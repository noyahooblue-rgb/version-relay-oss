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
//   - the network: the largest file this task sent, downloaded for up to
//     diagWindow over one connection and then over four (byte ranges),
//     read and thrown away (never written to disk). The rate comes from
//     what arrived in that time, so a slow or cut connection still gives
//     a number;
//   - the local disk: up to 256 MiB read from the local file;
//   - proxy and round trip: whether the JFrog address goes through a
//     proxy, and the time of one HEAD.
//
// Its verdict compares one connection's upload rate with one
// connection's download rate, and all connections together with four:
// 70 % or more of either means the network is the limit. Every request is a GET or HEAD through artifactoryDo's
// method/path gate: nothing is written and nothing is deleted.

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
	// Uncertain: some counted files may have been deployed by
	// checksum (the CLI's content lookup could not run), so MBps may
	// be too high. The page says 可能含秒传; the diagnosis never calls
	// the network the limit on such a rate when it beats the download.
	Uncertain  bool    `json:"checksum_unknown,omitempty"`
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
	if s.Uncertain {
		t += "；未能确认是否有文件秒传，速度可能偏高"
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
		if f.MaybeHit {
			s.Uncertain = true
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
	DiagRetried      = "retried"
	DiagUncertain    = "uncertain" // upload faster than download: likely checksum deploys
)

// diagSample is the most each measurement reads, diagWindow the longest
// a download measurement runs. diagMinSample: less than this is no rate.
var (
	diagSample    int64 = 256 * mib
	diagWindow          = 20 * time.Second
	diagMinSample int64 = 256 << 10
)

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
	// ConnMBps is the sample file's own upload rate over its one
	// connection (0 = unknown, it shared a CLI call): with several files
	// at once UploadMBps is the sum of the connections.
	ConnMBps float64 `json:"conn_mb_s,omitempty"`
	// Retried: the sample file was sent more than once, and there was no
	// other to take a connection's rate from.
	Retried    bool    `json:"retried,omitempty"`
	Uncertain  bool    `json:"checksum_unknown,omitempty"`
	SingleMBps float64 `json:"single_mb_s,omitempty"`
	QuadMBps   float64 `json:"quad_mb_s,omitempty"`
	DiskMBps   float64 `json:"disk_mb_s,omitempty"`
	RTTMS      int64   `json:"rtt_ms,omitempty"`
	// ViaProxy: the JFrog address goes through a proxy. The address
	// itself is never kept here (task records are shown to every
	// version admin; the address is for system admins, self_check).
	ViaProxy bool    `json:"via_proxy,omitempty"`
	Ratio    float64 `json:"ratio,omitempty"` // one connection: upload ÷ download
	// Cut: a download was cut off by the other side (JFrog or a device
	// in between) before its time was up.
	Cut        bool   `json:"cut,omitempty"`
	Verdict    string `json:"verdict,omitempty"`
	Conclusion string `json:"conclusion"`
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
	// One quoted cmd argument: drop characters that would break it.
	val = strings.Map(func(r rune) rune {
		if r == '"' || r == '%' || r == '^' || r == '&' || r == '|' || r == '<' || r == '>' || r < 0x20 {
			return -1
		}
		return r
	}, val)
	return proxy, fmt.Sprintf(`setx NO_PROXY "%s" /M`, val)
}

