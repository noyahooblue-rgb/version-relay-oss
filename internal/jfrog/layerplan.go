package jfrog

// Type-layer plan + remote precheck classification (plan-0.8.0 §5,
// B3/B4 + R2). One classification function serves all three
// callers — the confirmation-panel precheck (display), the
// execution precheck (decisive) and the post-upload full-snapshot
// verification — because §5/R2 require the SAME boundary rules in
// all three places:
//
//   - query failure (search error / timeout / no permission / repo
//     missing) is an ERROR, never "remote is empty";
//   - pagination already happened inside Client.SearchPrefix, so a
//     snapshot here is the full set or an error;
//   - a remote file with an empty sha256 counts as DIFFERENT;
//   - target matching is segment-bounded: the snapshot of
//     "<prefix>/<folder>/" can never contain a sibling folder's
//     files (the trailing slash is part of the prefix).

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"version-relay/internal/hashman"
	"version-relay/internal/seal"
)

// Remote classification states (§5 three states + resume split out).
const (
	ClassEmpty      = "empty"      // remote empty → upload everything
	ClassConsistent = "consistent" // remote == manifest exactly → zero-transfer 已上传
	ClassResume     = "resume"     // remote ⊊ manifest, all present match → upload the missing only
	ClassBlocked    = "blocked"    // any different or extra → 需先清理远端, no upload
)

// fileCheck is one manifest file's REMOTE-COMPARISON data
// (plan §5「远端比对口径」): size + SHA-1 + MD5. Local
// integrity never uses these — the manifest and every seal
// judgement stay SHA-256 only; the triple exists solely because
// the real Artifactory search answer carries no SHA-256.
type fileCheck struct {
	SHA1 string
	MD5  string
	Size int64
}

// remoteEntry is one remote file's comparison data as parsed from
// the search answer. Size is -1 when the answer carried no size
// field: "not reported" must never alias a real size.
type remoteEntry struct {
	SHA1 string
	MD5  string
	Size int64
}

// emptySHA1 / emptyMD5 are the well-known checksums of empty
// content (the standard values for a 0-byte file).
const (
	emptySHA1 = "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	emptyMD5  = "d41d8cd98f00b204e9800998ecf8427e"
)

// tripleEqual is the consistency rule: consistent ⟺ size
// equal AND SHA-1 equal AND MD5 equal; any value empty or
// unobtainable on either side counts as NOT consistent (the §5
// boundary-3 spirit: unknown never passes as a match).
//
// The ONE exception is the 0-byte rule (0.8.2): the real
// JFrog CLI 1.39.7 `rt search` returns NO size field for a 0-byte
// artifact (verified in the field, 2026-11-26), so the parser
// records Size -1 ("not reported"). When the size is missing AND
// both remote checksums equal the empty-content standard values,
// the remote size is derived as 0 — the two checksums together
// prove the content is empty, so this derives a size from
// checksums rather than loosening the comparison. Any other
// missing-size case (a non-empty file's checksums, only one
// checksum matching) still fails: the local side's own checksums
// differ from the empty values then, and tripleEqual returns false.
func tripleEqual(local fileCheck, remote remoteEntry) bool {
	if local.SHA1 == "" || local.MD5 == "" || remote.SHA1 == "" || remote.MD5 == "" {
		return false
	}
	rSize := remote.Size
	if rSize < 0 && remote.SHA1 == emptySHA1 && remote.MD5 == emptyMD5 {
		rSize = 0
	}
	return local.Size == rSize && local.SHA1 == remote.SHA1 && local.MD5 == remote.MD5
}

// shortHash renders a checksum for a mismatch detail: the first
// 12 hex digits plus an ellipsis, matching the decision's example
// style ("MD5 不同：本地 ab12… / 远端 cd34…"). An empty value
// renders as 未返回.
func shortHash(h string) string {
	if h == "" {
		return "未返回"
	}
	if len(h) > 12 {
		return h[:12] + "…"
	}
	return h
}

