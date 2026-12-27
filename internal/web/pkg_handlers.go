package web

// N9-04 HTTP handlers: nested archive browsing, cross-level search,
// single-file streaming download (with permalink), text/PDF/image preview,
// and async index warming on seal.

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"version-relay/internal/access"
	"version-relay/internal/config"
	"version-relay/internal/ioprio"
	"version-relay/internal/pkgview"
	"version-relay/internal/seal"
	"version-relay/internal/space"
	"version-relay/internal/upload"
)

func (s *Server) isRelSealed(rel string) bool {
	if s.seals == nil {
		return false
	}
	layer, ok := seal.GoverningLayer(rel)
	if !ok {
		return false
	}
	return s.seals.LayerStatus(layer).State == seal.StateSealed
}

func (s *Server) writePkgErr(w http.ResponseWriter, err error, plain bool) {
	status := http.StatusInternalServerError
	msg := "读取压缩包失败"
	switch {
	case errors.Is(err, pkgview.ErrNotArchive):
		status = http.StatusBadRequest
		msg = "目标文件不是受支持的压缩包"
	case errors.Is(err, pkgview.ErrInvalidInner):
		status = http.StatusBadRequest
		msg = "包内路径不合法"
	case errors.Is(err, pkgview.ErrEntryNotFound):
		status = http.StatusNotFound
		msg = "包内文件不存在"
	case errors.Is(err, pkgview.ErrDepthExceeded):
		status = http.StatusBadRequest
		msg = "超过最大嵌套层数上限，这里没展开"
	case errors.Is(err, pkgview.ErrTooLarge), errors.Is(err, pkgview.ErrDirTooBig):
		status = http.StatusUnprocessableEntity
		msg = s.pkgIdx.Explain(err)
	case errors.Is(err, pkgview.ErrTempSpace):
		status = http.StatusInsufficientStorage
		msg = s.pkgIdx.Explain(err)
	case errors.Is(err, pkgview.ErrSuperseded):
		status = http.StatusConflict
		msg = s.pkgIdx.Explain(err)
	case errors.Is(err, context.Canceled):
		status = http.StatusServiceUnavailable
		msg = "已取消"
	case pkgview.Temporary(err):
		status = http.StatusServiceUnavailable
		msg = s.pkgIdx.Explain(err)
	case errors.Is(err, pkgview.ErrUnsafeArchive):
		status = http.StatusForbidden
		msg = err.Error()
	default:
		if os.IsNotExist(err) {
			status = http.StatusNotFound
			msg = "目标文件不存在"
		}
	}
	if plain {
		writePlainError(w, status, msg)
		return
	}
	writeJSONError(w, status, msg)
}

// pkgClient says for whom a package is opened: turns go by account, or
// by address for people not signed in. cid is a random number the page
// makes up; it only lets a new preview replace this page's previous one.
func (s *Server) pkgClient(r *http.Request) pkgview.Client {
	c := pkgview.Client{Key: "ip:" + clientIP(r)}
	if rec, ok := s.currentSession(r); ok {
		c.Key = "user:" + rec.Username
	}
	if id := r.URL.Query().Get("cid"); rePkgCID.MatchString(id) {
		c.ID = id
	}
	return c
}

var rePkgCID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// pkgTmpDiskOK applies the upload disk rule to the preview temp files:
// free space minus what running uploads still need must leave the safety
// margin. The data directory may lie on another disk than the packages.
func pkgTmpDiskOK(sp *space.Manager, dir, root string, need int64) error {
	if config.SameVolume(dir, root) {
		_, err := sp.CheckRestoreDisk(need)
		return err
	}
	free, err := upload.FreeSpace(dir)
	if err != nil {
		return space.ErrDiskUnknown
	}
	if int64(free) < need+sp.SafetyMargin() {
		return space.ErrDisk
	}
	return nil
}

func pkgPermalink(relPath, innerPath string) string {
	relPath = strings.Trim(strings.ReplaceAll(relPath, "\\", "/"), "/")
	segs := strings.Split(relPath, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return "/pkg/" + strings.Join(segs, "/") + "?inner=" + url.QueryEscape(innerPath)
}

// handlePkgStatus serves GET /api/pkg/status?path=<rel> (index build progress).
func (s *Server) handlePkgStatus(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	if _, ok := s.guardFeatureRead(w, r, access.FeaturePkgBrowse, rel, false); !ok {
		return
	}
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "目标文件不存在")
		return
	}
	if fi.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "目标是目录，不是压缩包")
		return
	}
	if inner := r.URL.Query().Get("inner"); inner != "" {
		writeJSON(w, http.StatusOK, s.pkgIdx.EntryStatus(rel, inner))
		return
	}
	st := s.pkgIdx.Status(rel, abs, s.isRelSealed(rel))
	writeJSON(w, http.StatusOK, st)
}

