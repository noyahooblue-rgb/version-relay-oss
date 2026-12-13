package jfrog

// rc6 batch 3 (design "JFrog 上传慢"): every publish measures its own
// speed and, afterwards, diagnoses where the time went — read-only.
//
// The time to put one file on JFrog is the bytes to send divided by
// the rate of its one connection. Checksum deploy is the only way to
// send fewer bytes and only works for content JFrog already holds; a
// single file never uses more than one connection (CLI v1, CLI v2 and
// Path B alike). So the question for a slow publish is whether the
// connection is the limit (nothing to gain on this side) or something
// slows it down: a proxy, the local disk, or the program itself.
//
// SpeedSummary comes from the per-file transfer windows the task
// already records. SpeedDiag (after the task, in the background, off
// with publish config self_diagnosis_off) measures:
//   - the network: the first 256 MiB of the largest file this task
//     sent, downloaded once over one connection and once over four
//     (byte ranges), read and thrown away (never written to disk);
//   - the local disk: the same 256 MiB read from the local file;
//   - proxy and round trip: whether the JFrog address goes through a
//     proxy, and the time of one HEAD.
// Its verdict is upload rate ÷ single-connection download rate: 70 %
// or more means the network is the limit. Every request is a GET or
// HEAD through artifactoryDo's method/path gate: nothing is written
// and nothing is deleted.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// SpeedSummary is a task's transfer rate: bytes actually sent (files
// deployed by checksum excluded) over the merged time windows in which
// transfers ran.
type SpeedSummary struct {
	Bytes      int64   `json:"bytes"`
	Files      int     `json:"files"`
	TransferMS int64   `json:"transfer_ms"`
	MBps       float64 `json:"mb_s"`
	HitFiles   int     `json:"checksum_hit_files,omitempty"`
	HitBytes   int64   `json:"checksum_hit_bytes,omitempty"`
}

// Text is the one-line form used in the task log.
func (s *SpeedSummary) Text() string {
	t := fmt.Sprintf("实际传输 %d 个文件 %s，用时 %s，平均 %.1f MB/s", s.Files, fmtBytes(s.Bytes), fmtMS(s.TransferMS), s.MBps)
	if s.HitFiles > 0 {
		t += fmt.Sprintf("；另有 %d 个文件（%s）秒传，不计入速度", s.HitFiles, fmtBytes(s.HitBytes))
	}
	return t
}

const mib = 1 << 20

func mbps(bytes int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return float64(bytes) / mib / d.Seconds()
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= mib:
		return fmt.Sprintf("%.1f MB", float64(n)/mib)
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func fmtMS(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d < time.Minute {
		return fmt.Sprintf("%.1f 秒", d.Seconds())
	}
	return fmt.Sprintf("%d 分 %d 秒", int(d.Minutes()), int(d.Seconds())%60)
}

// computeSpeed sums the uploaded files' bytes and merges their windows
// (parallel files overlap; folders run one after another). nil when the
// task sent nothing.
func computeSpeed(t *Task) *SpeedSummary {
	type span struct{ a, b time.Time }
	var spans []span
	s := &SpeedSummary{}
	for _, f := range t.Files {
		if f.State != FileUploaded {
			continue
		}
		if f.ChecksumHit {
			s.HitFiles++
			s.HitBytes += f.Size
			continue
		}
		if f.StartedAt.IsZero() || !f.FinishedAt.After(f.StartedAt) {
			continue
		}
		s.Files++
		s.Bytes += f.Size
		spans = append(spans, span{f.StartedAt, f.FinishedAt})
	}
	if s.Files == 0 && s.HitFiles == 0 {
		return nil
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].a.Before(spans[j].a) })
	var total time.Duration
	var cur span
	for i, sp := range spans {
		if i == 0 {
			cur = sp
			continue
		}
		if !sp.a.After(cur.b) {
			if sp.b.After(cur.b) {
				cur.b = sp.b
			}
			continue
		}
		total += cur.b.Sub(cur.a)
		cur = sp
	}
	if len(spans) > 0 {
		total += cur.b.Sub(cur.a)
	}
	s.TransferMS = total.Milliseconds()
	s.MBps = mbps(s.Bytes, total)
	return s
}

// Diagnosis verdicts.
const (
	DiagNetworkLimit = "network_limit" // 网络到顶
	DiagProxy        = "proxy"
	DiagDisk         = "disk"
	DiagLatency      = "latency"
	DiagProgram      = "program"
	DiagSkipped      = "skipped"
	DiagFailed       = "failed"
)

