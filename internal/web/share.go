package web

// rc6 batch 6: independent file sharing area.
// - Completely isolated from storage.root (version folders), seals, and JFrog.
// - Unauthenticated users can browse (/share, /api/share/list) and download (/share-raw/...).
// - Only logged-in version admins / system admins (permUser) can upload, mkdir, or delete.
// - Independent quota (share.quota_gb, default 10 GiB; adjustable by sysadmin via /api/share/quota).
// - Every mutating operation is written to the audit log.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const defaultShareQuotaBytes int64 = 10 << 30 // 10 GiB

type shareQuotaFile struct {
	QuotaBytes int64 `json:"quota_bytes"`
}

func (s *Server) initShare() {
	root := strings.TrimSpace(s.cfg.Share.Root)
	if root == "" {
		root = filepath.Join(s.cfg.Storage.DataDir, "share")
	}
	s.shareRoot = filepath.Clean(root)
	_ = os.MkdirAll(s.shareRoot, 0o755)

	quota := defaultShareQuotaBytes
	if s.cfg.Share.QuotaGB > 0 {
		quota = int64(s.cfg.Share.QuotaGB * float64(1<<30))
		if quota < 1024 {
			quota = 1024
		}
	}
	// Persisted admin override takes precedence if present.
	if b, err := os.ReadFile(s.shareQuotaPath()); err == nil {
		var qf shareQuotaFile
		if json.Unmarshal(b, &qf) == nil && qf.QuotaBytes >= 1024 {
			quota = qf.QuotaBytes
		}
	}
	s.shareQuotaMu.Lock()
	s.shareQuotaBytes = quota
	s.shareQuotaMu.Unlock()
}

func (s *Server) shareQuotaPath() string {
	return filepath.Join(s.cfg.Storage.DataDir, "share-quota.json")
}

func (s *Server) shareQuota() int64 {
	s.shareQuotaMu.RLock()
	defer s.shareQuotaMu.RUnlock()
	if s.shareQuotaBytes <= 0 {
		return defaultShareQuotaBytes
	}
	return s.shareQuotaBytes
}

func (s *Server) setShareQuota(bytesLimit int64) error {
	s.shareQuotaMu.Lock()
	s.shareQuotaBytes = bytesLimit
	s.shareQuotaMu.Unlock()
	b, _ := json.MarshalIndent(shareQuotaFile{QuotaBytes: bytesLimit}, "", "  ")
	return os.WriteFile(s.shareQuotaPath(), b, 0o600)
}

func cleanShareRel(raw string) (string, bool) {
	p := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	p = strings.Trim(p, "/")
	if p == "" {
		return "", true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\x00:*?\"<>|") {
			return "", false
		}
	}
	return p, true
}