// pkgTreeRows: a folder can hold tens of thousands of files, too many for
// one answer and for the page.
const pkgTreeRows = 2000

// handlePkgTree serves GET /api/pkg/tree?path=<rel>&dir=<innerDir>[&offset=N].
func (s *Server) handlePkgTree(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	dir := r.URL.Query().Get("dir") // names may begin or end with a space
	if _, ok := s.guardFeatureRead(w, r, access.FeaturePkgBrowse, rel, false); !ok {
		return
	}
	if slices.Contains(strings.Split(dir, "/"), "..") || strings.ContainsRune(dir, 0) {
		writeJSONError(w, http.StatusBadRequest, "包内路径不合法")
		return
	}
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "目标文件不存在")
		return
	}
	if fi.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "目标是目录，不是压缩包")
		return
	}
	sealed := s.isRelSealed(rel)
	idx, err := s.pkgIdx.GetOrBuild(r.Context(), s.pkgClient(r), rel, abs, sealed)
	if err != nil {
		s.writePkgErr(w, err, false)
		return
	}

	children := pkgview.ListDir(idx, dir)
	total := len(children)
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	offset = min(max(offset, 0), total)
	children = children[offset:min(offset+pkgTreeRows, total)]
	type treeItem struct {
		pkgview.Entry
		PreviewKind string `json:"preview_kind"`
		DownloadURL string `json:"download_url,omitempty"`
		Permalink   string `json:"permalink,omitempty"`
	}
	items := make([]treeItem, 0, len(children))
	for _, e := range children {
		ti := treeItem{
			Entry:       e,
			PreviewKind: pkgview.ClassifyPreview(e.Name).Kind,
		}
		if !e.IsDir && !e.Blocked {
			ti.DownloadURL = "/api/pkg/file?path=" + url.QueryEscape(rel) + "&inner=" + url.QueryEscape(e.Path)
			ti.Permalink = pkgPermalink(rel, e.Path)
		}
		items = append(items, ti)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"path":         rel,
		"dir":          dir,
		"sealed":       sealed,
		"total_files":  idx.TotalFiles,
		"truncated":    idx.Truncated,
		"warnings":     idx.Missing(dir),
		"total":        total, // of this folder; entries holds pkgTreeRows of them from offset on
		"entries":      items,
		"can_download": s.accessPolicy.FeatureEnabled(access.FeaturePkgDownload),
		"can_preview":  s.accessPolicy.FeatureEnabled(access.FeaturePkgPreview),
		"can_search":   s.accessPolicy.FeatureEnabled(access.FeaturePkgSearch),
	})
}

const pkgSearchRows = 200

// handlePkgSearch serves GET /api/pkg/search?path=<rel>&q=<query>.
func (s *Server) handlePkgSearch(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if _, ok := s.guardFeatureRead(w, r, access.FeaturePkgSearch, rel, false); !ok {
		return
	}
	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{"path": rel, "q": q, "hits": []any{}})
		return
	}
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "目标文件不存在")
		return
	}
	if fi.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "目标是目录，不是压缩包")
		return
	}
	idx, err := s.pkgIdx.GetOrBuild(r.Context(), s.pkgClient(r), rel, abs, s.isRelSealed(rel))
	if err != nil {
		s.writePkgErr(w, err, false)
		return
	}
	rawHits := pkgview.Search(idx, q, pkgSearchRows+1)
	more := len(rawHits) > pkgSearchRows
	if more {
		rawHits = rawHits[:pkgSearchRows]
	}
	type hitItem struct {
		pkgview.SearchHit
		DownloadURL string `json:"download_url,omitempty"`
		Permalink   string `json:"permalink,omitempty"`
	}
	hits := make([]hitItem, 0, len(rawHits))
	for _, h := range rawHits {
		hi := hitItem{SearchHit: h}
		if !h.IsDir && !h.Blocked {
			hi.DownloadURL = "/api/pkg/file?path=" + url.QueryEscape(rel) + "&inner=" + url.QueryEscape(h.Path)
			hi.Permalink = pkgPermalink(rel, h.Path)
		}
		hits = append(hits, hi)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":     rel,
		"q":        q,
		"total":    len(hits),
		"more":     more, // the page says that the list is not complete
		"lib_jars": idx.LibJars(),
		"warnings": idx.Missing(""),
		"hits":     hits,
	})
}

