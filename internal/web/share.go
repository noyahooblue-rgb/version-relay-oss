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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"version-relay/internal/atomicfile"
	"version-relay/internal/fsopen"
	"version-relay/internal/users"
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
	s.refreshShareUsed()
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
	tmp := s.shareQuotaPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, s.shareQuotaPath())
}

// isWinReservedDeviceName reports whether seg (or its stem before the first '.')
// is a Windows reserved device name (CON, PRN, AUX, NUL, COM1..9, LPT1..9, etc.).
func isWinReservedDeviceName(seg string) bool {
	stem := seg
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"COM¹", "COM²", "COM³",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
		"LPT¹", "LPT²", "LPT³":
		return true
	}
	return false
}

// isSafeShareSegment validates one path segment for cross-platform and Windows safety.
func isSafeShareSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	// Reject trailing spaces or trailing dots (Win32 silently strips them, turning ".. " into "..").
	if strings.HasSuffix(seg, " ") || strings.HasSuffix(seg, ".") {
		return false
	}
	// Reject control characters and Windows-forbidden characters (including ':' for drive letters & ADS).
	for _, r := range seg {
		if r < 0x20 || strings.ContainsRune(":*?\"<>|\\/", r) {
			return false
		}
	}
	if isWinReservedDeviceName(seg) {
		return false
	}
	// Redesign v2: ".vr-" names belong to the service (staging files,
	// the share trash); no share route may name them.
	if strings.HasPrefix(strings.ToLower(seg), shareReservedPrefix) {
		return false
	}
	if !filepath.IsLocal(seg) {
		return false
	}
	return true
}

// cleanShareRel strictly validates a share-relative path (empty string = root).
func cleanShareRel(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	// Reject NUL, colon (drive letters / ADS like "C:x" or "a.txt::$DATA"),
	// UNC prefixes ("\\host\share" / "//host/share"), or backslash traversal.
	if strings.ContainsAny(raw, "\x00:") {
		return "", false
	}
	if strings.HasPrefix(raw, "\\\\") || strings.HasPrefix(raw, "//") {
		return "", false
	}
	// Reject percent-encoded dot traversal if still un-decoded (e.g. double-encoded "%2e%2e").
	low := strings.ToLower(raw)
	if strings.Contains(low, "%2e") || strings.Contains(low, "%2f") || strings.Contains(low, "%5c") {
		return "", false
	}
	// Reject leading/trailing spaces on the whole path if they hide a trailing-space segment.
	p := strings.ReplaceAll(raw, "\\", "/")
	p = strings.Trim(p, "/")
	if p == "" {
		// If raw was only slashes (e.g. "/"), treat as root; otherwise reject whitespace-only.
		if strings.Trim(strings.ReplaceAll(raw, "\\", "/"), "/") == "" && !strings.ContainsAny(raw, " \t\r\n") {
			return "", true
		}
		return "", false
	}
	segs := strings.Split(p, "/")
	for _, seg := range segs {
		if !isSafeShareSegment(seg) {
			return "", false
		}
	}
	joined := strings.Join(segs, "/")
	if !filepath.IsLocal(filepath.FromSlash(joined)) {
		return "", false
	}
	return joined, true
}

func isRegularOrRealDir(fi os.FileInfo) bool {
	if fi == nil {
		return false
	}
	if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeIrregular != 0 {
		return false
	}
	if isShareReparsePoint(fi) {
		return false
	}
	return fi.IsDir() || fi.Mode().IsRegular()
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
	if err != nil || !filepath.IsLocal(r) {
		return "", false
	}
	// Walk every existing segment with Lstat; allow ONLY regular files and real
	// directories (rejects symlinks, Windows junctions, and other reparse points).
	cur := s.shareRoot
	for _, seg := range strings.Split(clean, "/") {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				break
			}
			return "", false
		}
		if !isRegularOrRealDir(fi) {
			return "", false
		}
	}
	return abs, true
}

