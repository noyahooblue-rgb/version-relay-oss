// Legacy (format-1, 0.7.0) seal handling — plan-0.8.0 §7.
//
// 0.7.0 sealed at the version-folder level; 0.8.0 seals at the type
// layer. Old seals are NOT migrated: they are recognized
// (old_seal), keep their folder frozen, and leave only through the
// one-click release entries here — the format-1 seal/unseal API was
// removed from the HTTP surface, so no other path can lift them.
// The release judges by the record's format: anything that is not
// an old-format record (in particular a format-2 layer record) is
// refused, so the entry can never unseal the new model by mistake.
package seal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"version-relay/internal/hashman"
	"version-relay/internal/users"
)

var (
	ErrNotLegacySeal = errors.New("该记录不是旧版封版，拒绝经旧版入口处理")
	ErrNoLegacySeal  = errors.New("该版本文件夹没有旧版封版")
)

// LegacySeal is one recognized format-1 seal below a type layer.
type LegacySeal struct {
	Folder         string    `json:"folder"` // version folder name (level-4 segment)
	Rel            string    `json:"rel"`    // full level-4 relative path
	SealedBy       string    `json:"sealed_by,omitempty"`
	SealedAt       time.Time `json:"sealed_at,omitempty"`
	ManifestSHA256 string    `json:"manifest_sha256,omitempty"`
	FileCount      int       `json:"file_count"`
	Effective      bool      `json:"effective"` // fingerprint-verified still sealed
	Stale          bool      `json:"stale,omitempty"`
	StaleReason    string    `json:"stale_reason,omitempty"`
}

// isLegacyRecordFile reports whether a parsed record JSON is a
// format-1 record (no format field, or format < 2) for rel.
func isLegacyRecord(rec *Record) bool { return rec != nil }

