package web

// N9-11 (Homepage Latest-by-Chain, Global Search, Permalinks, Latest Bookmark)
// and N9-12 (Copy Download Command — PowerShell 5.1 & curl with resume + SHA-256).

import (
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"version-relay/internal/diffstore"
)

// SearchIndexEntry represents one indexed version (plus its files and .class names).
type SearchIndexEntry struct {
	VersionName  string   `json:"version_name"`
	VersionRel   string   `json:"version_rel"`
	LayerRel     string   `json:"layer_rel"`
	ChainKey     string   `json:"chain_key"`
	Build        string   `json:"build,omitempty"`
	Unrecognized bool     `json:"unrecognized"`
	Sealed       bool     `json:"sealed"`
	ModTime      int64    `json:"mod_time"`
	Files        []string `json:"files,omitempty"`
	Classes      []string `json:"classes,omitempty"`

	// Pre-lowercased fields for <= 1s search over 10,000+ versions.
	nameLower    string
	filesLower   []string
	classesLower []string
}

// SearchHit is one result returned by GET /api/search.
type SearchHit struct {
	Kind         string `json:"kind"` // "version" | "file" | "class"
	Match        string `json:"match"`
	VersionName  string `json:"version_name"`
	VersionRel   string `json:"version_rel"`
	Permalink    string `json:"permalink"`
	DownloadURL  string `json:"download_url,omitempty"`
	LatestURL    string `json:"latest_url,omitempty"`
	Unrecognized bool   `json:"unrecognized"`
}

// ChainLatestSummary is one chain's latest published entry on the home page.
type ChainLatestSummary struct {
	ChainKey    string   `json:"chain_key"`
	ChainLabel  string   `json:"chain_label"`
	VersionName string   `json:"version_name"`
	VersionRel  string   `json:"version_rel"`
	LatestURL   string   `json:"latest_url"`
	Permalink   string   `json:"permalink"`
	TopFiles    []string `json:"top_files,omitempty"`
	ModTime     int64    `json:"mod_time"`
}

type versionSearchIndex struct {
	mu          sync.RWMutex
	entries     []SearchIndexEntry
	builtAt     time.Time
	extraLoaded bool
}

func (s *Server) searchIdx() *versionSearchIndex {
	s.searchOnce.Do(func() {
		s.searchIndex = &versionSearchIndex{}
	})
	return s.searchIndex
}

// SeedSearchEntriesForTest allows benchmarks/tests to populate 10,000+ versions
// directly into the in-memory search index to verify N9-11 ④ (<= 1s search).
func (s *Server) SeedSearchEntriesForTest(entries []SearchIndexEntry) {
	idx := s.searchIdx()
	prepared := make([]SearchIndexEntry, len(entries))
	for i, e := range entries {
		e.nameLower = strings.ToLower(e.VersionName)
		e.filesLower = make([]string, len(e.Files))
		for j, f := range e.Files {
			e.filesLower[j] = strings.ToLower(f)
		}
		e.classesLower = make([]string, len(e.Classes))
		for j, c := range e.Classes {
			e.classesLower[j] = strings.ToLower(c)
		}
		prepared[i] = e
	}
	idx.mu.Lock()
	idx.entries = prepared
	idx.builtAt = time.Now()
	idx.extraLoaded = true
	idx.mu.Unlock()
}