// remoteClass is one folder's classification against its remote
// snapshot. Rel values are folder-relative.
type remoteClass struct {
	State     string
	Missing   []string
	Different []string
	Extras    []string
	RemoteN   int
	// Backfilled marks that this classification first computed the
	// layer's comparison values on demand (legacy sealed layer
	// without sidecar data).
	Backfilled bool
	// local / remote carry the comparison inputs (set by
	// classifyFolder, and by the PUT-403 re-query path since the
	// CI fix) so mismatches() can name the exact differing
	// item. They are nil only on
	// hand-built classes without comparison data, where the
	// detail falls back to the generic wording.
	local  map[string]fileCheck
	remote map[string]remoteEntry
}

// sizeText renders a size for a mismatch detail: -1 ("not
// reported") becomes 未返回.
func sizeText(size int64) string {
	if size < 0 {
		return "未返回"
	}
	return fmt.Sprintf("%d", size)
}

// mismatches renders the class as task mismatch rows with
// layer-manifest relative paths ("<folder>/<inner>"). The detail
// names the exact differing item (e.g.
// 「大小不同：本地 0 / 远端未返回」 or 「MD5 不同：本地 ab12… /
// 远端 cd34…」) and each row carries the local + remote triple
// values, so the failure detail can be read without another
// lookup. Rows built without comparison data keep the generic
// wording.
func (c remoteClass) mismatches(folder string) []Mismatch {
	var out []Mismatch
	for _, r := range c.Missing {
		mm := Mismatch{Rel: folder + "/" + r, Kind: "missing", Detail: "远端缺失"}
		if lc, ok := c.local[r]; ok {
			mm.Detail = fmt.Sprintf("远端缺失（本地大小 %d 字节）", lc.Size)
			mm.LocalSize, mm.LocalSHA1, mm.LocalMD5 = lc.Size, lc.SHA1, lc.MD5
		}
		out = append(out, mm)
	}
	for _, r := range c.Different {
		mm := Mismatch{Rel: folder + "/" + r, Kind: "different", Detail: "目标已存在但不一致"}
		if lc, ok := c.local[r]; ok {
			if re, rok := c.remote[r]; rok {
				var parts []string
				// Effective remote size applies the same
				// derivation as tripleEqual: a missing size with
				// both checksums at the empty-content values IS
				// size 0, so a local non-empty file still reports
				// a size difference against it.
				effSize := re.Size
				if effSize < 0 && re.SHA1 == emptySHA1 && re.MD5 == emptyMD5 {
					effSize = 0
				}
				if lc.Size != effSize {
					parts = append(parts, fmt.Sprintf("大小不同：本地 %d / 远端 %s", lc.Size, sizeText(re.Size)))
				}
				if lc.SHA1 != re.SHA1 {
					parts = append(parts, fmt.Sprintf("SHA-1 不同：本地 %s / 远端 %s", shortHash(lc.SHA1), shortHash(re.SHA1)))
				}
				if lc.MD5 != re.MD5 {
					parts = append(parts, fmt.Sprintf("MD5 不同：本地 %s / 远端 %s", shortHash(lc.MD5), shortHash(re.MD5)))
				}
				if len(parts) > 0 {
					mm.Detail = strings.Join(parts, "；")
				}
				mm.LocalSize, mm.LocalSHA1, mm.LocalMD5 = lc.Size, lc.SHA1, lc.MD5
				mm.RemoteSize, mm.RemoteSHA1, mm.RemoteMD5 = re.Size, re.SHA1, re.MD5
				mm.RemoteSizeMissing = re.Size < 0
			}
		}
		out = append(out, mm)
	}
	for _, r := range c.Extras {
		mm := Mismatch{Rel: folder + "/" + r, Kind: "extra", Detail: "目标存在清单外文件（本站不删除）"}
		if re, ok := c.remote[r]; ok {
			mm.RemoteSize, mm.RemoteSHA1, mm.RemoteMD5 = re.Size, re.SHA1, re.MD5
			mm.RemoteSizeMissing = re.Size < 0
		}
		out = append(out, mm)
	}
	return out
}