func (s *Server) resolveSharePath(rel string) (string, bool) {
	clean, ok := cleanShareRel(rel)
	if !ok {
		return "", false
	}
	if clean == "" {
		return s.shareRoot, true
	}
	abs := filepath.Join(s.shareRoot, filepath.FromSlash(clean))
	r, err := filepath.Rel(s.shareRoot, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	// Reject symlinks along existing segments.
	cur := s.shareRoot
	for _, seg := range strings.Split(clean, "/") {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			break
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
	}
	return abs, true
}

func (s *Server) shareUsedBytes() int64 {
	var total int64
	_ = filepath.WalkDir(s.shareRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if fi, serr := d.Info(); serr == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}

type shareEntry struct {
	Name    string `json:"name"`
	Rel     string `json:"rel"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	SizeStr string `json:"size_str"`
	ModTime string `json:"mod_time"`
}

func (s *Server) handleSharePage(w http.ResponseWriter, r *http.Request) {
	rawPath := r.PathValue("path")
	rel, ok := cleanShareRel(rawPath)
	if !ok {
		writePlainError(w, http.StatusBadRequest, "非法路径")
		return
	}
	ch := s.chrome(r)
	data := struct {
		pageChrome
		SharePath string
		CanManage bool
	}{
		pageChrome: ch,
		SharePath:  rel,
		CanManage:  ch.LoggedIn,
	}
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, "share.html", data); err != nil {
		writePlainError(w, http.StatusInternalServerError, "渲染共享区页面失败: "+s.sanitizePublic(err.Error()))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleShareList(w http.ResponseWriter, r *http.Request) {
	rel, ok := cleanShareRel(r.URL.Query().Get("path"))
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "非法路径")
		return
	}
	abs, ok := s.resolveSharePath(rel)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "非法路径")
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "目录不存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	items := make([]shareEntry, 0, len(entries))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".vr-tmp-") {
			continue
		}
		fi, err := e.Info()
		if err != nil || fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		childRel := e.Name()
		if rel != "" {
			childRel = rel + "/" + e.Name()
		}
		items = append(items, shareEntry{
			Name:    e.Name(),
			Rel:     childRel,
			IsDir:   e.IsDir(),
			Size:    fi.Size(),
			SizeStr: humanSize(fi.Size()),
			ModTime: fi.ModTime().Format("2006-01-02 15:04"),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].IsDir != items[j].IsDir {
			return items[i].IsDir
		}
		return items[i].Name < items[j].Name
	})
	ch := s.chrome(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"path":        rel,
		"items":       items,
		"used_bytes":  s.shareUsedBytes(),
		"quota_bytes": s.shareQuota(),
		"can_manage":  ch.LoggedIn,
		"is_admin":    ch.IsAdmin,
	})
}

func (s *Server) handleShareDownload(w http.ResponseWriter, r *http.Request) {
	rel, ok := cleanShareRel(r.PathValue("path"))
	if !ok || rel == "" {
		writePlainError(w, http.StatusBadRequest, "非法文件路径")
		return
	}
	abs, ok := s.resolveSharePath(rel)
	if !ok {
		writePlainError(w, http.StatusBadRequest, "非法文件路径")
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		if os.IsNotExist(err) {
			writePlainError(w, http.StatusNotFound, "文件不存在")
			return
		}
		writePlainError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		writePlainError(w, http.StatusBadRequest, "目标不是文件")
		return
	}
	name := path.Base(rel)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(name)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

func (s *Server) handleShareUpload(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "解析上传表单失败")
		return
	}
	dirRel, ok := cleanShareRel(r.FormValue("path"))
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "目录路径不合法")
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "缺少上传文件")
		return
	}
	defer file.Close()

	fname := path.Base(strings.ReplaceAll(strings.TrimSpace(hdr.Filename), "\\", "/"))
	if fname == "" || fname == "." || fname == ".." || strings.ContainsAny(fname, "\x00/:*?\"<>|") {
		writeJSONError(w, http.StatusBadRequest, "文件名不合法")
		return
	}
	targetRel := fname
	if dirRel != "" {
		targetRel = dirRel + "/" + fname
	}
	abs, ok := s.resolveSharePath(targetRel)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "目标路径不合法")
		return
	}

	quota := s.shareQuota()
	used := s.shareUsedBytes()
	var existingSize int64
	if fi, serr := os.Stat(abs); serr == nil && !fi.IsDir() {
		existingSize = fi.Size()
	}
	avail := quota - (used - existingSize)
	if hdr.Size > 0 && hdr.Size > avail {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("超出共享区配额（剩余 %s，文件 %s）", humanSize(max(avail, 0)), humanSize(hdr.Size)))
		return
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), ".vr-tmp-*")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	tmpName := tmp.Name()
	n, copyErr := io.Copy(tmp, io.LimitReader(file, max(avail, 0)+1))
	_ = tmp.Close()
	if copyErr != nil {
		_ = os.Remove(tmpName)
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(copyErr.Error()))
		return
	}
	if n > avail {
		_ = os.Remove(tmpName)
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("超出共享区配额（剩余 %s）", humanSize(max(avail, 0))))
		return
	}
	if err := os.Rename(tmpName, abs); err != nil {
		_ = os.Remove(tmpName)
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	s.auditOp(ac.User, clientIP(r), "共享区上传", targetRel, fmt.Sprintf("大小 %s（操作人 %s）", humanSize(n), ac.Operator(clientIP(r)).Display()))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"rel":         targetRel,
		"size":        n,
		"used_bytes":  s.shareUsedBytes(),
		"quota_bytes": quota,
	})
}

func (s *Server) handleShareMkdir(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	rel, ok := cleanShareRel(req.Path)
	if !ok || rel == "" {
		writeJSONError(w, http.StatusBadRequest, "目录名不合法")
		return
	}
	abs, ok := s.resolveSharePath(rel)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "目录路径不合法")
		return
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	s.auditOp(ac.User, clientIP(r), "共享区新建目录", rel, "操作人 "+ac.Operator(clientIP(r)).Display())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rel": rel})
}

func (s *Server) handleShareDelete(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	rel, ok := cleanShareRel(req.Path)
	if !ok || rel == "" {
		writeJSONError(w, http.StatusBadRequest, "路径不合法")
		return
	}
	abs, ok := s.resolveSharePath(rel)
	if !ok || abs == s.shareRoot {
		writeJSONError(w, http.StatusBadRequest, "路径不合法")
		return
	}
	if _, err := os.Lstat(abs); err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "文件或目录不存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	if err := os.RemoveAll(abs); err != nil {
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	s.auditOp(ac.User, clientIP(r), "共享区删除", rel, fmt.Sprintf("操作人 %s · %s", ac.Operator(clientIP(r)).Display(), time.Now().Format("15:04:05")))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"deleted":     rel,
		"used_bytes":  s.shareUsedBytes(),
		"quota_bytes": s.shareQuota(),
	})
}

func (s *Server) handleShareQuota(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !ac.IsAdmin() {
		writeJSONError(w, http.StatusForbidden, "仅系统管理员可调整共享区配额")
		return
	}
	var req struct {
		QuotaGB float64 `json:"quota_gb"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if req.QuotaGB <= 0 || req.QuotaGB > 10000 {
		writeJSONError(w, http.StatusBadRequest, "配额需大于 0 且不超过 10000 GB")
		return
	}
	bytesLimit := int64(req.QuotaGB * float64(1<<30))
	if err := s.setShareQuota(bytesLimit); err != nil {
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	s.auditOp(ac.User, clientIP(r), "共享区配额调整", fmt.Sprintf("%.2f GB", req.QuotaGB), "操作人 "+ac.Operator(clientIP(r)).Display())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"quota_bytes": bytesLimit,
		"used_bytes":  s.shareUsedBytes(),
	})
}