// diagnosisTarget picks the largest file the task actually sent. One
// with a connection of its own that was never cut goes first: only its
// time is one connection's rate.
func diagnosisTarget(t *Task) (FileEntry, FolderResult, bool) {
	var best FileEntry
	found := false
	for _, f := range t.Files {
		if f.State != FileUploaded || f.ChecksumHit || f.DurationMS <= 0 {
			continue
		}
		if !found || cleanWindow(f) && !cleanWindow(best) || cleanWindow(f) == cleanWindow(best) && f.Size > best.Size {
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

// cleanWindow: the file's time is that of sending it once over one
// connection, and it is big enough for a rate.
func cleanWindow(f FileEntry) bool {
	return !f.BatchWindow && f.Retries == 0 && f.Size >= bigFile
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
	d := &SpeedDiag{State: "running", StartedAt: time.Now(), File: f.Rel, UploadMBps: t.Speed.MBps, Uncertain: t.Speed.Uncertain}
	d.Retried = f.Retries > 0
	if !f.BatchWindow && !d.Retried {
		d.ConnMBps = mbps(f.Size, f.FinishedAt.Sub(f.StartedAt))
		d.Uncertain = f.MaybeHit
	}
	m.setDiag(id, d)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Minute)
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
		d.Conclusion = "自诊断未完成：" + transferErrText(msg) + "（只读，不影响已完成的上传）"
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
	d.ViaProxy = proxyFor(cfg.URL) != ""
	n := diagSample
	if size < n {
		n = size
	}

	if rtt, err := u.headRTT(ctx, repoPath); err == nil {
		d.RTTMS = rtt.Milliseconds()
	}
	var got int64
	got, d.SingleMBps, d.Cut, err = u.measureDownload(ctx, repoPath, n, 1)
	if err != nil {
		return fail("单连接下载：" + err.Error())
	}
	d.SampleBytes = got
	// Fresh connections so the four really run side by side.
	u.Close()
	if _, rate, cut, err := u.measureDownload(ctx, repoPath, n, 4); err == nil {
		d.QuadMBps = rate
		d.Cut = d.Cut || cut
	}
	// Local disk: the same bytes from the local copy.
	if fh, err := os.Open(local); err == nil {
		start := time.Now()
		rd, _ := io.Copy(io.Discard, io.LimitReader(fh, n))
		_ = fh.Close()
		d.DiskMBps = mbps(rd, time.Since(start))
	}
	d.State = "done"
	judgeSpeed(&d)
	return d
}

// measureDownload reads the first n bytes of repoPath over conns
// connections, for at most diagWindow, and returns the rate of what
// arrived. cut: the other side ended a download early. An error means
// too little arrived to tell a rate.
func (u *HTTPUploader) measureDownload(ctx context.Context, repoPath string, n int64, conns int) (got int64, rate float64, cut bool, err error) {
	wctx, cancel := context.WithTimeout(ctx, diagWindow)
	defer cancel()
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		part = n / int64(conns)
	)
	start := time.Now()
	for i := range int64(conns) {
		off, ln := i*part, part
		if i == int64(conns)-1 {
			ln = n - off
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, e := u.getRange(wctx, repoPath, off, ln)
			mu.Lock()
			defer mu.Unlock()
			got += g
			if e != nil && wctx.Err() == nil {
				cut = cut || g > 0
			}
			if e != nil && err == nil {
				err = e
			}
		}()
	}
	wg.Wait()
	took := time.Since(start)
	if ctx.Err() != nil {
		return got, 0, cut, ctx.Err()
	}
	if err != nil && got < min(diagMinSample, n) {
		if wctx.Err() != nil {
			err = fmt.Errorf("%d 秒内几乎没有收到数据", int(diagWindow.Seconds()))
		}
		return got, 0, cut, err
	}
	return got, mbps(got, took), cut, nil
}

// judgeSpeed sets Ratio, Verdict and the one-sentence conclusion.
func judgeSpeed(d *SpeedDiag) {
	if d.SingleMBps <= 0 {
		d.Verdict = DiagFailed
		d.Conclusion = "自诊断未能测出下载速度"
		return
	}
	up := d.UploadMBps
	head := fmt.Sprintf("本次上传 %.1f MB/s", up)
	if d.ConnMBps > 0 {
		up = d.ConnMBps
		head += fmt.Sprintf("，最大的文件单连接上传 %.1f MB/s", up)
	}
	d.Ratio = up / d.SingleMBps
	head += fmt.Sprintf("，单连接下载 %.1f MB/s（%.0f%%）", d.SingleMBps, d.Ratio*100)
	if d.QuadMBps > 0 {
		head += fmt.Sprintf("，四连接下载 %.1f MB/s", d.QuadMBps)
	}
	if d.DiskMBps > 0 {
		head += fmt.Sprintf("，本机磁盘读 %.1f MB/s", d.DiskMBps)
	}
	if d.RTTMS > 0 {
		head += fmt.Sprintf("，往返 %d ms", d.RTTMS)
	}
	if d.Cut {
		head += "，测速中途连接被对方断开过，按已收到的数据计算"
	}
	// full: all connections together carried what the network can.
	full := d.QuadMBps > 0 && d.UploadMBps >= 0.7*d.QuadMBps && d.UploadMBps <= 1.05*d.QuadMBps
	switch {
	case d.Uncertain && (full || d.Ratio >= 0.7 && !d.Retried):
		// Counted files JFrog may have taken by checksum: the real
		// transfer was slower than this, so it cannot prove a limit.
		d.Verdict = DiagUncertain
		d.Conclusion = head + "。结论：有文件可能是秒传（没有实际传输），这次的速度不能用来判断瓶颈；换一次全新内容的发版再看"
	case d.ConnMBps == 0 && d.UploadMBps > 1.05*max(d.SingleMBps, d.QuadMBps):
		// Faster than the network can carry one connection: bytes were
		// not all sent, i.e. checksum deploys were counted.
		d.Verdict = DiagUncertain
		d.Conclusion = head + "。结论：上传比下载还快，说明有文件是秒传（没有实际传输），这次的速度不能用来判断瓶颈；换一次全新内容的发版再看"
	case d.Ratio >= 0.7 && !d.Retried || full:
		d.Verdict = DiagNetworkLimit
		d.Conclusion = head + "。结论：网络本身就这么快，上传已到顶"
		if full && d.Ratio < 0.7 {
			d.Conclusion += "（几个文件同时传，合计已接近四连接下载）"
		} else if !full && d.QuadMBps > d.SingleMBps*1.5 {
			d.Conclusion += "；四连接明显更快，说明每条连接各有上限：多个大文件同时传能缩短总时间，单个大文件不会变快"
		}
	case d.Retried:
		d.Verdict = DiagRetried
		d.Conclusion = head + "。结论：最大的文件中途断过、从头重传，拖慢了上传，这次的速度不能用来判断瓶颈"
	case d.ViaProxy:
		d.Verdict = DiagProxy
		d.Conclusion = head + "。结论：JFrog 地址走了代理，建议加入 NO_PROXY（系统管理员可在 JFrog 设置页查看命令）"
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

// cliMinChecksumDeploy: the CLI does not ask JFrog for the content of
// smaller files, it sends them.
const cliMinChecksumDeploy = 10 << 10

// markKnownContent (Path A, before the transfer) marks the missing
// files JFrog already holds by content as checksum hits, so their time
// never counts as a transfer rate. If the lookup cannot run, every file
// the CLI would try to checksum-deploy (≥ 10 KiB, its default
// threshold) is marked MaybeHit instead. Read-only: one AQL search per
// 100 files.
func (m *Manager) markKnownContent(id string, idx int, fr FolderResult, missing []string, manifest map[string]fileCheck) {
	var want []string
	seen := map[string]bool{}
	for _, rel := range missing {
		c := manifest[rel]
		h := strings.ToLower(c.SHA1)
		if c.Size >= cliMinChecksumDeploy && h != "" && !seen[h] {
			seen[h] = true
			want = append(want, h)
		}
	}
	if len(want) == 0 || m.cli == nil {
		return
	}
	known, err := func() (map[string]bool, error) {
		cfg, err := LoadHTTPServerConfig(m.cli.HomeDir, m.cli.ServerID)
		if err != nil {
			return nil, err
		}
		u, err := NewHTTPUploader(*cfg)
		if err != nil {
			return nil, err
		}
		defer u.Close()
		ctx, cancel := context.WithTimeout(m.ctx, 2*time.Minute)
		defer cancel()
		return u.knownSHA1(ctx, want)
	}()
	missingSet := map[string]bool{}
	for _, rel := range missing {
		missingSet[rel] = true
	}
	hits := 0
	m.mutate(id, func(t *Task) {
		for i := range t.Files {
			f := &t.Files[i]
			rel := strings.TrimPrefix(f.Rel, fr.Name+"/")
			if f.Sub != fr.Name || !missingSet[rel] || manifest[rel].Size < cliMinChecksumDeploy {
				continue
			}
			if err != nil {
				f.MaybeHit = true
				continue
			}
			if known[strings.ToLower(manifest[rel].SHA1)] {
				f.ChecksumHit = true
				hits++
			}
		}
	})
	if err != nil {
		m.logTask(id, "文件夹 "+fr.Name+"：未能只读查询 JFrog 已有内容（"+netErrText(err.Error())+"），本次速度可能含秒传")
	} else if hits > 0 {
		m.logTask(id, fmt.Sprintf("文件夹 %s：%d 个文件的内容 JFrog 已有，将秒传，不计入速度", fr.Name, hits))
	}
}

// netErrText turns a network/HTTP error into words without addresses:
// net/http errors carry the request URL and proxy host:port, which must
// not reach the page or the audit log (rc6 B3 walkthrough P1-2).
func netErrText(msg string) string {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "jfrog cli 配置"), strings.Contains(msg, "读取 JFrog CLI 配置失败"):
		return "读不到 JFrog CLI 配置"
	case strings.Contains(low, "timeout"), strings.Contains(low, "deadline exceeded"):
		return "连接 JFrog 超时"
	case strings.Contains(low, "proxyconnect"):
		return "经代理连接 JFrog 失败"
	case strings.Contains(low, "connection refused"), strings.Contains(low, "no such host"), strings.Contains(low, "connectex"), strings.Contains(low, "dial tcp"):
		return "连接不上 JFrog"
	case strings.Contains(low, "certificate"), strings.Contains(low, "tls"):
		return "与 JFrog 的 TLS 握手失败"
	}
	// Our own texts ("下载返回 403", "AQL 查询返回 500") carry no address.
	if i := strings.Index(msg, "返回 "); i >= 0 {
		return strings.TrimSpace(msg[i:])
	}
	if !strings.ContainsAny(msg, ":/\\") {
		return msg
	}
	return "网络请求失败"
}