// classifyFolder is the pure §5 comparison under the
// triple rule: manifest entries of one folder (folder-relative
// rel → fileCheck) vs its remote snapshot (folder-relative rel →
// remoteEntry). Any missing/empty comparison value is a
// difference (boundary rule 3), never a match.
func classifyFolder(manifest map[string]fileCheck, remote map[string]remoteEntry) remoteClass {
	cls := remoteClass{RemoteN: len(remote), local: manifest, remote: remote}
	for rel, lc := range manifest {
		re, ok := remote[rel]
		switch {
		case !ok:
			cls.Missing = append(cls.Missing, rel)
		case !tripleEqual(lc, re):
			cls.Different = append(cls.Different, rel)
		}
	}
	for rel := range remote {
		if _, ok := manifest[rel]; !ok {
			cls.Extras = append(cls.Extras, rel)
		}
	}
	sort.Strings(cls.Missing)
	sort.Strings(cls.Different)
	sort.Strings(cls.Extras)
	switch {
	case len(cls.Different) > 0 || len(cls.Extras) > 0:
		cls.State = ClassBlocked
	case cls.RemoteN == 0:
		cls.State = ClassEmpty
	case len(cls.Missing) > 0:
		cls.State = ClassResume
	default:
		cls.State = ClassConsistent
	}
	return cls
}

// snapshotFolder fetches one folder's full remote snapshot (paged,
// see Client.SearchPrefix) re-keyed to folder-relative paths. The
// trailing-slash prefix makes the match segment-bounded (§5 rule
// 4); the HasPrefix re-check is belt-and-braces against a CLI that
// widens patterns.
func (m *Manager) snapshotFolder(ctx context.Context, targetPrefix string) (map[string]remoteEntry, error) {
	remote, err := m.cli.SearchPrefix(ctx, targetPrefix)
	if err != nil {
		return nil, err
	}
	byRel := map[string]remoteEntry{}
	for _, rf := range remote {
		if !strings.HasPrefix(rf.Path, targetPrefix) {
			continue
		}
		byRel[strings.TrimPrefix(rf.Path, targetPrefix)] = remoteEntry{SHA1: rf.SHA1, MD5: rf.MD5, Size: rf.Size}
	}
	return byRel, nil
}

// classifyRemote runs one folder's snapshot + classification.
func (m *Manager) classifyRemote(ctx context.Context, layerRel string, fp FolderPlan) (remoteClass, error) {
	checks, backfilled, err := m.localChecks(layerRel)
	if err != nil {
		return remoteClass{}, err
	}
	remote, err := m.snapshotFolder(ctx, fp.TargetPrefix)
	if err != nil {
		return remoteClass{}, err
	}
	cls := classifyFolder(folderChecks(checks, fp.Name), remote)
	cls.Backfilled = backfilled
	return cls, nil
}

// folderChecks slices a layer-wide check map down to one folder,
// re-keyed to folder-relative paths.
func folderChecks(layer map[string]fileCheck, folder string) map[string]fileCheck {
	out := map[string]fileCheck{}
	prefix := folder + "/"
	for rel, c := range layer {
		if strings.HasPrefix(rel, prefix) {
			out[strings.TrimPrefix(rel, prefix)] = c
		}
	}
	return out
}

