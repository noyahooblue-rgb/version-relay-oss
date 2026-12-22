package seal

// Recovery of a damaged seal record (audit A1, 2026-12).
//
// The record <data_dir>/seals/<sha256-of-rel>.json is what freezes a
// type layer. Before this file existed, a record that could not be
// read was treated like "never sealed": the layer silently accepted
// uploads and deletes again, while seal, unseal, verify and clear all
// failed on the same unreadable file. Now:
//
//   - every save writes the backup "<record>.bak" first and the record
//     second, both flushed, so one of the two is always whole and the
//     backup is never older than the record this version wrote;
//   - a record that is damaged, or missing although the history says
//     the layer was sealed or inside an unseal window, freezes the
//     layer at once (state abnormal);
//   - the expected manifest digest comes from the backup or from the
//     last "seal" line of the history. In the background every file of
//     the layer is read again and the manifest is rebuilt from the
//     contents; only when its digest equals the expected one does the
//     layer return to sealed. Anything else stays abnormal and names
//     what differs, and the system administrator decides (clear, fix,
//     seal again).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/hashman"
)

const (
	backupSuffix  = ".bak"
	damagedSuffix = ".damaged-"

	reasonRecovering  = "封版记录损坏，已自动找回，正在逐个核对文件；核对一致后自动恢复为已封版"
	reasonUnreadable  = "封版记录暂时读不出来，已按锁定处理"
	reasonLostRecord  = "封版记录损坏且无法自动恢复，请系统管理员核对文件后“清除需要处理”，再重新封版"
	recordSumField    = `"sum": "`
	recordSumBlank    = "0000000000000000000000000000000000000000000000000000000000000000"
	maxReasonFiles    = 5
	actionRecovered   = "record_recovered"
	actionRecoverFail = "record_recover_failed"
)

// readRecordFile is a seam for fault-injection tests.
var readRecordFile = os.ReadFile

// readRecordRetry rides out the short sharing violations a Windows
// scanner causes: a locked record is not a damaged one.
func readRecordRetry(path string) ([]byte, error) {
	data, err := readRecordFile(path)
	for i := 0; i < 5 && err != nil && !os.IsNotExist(err); i++ {
		time.Sleep(20 * time.Millisecond)
		data, err = readRecordFile(path)
	}
	return data, err
}

var recordSumRe = regexp.MustCompile(`"sum": "([0-9a-f]{64})"`)

// encodeRecord renders a record with a digest over its own text (the
// digest field itself counted as zeros), so a partly overwritten file
// that still parses is recognised. Older versions ignore the field.
func encodeRecord(rec *LayerRecord) ([]byte, error) {
	rec.Format = manifestFmtV2
	cp := *rec
	cp.Sum = recordSumBlank
	data, err := json.MarshalIndent(&cp, "", "  ")
	if err != nil {
		return nil, err
	}
	sum := sha256Hex(string(data))
	return bytes.Replace(data, []byte(recordSumField+recordSumBlank), []byte(recordSumField+sum), 1), nil
}

// decodeRecord parses a record file. A record without a digest (written
// by an older version) is accepted as before.
func decodeRecord(data []byte) (*LayerRecord, error) {
	var rec LayerRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("封版状态文件损坏: %w", err)
	}
	if rec.Sum != "" {
		loc := recordSumRe.FindSubmatchIndex(data)
		if loc == nil {
			return nil, errors.New("封版状态文件损坏: 校验值格式不对")
		}
		blank := append([]byte(nil), data...)
		copy(blank[loc[2]:loc[3]], recordSumBlank)
		if sha256Hex(string(blank)) != rec.Sum {
			return nil, errors.New("封版状态文件损坏: 内容与校验值不符")
		}
	}
	rec.Sum = ""
	return &rec, nil
}

func (s *Store) backupPath(rel string) string { return s.recordPath(rel) + backupSuffix }

// readBackup returns the backup when it is whole and belongs to rel.
func (s *Store) readBackup(rel string) *LayerRecord {
	data, err := readRecordRetry(s.backupPath(rel))
	if err != nil {
		return nil
	}
	rec, err := decodeRecord(data)
	if err != nil || rec.Format != manifestFmtV2 || rec.Rel != rel {
		return nil
	}
	return rec
}

