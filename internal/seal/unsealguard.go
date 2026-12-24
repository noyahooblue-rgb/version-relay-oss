package seal

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"version-relay/internal/users"
)

// Unseal modes (overall design v1.5, 发错了怎么补救).
const (
	// UnsealAppend opens the layer for NEW version folders only: every
	// folder and the layer root present at unseal time stay locked and
	// read-only.
	UnsealAppend = "append"
	// UnsealDelete opens exactly one existing version folder (the
	// target) for deletion and same-name re-upload; everything else
	// stays locked. Admin-only at the web layer.
	UnsealDelete = "delete"
)

var (
	ErrUnsealMode     = errors.New("解封模式只能是 append（追加）或 delete（删除）")
	ErrUnsealTarget   = errors.New("删除解封必须写明层内已有的一个非空版本文件夹")
	ErrUnsealWindow   = errors.New("该类型层已在解封窗口内，不能再次解封或切换解封模式")
	ErrResealMismatch = errors.New("重封校验不通过：锁定内容与解封前不一致，层已置为“需要处理”，须系统管理员核对后清除")
	ErrNotAbnormal    = errors.New("该类型层不处于“需要处理”状态")
	ErrClearReason    = errors.New("清除“需要处理”必须填写原因")
)

// UnsealGuard is the persisted unseal window of a layer (v1.4/v1.5):
// stored next to, never inside, Folders/ManifestSHA256, kept by a
// failed seal (fail()) and by the startup reconcile, cleared only by
// a successful reseal or the admin abnormal-clear.
type UnsealGuard struct {
	Mode string `json:"mode"`
	// Locked holds each version folder's digest from the seal record
	// at unseal time (the baseline a reseal must reproduce).
	Locked []FolderDigest `json:"locked"`
	// LockedEmpty names folders that existed but held no files; they
	// stay locked and must still be empty at reseal.
	LockedEmpty   []string  `json:"locked_empty,omitempty"`
	RootDigest    string    `json:"root_digest"`
	RootFileCount int       `json:"root_file_count"`
	Target        string    `json:"target,omitempty"`
	By            string    `json:"by"`
	ByID          string    `json:"by_id,omitempty"`
	ByName        string    `json:"by_name,omitempty"`
	At            time.Time `json:"at"`
	// Dropped lists the locked version folders a system admin deleted
	// inside this window (0.9.1). They left Locked/LockedEmpty, so the
	// reseal no longer expects them; restoring one from its trash
	// session locks it again.
	Dropped []DroppedFolder `json:"dropped,omitempty"`
}

// DroppedFolder is one locked version folder deleted inside the open
// window. Session is its identity: a new folder uploaded under the
// same name and deleted later has another session and is never taken
// for the old version.
type DroppedFolder struct {
	FolderDigest
	WasEmpty bool      `json:"was_empty,omitempty"`
	Session  string    `json:"session"`
	By       string    `json:"by,omitempty"`
	At       time.Time `json:"at"`
}

func (g *UnsealGuard) lockedName(name string) bool {
	if g.Mode == UnsealDelete && name == g.Target {
		return false
	}
	for _, f := range g.Locked {
		if f.Name == name {
			return true
		}
	}
	for _, n := range g.LockedEmpty {
		if n == name {
			return true
		}
	}
	return false
}