// handlePkgPreview serves GET /api/pkg/preview?path=<rel>&inner=<innerPath>.
func (s *Server) handlePkgPreview(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	inner := r.URL.Query().Get("inner")
	if _, ok := s.guardFeatureRead(w, r, access.FeaturePkgPreview, rel+"!/"+inner, false); !ok {
		return
	}
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "目标文件不存在")
		return
	}
	if fi.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "目标是目录，不是压缩包")
		return
	}
	pv, ent, err := s.pkgIdx.PreviewEntry(r.Context(), pkgview.Request{Client: s.pkgClient(r), RelPath: rel, DiskPath: abs, Inner: inner})
	if err != nil {
		s.writePkgErr(w, err, false)
		return
	}
	dlURL := "/api/pkg/file?path=" + url.QueryEscape(rel) + "&inner=" + url.QueryEscape(ent.Path)
	inlineURL := dlURL + "&inline=1"
	writeJSON(w, http.StatusOK, map[string]any{
		"path":          rel,
		"inner":         ent.Path,
		"name":          ent.Name,
		"kind":          pv.Kind,
		"language":      pv.Language,
		"encoding":      pv.Encoding,
		"mime_type":     pv.MIMEType,
		"previewable":   pv.Previewable,
		"truncated":     pv.Truncated,
		"preview_bytes": pv.PreviewBytes,
		"total_bytes":   pv.TotalBytes,
		"content":       pv.Content,
		"reason":        pv.Reason,
		"download_url":  dlURL,
		"inline_url":    inlineURL,
		"permalink":     pkgPermalink(rel, ent.Path),
	})
}

// handlePkgFile serves GET /api/pkg/file?path=<rel>&inner=<innerPath>[&inline=1].
func (s *Server) handlePkgFile(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	inner := r.URL.Query().Get("inner")
	inline := r.URL.Query().Get("inline") == "1"
	s.servePkgEntry(w, r, rel, inner, inline)
}

// handlePkgPermalink serves GET /pkg/{rest...}?inner=<innerPath> (permalink download).
func (s *Server) handlePkgPermalink(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimSpace(r.PathValue("rest"))
	inner := r.URL.Query().Get("inner")
	inline := r.URL.Query().Get("inline") == "1"
	s.servePkgEntry(w, r, rel, inner, inline)
}

func (s *Server) servePkgEntry(w http.ResponseWriter, r *http.Request, rel, inner string, inline bool) {
	feature := access.FeaturePkgDownload
	if inline {
		feature = access.FeaturePkgPreview
	}
	if _, ok := s.guardFeatureRead(w, r, feature, rel+"!/"+inner, true); !ok {
		return
	}
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if fi.IsDir() {
		writePlainError(w, http.StatusBadRequest, "目标是目录，不是压缩包")
		return
	}
	// Take the file out of its archives first: waiting for a turn must
	// not occupy one of the shared download streams.
	req := pkgview.Request{Client: s.pkgClient(r), RelPath: rel, DiskPath: abs, Inner: inner}
	var (
		rc  io.ReadCloser
		ent pkgview.Entry
	)
	if inline {
		rc, ent, err = s.pkgIdx.OpenPreviewEntry(r.Context(), req)
	} else {
		// A plain download has no page that could show the queue, so it
		// is given longer before it fails.
		req.Wait = 4 * time.Duration(s.cfg.PkgView.QueueWaitSeconds) * time.Second
		rc, ent, err = s.pkgIdx.OpenEntry(r.Context(), req)
	}
	if err != nil {
		s.writePkgErr(w, err, true)
		return
	}
	defer rc.Close()
	if !s.acquireSlot(w, r) {
		return
	}
	defer s.releaseSlot()

	w.Header().Set("X-Content-Type-Options", "nosniff")
	cls := pkgview.ClassifyPreview(ent.Name)
	if inline && (cls.Kind == "pdf" || cls.Kind == "image") {
		w.Header().Set("Content-Type", cls.MIMEType)
		w.Header().Set("Content-Disposition", "inline")
		w.Header().Set("Content-Security-Policy", "sandbox")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", contentDisposition(ent.Name))
	}
	if ent.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatUint(ent.Size, 10))
	}

	pw := s.progressWriter(w)
	_, _ = io.Copy(pw, rc)
}

// warmSealedLayerPkgIndexes builds persisted package indexes for archive files
// in a newly sealed type layer asynchronously (yielding to active downloads per G5).
func (s *Server) warmSealedLayerPkgIndexes(layerRel string) {
	if s.pkgIdx == nil {
		return
	}
	abs, fi, _, err := s.resolveRel(layerRel)
	if err != nil || !fi.IsDir() {
		return
	}
	go ioprio.Background("pkgindex", func() {
		_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			if !pkgview.IsArchiveCandidate(d.Name()) {
				return nil
			}
			if !pkgview.IsZipFile(p) {
				return nil
			}
			relFromRoot, err := filepath.Rel(s.cfg.Storage.Root, p)
			if err != nil {
				return nil
			}
			rel := filepath.ToSlash(relFromRoot)
			_ = s.pkgIdx.BuildForSealed(rel, p)
			return nil
		})
	})
}