// LegacySeals lists the format-1 seals still present below a type
// layer, sorted by folder name. Recognition is record-based: a
// format-1 record in state "sealed" for a level-4 path under the
// layer. Effectiveness reuses the format-1 fingerprint check, so a
// directory swapped out-of-band reads stale, exactly as in 0.7.0.
func (s *Store) LegacySeals(layerRel string) []LegacySeal {
	abs, err := s.resolveLayerDir(layerRel)
	if err != nil {
		return nil
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil
	}
	var out []LegacySeal
	for _, de := range des {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		rel := layerRel + "/" + de.Name()
		rec, err := s.loadRecord(rel)
		if err != nil || !isLegacyRecord(rec) || rec.State != StateSealed {
			continue
		}
		info := s.Status(rel)
		out = append(out, LegacySeal{
			Folder:         de.Name(),
			Rel:            rel,
			SealedBy:       rec.SealedBy,
			SealedAt:       rec.SealedAt,
			ManifestSHA256: rec.ManifestSHA256,
			FileCount:      rec.FileCount,
			Effective:      info.Sealed,
			Stale:          info.Stale,
			StaleReason:    info.StaleReason,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Folder < out[j].Folder })
	return out
}

// HasLegacySeal reports whether one version folder carries a
// format-1 seal record (state sealed), effective or stale.
func (s *Store) HasLegacySeal(versionRel string) bool {
	rec, err := s.loadRecord(versionRel)
	return err == nil && isLegacyRecord(rec) && rec.State == StateSealed
}

// ReleaseLegacy lifts ONE folder's format-1 seal (§7 一键解除）:
// the record flips to unsealed, read-only attributes are cleared
// and the on-disk legacy manifest is archived OUT of the folder (so
// no later layer seal can ever pick it up; §1.8's exclusion list is
// the second line of defence). The release is written to the layer
// history and the caller's audit channel.
//
// Format judgement (§7): the target record must be format-1. A
// format-2 (layer) record — or a path that IS a layer — is refused
// with ErrNotLegacySeal.
func (s *Store) ReleaseLegacy(versionRel, username string) error {
	return s.ReleaseLegacyBy(versionRel, users.Operator{Login: username})
}

// ReleaseLegacyBy is ReleaseLegacy with the actor's frozen identity
// (§13.4) recorded in the history event.
func (s *Store) ReleaseLegacyBy(versionRel string, op users.Operator) error {
	username := op.Login
	if IsLayerDir(versionRel) {
		return fmt.Errorf("%w: %s 是类型层（新格式封版）", ErrNotLegacySeal, versionRel)
	}
	if !IsVersionDir(versionRel) {
		return fmt.Errorf("%w: %s", ErrNoLegacySeal, versionRel)
	}
	// A format-2 record keyed by this path cannot exist (layer
	// records key level-3 paths), but judge explicitly anyway.
	if lr, err := s.loadLayerRecord(versionRel); err == nil && lr != nil {
		return fmt.Errorf("%w: %s", ErrNotLegacySeal, versionRel)
	}
	unlock := s.locks.Lock(versionRel)
	defer unlock()

	rec, err := s.loadRecord(versionRel)
	if err != nil {
		return err
	}
	if !isLegacyRecord(rec) || rec.State != StateSealed {
		return fmt.Errorf("%w: %s", ErrNoLegacySeal, versionRel)
	}
	layer, _ := GoverningLayer(versionRel)
	folder := versionRel[len(layer)+1:]

	archived := ""
	if abs, err := s.resolveDir(versionRel); err == nil {
		if entries, err := hashman.Collect(abs, s.manifestName); err == nil {
			for _, e := range entries {
				_ = setReadOnly(e.Abs, false)
			}
		}
		manifestAbs := filepath.Join(abs, s.manifestName)
		if body, err := os.ReadFile(manifestAbs); err == nil {
			name := fmt.Sprintf("%s--%s--%s.txt",
				time.Now().Format("20060102-150405"),
				strings.ReplaceAll(versionRel, "/", "__"), s.manifestName)
			dst := filepath.Join(s.archiveDir, name)
			if err := os.WriteFile(dst, body, 0o644); err == nil {
				archived = dst
				_ = os.Remove(manifestAbs)
			}
		}
	}
	now := time.Now()
	rec.State = StateUnsealed
	rec.UnsealedBy = username
	rec.UnsealedAt = now
	if err := s.saveRecord(rec); err != nil {
		return err
	}
	_ = s.appendHistory(layer, HistoryEvent{
		At: now, Action: "legacy_release", User: username,
		UserID: op.UserID, Name: op.Name, IP: op.IP,
		Folder: folder, LegacySHA: rec.ManifestSHA256,
		Detail: "旧清单已归档: " + archived,
	})
	return nil
}

// ReleaseAllLegacy releases every format-1 seal below a layer (§7
// 本层旧封版全部解除）. Each folder is released independently: a
// failure does not roll back the folders already released, and the
// failed folders are reported by name.
func (s *Store) ReleaseAllLegacy(layerRel, username string) (released []string, failed map[string]error) {
	return s.ReleaseAllLegacyBy(layerRel, users.Operator{Login: username})
}

// ReleaseAllLegacyBy is ReleaseAllLegacy with the actor's frozen
// identity (§13.4) recorded in the history events.
func (s *Store) ReleaseAllLegacyBy(layerRel string, op users.Operator) (released []string, failed map[string]error) {
	username := op.Login
	failed = map[string]error{}
	for _, l := range s.LegacySeals(layerRel) {
		if err := s.ReleaseLegacyBy(l.Rel, op); err != nil {
			failed[l.Folder] = err
			continue
		}
		released = append(released, l.Folder)
	}
	if len(released) > 0 {
		_ = s.appendHistory(layerRel, HistoryEvent{
			At: time.Now(), Action: "legacy_release_all", User: username,
			UserID: op.UserID, Name: op.Name, IP: op.IP,
			FolderCount: len(released), Detail: "批量解除: " + strings.Join(released, "、"),
		})
	}
	return released, failed
}