// diagSample is how much of the file each measurement reads.
var diagSample int64 = 256 * mib

// diagMinUpload: below this the upload rate is noise (connection set-up
// dominates), so no diagnosis is run.
var diagMinUpload int64 = 32 * mib

// SpeedDiag is the read-only self-diagnosis of one finished task.
type SpeedDiag struct {
	State       string    `json:"state"` // running | done | skipped | failed
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at,omitempty"`
	File        string    `json:"file,omitempty"` // manifest-relative name of the sample file
	SampleBytes int64     `json:"sample_bytes,omitempty"`
	UploadMBps  float64   `json:"upload_mb_s,omitempty"`
	SingleMBps  float64   `json:"single_mb_s,omitempty"`
	QuadMBps    float64   `json:"quad_mb_s,omitempty"`
	DiskMBps    float64   `json:"disk_mb_s,omitempty"`
	RTTMS       int64     `json:"rtt_ms,omitempty"`
	Proxy       string    `json:"proxy,omitempty"`
	Ratio       float64   `json:"ratio,omitempty"` // upload ÷ single download
	Verdict     string    `json:"verdict,omitempty"`
	Conclusion  string    `json:"conclusion"`
}

// proxyFunc is the proxy choice the uploads use (a seam for tests:
// net/http reads the environment once per process).
var proxyFunc = http.ProxyFromEnvironment

// proxyFor returns the proxy (scheme://host:port, no credentials) the
// environment selects for rawURL, or "".
func proxyFor(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	p, err := proxyFunc(&http.Request{URL: u})
	if err != nil || p == nil {
		return ""
	}
	return p.Scheme + "://" + p.Host
}

// proxyInfo reports the proxy the JFrog address goes through and the
// cmd line that bypasses it ("" when no proxy or no configured server).
func (m *Manager) proxyInfo() (proxy, cmd string) {
	if m.cli == nil {
		return "", ""
	}
	cfg, err := LoadHTTPServerConfig(m.cli.HomeDir, m.cli.ServerID)
	if err != nil {
		return "", ""
	}
	proxy = proxyFor(cfg.URL)
	if proxy == "" {
		return "", ""
	}
	u, _ := url.Parse(cfg.URL)
	host := u.Hostname()
	cur := os.Getenv("NO_PROXY")
	if cur == "" {
		cur = os.Getenv("no_proxy")
	}
	val := host
	if cur != "" {
		val = cur + "," + host
	}
	return proxy, fmt.Sprintf(`setx NO_PROXY "%s" /M`, val)
}

// diagnosisTarget picks the largest file the task actually sent.
func diagnosisTarget(t *Task) (FileEntry, FolderResult, bool) {
	var best FileEntry
	found := false
	for _, f := range t.Files {
		if f.State != FileUploaded || f.ChecksumHit || f.DurationMS <= 0 {
			continue
		}
		if !found || f.Size > best.Size {
			best, found = f, true
		}
	}
	if !found {
		return FileEntry{}, FolderResult{}, false
	}
	for _, fr := range t.Folders {
		if fr.Name == best.Sub {
			return best, fr, true
		}
	}
	return FileEntry{}, FolderResult{}, false
}

// startSpeedDiag runs the diagnosis of a finished task in the
// background (Close waits for it). It records why when it does not run.
func (m *Manager) startSpeedDiag(id string) {
	if m.PublishConfig().SelfDiagnosisOff || m.cli == nil {
		return
	}
	t, ok := m.getCopy(id)
	if !ok || t.Speed == nil || t.Speed.Bytes < diagMinUpload {
		return
	}
	f, fr, ok := diagnosisTarget(t)
	if !ok {
		return
	}
	layerAbs, err := m.layerAbs(t.LayerRel)
	if err != nil {
		return
	}
	local := layerAbs + string(os.PathSeparator) + strings.ReplaceAll(f.Rel, "/", string(os.PathSeparator))
	repoPath := fr.TargetPrefix + strings.TrimPrefix(f.Rel, fr.Name+"/")
	d := &SpeedDiag{State: "running", StartedAt: time.Now(), File: f.Rel, UploadMBps: t.Speed.MBps}
	m.setDiag(id, d)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(m.ctx, 15*time.Minute)
		defer cancel()
		res := m.runSpeedDiag(ctx, *d, local, repoPath, f.Size)
		res.FinishedAt = time.Now()
		m.setDiag(id, &res)
		if m.audit != nil {
			m.audit(t.User, t.IP, "JFrog 上传自诊断", t.LayerRel, fmt.Sprintf("任务 %s：%s", id, res.Conclusion))
		}
	}()
}