// refreshSearchIndex scans depth-3 version folders under storage root + seal/diff
// snapshots into the in-memory search index (cached briefly to avoid redundant walks).
func (s *Server) refreshSearchIndex(force bool) []SearchIndexEntry {
	idx := s.searchIdx()
	idx.mu.RLock()
	if idx.extraLoaded && !force {
		out := idx.entries
		idx.mu.RUnlock()
		return out
	}
	if !force && time.Since(idx.builtAt) < 3*time.Second && len(idx.entries) > 0 {
		out := idx.entries
		idx.mu.RUnlock()
		return out
	}
	idx.mu.RUnlock()

	var entries []SearchIndexEntry
	root := s.store.Root()
	projs, err := os.ReadDir(root)
	if err == nil {
		for _, proj := range projs {
			if !proj.IsDir() || strings.HasPrefix(proj.Name(), ".") {
				continue
			}
			batches, berr := os.ReadDir(filepath.Join(root, proj.Name()))
			if berr != nil {
				continue
			}
			for _, batch := range batches {
				if !batch.IsDir() || strings.HasPrefix(batch.Name(), ".") {
					continue
				}
				layers, lerr := os.ReadDir(filepath.Join(root, proj.Name(), batch.Name()))
				if lerr != nil {
					continue
				}
				for _, layer := range layers {
					if !layer.IsDir() || strings.HasPrefix(layer.Name(), ".") {
						continue
					}
					layerRel := proj.Name() + "/" + batch.Name() + "/" + layer.Name()
					layerAbs := filepath.Join(root, proj.Name(), batch.Name(), layer.Name())
					sealed := s.seals != nil && s.seals.LayerFrozen(layerRel)
					vers, verr := os.ReadDir(layerAbs)
					if verr != nil {
						continue
					}
					for _, ver := range vers {
						if !ver.IsDir() || strings.HasPrefix(ver.Name(), ".") {
							continue
						}
						verRel := layerRel + "/" + ver.Name()
						verAbs := filepath.Join(layerAbs, ver.Name())
						info, _ := ver.Info()
						var mt int64
						if info != nil {
							mt = info.ModTime().Unix()
						}
						parsed := diffstore.ParseVersionName(diffstore.DefaultVersionPattern, ver.Name())
						chainKey := ""
						if !parsed.Unrecognized {
							chainKey = diffstore.MakeChainKey(proj.Name(), batch.Name(), layer.Name(), parsed.Region, parsed.App, parsed.SubVersion)
						}

						s.searchWalks.Add(1)
						var files []string
						var classes []string
						classSeen := make(map[string]struct{})
						_ = filepath.WalkDir(verAbs, func(p string, d fs.DirEntry, werr error) error {
							if werr != nil {
								return nil
							}
							if d.IsDir() {
								if p != verAbs && strings.HasPrefix(d.Name(), ".") {
									return filepath.SkipDir
								}
								return nil
							}
							if strings.HasPrefix(d.Name(), ".") {
								return nil
							}
							relFile, rerr := filepath.Rel(verAbs, p)
							if rerr == nil {
								files = append(files, filepath.ToSlash(relFile))
							}
							return nil
						})
						// Include indexed .class names from diffstore snapshot if available.
						if s.diffs != nil {
							for _, sm := range s.diffs.ListSnapshots("") {
								if sm.VersionRel == verRel {
									if snap, serr := s.diffs.LoadSnapshot(sm.ID); serr == nil && snap != nil {
										for _, fe := range snap.Files {
											if strings.HasSuffix(strings.ToLower(fe.Path), ".class") {
												if _, ok := classSeen[fe.Path]; !ok {
													classSeen[fe.Path] = struct{}{}
													classes = append(classes, fe.Path)
												}
											}
										}
									}
									break
								}
							}
						}
						// Fallback: also include .class entries from pkgview index for archives in sealed versions.
						if len(classes) == 0 && sealed && s.pkgIdx != nil {
							for _, f := range files {
								low := strings.ToLower(f)
								if !strings.HasSuffix(low, ".jar") && !strings.HasSuffix(low, ".zip") && !strings.HasSuffix(low, ".war") {
									continue
								}
								fileRel := verRel + "/" + f
								fileAbs := filepath.Join(verAbs, filepath.FromSlash(f))
								if idxObj, ierr := s.pkgIdx.GetOrBuild(fileRel, fileAbs, true); ierr == nil && idxObj != nil {
									for _, pe := range idxObj.Entries {
										if !pe.IsDir && strings.HasSuffix(strings.ToLower(pe.Path), ".class") {
											full := f + "!/" + pe.Path
											if _, ok := classSeen[full]; !ok {
												classSeen[full] = struct{}{}
												classes = append(classes, full)
											}
										}
									}
								}
							}
						}

						e := SearchIndexEntry{
							VersionName:  ver.Name(),
							VersionRel:   verRel,
							LayerRel:     layerRel,
							ChainKey:     chainKey,
							Build:        parsed.Build,
							Unrecognized: parsed.Unrecognized,
							Sealed:       sealed,
							ModTime:      mt,
							Files:        files,
							Classes:      classes,
							nameLower:    strings.ToLower(ver.Name()),
						}
						e.filesLower = make([]string, len(files))
						for i, f := range files {
							e.filesLower[i] = strings.ToLower(f)
						}
						e.classesLower = make([]string, len(classes))
						for i, c := range classes {
							e.classesLower[i] = strings.ToLower(c)
						}
						entries = append(entries, e)
					}
				}
			}
		}
	}

	idx.mu.Lock()
	idx.entries = entries
	idx.builtAt = time.Now()
	idx.mu.Unlock()
	return entries
}

// reconcileSearch is the rc5 §6.1 periodic reconcile (red stub).
func (s *Server) reconcileSearch() {}