// lastStateEvent is the newest history line that changed whether the
// layer is protected (nil when there is none). Lines this file adds and
// legacy releases do not count.
func (s *Store) lastStateEvent(rel string) *HistoryEvent {
	evs, err := s.History(rel)
	if err != nil {
		return nil
	}
	for i := len(evs) - 1; i >= 0; i-- {
		switch evs[i].Action {
		case "seal", "unseal", "reseal_refused", "voided", "abnormal_cleared", "unseal_closed_empty":
			return &evs[i]
		}
	}
	return nil
}

// recordLost reports whether a layer without a record file should have
// one: its history ends in a protected state, or only the backup is
// left.
func (s *Store) recordLost(rel string) bool {
	if last := s.lastStateEvent(rel); last != nil {
		switch last.Action {
		case "seal", "unseal", "reseal_refused":
			return true
		}
		return false
	}
	return s.readBackup(rel) != nil
}

func isLayerRel(rel string) bool { return strings.Count(rel, "/") == 2 }

// recoverRecord answers for a damaged (data != nil) or lost record. It
// never returns an unprotected state unless the backup proves it, and
// starts the background check when there is a digest to check against.
func (s *Store) recoverRecord(rel string) *LayerRecord {
	s.recoverMu.Lock()
	defer s.recoverMu.Unlock()
	// Another caller may have repaired it meanwhile.
	data, err := readRecordRetry(s.recordPath(rel))
	if err == nil {
		if rec, derr := decodeRecord(data); derr == nil && rec.Rel == rel && rec.Format == manifestFmtV2 {
			return rec
		}
	}
	rec, keep := s.recoveryCandidate(rel)
	if !keep {
		return rec
	}
	if data != nil {
		// Named by content: while the save below keeps failing, every
		// read comes through here with the same bytes.
		dst := s.recordPath(rel) + damagedSuffix + sha256Hex(string(data))[:16]
		if _, err := os.Stat(dst); os.IsNotExist(err) {
			_ = os.WriteFile(dst, data, 0o600)
		}
	}
	if err := s.saveLayerRecord(rec); err != nil {
		return rec // still answers "locked"; the next read tries again
	}
	s.Invalidate(rel)
	if rec.Recovering {
		s.startRecovery(rel)
	}
	return rec
}

// recoveryCandidate decides what the lost record said. keep is false
// for the unrecoverable case, which is answered but not written: the
// administrator's clear replaces it.
func (s *Store) recoveryCandidate(rel string) (rec *LayerRecord, keep bool) {
	bak, last := s.readBackup(rel), s.lastStateEvent(rel)
	expect := func(r LayerRecord) (*LayerRecord, bool) {
		r.Rel, r.State, r.AbnormalReason, r.Recovering, r.Guard = rel, StateAbnormal, reasonRecovering, true, nil
		return &r, true
	}
	if bak != nil {
		// A line newer than the backup means an older program version,
		// which writes no backup, changed the layer afterwards.
		newer := last != nil && last.At.After(backupTime(bak))
		switch {
		case bak.State == StateSealed && (!newer || last.ManifestSHA == bak.ManifestSHA256):
			return expect(*bak)
		case bak.State == StateSealing:
			// Only a crash leaves this; startup turns it back to unsealed.
			return bak, true
		case bak.State == StateAbnormal && (!newer || last.Action == "reseal_refused"):
			return bak, true
		case bak.State == StateUnsealed && !newer && bak.Guard != nil:
			return bak, true
		case bak.State == StateUnsealed && bak.Guard == nil && (last == nil || last.Action == "abnormal_cleared" || last.Action == "unseal_closed_empty" || last.Action == "voided"):
			return bak, true
		}
	}
	if last != nil && last.Action == "seal" && len(last.ManifestSHA) == 64 {
		return expect(LayerRecord{
			SealedBy: last.User, SealedByID: last.UserID, SealedByName: last.Name,
			SealedAt: last.At, ManifestSHA256: last.ManifestSHA,
		})
	}
	return &LayerRecord{Format: manifestFmtV2, Rel: rel, State: StateAbnormal, AbnormalReason: reasonLostRecord}, false
}

// backupTime is the moment of the state a backup describes.
func backupTime(r *LayerRecord) time.Time {
	if r.Guard != nil && r.Guard.At.After(r.SealedAt) {
		return r.Guard.At
	}
	return r.SealedAt
}