// localChecks returns the whole layer's remote-comparison values
// keyed by MANIFEST rel paths:
//
//   - sidecar present and bound to the current manifest → use it;
//   - otherwise BACKFILL: compute each file's triple through the
//     hash cache (rate-limited reads), verifying every computed
//     SHA-256 against the authenticated manifest FIRST — a file
//     whose content no longer matches goes down the seal-abnormality
//     path and its fresh values are NEVER used for remote
//     comparison (§3c). The backfilled set is then persisted as
//     the layer's sidecar so later prechecks hit it.
//
// 0.8.6 (item 1): the mechanics live in prep.go. The second result
// is true when this call computed the values (or waited for a
// computation already running for the layer — one backfill per
// layer at a time). Task starts no longer call this synchronously:
// the task's visible preparation phase (runPrepPhase) does.
func (m *Manager) localChecks(layerRel string) (map[string]fileCheck, bool, error) {
	out, src, err := m.prepareLayerChecks(layerRel, prepHook{}, nil)
	if err != nil {
		return nil, false, err
	}
	return out, src == prepSrcBackfill || src == prepSrcJoined, nil
}

// folderManifest returns one folder's manifest entries as
// folder-relative rel → sha256, from the layer's authenticated
// total manifest.
func (m *Manager) folderManifest(layerRel, folder string) (map[string]string, error) {
	pairs, err := m.layerManifestPairs(layerRel)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	prefix := folder + "/"
	for _, p := range pairs {
		if strings.HasPrefix(p.Rel, prefix) {
			out[strings.TrimPrefix(p.Rel, prefix)] = p.Hash
		}
	}
	return out, nil
}

// layerManifestPairs parses the layer's total manifest after the
// seal store's body authentication.
func (m *Manager) layerManifestPairs(layerRel string) ([]hashman.Pair, error) {
	body, err := m.seals.LayerManifestBody(layerRel)
	if err != nil {
		return nil, err
	}
	return hashman.Parse(body)
}

// sourceFor annotates a target prefix from task history: the newest
// folder sub-result (any layer) that uploaded to this exact target.
// Returns ("本站上传", user, userName, userIP, at, layerRel) or
// ("非本站上传", "", "", "", zero, ""). userName/userIP are the
// uploading task's frozen display name + IP (§13.9 item 4 — the
// interception card renders name-first, login/IP on hover).
func (m *Manager) sourceFor(target string) (string, string, string, string, time.Time, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *Task
	var bestFR *FolderResult
	for _, t := range m.tasks {
		for i := range t.Folders {
			fr := &t.Folders[i]
			if fr.TargetPrefix != target || fr.Outcome != OutcomeUploaded {
				continue
			}
			if bestFR == nil || fr.FinishedAt.After(bestFR.FinishedAt) {
				best, bestFR = t, fr
			}
		}
	}
	if bestFR == nil {
		return "非本站上传", "", "", "", time.Time{}, ""
	}
	return "本站上传", best.User, best.UserName, best.IP, bestFR.FinishedAt, best.ScopeRel()
}

// collisionNote implements the §5 撞路径提示： the folder's current
// target carries an upload record from a DIFFERENT layer (batch or
// type) — the plan must say so before the operator misreads the
// source annotation.
func (m *Manager) collisionNote(layerRel, target string) string {
	_, _, _, _, at, srcLayer := m.sourceFor(target)
	if srcLayer == "" || srcLayer == layerRel {
		return ""
	}
	segs := strings.Split(srcLayer, "/")
	if len(segs) != 3 {
		return ""
	}
	return fmt.Sprintf("该路径曾由 %s/%s 于 %s 上传", segs[1], segs[2], at.Format("2006-01-02 15:04"))
}

// ---------- layer plan (§9) ----------