// LatestChains computes the latest version per recognized chain (excluding unrecognized versions).
func (s *Server) LatestChains() []ChainLatestSummary {
	entries := s.refreshSearchIndex(false)
	best := make(map[string]SearchIndexEntry)
	for _, e := range entries {
		if e.Unrecognized || e.ChainKey == "" {
			continue
		}
		cur, ok := best[e.ChainKey]
		if !ok || compareVersionOrder(e, cur) > 0 {
			best[e.ChainKey] = e
		}
	}
	out := make([]ChainLatestSummary, 0, len(best))
	for ck, e := range best {
		top := e.Files
		if len(top) > 4 {
			top = top[:4]
		}
		out = append(out, ChainLatestSummary{
			ChainKey:    ck,
			ChainLabel:  strings.ReplaceAll(ck, "|", " / "),
			VersionName: e.VersionName,
			VersionRel:  e.VersionRel,
			LatestURL:   "/latest/" + url.PathEscape(ck),
			Permalink:   "/p/" + e.VersionRel,
			TopFiles:    top,
			ModTime:     e.ModTime,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ModTime != out[j].ModTime {
			return out[i].ModTime > out[j].ModTime
		}
		return out[i].ChainKey < out[j].ChainKey
	})
	return out
}

func compareVersionOrder(a, b SearchIndexEntry) int {
	if a.ModTime != b.ModTime {
		if a.ModTime > b.ModTime {
			return 1
		}
		return -1
	}
	if a.VersionName > b.VersionName {
		return 1
	}
	if a.VersionName < b.VersionName {
		return -1
	}
	return 0
}

// SearchVersions executes fast substring search over version names, file names,
// and indexed class names. Unrecognized versions ARE searchable (N9-11 ③).
func (s *Server) SearchVersions(q string, limit int) ([]SearchHit, time.Duration) {
	start := time.Now()
	q = strings.TrimSpace(strings.ToLower(q))
	if q == "" {
		return nil, 0
	}
	if limit <= 0 {
		limit = 50
	}
	entries := s.refreshSearchIndex(false)
	var hits []SearchHit
	for i := range entries {
		e := &entries[i]
		latestURL := ""
		if !e.Unrecognized && e.ChainKey != "" {
			latestURL = "/latest/" + url.PathEscape(e.ChainKey)
		}
		if strings.Contains(e.nameLower, q) {
			hits = append(hits, SearchHit{
				Kind:         "version",
				Match:        e.VersionName,
				VersionName:  e.VersionName,
				VersionRel:   e.VersionRel,
				Permalink:    "/p/" + e.VersionRel,
				LatestURL:    latestURL,
				Unrecognized: e.Unrecognized,
			})
			if len(hits) >= limit {
				break
			}
		}
		for j, fl := range e.filesLower {
			if strings.Contains(fl, q) {
				f := e.Files[j]
				hits = append(hits, SearchHit{
					Kind:         "file",
					Match:        f,
					VersionName:  e.VersionName,
					VersionRel:   e.VersionRel,
					Permalink:    "/p/" + e.VersionRel + "/" + f,
					DownloadURL:  "/dl/" + e.VersionRel + "/" + f,
					LatestURL:    latestURL,
					Unrecognized: e.Unrecognized,
				})
				if len(hits) >= limit {
					break
				}
			}
		}
		if len(hits) >= limit {
			break
		}
		for j, cl := range e.classesLower {
			if strings.Contains(cl, q) {
				c := e.Classes[j]
				hits = append(hits, SearchHit{
					Kind:         "class",
					Match:        c,
					VersionName:  e.VersionName,
					VersionRel:   e.VersionRel,
					Permalink:    "/p/" + e.VersionRel + "!/" + c,
					LatestURL:    latestURL,
					Unrecognized: e.Unrecognized,
				})
				if len(hits) >= limit {
					break
				}
			}
		}
		if len(hits) >= limit {
			break
		}
	}
	return hits, time.Since(start)
}

// handleAPISearch handles GET /api/search?q=... (permPublic).
func (s *Server) handleAPISearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	hits, elapsed := s.SearchVersions(q, 50)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"query":      q,
		"total":      len(hits),
		"elapsed_ms": elapsed.Milliseconds(),
		"results":    hits,
	})
}

// handleAPIHomeChains handles GET /api/home/chains (permPublic).
func (s *Server) handleAPIHomeChains(w http.ResponseWriter, r *http.Request) {
	chains := s.LatestChains()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"chains": chains,
	})
}

