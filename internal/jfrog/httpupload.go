package jfrog

// rc5 §16.2 Path B: native HTTP upload, an EXPERIMENTAL switch that is
// off by default (jfrog.transport_experimental: http). Path A (the
// official CLI) stays the default; this exists so G-B can measure both
// on the same machine and the user can decide.
//
// The three things rc2's own HTTP upload lacked are built in:
//   - checksum deploy first (X-Checksum-Deploy: true, no body): a file
//     the server already holds by content is linked, not re-sent;
//   - the system proxy (HTTP_PROXY / HTTPS_PROXY / NO_PROXY);
//   - every response body is drained before it is closed, so the
//     connection goes back to the pool and is reused.
//
// Address and credentials come from the JFrog CLI's own configuration
// (jfrog-cli.conf under the CLI home); nothing is stored a second time.
//
// Structural zero deletion: every request goes through artifactoryDo,
// which calls CheckArtifactoryRequest BEFORE building the request. The
// only methods are GET, HEAD, PUT and POST to /api/search/aql. There is
// no overwrite parameter on any PUT; a file already present is caught by
// the pre-check, as on Path A.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// TransportHTTP is the only accepted value of jfrog.transport_experimental.
const TransportHTTP = "http"

// ErrHTTPForbidden is a PUT the server refused with 403 (as on Path A,
// the post-upload snapshot decides whether an identical file is there).
var ErrHTTPForbidden = errors.New("Artifactory 拒绝写入（403）")

// HTTPServerConfig is the part of one jfrog-cli.conf server entry Path B
// needs. Secrets never leave this struct except as request headers.
type HTTPServerConfig struct {
	ServerID    string
	URL         string // Artifactory base URL, ending in "/"
	User        string
	Password    string
	APIKey      string
	AccessToken string
}