// lockedRecord answers for a record that cannot be read right now.
func lockedRecord(rel string, err error) *LayerRecord {
	return &LayerRecord{Format: manifestFmtV2, Rel: rel, State: StateAbnormal,
		AbnormalReason: reasonUnreadable + "：" + err.Error()}
}

func (s *Store) startRecovery(rel string) {
	s.recoverWG.Add(1)
	go func() {
		defer s.recoverWG.Done()
		unlock := s.locks.Lock(rel)
		defer unlock()
		rec, err := s.loadLayerRecord(rel)
		if err != nil || rec == nil || !rec.Recovering {
			return
		}
		if _, err := s.finishRecovery(rec); err != nil && !errors.Is(err, errClosing) {
			rec.AbnormalReason = "封版记录曾损坏，核对文件时出错（" + err.Error() + "）；请点“校验完整性”重试"
			_ = s.saveLayerRecord(rec)
		}
	}()
}

// errClosing ends a layer read at shutdown; the record stays marked and
// the next start takes the check up again.
var errClosing = errors.New("服务正在停止")

// Close stops background checks: files being read are finished, no new
// one is started.
func (s *Store) Close() {
	s.closing.Store(true)
	s.recoverWG.Wait()
}

// WaitRecovery blocks until no background check is running (tests).
func (s *Store) WaitRecovery() { s.recoverWG.Wait() }

// finishRecovery reads the whole layer and compares it with the digest
// the seal recorded. Caller holds the layer lock.
func (s *Store) finishRecovery(rec *LayerRecord) (*LayerDiff, error) {
	rel := rec.Rel
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return nil, err
	}
	tree, err := s.collectLayer(abs)
	if err != nil {
		return nil, err
	}
	if err := s.hashTreeOnce(rel, tree, nil, true); err != nil {
		if errors.Is(err, errChangedDuringSeal) {
			return nil, errChangedDuringVerify
		}
		return nil, err
	}
	manifestAbs := filepath.Join(abs, s.manifestName)
	body, berr := os.ReadFile(manifestAbs)
	text := hashman.Render(manifestPairs(tree))
	if sha256Hex(text) != rec.ManifestSHA256 {
		d := s.recoveryDiff(rec, tree, body, berr)
		rec.AbnormalReason = "封版记录曾损坏，核对后有文件与封版时不一致：" + diffSummary(d)
		if err := s.saveLayerRecord(rec); err != nil {
			return nil, err
		}
		_ = s.appendHistory(rel, HistoryEvent{At: time.Now(), Action: actionRecoverFail, User: "系统",
			ManifestSHA: rec.ManifestSHA256, Detail: rec.AbnormalReason})
		return d, nil
	}
	// Every byte is what was sealed. A damaged manifest file is written
	// again: its text is proven by the same digest.
	if berr != nil || string(body) != text {
		tmp := filepath.Join(abs, "."+s.manifestName+".tmp")
		if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
			return nil, fmt.Errorf("重写封版清单失败: %w", err)
		}
		if err := atomicfile.Replace(tmp, manifestAbs); err != nil {
			_ = os.Remove(tmp)
			return nil, fmt.Errorf("重写封版清单失败: %w", err)
		}
	}
	rec.fill(tree)
	rec.State, rec.AbnormalReason, rec.Recovering, rec.Guard = StateSealed, "", false, nil
	if err := s.saveLayerRecord(rec); err != nil {
		return nil, err
	}
	// The remote-comparison values were just computed as well; on
	// failure the JFrog precheck computes them when needed.
	_ = s.SaveLayerChecks(rel, rec.ManifestSHA256, checksFromTree(tree, rec.ManifestSHA256, rel).Entries)
	s.Invalidate(rel)
	_ = s.appendHistory(rel, HistoryEvent{At: time.Now(), Action: actionRecovered, User: "系统",
		ManifestSHA: rec.ManifestSHA256, FolderCount: len(rec.Folders), FileCount: rec.FileCount,
		Detail: "封版记录损坏后自动恢复：全部文件与封版时一致"})
	return &LayerDiff{OK: true}, nil
}