// handleLatestChain handles GET /latest/{chain...} (permPublic):
// Permanent "最新版" bookmark that automatically resolves to the latest version
// on the requested chain whenever a newer version is published (N9-11 ②).
func (s *Server) handleLatestChain(w http.ResponseWriter, r *http.Request) {
	rawChain := strings.Trim(strings.TrimPrefix(r.URL.Path, "/latest/"), "/")
	chainKey, err := url.PathUnescape(rawChain)
	if err != nil {
		chainKey = rawChain
	}
	if chainKey == "" {
		http.Redirect(w, r, "/browse/", http.StatusFound)
		return
	}
	// Force fresh scan so a newly published version is resolved immediately.
	s.refreshSearchIndex(true)
	chains := s.LatestChains()
	for _, ch := range chains {
		if ch.ChainKey == chainKey {
			if file := strings.TrimSpace(r.URL.Query().Get("file")); file != "" {
				http.Redirect(w, r, "/dl/"+ch.VersionRel+"/"+file, http.StatusFound)
				return
			}
			http.Redirect(w, r, "/browse/"+ch.VersionRel+"/", http.StatusFound)
			return
		}
	}
	if _, fi, segs, rerr := s.resolveRel(chainKey); rerr == nil && fi.IsDir() {
		http.Redirect(w, r, escapePath("/browse/", segs)+"/", http.StatusFound)
		return
	}
	writeCodedError(w, http.StatusNotFound, "not_found", "未找到该版本链的最新版本", "")
}

// handlePermalink handles GET /p/{rest...} (permPublic):
// Permanent link for any version (/p/<ver_rel>), file (/p/<ver_rel>/<file>),
// or in-package entry (/p/<ver_rel>!/<inner>).
func (s *Server) handlePermalink(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/p/"), "/")
	if rest == "" {
		http.Redirect(w, r, "/browse/", http.StatusFound)
		return
	}
	if before, after, hasInner := strings.Cut(rest, "!/"); hasInner {
		http.Redirect(w, r, "/pkg/"+before+"?inner="+url.QueryEscape(after), http.StatusFound)
		return
	}
	abs, err := s.store.Resolve(strings.Split(rest, "/"))
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "not_found", "永久链接目标不存在", "")
		return
	}
	fi, err := os.Stat(abs)
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "not_found", "永久链接目标不存在", "")
		return
	}
	if fi.IsDir() {
		http.Redirect(w, r, "/browse/"+rest+"/", http.StatusFound)
		return
	}
	http.Redirect(w, r, "/dl/"+rest, http.StatusFound)
}

// BuildDownloadCommands constructs N9-12 PowerShell 5.1 and curl download
// commands using the caller-provided origin (never a hardcoded IP), with
// resume support and post-download SHA-256 verification.
func BuildDownloadCommands(origin, downloadPath, fileName, expectedSHA256 string) (psCmd, curlCmd string) {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if !strings.HasPrefix(downloadPath, "/") {
		downloadPath = "/" + downloadPath
	}
	fullURL := origin + downloadPath
	safeName := strings.ReplaceAll(fileName, `"`, "")
	shaLower := strings.ToLower(strings.TrimSpace(expectedSHA256))

	if shaLower != "" {
		curlCmd = fmt.Sprintf(`curl -C - -fL -o "%s" "%s" && echo "%s  %s" | sha256sum -c -`, safeName, fullURL, shaLower, safeName)
		psCmd = fmt.Sprintf(`$u="%s";$f="%s";$h="%s";$req=[Net.HttpWebRequest]::Create($u);if(Test-Path $f){$req.AddRange((Get-Item $f).Length)};$resp=$req.GetResponse();$s=$resp.GetResponseStream();$fs=[IO.File]::Open($f,[IO.FileMode]::Append);$s.CopyTo($fs);$fs.Close();$resp.Close();if((Get-FileHash $f -Algorithm SHA256).Hash.ToLower() -ne $h){throw "SHA256 mismatch"}`, fullURL, safeName, shaLower)
	} else {
		curlCmd = fmt.Sprintf(`curl -C - -fL -o "%s" "%s"`, safeName, fullURL)
		psCmd = fmt.Sprintf(`$u="%s";$f="%s";$req=[Net.HttpWebRequest]::Create($u);if(Test-Path $f){$req.AddRange((Get-Item $f).Length)};$resp=$req.GetResponse();$s=$resp.GetResponseStream();$fs=[IO.File]::Open($f,[IO.FileMode]::Append);$s.CopyTo($fs);$fs.Close();$resp.Close()`, fullURL, safeName)
	}
	return psCmd, curlCmd
}