// FolderPlan is one row of the layer plan: a version folder's
// identity, target and (when computed) remote precheck verdict.
type FolderPlan struct {
	Name          string     `json:"name"`
	FileCount     int        `json:"file_count"`
	TotalBytes    int64      `json:"total_bytes"`
	Digest        string     `json:"digest"`
	TargetPrefix  string     `json:"target_prefix"`
	Valid         bool       `json:"valid"`
	InvalidReason string     `json:"invalid_reason,omitempty"`
	Warn          string     `json:"warn,omitempty"`
	Precheck      string     `json:"precheck,omitempty"` // empty|consistent|resume|blocked|undetermined|preparing
	PrecheckNote  string     `json:"precheck_note,omitempty"`
	Missing       int        `json:"missing_count,omitempty"`
	Different     int        `json:"different_count,omitempty"`
	Extras        int        `json:"extra_count,omitempty"`
	Mismatches    []Mismatch `json:"mismatches,omitempty"`
	Source        string     `json:"source,omitempty"`
	SourceUser    string     `json:"source_user,omitempty"`
	// §13.9 item 4: the source uploader's frozen display name +
	// IP, same口径 as BlockedInfo.
	SourceUserName string    `json:"source_user_name,omitempty"`
	SourceUserIP   string    `json:"source_user_ip,omitempty"`
	SourceAt       time.Time `json:"source_at,omitempty"`
	CollisionNote  string    `json:"collision_note,omitempty"`

	group SubfolderGroup // internal: manifest slice for Start
}

// LayerPlanResult is the POST /api/jfrog/plan response (§9): the
// plan_digest binds template text + settings revision + base prefix
// + the sealed manifest + per-folder grouping, exactly like the
// 0.7.0 digest (§4.5 anti-drift), re-based on the layer manifest.
type LayerPlanResult struct {
	PlanDigest       string       `json:"plan_digest"`
	LayerRel         string       `json:"layer_path"`
	Template         string       `json:"template"`
	TemplateRevision int          `json:"template_revision"`
	BasePrefix       string       `json:"base_prefix"`
	Folders          []FolderPlan `json:"folders"`
	EmptyFolders     []string     `json:"empty_folders,omitempty"`
	RootFileCount    int          `json:"root_file_count"`
	RootTotalBytes   int64        `json:"root_total_bytes"`
	RootMessage      string       `json:"root_message"`
	Messages         []string     `json:"messages,omitempty"`
	// Prep (0.8.6, item 1): present while the layer's remote-
	// comparison values are still being computed in the
	// background. The folders then answer precheck "preparing";
	// the page polls plan until prep is absent.
	Prep *PrepState `json:"prep,omitempty"`
}