// recoveryDiff names the files that differ. The manifest file is used
// when it is still the sealed one; otherwise the sidecar values, when
// they are bound to the same seal; otherwise nothing can be named.
func (s *Store) recoveryDiff(rec *LayerRecord, tree *layerTree, body []byte, berr error) *LayerDiff {
	d := &LayerDiff{}
	have := map[string]ManifestEntry{}
	for name, list := range tree.Folders {
		for _, e := range list {
			have[name+"/"+e.Rel] = e
		}
	}
	for _, e := range tree.Root {
		have[e.Rel] = e
	}
	want := map[string]func(ManifestEntry) bool{}
	pairs, perr := hashman.Parse(string(body))
	switch {
	case berr == nil && perr == nil && sha256Hex(string(body)) == rec.ManifestSHA256:
		for _, p := range pairs {
			h := p.Hash
			want[p.Rel] = func(e ManifestEntry) bool { return e.Hash == h }
		}
	default:
		d.ManifestMissing = os.IsNotExist(berr)
		d.ManifestTampered = !d.ManifestMissing
		doc, err := s.LayerChecks(rec.Rel)
		if err != nil || doc == nil || doc.ManifestSHA256 != rec.ManifestSHA256 {
			return d
		}
		for _, c := range doc.Entries {
			c := c
			want[c.Rel] = func(e ManifestEntry) bool { return e.SHA1 == c.SHA1 && e.MD5 == c.MD5 && e.Size == c.Size }
		}
	}
	for rel, same := range want {
		if e, ok := have[rel]; !ok {
			d.Missing = append(d.Missing, rel)
		} else if !same(e) {
			d.Changed = append(d.Changed, rel)
		}
	}
	for rel := range have {
		if _, ok := want[rel]; !ok {
			d.Extra = append(d.Extra, rel)
		}
	}
	sort.Strings(d.Missing)
	sort.Strings(d.Changed)
	sort.Strings(d.Extra)
	return d
}

func diffSummary(d *LayerDiff) string {
	var parts []string
	add := func(label string, list []string) {
		if len(list) == 0 {
			return
		}
		shown := list
		more := ""
		if len(shown) > maxReasonFiles {
			shown, more = shown[:maxReasonFiles], " 等"
		}
		parts = append(parts, fmt.Sprintf("%s %d 个（%s%s）", label, len(list), strings.Join(shown, "、"), more))
	}
	add("内容不同", d.Changed)
	add("缺少", d.Missing)
	add("多出", d.Extra)
	if len(parts) == 0 {
		return "封版清单也已损坏，无法列出具体文件，请人工核对"
	}
	return strings.Join(parts, "；")
}

// fill sets the per-folder digests and totals from a hashed tree.
func (r *LayerRecord) fill(tree *layerTree) {
	r.Folders, r.RootDigest, r.FileCount, r.TotalSize = summarize(tree)
	r.RootFileCount, r.RootTotalSize = len(tree.Root), 0
	for _, e := range tree.Root {
		r.RootTotalSize += e.Size
	}
}

// reconcileRecords is the startup half: every type layer's record is
// read once (which freezes and starts recovering a damaged one), an
// interrupted recovery is taken up again, and a backup that is missing
// or differs from the whole record (written by an older version, or
// power lost between the two writes) is written again.
func (s *Store) reconcileRecords() {
	for _, rel := range s.layersOnDisk("") {
		rec, err := s.loadLayerRecord(rel)
		if err != nil || rec == nil {
			continue
		}
		if rec.Recovering {
			s.startRecovery(rel)
			continue
		}
		s.syncBackup(rel)
	}
}

// syncBackup makes the backup follow the record file, if that is whole.
func (s *Store) syncBackup(rel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := readRecordRetry(s.recordPath(rel))
	if err != nil {
		return
	}
	rec, err := decodeRecord(raw)
	if err != nil || rec.Format != manifestFmtV2 || rec.Rel != rel {
		return
	}
	data, err := encodeRecord(rec)
	if err != nil {
		return
	}
	if have, err := os.ReadFile(s.backupPath(rel)); err != nil || !bytes.Equal(have, data) {
		_ = writeFlushed(s.backupPath(rel), data)
	}
}

// writeFlushed replaces path with data through a flushed temp file.
func writeFlushed(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := atomicfile.Replace(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