// UnsealLayerMode opens an unseal window on a sealed layer. Abnormal
// and sealing layers refuse (v1.5), as does a layer already inside a
// window (the two modes are mutually exclusive). Append keeps every
// read-only attribute; delete lifts it on the target folder only.
func (s *Store) UnsealLayerMode(rel string, op users.Operator, mode, target string) error {
	if mode != UnsealAppend && mode != UnsealDelete {
		return ErrUnsealMode
	}
	unlock := s.locks.Lock(rel)
	defer unlock()

	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return err
	}
	switch {
	case rec == nil:
		return fmt.Errorf("%w: %s", ErrNotSealed, rel)
	case rec.State == StateSealing:
		return fmt.Errorf("%w: %s", ErrAlreadySealing, rel)
	case rec.State == StateAbnormal:
		return fmt.Errorf("%w: %s（“需要处理”只能由系统管理员清除）", ErrSealAbnormal, rel)
	case rec.State != StateSealed && rec.Guard != nil:
		return fmt.Errorf("%w: %s", ErrUnsealWindow, rel)
	case rec.State != StateSealed:
		return fmt.Errorf("%w: %s", ErrNotSealed, rel)
	}
	if mode == UnsealDelete {
		ok := target != "" && !strings.ContainsAny(target, `/\`) && target != "." && target != ".."
		if ok {
			ok = false
			for _, f := range rec.Folders {
				if f.Name == target {
					ok = true
				}
			}
		}
		if !ok {
			return fmt.Errorf("%w（%q）", ErrUnsealTarget, target)
		}
	} else {
		target = ""
	}
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return err
	}
	tree, err := s.collectLayer(abs)
	if err != nil {
		return err
	}
	now := time.Now()
	g := &UnsealGuard{
		Mode:          mode,
		Locked:        append([]FolderDigest(nil), rec.Folders...),
		RootDigest:    rec.RootDigest,
		RootFileCount: rec.RootFileCount,
		Target:        target,
		By:            op.Login, ByID: op.UserID, ByName: op.Name,
		At: now,
	}
	for _, name := range tree.EmptyDirs {
		if !g.lockedName(name) {
			g.LockedEmpty = append(g.LockedEmpty, name)
		}
	}
	sort.Strings(g.LockedEmpty)
	if mode == UnsealDelete {
		for _, e := range tree.Folders[target] {
			_ = s.setReadOnlyKeep(e.Abs, rel+"/"+target+"/"+e.Rel, false)
		}
	}
	rec.State = StateUnsealed
	rec.Guard = g
	rec.Folders = nil
	rec.ManifestSHA256 = ""
	rec.RootDigest = ""
	rec.RootFileCount = 0
	rec.RootTotalSize = 0
	rec.FileCount = 0
	rec.TotalSize = 0
	rec.AbnormalReason = ""
	if err := s.saveLayerRecord(rec); err != nil {
		return err
	}
	s.DropLayerChecks(rel)
	s.Invalidate(rel)
	detail := "追加解封：已有版本与层根保持锁定"
	if mode == UnsealDelete {
		detail = "删除解封：只开放 " + target
	}
	_ = s.appendHistory(rel, HistoryEvent{At: now, Action: "unseal", User: op.Login,
		UserID: op.UserID, Name: op.Name, IP: op.IP, Folder: target, Detail: detail})
	return nil
}

// WindowRefusal reports why a write located at pathRel (a directory
// being written into, created or deleted) is refused by an open
// unseal window, or "" when the window allows it or there is none.
// The layer root itself is locked in both modes; a locked folder
// refuses everything below it; append allows any new folder, delete
// allows only its target.
func (s *Store) WindowRefusal(pathRel string) string {
	layer, ok := GoverningLayer(pathRel)
	if !ok {
		return ""
	}
	if why := s.Held(layer); why != "" {
		return why
	}
	rec, err := s.loadLayerRecord(layer)
	if err != nil {
		return "类型层 " + layer + " 的" + reasonUnreadable
	}
	if rec == nil || rec.Guard == nil || rec.State != StateUnsealed {
		return ""
	}
	g := rec.Guard
	rest := strings.TrimPrefix(strings.TrimPrefix(pathRel, layer), "/")
	if rest == "" {
		return "类型层 " + layer + " 在解封窗口内，层根目录已锁定"
	}
	folder := rest
	if i := strings.Index(rest, "/"); i >= 0 {
		folder = rest[:i]
	}
	if g.lockedName(folder) {
		return "版本 " + folder + " 在解封窗口内已锁定，不能新增、覆盖、删除或改名"
	}
	if g.Mode == UnsealDelete && folder != g.Target {
		return "删除解封窗口只开放 " + g.Target + "，不能新建其他版本文件夹"
	}
	return ""
}

// checkGuard compares a hashed tree with the window's baseline and
// returns the mismatches ("" when the reseal may proceed).
func checkGuard(g *UnsealGuard, tree *layerTree, folders []FolderDigest, rootDigest string) string {
	var bad []string
	have := map[string]FolderDigest{}
	for _, f := range folders {
		have[f.Name] = f
	}
	for _, want := range g.Locked {
		if g.Mode == UnsealDelete && want.Name == g.Target {
			continue
		}
		got, ok := have[want.Name]
		switch {
		case !ok:
			bad = append(bad, want.Name+" 缺失")
		case got.Digest != want.Digest:
			bad = append(bad, want.Name+" 摘要变化")
		}
	}
	for _, name := range g.LockedEmpty {
		if _, ok := have[name]; ok {
			bad = append(bad, name+" 原为空，现有文件")
		}
	}
	if rootDigest != g.RootDigest || len(tree.Root) != g.RootFileCount {
		bad = append(bad, "层根零散文件变化")
	}
	if g.Mode == UnsealDelete {
		for _, f := range folders {
			if f.Name != g.Target && !g.lockedName(f.Name) {
				bad = append(bad, f.Name+" 是删除窗口外新建的版本")
			}
		}
	}
	return strings.Join(bad, "；")
}

// MarkAbnormal transitions a layer into StateAbnormal ("需要处理") with reason
// (rc6 B5 P2-1: used when cross-volume trash move and its rollback both fail,
// so the layer is never silently resealed over a half-moved folder).
func (s *Store) MarkAbnormal(rel, reason string) error {
	unlock := s.locks.Lock(rel)
	defer unlock()
	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return err
	}
	if rec == nil {
		rec = &LayerRecord{Rel: rel}
	}
	rec.State = StateAbnormal
	rec.AbnormalReason = reason
	if err := s.saveLayerRecord(rec); err != nil {
		return err
	}
	s.Invalidate(rel)
	return nil
}

// ClearAbnormalBy is the admin-only exit from "需要处理" (v1.5): the
// layer returns to unsealed with no guard and no read-only
// attributes, ready for a fresh seal. The web layer restricts it to
// permAdmin and audits it; the reason is mandatory.
func (s *Store) ClearAbnormalBy(rel string, op users.Operator, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ErrClearReason
	}
	unlock := s.locks.Lock(rel)
	defer unlock()
	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return err
	}
	if rec == nil || rec.State != StateAbnormal {
		return fmt.Errorf("%w: %s", ErrNotAbnormal, rel)
	}
	s.setLayerReadOnly(rel, false)
	rec.State = StateUnsealed
	rec.Guard = nil
	rec.Folders = nil
	rec.ManifestSHA256 = ""
	rec.RootDigest = ""
	rec.RootFileCount = 0
	rec.RootTotalSize = 0
	rec.FileCount = 0
	rec.TotalSize = 0
	rec.AbnormalReason = ""
	if err := s.saveLayerRecord(rec); err != nil {
		return err
	}
	s.DropLayerChecks(rel)
	s.Invalidate(rel)
	_ = s.appendHistory(rel, HistoryEvent{At: time.Now(), Action: "abnormal_cleared", User: op.Login,
		UserID: op.UserID, Name: op.Name, IP: op.IP, Detail: reason})
	return nil
}

// setLayerReadOnly toggles the read-only attribute on every file of
// the layer (best effort).
func (s *Store) setLayerReadOnly(rel string, ro bool) {
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return
	}
	tree, err := s.collectLayer(abs)
	if err != nil {
		return
	}
	for name, list := range tree.Folders {
		for _, e := range list {
			_ = s.setReadOnlyKeep(e.Abs, rel+"/"+name+"/"+e.Rel, ro)
		}
	}
	for _, e := range tree.Root {
		_ = s.setReadOnlyKeep(e.Abs, rel+"/"+e.Rel, ro)
	}
}

// LayerRecordOf returns the stored layer record without walking the
// tree (nil when the layer was never sealed under the layer model).
func (s *Store) LayerRecordOf(rel string) *LayerRecord {
	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return lockedRecord(rel, err)
	}
	return rec
}

// HasFolder reports whether the record lists a version folder.
func (r *LayerRecord) HasFolder(name string) bool {
	for _, f := range r.Folders {
		if f.Name == name {
			return true
		}
	}
	return false
}

// ReleaseEmptyAfterDelete closes a delete window whose target was the
// layer's last non-empty version folder (redesign v2 batch 4 review
// P1-1): with no version left there is nothing to reseal, so the layer
// returns to plain unsealed. It refuses unless the layer is in a
// delete window, no non-empty version folder remains, and the layer
// root and the folders that were empty at unseal time are as the
// window recorded them — the same guard check a reseal makes.
func (s *Store) ReleaseEmptyAfterDelete(rel string, op users.Operator) error {
	unlock := s.locks.Lock(rel)
	defer unlock()
	rec, err := s.loadLayerRecord(rel)
	if err != nil {
		return err
	}
	if rec == nil || rec.State != StateUnsealed || rec.Guard == nil || rec.Guard.Mode != UnsealDelete {
		return fmt.Errorf("%w: %s", ErrNotSealed, rel)
	}
	abs, err := s.resolveLayerDir(rel)
	if err != nil {
		return err
	}
	tree, err := s.collectLayer(abs)
	if err != nil {
		return err
	}
	if len(tree.Folders) != 0 {
		return fmt.Errorf("%w: %s", ErrLayerHasVersions, rel)
	}
	if err := s.hashTreeOnce(rel, tree, nil, false); err != nil {
		return err
	}
	folders, rootDigest, _, _ := summarize(tree)
	if bad := checkGuard(rec.Guard, tree, folders, rootDigest); bad != "" {
		return fmt.Errorf("重封校验不通过：%s", bad)
	}
	target := rec.Guard.Target
	s.setLayerReadOnly(rel, false)
	rec.Guard = nil
	if err := s.saveLayerRecord(rec); err != nil {
		return err
	}
	s.DropLayerChecks(rel)
	s.Invalidate(rel)
	_ = s.appendHistory(rel, HistoryEvent{At: time.Now(), Action: "unseal_closed_empty", User: op.Login,
		UserID: op.UserID, Name: op.Name, IP: op.IP, Folder: target,
		Detail: "删除了本层最后一个版本，本层没有版本可封，回到未封版"})
	return nil
}