// buildLayerPlan computes the plan for a sealed layer. With
// withRemote it also runs the display precheck per folder (§5
// precheck ①: shown, never locking); a folder whose search fails is
// marked undetermined instead of failing the whole plan.
func (m *Manager) buildLayerPlan(layerRel string, withRemote bool) (*LayerPlanResult, error) {
	if !seal.IsLayerDir(layerRel) {
		return nil, fmt.Errorf("目标必须是第 3 级类型层目录（业务线/批次/类型）")
	}
	if m.repo == "" {
		return nil, fmt.Errorf("%w: 未配置 jfrog.repo_name，JFrog 一键上传未启用", ErrNotReady)
	}
	info := m.seals.LayerStatus(layerRel)
	switch {
	case info.Record == nil:
		return nil, fmt.Errorf("该类型层未封版，拒绝上传（未封版不能上传 JFrog，§1.4）")
	case info.State == seal.StateAbnormal:
		return nil, fmt.Errorf("%w：该类型层处于封版异常状态，拒绝一切 JFrog 上传，请先校验完整性或整层解封", seal.ErrSealAbnormal)
	case info.State != seal.StateSealed:
		return nil, fmt.Errorf("该类型层未封版（当前状态 %s），拒绝上传", info.State)
	case info.ManifestTampered:
		return nil, seal.ErrManifestTampered
	case info.ManifestStale:
		return nil, fmt.Errorf("封版内容与封版记录不一致（%s），请先在类型层页面校验完整性", info.StaleReason)
	}
	targets, err := m.targets.Get()
	if err != nil {
		return nil, err
	}
	segs := strings.Split(layerRel, "/")
	tmpl := targets.EffectiveTemplate(segs[2])
	base, err := Expand(tmpl, segs[1], segs[2])
	if err != nil {
		return nil, fmt.Errorf("生效目标模板不合法：%w", err)
	}
	pairs, err := m.layerManifestPairs(layerRel)
	if err != nil {
		return nil, err
	}
	abs, err := m.layerAbs(layerRel)
	if err != nil {
		return nil, err
	}
	sizes := layerFileSizes(abs, m.seals.ManifestName())
	groups, rootCount, rootBytes, err := groupManifest(pairs, sizes)
	if err != nil {
		return nil, err
	}
	plan := &LayerPlanResult{
		LayerRel: layerRel, Template: tmpl, TemplateRevision: targets.Revision,
		BasePrefix: base, RootFileCount: rootCount, RootTotalBytes: rootBytes,
		RootMessage: fmt.Sprintf("类型层根目录下的 %d 个文件（%d 字节）已随整层封版冻结，但不属于任何版本文件夹，按规则永不上传；封版清单文件也不上传。",
			rootCount, rootBytes),
	}
	// Per-folder digests come from the seal record (§1.9) — the
	// same values status derivation keys on.
	digestByName := map[string]string{}
	for _, fd := range info.Record.Folders {
		digestByName[fd.Name] = fd.Digest
	}
	for _, g := range groups {
		valid, reason, warn := folderValidity(g.Name)
		plan.Folders = append(plan.Folders, FolderPlan{
			Name: g.Name, FileCount: len(g.Files), TotalBytes: g.TotalBytes,
			Digest: digestByName[g.Name], TargetPrefix: base + g.Name + "/",
			Valid: valid, InvalidReason: reason, Warn: warn, group: g,
		})
	}
	if plan.Folders == nil {
		plan.Folders = []FolderPlan{}
	}
	plan.EmptyFolders = emptyLayerFolders(abs, groups)
	if len(plan.EmptyFolders) > 0 {
		plan.Messages = append(plan.Messages, fmt.Sprintf(
			"以下版本文件夹为空（没有任何文件），不会上传：%s。",
			strings.Join(plan.EmptyFolders, "、")))
	}
	body, err := m.seals.LayerManifestBody(layerRel)
	if err != nil {
		return nil, err
	}
	plan.PlanDigest = planDigest(tmpl, targets.Revision, base, groups, manifestHashOf(body))
	if withRemote {
		m.fillPrechecks(layerRel, plan)
	}
	return plan, nil
}

// fillPrecheck runs the display precheck for one plan folder and
// folds the verdict + interception detail into the plan row.
func (m *Manager) fillPrecheck(layerRel string, fp *FolderPlan) {
	if !fp.Valid {
		return
	}
	ctx, cancel := m.callCtx(m.SearchTimeout)
	defer cancel()
	cls, err := m.classifyRemote(ctx, layerRel, *fp)
	if err != nil {
		fp.Precheck = "undetermined"
		fp.PrecheckNote = "远端查询失败，无法判定：" + err.Error()
		return
	}
	fp.Precheck = cls.State
	fp.Missing, fp.Different, fp.Extras = len(cls.Missing), len(cls.Different), len(cls.Extras)
	switch cls.State {
	case ClassBlocked:
		fp.Mismatches = cls.mismatches(fp.Name)
		fp.Source, fp.SourceUser, fp.SourceUserName, fp.SourceUserIP, fp.SourceAt, _ = m.sourceFor(fp.TargetPrefix)
	case ClassResume:
		fp.PrecheckNote = fmt.Sprintf("远端已有部分文件且全部一致，将续传远端缺失的 %d 个文件", len(cls.Missing))
	case ClassConsistent:
		fp.PrecheckNote = "远端已与清单完全一致，将直接判已上传（不产生传输）"
	}
	if cls.Backfilled {
		// the layer was sealed before
		// comparison values existed; this precheck computed them
		// on demand. The precheck is synchronous in this codebase,
		// so the card reports the completed backfill rather than
		// an in-progress state (see the report).
		note := "预检中（首次补算校验值）：该类型层封版时未保存远端比对校验值，本次预检已按需补算并保存"
		if fp.PrecheckNote == "" {
			fp.PrecheckNote = note
		} else {
			fp.PrecheckNote = note + "；" + fp.PrecheckNote
		}
	}
	fp.CollisionNote = m.collisionNote(layerRel, fp.TargetPrefix)
}

