package seal

// Remote-comparison sidecar data (plan-0.8.0 §5): the JFrog remote comparison needs SHA1+MD5+size per
// sealed file, because the real JFrog CLI v1 `rt search` returns
// no sha256. Those values are NOT part of the manifest (the
// manifest format and the §1.9 digest definition are byte-frozen
// and stay SHA256-only); they live here, as service-private
// sidecar data next to the layer's seal record:
//
//	<data_dir>/seals/<sha256-of-layer-rel>.checks.json
//
//	{
//	  "rel": "<layer rel>",
//	  "manifest_sha256": "<sha256 of the manifest body>",
//	  "entries": [{"rel": "<folder>/<inner>" | "<root file>",
//	               "sha1": "...", "md5": "...", "size": N}, ...]
//	}
//
// The ManifestSHA256 binding is the staleness guard: a sidecar
// whose binding differs from the current manifest body hash is
// void (the layer was re-sealed) and consumers must backfill
// instead of trusting it. Entries are keyed by the manifest's own
// relative paths (folder-prefixed; bare names for the root
// segment), exactly like the manifest pairs.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"version-relay/internal/atomicfile"
)

// CheckEntry is one sealed file's remote-comparison values.
type CheckEntry struct {
	Rel  string `json:"rel"`
	SHA1 string `json:"sha1"`
	MD5  string `json:"md5"`
	Size int64  `json:"size"`
}

// LayerChecks is a layer's sidecar document.
type LayerChecks struct {
	Rel            string       `json:"rel"`
	ManifestSHA256 string       `json:"manifest_sha256"`
	Entries        []CheckEntry `json:"entries"`
}

// checksPath is the sidecar file path for a layer.
func (s *Store) checksPath(rel string) string {
	sum := sha256.Sum256([]byte(rel))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:])+".checks.json")
}

// checksFromTree renders a hashed layer tree into sidecar entries
// (folder segments prefixed, root segment bare — manifest order).
func checksFromTree(tree *layerTree, manifestSHA string, rel string) *LayerChecks {
	out := &LayerChecks{Rel: rel, ManifestSHA256: manifestSHA}
	names := make([]string, 0, len(tree.Folders))
	for name := range tree.Folders {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entries := append([]ManifestEntry(nil), tree.Folders[name]...)
		sort.Slice(entries, func(i, j int) bool { return entries[i].Rel < entries[j].Rel })
		for _, e := range entries {
			out.Entries = append(out.Entries, CheckEntry{
				Rel: name + "/" + e.Rel, SHA1: e.SHA1, MD5: e.MD5, Size: e.Size,
			})
		}
	}
	root := append([]ManifestEntry(nil), tree.Root...)
	sort.Slice(root, func(i, j int) bool { return root[i].Rel < root[j].Rel })
	for _, e := range root {
		out.Entries = append(out.Entries, CheckEntry{
			Rel: e.Rel, SHA1: e.SHA1, MD5: e.MD5, Size: e.Size,
		})
	}
	return out
}

// writeChecksFile and replaceChecksFile are package-level seams for
// fault-injection tests (N9-03); production always uses os.WriteFile
// and atomicfile.Replace.
var (
	writeChecksFile = func(path string, data []byte) error {
		return os.WriteFile(path, data, 0o644)
	}
	replaceChecksFile = atomicfile.Replace
)

// SaveLayerChecks persists sidecar entries for a layer, bound to
// the given manifest body hash. Used by the seal path (values from
// the seal read pass) and by the JFrog precheck backfill (values
// computed on demand and verified against the manifest first).
// On any write or replace failure, the same-name .tmp file is removed
// so no orphan .tmp is left behind (N9-03).
func (s *Store) SaveLayerChecks(rel, manifestSHA string, entries []CheckEntry) error {
	doc := &LayerChecks{Rel: rel, ManifestSHA256: manifestSHA, Entries: entries}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("写封版附属数据失败: %w", err)
	}
	tmp := s.checksPath(rel) + ".tmp"
	if err := writeChecksFile(tmp, data); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("写封版附属数据失败: %w", err)
	}
	if err := replaceChecksFile(tmp, s.checksPath(rel)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换封版附属数据失败: %w", err)
	}
	return nil
}

// SidecarWarningText is the fixed, user-facing text of the seal
// result's sidecar_warning (0.8.6): the
// sidecar could not be written even after one automatic retry, so
// the first JFrog upload of this layer has to compute the remote-
// comparison values first (slower). Seal result pages render it
// prominently; it also rides in the seal warnings list.
const SidecarWarningText = "首次上传前需补算，会较慢"

// sidecarRetryDelay is the pause before the single sidecar write
// retry (a transient AV / indexer lock rarely outlives it).
// A variable so tests can shrink it.
var sidecarRetryDelay = 200 * time.Millisecond

// saveWithRetry runs save and, when it fails, runs it exactly one
// more time after sidecarRetryDelay. It returns how many attempts
// were made (1 or 2) and the final error (nil when either
// attempt succeeded).
func saveWithRetry(save func() error) (attempts int, err error) {
	attempts = 1
	if err = save(); err == nil {
		return attempts, nil
	}
	time.Sleep(sidecarRetryDelay)
	attempts = 2
	err = save()
	return attempts, err
}

// saveLayerChecksRetry is SaveLayerChecks with the one automatic
// retry of saveWithRetry.
func (s *Store) saveLayerChecksRetry(rel, manifestSHA string, entries []CheckEntry) (int, error) {
	return saveWithRetry(func() error { return s.SaveLayerChecks(rel, manifestSHA, entries) })
}

// SidecarWarningFrom returns SidecarWarningText when the seal's
// warnings list carries it, "" otherwise. The seal result's
// dedicated sidecar_warning field is derived through here, so
// the list entry stays the single source of truth.
func SidecarWarningFrom(warnings []string) string {
	for _, w := range warnings {
		if w == SidecarWarningText {
			return w
		}
	}
	return ""
}

// LayerChecks loads a layer's sidecar document. (nil, nil) means
// "no sidecar" — the normal state of layers sealed before 0.8.1,
// whose consumers backfill on first precheck. A document whose
// Rel does not match is foreign and ignored, like records.
func (s *Store) LayerChecks(rel string) (*LayerChecks, error) {
	data, err := atomicfile.ReadFile(s.checksPath(rel))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取封版附属数据失败: %w", err)
	}
	var doc LayerChecks
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("封版附属数据文件损坏: %w", err)
	}
	if doc.Rel != rel {
		return nil, nil
	}
	return &doc, nil
}

// DropLayerChecks removes a layer's sidecar (unseal / void: the
// values describe a seal that no longer exists).
func (s *Store) DropLayerChecks(rel string) {
	if err := os.Remove(s.checksPath(rel)); err != nil && !os.IsNotExist(err) {
		// Best effort: a leftover sidecar is bound to a manifest
		// hash that no future seal reproduces, so it can never be
		// trusted by mistake.
		_ = err
	}
}