// LoadHTTPServerConfig reads the CLI's own configuration file in homeDir
// and returns serverID's entry (or the default one when serverID is "").
func LoadHTTPServerConfig(homeDir, serverID string) (*HTTPServerConfig, error) {
	data, err := os.ReadFile(filepath.Join(homeDir, "jfrog-cli.conf"))
	if err != nil {
		return nil, fmt.Errorf("读取 JFrog CLI 配置失败（请先执行 jfrog rt config）: %w", err)
	}
	var doc struct {
		Artifactory []struct {
			ServerID    string `json:"serverId"`
			URL         string `json:"url"`
			User        string `json:"user"`
			Password    string `json:"password"`
			APIKey      string `json:"apiKey"`
			AccessToken string `json:"accessToken"`
			IsDefault   bool   `json:"isDefault"`
		} `json:"artifactory"`
		Enc bool `json:"enc"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("JFrog CLI 配置不是可解析的 JSON: %w", err)
	}
	if doc.Enc {
		return nil, fmt.Errorf("JFrog CLI 配置已加密，实验传输无法读取凭据；请改回默认传输（CLI）")
	}
	for _, a := range doc.Artifactory {
		if (serverID != "" && a.ServerID == serverID) || (serverID == "" && (a.IsDefault || len(doc.Artifactory) == 1)) {
			u := strings.TrimSpace(a.URL)
			if u == "" {
				return nil, fmt.Errorf("JFrog CLI 配置里服务器 %q 没有地址", a.ServerID)
			}
			if !strings.HasSuffix(u, "/") {
				u += "/"
			}
			return &HTTPServerConfig{
				ServerID: a.ServerID, URL: u, User: a.User, Password: a.Password,
				APIKey: a.APIKey, AccessToken: a.AccessToken,
			}, nil
		}
	}
	if serverID != "" {
		return nil, fmt.Errorf("JFrog CLI 配置里没有服务器 %q", serverID)
	}
	return nil, fmt.Errorf("JFrog CLI 配置里没有默认服务器")
}

// HTTPUploader is the Path B transport.
type HTTPUploader struct {
	cfg    HTTPServerConfig
	base   *url.URL
	client *http.Client
	mode   atomic.Int32 // credMode in use; see authMode
}

// NewHTTPUploader builds the uploader. The transport reads the system
// proxy from the environment and keeps connections alive.
func NewHTTPUploader(cfg HTTPServerConfig) (*HTTPUploader, error) {
	base, err := url.Parse(cfg.URL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("JFrog 地址无效: %q", cfg.URL)
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   MaxConnections * 2,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 10 * time.Minute,
		ExpectContinueTimeout: time.Second,
	}
	return &HTTPUploader{cfg: cfg, base: base, client: &http.Client{
		Transport: tr,
		// A redirect would re-send a PUT somewhere this code never
		// checked; refuse it.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Close releases idle connections.
func (u *HTTPUploader) Close() {
	if tr, ok := u.client.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

// artifactoryDo is the ONE place an Artifactory HTTP request is made.
// The method/path gate runs before the request exists; the response
// body is always drained and closed, the status and a capped excerpt
// of the body are returned.
func (u *HTTPUploader) artifactoryDo(ctx context.Context, method, repoPath string, body io.Reader, size int64, header http.Header) (int, string, error) {
	if err := CheckArtifactoryRequest(method, "/"+strings.TrimLeft(repoPath, "/")); err != nil {
		return 0, "", err
	}
	mode := u.authMode()
	status, text, err := u.send(ctx, method, repoPath, body, size, header, mode)
	// A 401 on a bodiless request (the checksum deploy, which always comes
	// first) switches to the other credential kind once and retries; the
	// switch sticks, so the content PUT that may follow uses it directly.
	if err == nil && status == http.StatusUnauthorized && body == nil {
		if alt, ok := u.altMode(mode); ok {
			u.mode.CompareAndSwap(int32(mode), int32(alt))
			return u.send(ctx, method, repoPath, nil, 0, header, alt)
		}
	}
	return status, text, err
}

func (u *HTTPUploader) send(ctx context.Context, method, repoPath string, body io.Reader, size int64, header http.Header, mode credMode) (int, string, error) {
	target := u.base.JoinPath(splitEscapedPath(repoPath)...)
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return 0, "", err
	}
	if body != nil {
		req.ContentLength = size
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	u.authorize(req, mode)
	resp, err := u.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	_, _ = io.Copy(io.Discard, resp.Body) // drain: the connection is reused
	_ = resp.Body.Close()
	return resp.StatusCode, string(excerpt), nil
}

// splitEscapedPath keeps each path segment literal (spaces, brackets,
// non-ASCII): JoinPath escapes them, never interprets them.
func splitEscapedPath(p string) []string {
	var out []string
	for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

// credMode is which kind of credential a request carries.
type credMode int32

const (
	credPersistent credMode = iota // API key, or user + password
	credBearer                     // access token
)

func (u *HTTPUploader) hasPersistent() bool {
	return u.cfg.APIKey != "" || (u.cfg.User != "" && u.cfg.Password != "")
}

// authMode is the credential kind to use now. Persistent credentials win
// when present: CLI 1.39.x keeps user/password next to a one-hour access
// token (plus a refresh token Path B may not use — the token endpoint is
// outside the request gate), so preferring the token would make every
// upload fail with 401 an hour after "jfrog rt config".
func (u *HTTPUploader) authMode() credMode {
	return credMode(u.mode.Load())
}

func (u *HTTPUploader) altMode(m credMode) (credMode, bool) {
	if m == credPersistent && u.hasPersistent() && u.cfg.AccessToken != "" {
		return credBearer, true
	}
	if m == credBearer && u.hasPersistent() {
		return credPersistent, true
	}
	return m, false
}

// authorize sets the credential header. Secrets go only into the header,
// never into an error, a log line or the task record.
func (u *HTTPUploader) authorize(req *http.Request, m credMode) {
	if m == credBearer && u.cfg.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+u.cfg.AccessToken)
		return
	}
	switch {
	case u.cfg.APIKey != "":
		req.Header.Set("X-JFrog-Art-Api", u.cfg.APIKey)
	case u.cfg.User != "" && u.cfg.Password != "":
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.cfg.User+":"+u.cfg.Password)))
	case u.cfg.AccessToken != "":
		req.Header.Set("Authorization", "Bearer "+u.cfg.AccessToken)
	}
}

// HTTPPutResult says how a file got there.
type HTTPPutResult struct {
	ChecksumHit bool // deployed by checksum, no content sent
	SentBytes   int64
}

// PutFile uploads localPath to targetPath (repo-relative, "<repo>/<…>").
// It first tries checksum deploy; only on a miss is the content sent,
// with the three checksum headers so the server verifies it.
func (u *HTTPUploader) PutFile(ctx context.Context, localPath, targetPath string, want fileCheck) (HTTPPutResult, error) {
	if want.SHA1 == "" || want.MD5 == "" {
		return HTTPPutResult{}, fmt.Errorf("本地校验值不全，不能上传 %s", targetPath)
	}
	sums := http.Header{}
	sums.Set("X-Checksum-Sha1", want.SHA1)
	sums.Set("X-Checksum", want.MD5)

	deploy := sums.Clone()
	deploy.Set("X-Checksum-Deploy", "true")
	status, text, err := u.artifactoryDo(ctx, http.MethodPut, targetPath, nil, 0, deploy)
	if err != nil {
		return HTTPPutResult{}, err
	}
	switch {
	case status == http.StatusOK || status == http.StatusCreated:
		return HTTPPutResult{ChecksumHit: true}, nil
	case status == http.StatusForbidden:
		return HTTPPutResult{}, ErrHTTPForbidden
	case status != http.StatusNotFound:
		return HTTPPutResult{}, fmt.Errorf("秒传请求失败（HTTP %d）: %s", status, tailText(text, 200))
	}

	f, err := os.Open(localPath)
	if err != nil {
		return HTTPPutResult{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return HTTPPutResult{}, err
	}
	if fi.Size() != want.Size {
		return HTTPPutResult{}, fmt.Errorf("本地文件 %s 大小已变（%d，清单 %d），不上传", targetPath, fi.Size(), want.Size)
	}
	counter := &countingReader{r: f}
	status, text, err = u.artifactoryDo(ctx, http.MethodPut, targetPath, counter, fi.Size(), sums)
	if err != nil {
		return HTTPPutResult{SentBytes: counter.n}, err
	}
	switch {
	case status == http.StatusOK || status == http.StatusCreated:
		return HTTPPutResult{SentBytes: counter.n}, nil
	case status == http.StatusForbidden:
		return HTTPPutResult{SentBytes: counter.n}, ErrHTTPForbidden
	}
	return HTTPPutResult{SentBytes: counter.n}, fmt.Errorf("上传失败（HTTP %d）: %s", status, tailText(text, 200))
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// httpTransfer is Path B's transfer step for one folder batch: up to
// connections() workers, each file checksum-deploy first. A stop request
// takes effect between files (the files in flight finish). Files the
// server refused with 403 go into refused; the caller's fresh snapshot
// decides what actually landed.
func (m *Manager) httpTransfer(ctx context.Context, id string, idx int, folderAbs string, fr FolderResult, batch []string, manifest map[string]fileCheck, refused map[string]bool, mu *sync.Mutex) error {
	prog := m.newBatchProgress(id, idx, fr.Name, batch, manifest)
	err := m.httpTransferTimed(ctx, id, folderAbs, fr, batch, manifest, prog, map[string]fileWindow{}, nil)
	mu.Lock()
	defer mu.Unlock()
	maps.Copy(refused, prog.refused)
	return err
}

// httpTransferTimed is httpTransfer that also records each file's own
// transfer window into windows (guarded by prog.mu; rc6 B3) and takes
// its connections from share.
func (m *Manager) httpTransferTimed(ctx context.Context, id string, folderAbs string, fr FolderResult, batch []string, manifest map[string]fileCheck, prog *batchProgress, windows map[string]fileWindow, share *connShare) error {
	// rc6 B3: largest first, so the total is not stretched by a big
	// file that only starts when the small ones are done (ties keep
	// the manifest order).
	batch = bySizeDesc(batch, manifest)
	type job struct {
		rel     string
		release func(sent bool)
	}
	jobs := make(chan job)
	var wg sync.WaitGroup
	finished, hits := 0, 0 // guarded by prog.mu
	var firstErr error
	for range min(m.connections(), len(batch)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				rel := j.rel
				prog.beginFile(rel)
				fileStart := time.Now()
				res, err := m.HTTP.PutFile(ctx, filepath.Join(folderAbs, filepath.FromSlash(rel)), fr.TargetPrefix+rel, manifest[rel])
				fileEnd := time.Now()
				j.release(err == nil)
				prog.endFile(rel, err == nil)
				prog.mu.Lock()
				finished++
				if err == nil {
					windows[rel] = fileWindow{start: fileStart, end: fileEnd, hit: res.ChecksumHit}
				}
				if res.ChecksumHit {
					hits++
				}
				if errors.Is(err, ErrHTTPForbidden) {
					prog.refused[rel] = true
				} else if err != nil && firstErr == nil {
					firstErr = err
				}
				prog.mu.Unlock()
			}
		}()
	}
	left := make([]connCall, len(batch))
	for i, rel := range batch {
		left[i] = newConnCall([]string{rel}, manifest)
	}
	todo := batch
	var lookErr error
dispatch:
	for len(todo) > 0 {
		i, release := share.acquire(left...)
		rel := todo[i]
		todo, left = slices.Delete(slices.Clone(todo), i, i+1), slices.Delete(slices.Clone(left), i, i+1)
		if m.stopRequested(id) || m.aborted() {
			release(false)
			break
		}
		send, differ, err := m.lookAgain(id, prog.idx, fr, []string{rel}, manifest, share)
		if err != nil || len(differ) > 0 {
			release(false)
			lookErr = err // the caller's snapshot blocks a different file
			break
		}
		if len(send) == 0 {
			release(true)
			prog.present([]string{rel}, nil)
			continue
		}
		select {
		case jobs <- job{rel, release}: // the worker gives the connection back
		case <-ctx.Done():
			release(false)
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr == nil {
		firstErr = lookErr
	}
	m.logTask(id, fmt.Sprintf("文件夹 %s：实验传输完成 %d/%d 个请求，其中秒传命中 %d 个", fr.Name, finished, len(batch), hits))
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// rc6 B3 self-diagnosis reads (GET with Range, HEAD): kept here so
// every Artifactory request is built in this one file.
// getRange downloads [off, off+n) of repoPath and throws it away,
// returning the bytes read. GET only, through the request gate.
func (u *HTTPUploader) getRange(ctx context.Context, repoPath string, off, n int64) (int64, error) {
	if n <= 0 || off < 0 {
		return 0, fmt.Errorf("下载范围无效")
	}
	if err := CheckArtifactoryRequest(http.MethodGet, "/"+strings.TrimLeft(repoPath, "/")); err != nil {
		return 0, err
	}
	got, status, err := u.getRangeOnce(ctx, repoPath, off, n, u.authMode())
	if status == http.StatusUnauthorized {
		// As artifactoryDo: switch credential kind once and retry.
		mode := u.authMode()
		if alt, ok := u.altMode(mode); ok {
			u.mode.CompareAndSwap(int32(mode), int32(alt))
			got, _, err = u.getRangeOnce(ctx, repoPath, off, n, alt)
		}
	}
	return got, err
}

func (u *HTTPUploader) getRangeOnce(ctx context.Context, repoPath string, off, n int64, mode credMode) (int64, int, error) {
	target := u.base.JoinPath(splitEscapedPath(repoPath)...)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
	u.authorize(req, mode)
	resp, err := u.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return 0, resp.StatusCode, fmt.Errorf("下载返回 %d", resp.StatusCode)
	}
	// A server that ignores Range answers 200 with the whole file:
	// read only what was asked for, then drop the connection.
	got, err := io.Copy(io.Discard, io.LimitReader(resp.Body, n))
	return got, resp.StatusCode, err
}

// headRTT times one HEAD of repoPath (round trip incl. server time).
func (u *HTTPUploader) headRTT(ctx context.Context, repoPath string) (time.Duration, error) {
	start := time.Now()
	status, _, err := u.artifactoryDo(ctx, http.MethodHead, repoPath, nil, 0, nil)
	if err != nil {
		return 0, err
	}
	if status >= 400 {
		return 0, fmt.Errorf("HEAD 返回 %d", status)
	}
	return time.Since(start), nil
}

// knownSHA1 asks JFrog (read-only AQL, POST /api/search/aql only) which
// of the given SHA-1 values it already stores anywhere the configured
// account can read. Such a file is deployed by checksum (no bytes sent)
// by both the CLI and Path B. rc6 B3.
func (u *HTTPUploader) knownSHA1(ctx context.Context, sha1s []string) (map[string]bool, error) {
	const aqlPath = "/api/search/aql"
	if err := CheckArtifactoryRequest(http.MethodPost, aqlPath); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for todo := sha1s; len(todo) > 0; {
		ask := todo[:min(100, len(todo))]
		todo = todo[len(ask):]
		var terms []string
		for _, h := range ask {
			if !isHexSHA1(h) {
				continue
			}
			terms = append(terms, `{"actual_sha1":"`+h+`"}`)
		}
		if len(terms) == 0 {
			continue
		}
		// repo, path and name must be in the include list: Artifactory
		// refuses an AQL query from a non-admin account (the site has
		// Deploy/Read only) whose results lack them.
		limit := len(terms) * 20
		q := `items.find({"$or":[` + strings.Join(terms, ",") + `]}).include("repo","path","name","actual_sha1").limit(` + fmt.Sprint(limit) + `)`
		target := u.base.JoinPath(splitEscapedPath(aqlPath)...)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(q))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "text/plain")
		u.authorize(req, u.authMode())
		resp, err := u.client.Do(req)
		if err != nil {
			return nil, err
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("AQL 查询返回 %d", resp.StatusCode)
		}
		var doc struct {
			Results []struct {
				SHA1 string `json:"actual_sha1"`
			} `json:"results"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("AQL 结果不可解析: %w", err)
		}
		for _, r := range doc.Results {
			out[strings.ToLower(r.SHA1)] = true
		}
		// A full answer may be all copies of a few common files: ask
		// again for the ones it did not mention.
		if len(doc.Results) >= limit {
			var left []string
			for _, h := range ask {
				if !out[strings.ToLower(h)] {
					left = append(left, h)
				}
			}
			if len(left) < len(ask) {
				todo = append(left, todo...)
			}
		}
	}
	return out, nil
}

func isHexSHA1(h string) bool {
	if len(h) != 40 {
		return false
	}
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