// PlanLayer is the confirmation-panel entry: sealed check + plan +
// display precheck (§5 precheck ①).
func (m *Manager) PlanLayer(layerRel string) (*LayerPlanResult, error) {
	return m.buildLayerPlan(layerRel, true)
}

// PlanLayerLight is the digest-only plan (0.8.2): the same sealed check and digest computation as
// PlanLayer but WITHOUT the per-folder remote precheck, so the
// folder-card buttons （重试此文件夹 / 上传此文件夹） can fetch a
// current plan_digest cheaply right before starting an upload —
// any template/manifest drift since the page loaded then fails
// the start with ErrPlanExpired instead of uploading blind.
// Folder rows carry no precheck verdict in this mode.
func (m *Manager) PlanLayerLight(layerRel string) (*LayerPlanResult, error) {
	return m.buildLayerPlan(layerRel, false)
}

// folderValidity judges a version-folder name as a TARGET-PREFIX
// segment (§4.3 carried over: the folder name now sits in the
// prefix, so the strict character set applies). A non-ASCII name is
// legal but warned.
func folderValidity(name string) (valid bool, reason, warn string) {
	if err := ValidateJFrogSegment(name); err != nil {
		if strings.Contains(err.Error(), "JFrog 路径不允许") {
			return false, fmt.Sprintf("版本文件夹名 %q 含 JFrog 路径不允许的字符，不能上传到 JFrog", name), ""
		}
		return false, fmt.Sprintf("版本文件夹名不合法：%v", err), ""
	}
	if hasNonASCII(name) {
		return true, "", "该版本文件夹名含中文，JFrog 侧能否接受未在开发环境验证，已列入 M8 现场实测"
	}
	return true, "", ""
}

// layerFileSizes collects per-file sizes under a layer directory,
// mirroring seal.collectLayer's exclusions (the layer manifest
// itself, and a legacy manifest sitting directly inside a version
// folder) so sizes line up with the manifest's file set.
func layerFileSizes(abs, manifestName string) map[string]int64 {
	sizes := map[string]int64{}
	entries, err := collectLayerEntries(abs)
	if err != nil {
		return sizes
	}
	for _, e := range entries {
		if e.Rel == manifestName {
			continue
		}
		if i := strings.Index(e.Rel, "/"); i > 0 && e.Rel[i+1:] == manifestName {
			continue
		}
		sizes[e.Rel] = e.Size
	}
	return sizes
}

// collectLayerEntries is hashman.Collect over the layer root.
func collectLayerEntries(abs string) ([]hashman.Entry, error) {
	return hashman.Collect(abs, "")
}

// readDirNames lists the directory (not file) names directly under abs.
func readDirNames(abs string) ([]string, error) {
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, de := range des {
		if de.IsDir() && !strings.HasPrefix(de.Name(), ".") {
			out = append(out, de.Name())
		}
	}
	return out, nil
}

// emptyLayerFolders lists level-4 directories of the layer that
// hold no manifest files at all (§1.8 (b) display set).
func emptyLayerFolders(abs string, groups []SubfolderGroup) []string {
	nonEmpty := map[string]bool{}
	for _, g := range groups {
		nonEmpty[g.Name] = true
	}
	entries, err := collectLayerEntries(abs)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if i := strings.Index(e.Rel, "/"); i > 0 {
			nonEmpty[e.Rel[:i]] = true
		}
	}
	des, err := readDirNames(abs)
	if err != nil {
		return nil
	}
	var out []string
	for _, name := range des {
		if !nonEmpty[name] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