func (m *Manager) setDiag(id string, d *SpeedDiag) {
	m.mutate(id, func(t *Task) { t.Diag = d })
}

func (m *Manager) runSpeedDiag(ctx context.Context, d SpeedDiag, local, repoPath string, size int64) SpeedDiag {
	fail := func(msg string) SpeedDiag {
		d.State, d.Verdict = "failed", DiagFailed
		d.Conclusion = "自诊断未完成：" + m.scrubDetail(msg) + "（只读，不影响已完成的上传）"
		return d
	}
	cfg, err := LoadHTTPServerConfig(m.cli.HomeDir, m.cli.ServerID)
	if err != nil {
		return fail(err.Error())
	}
	u, err := NewHTTPUploader(*cfg)
	if err != nil {
		return fail(err.Error())
	}
	defer u.Close()
	d.Proxy = proxyFor(cfg.URL)
	n := diagSample
	if size < n {
		n = size
	}
	d.SampleBytes = n

	if rtt, err := u.headRTT(ctx, repoPath); err == nil {
		d.RTTMS = rtt.Milliseconds()
	}
	// One connection.
	start := time.Now()
	got, err := u.getRange(ctx, repoPath, 0, n)
	if err != nil {
		return fail("单连接下载：" + err.Error())
	}
	d.SingleMBps = mbps(got, time.Since(start))
	// Four connections, a quarter each, fresh connections so the
	// four really run side by side.
	u.Close()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var quadErr error
	var quadGot int64
	part := n / 4
	start = time.Now()
	for i := int64(0); i < 4; i++ {
		off, ln := i*part, part
		if i == 3 {
			ln = n - off
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, err := u.getRange(ctx, repoPath, off, ln)
			mu.Lock()
			quadGot += g
			if err != nil && quadErr == nil {
				quadErr = err
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if quadErr == nil {
		d.QuadMBps = mbps(quadGot, time.Since(start))
	}
	// Local disk: the same bytes from the local copy.
	if fh, err := os.Open(local); err == nil {
		start = time.Now()
		rd, _ := io.Copy(io.Discard, io.LimitReader(fh, n))
		_ = fh.Close()
		d.DiskMBps = mbps(rd, time.Since(start))
	}
	d.State = "done"
	judgeSpeed(&d)
	return d
}

// judgeSpeed sets Ratio, Verdict and the one-sentence conclusion.
func judgeSpeed(d *SpeedDiag) {
	if d.SingleMBps <= 0 {
		d.Verdict = DiagFailed
		d.Conclusion = "自诊断未能测出下载速度"
		return
	}
	d.Ratio = d.UploadMBps / d.SingleMBps
	head := fmt.Sprintf("本次上传 %.1f MB/s，单连接下载 %.1f MB/s（%.0f%%）", d.UploadMBps, d.SingleMBps, d.Ratio*100)
	if d.QuadMBps > 0 {
		head += fmt.Sprintf("，四连接下载 %.1f MB/s", d.QuadMBps)
	}
	if d.DiskMBps > 0 {
		head += fmt.Sprintf("，本机磁盘读 %.1f MB/s", d.DiskMBps)
	}
	if d.RTTMS > 0 {
		head += fmt.Sprintf("，往返 %d ms", d.RTTMS)
	}
	switch {
	case d.Ratio >= 0.7:
		d.Verdict = DiagNetworkLimit
		d.Conclusion = head + "。结论：网络本身就这么快，上传已到顶"
		if d.QuadMBps > d.SingleMBps*1.5 {
			d.Conclusion += "；四连接明显更快，说明单连接被限速，可请 JFrog 管理员评估分片上传（需云存储）"
		}
	case d.Proxy != "":
		d.Verdict = DiagProxy
		d.Conclusion = head + "。结论：JFrog 地址走了代理（" + d.Proxy + "），建议加入 NO_PROXY"
	case d.DiskMBps > 0 && d.DiskMBps < d.SingleMBps:
		d.Verdict = DiagDisk
		d.Conclusion = head + "。结论：本机磁盘读得比网络慢，可能是杀毒软件扫描或磁盘繁忙"
	case d.RTTMS >= 100:
		d.Verdict = DiagLatency
		d.Conclusion = head + "。结论：到 JFrog 的往返延迟偏高，单连接上传受延迟拖累"
	default:
		d.Verdict = DiagProgram
		d.Conclusion = head + "。结论：网络和磁盘都比上传快，瓶颈在上传程序本身，可换另一种传输方式对比"
	}
}