func (s *Server) computeShareUsedBytes() int64 {
	var total int64
	_ = filepath.WalkDir(s.shareRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p == s.shareRoot {
			return nil
		}
		if d.IsDir() && p == s.shareTrashDir() {
			return filepath.SkipDir
		}
		fi, lerr := os.Lstat(p)
		if lerr != nil || !isRegularOrRealDir(fi) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if fi.Mode().IsRegular() && !strings.HasPrefix(d.Name(), ".vr-tmp-") {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func (s *Server) refreshShareUsed() int64 {
	total := s.computeShareUsedBytes()
	s.shareUsedMu.Lock()
	s.shareUsed = total
	s.shareUsedInit = true
	s.shareUsedMu.Unlock()
	return total
}

func (s *Server) shareUsedBytes() int64 {
	s.shareUsedMu.RLock()
	if s.shareUsedInit {
		v := s.shareUsed
		s.shareUsedMu.RUnlock()
		return v
	}
	s.shareUsedMu.RUnlock()
	return s.refreshShareUsed()
}

type shareEntry struct {
	Name    string `json:"name"`
	Rel     string `json:"rel"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	SizeStr string `json:"size_str"`
	ModTime string `json:"mod_time"`
}

func rawRequestHasTraversal(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	raw := strings.ToLower(r.URL.RawPath)
	if raw == "" {
		raw = strings.ToLower(r.RequestURI)
	}
	return strings.Contains(raw, "%2e%2e") || strings.Contains(raw, "%5c") || strings.Contains(raw, "..%2f") || strings.Contains(raw, "%2f..")
}

func (s *Server) handleSharePage(w http.ResponseWriter, r *http.Request) {
	if rawRequestHasTraversal(r) {
		writePlainError(w, http.StatusBadRequest, "非法路径")
		return
	}
	rawPath := r.PathValue("path")
	rel, ok := cleanShareRel(rawPath)
	if !ok {
		writePlainError(w, http.StatusBadRequest, "非法路径")
		return
	}
	ch := s.chrome(r)
	// Redesign v2 batch 6: the trail is rendered here (app.js moves the
	// page's crumbs into the top bar before the page script runs), one
	// link per folder level.
	type shareCrumb struct{ Name, Href string }
	var crumbs []shareCrumb
	if rel != "" {
		segs := strings.Split(rel, "/")
		for i := range segs {
			esc := make([]string, i+1)
			for j := range esc {
				esc[j] = url.PathEscape(segs[j]) // "#", "%", "?" in names (review ax78jgvb P2-1)
			}
			crumbs = append(crumbs, shareCrumb{Name: segs[i], Href: "/share/" + strings.Join(esc, "/")})
		}
	}
	data := struct {
		pageChrome
		SharePath   string
		ShareCrumbs []shareCrumb
		CanManage   bool
	}{
		pageChrome:  ch,
		SharePath:   rel,
		ShareCrumbs: crumbs,
		CanManage:   ch.LoggedIn,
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
	if rawRequestHasTraversal(r) {
		writeJSONError(w, http.StatusBadRequest, "非法路径")
		return
	}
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
		if strings.HasPrefix(strings.ToLower(e.Name()), shareReservedPrefix) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(abs, e.Name()))
		if err != nil || !isRegularOrRealDir(fi) {
			continue
		}
		childRel := e.Name()
		if rel != "" {
			childRel = rel + "/" + e.Name()
		}
		items = append(items, shareEntry{
			Name:    e.Name(),
			Rel:     childRel,
			IsDir:   fi.IsDir(),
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
	if rawRequestHasTraversal(r) {
		writePlainError(w, http.StatusBadRequest, "非法文件路径")
		return
	}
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
	fi, err := os.Lstat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			writePlainError(w, http.StatusNotFound, "文件不存在")
			return
		}
		writePlainError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	if !isRegularOrRealDir(fi) || fi.IsDir() {
		writePlainError(w, http.StatusBadRequest, "目标不是文件")
		return
	}
	f, err := fsopen.Open(abs)
	if err != nil {
		if os.IsNotExist(err) {
			writePlainError(w, http.StatusNotFound, "文件不存在")
			return
		}
		writePlainError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	defer f.Close()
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

	// Stream upload into staging temp file OUTSIDE shareWriteMu so slow uploads
	// never block concurrent share operations; acquire shareWriteMu only for the
	// final quota re-check + atomic rename (+ usage refresh).
	quota := s.shareQuota()
	used := s.shareUsedBytes()
	maxBody := quota + (1 << 20)
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)

	mr, err := r.MultipartReader()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "解析上传表单失败")
		return
	}

	var dirRaw string
	var overwrite bool
	var gotFile bool
	var rawFilename string
	var tmpName string
	var written int64
	cleanupTmp := func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
			tmpName = ""
		}
	}
	defer cleanupTmp()

	// Stream directly into a staging temp file inside shareRoot (not OS temp).
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("超出共享区配额（剩余 %s）", humanSize(max(quota-used, 0))))
				return
			}
			writeJSONError(w, http.StatusBadRequest, "读取上传表单失败")
			return
		}
		switch part.FormName() {
		case "path":
			b, rerr := io.ReadAll(io.LimitReader(part, 8<<10))
			_ = part.Close()
			if rerr != nil {
				writeJSONError(w, http.StatusBadRequest, "读取目录路径失败")
				return
			}
			dirRaw = string(b)
		case "overwrite":
			b, _ := io.ReadAll(io.LimitReader(part, 16))
			_ = part.Close()
			overwrite = strings.TrimSpace(string(b)) == "1"
		case "file":
			// Read raw Content-Disposition filename param directly instead of
			// part.FileName(), because Go's part.FileName() runs filepath.Base
			// which silently strips "C:" or "../" prefixes on Windows!
			rawFilename = part.FileName()
			if _, params, perr := mime.ParseMediaType(part.Header.Get("Content-Disposition")); perr == nil {
				if fn, ok := params["filename"]; ok {
					rawFilename = fn
				}
			}
			if err := os.MkdirAll(s.shareRoot, 0o755); err != nil {
				_ = part.Close()
				writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
				return
			}
			tmp, cerr := os.CreateTemp(s.shareRoot, ".vr-tmp-*")
			if cerr != nil {
				_ = part.Close()
				writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(cerr.Error()))
				return
			}
			tmpName = tmp.Name()
			// Bound streaming by initial remaining quota + existing target size (if known)
			// so oversized uploads fail fast without spooling up to the full quota; final
			// quota check is still enforced under shareWriteMu in commitShareUpload.
			var estExisting int64
			if dirRelEst, okDir := cleanShareRel(dirRaw); okDir && rawFilename != "" && !strings.ContainsAny(rawFilename, "/\\") && isSafeShareSegment(rawFilename) {
				relEst := rawFilename
				if dirRelEst != "" {
					relEst = dirRelEst + "/" + rawFilename
				}
				if absEst, okAbs := s.resolveSharePath(relEst); okAbs {
					if fi, serr := os.Lstat(absEst); serr == nil && isRegularOrRealDir(fi) && !fi.IsDir() {
						estExisting = fi.Size()
					}
				}
			}
			streamBudget := min(max(quota-used, 0)+estExisting, quota)
			n, copyErr := io.Copy(tmp, io.LimitReader(part, streamBudget+1))
			_ = tmp.Close()
			if copyErr != nil {
				var maxErr *http.MaxBytesError
				if errors.As(copyErr, &maxErr) {
					writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("超出共享区配额（剩余 %s）", humanSize(max(streamBudget, 0))))
					return
				}
				writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(copyErr.Error()))
				return
			}
			if n > streamBudget {
				// Return before part.Close(): multipart.Part.Close drains the entire
				// remaining part body, which would defeat fail-fast quota rejection.
				writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("超出共享区配额（剩余 %s）", humanSize(max(streamBudget, 0))))
				return
			}
			_ = part.Close()
			written = n
			gotFile = true
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 64<<10))
			_ = part.Close()
		}
	}

	if !gotFile {
		writeJSONError(w, http.StatusBadRequest, "缺少上传文件")
		return
	}
	dirRel, ok := cleanShareRel(dirRaw)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "目录路径不合法")
		return
	}
	// Validate filename strictly (do NOT silently strip path traversal prefixes!).
	if rawFilename == "" || strings.ContainsAny(rawFilename, "/\\") || !isSafeShareSegment(rawFilename) {
		writeJSONError(w, http.StatusBadRequest, "文件名不合法")
		return
	}
	targetRel := rawFilename
	if dirRel != "" {
		targetRel = dirRel + "/" + rawFilename
	}
	newUsed, finalQuota, status, errMsg := s.commitShareUpload(targetRel, tmpName, written, overwrite, ac.Operator(clientIP(r)))
	if status == http.StatusConflict {
		writeCodedError(w, status, "exists", errMsg, "")
		return
	}
	if status != http.StatusOK {
		writeJSONError(w, status, errMsg)
		return
	}
	tmpName = "" // moved cleanly

	s.auditOp(ac.User, clientIP(r), "共享区上传", targetRel, fmt.Sprintf("大小 %s（操作人 %s）", humanSize(written), ac.Operator(clientIP(r)).Display()))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"rel":         targetRel,
		"size":        written,
		"used_bytes":  newUsed,
		"quota_bytes": finalQuota,
	})
}

// commitShareUpload holds shareWriteMu strictly for the final quota re-check,
// target validation, atomic rename, and usage refresh (using defer Unlock).
//
// Redesign v2 D3: an existing file at the target is NEVER replaced
// silently. Without overwrite the upload is refused (409, code
// "exists"); with overwrite the old file first moves into the share
// trash (restorable), then the new one is renamed into place.
func (s *Server) commitShareUpload(targetRel, tmpName string, written int64, overwrite bool, op users.Operator) (int64, int64, int, string) {
	s.shareWriteMu.Lock()
	defer s.shareWriteMu.Unlock()

	quota := s.shareQuota()
	used := s.shareUsedBytes()
	abs, ok := s.resolveSharePath(targetRel)
	if !ok {
		return 0, quota, http.StatusBadRequest, "目标路径不合法"
	}

	var existingSize int64
	exists := false
	if fi, serr := os.Lstat(abs); serr == nil {
		if !isRegularOrRealDir(fi) || fi.IsDir() {
			return 0, quota, http.StatusBadRequest, "目标路径不合法"
		}
		if !overwrite {
			return 0, quota, http.StatusConflict, "已存在同名文件「" + filepath.Base(abs) + "」；如需替换请选择“替换”，旧文件会先移入共享区回收区"
		}
		existingSize = fi.Size()
		exists = true
	}
	avail := quota - (used - existingSize)
	if written > avail {
		return 0, quota, http.StatusRequestEntityTooLarge, fmt.Sprintf("超出共享区配额（剩余 %s）", humanSize(max(avail, 0)))
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return 0, quota, http.StatusInternalServerError, s.sanitizePublic(err.Error())
	}
	// Re-verify parent chain after MkdirAll.
	if _, ok := s.resolveSharePath(targetRel); !ok {
		return 0, quota, http.StatusBadRequest, "目标路径不合法"
	}
	var replaced *shareTrashItem
	if exists {
		item, err := s.shareMoveToTrash(abs, targetRel, shareTrashReplaced, op)
		if err != nil {
			return 0, quota, http.StatusInternalServerError, "旧文件移入回收区失败，未做替换: " + s.sanitizePublic(err.Error())
		}
		replaced = &item
	}
	if err := shareCommitRename(tmpName, abs); err != nil {
		msg := "保存新文件失败: " + s.sanitizePublic(err.Error())
		if replaced != nil {
			// Review P1-1: put the old file back rather than leave
			// it only in the trash.
			if uerr := s.shareUndoTrash(*replaced, abs); uerr != nil {
				msg += "；旧文件已保留在共享区回收区，可在那里恢复"
			} else {
				msg += "；旧文件已放回原位，未做替换"
			}
		}
		s.refreshShareUsed()
		return 0, quota, http.StatusInternalServerError, msg
	}
	return s.refreshShareUsed(), quota, http.StatusOK, ""
}

// shareCommitRename is a seam for fault-injection tests (review P1-1).
var shareCommitRename = os.Rename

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
	s.shareWriteMu.Lock()
	defer s.shareWriteMu.Unlock()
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
	s.shareWriteMu.Lock()
	defer s.shareWriteMu.Unlock()
	abs, ok := s.resolveSharePath(rel)
	if !ok || abs == s.shareRoot {
		writeJSONError(w, http.StatusBadRequest, "路径不合法")
		return
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "文件或目录不存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	if !isRegularOrRealDir(fi) {
		writeJSONError(w, http.StatusBadRequest, "路径不合法")
		return
	}
	// Redesign v2 D2: into the share trash (one same-volume rename),
	// never os.RemoveAll.
	item, err := s.shareMoveToTrash(abs, rel, shareTrashDeleted, ac.Operator(clientIP(r)))
	if err != nil {
		s.auditOp(ac.User, clientIP(r), "共享区删除", rel, "失败: "+err.Error())
		writeJSONError(w, http.StatusInternalServerError, "移入回收区失败，未做任何删除: "+s.sanitizePublic(err.Error()))
		return
	}
	newUsed := s.refreshShareUsed()
	s.auditOp(ac.User, clientIP(r), "共享区删除", rel, fmt.Sprintf("已移入共享区回收区（保留 %d 天）· 操作人 %s · %s", s.cfg.Storage.TrashRetentionDays, ac.Operator(clientIP(r)).Display(), time.Now().Format("15:04:05")))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"trashed":       true,
		"trash_session": item.Session,
		"deleted":       rel,
		"used_bytes":    newUsed,
		"quota_bytes":   s.shareQuota(),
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
