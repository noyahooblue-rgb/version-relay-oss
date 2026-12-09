package jfrog

// Script targets (plan-0.8.0 §8/§9, B8): the read-only target
// expansion the backup script (scripts/upload_version.sh) treats
// as its ONLY authoritative source of upload targets. The script
// expands its local template configuration solely to COMPARE
// against this answer: any disagreement aborts the run (exit 8)
// before anything is uploaded, and an unreachable endpoint aborts
// it too — the script never falls back to its local configuration,
// so the two sides cannot drift into uploading to different places.
//
// The response carries everything the script's pre-flight gates
// need in one round trip: the layer's seal state (unsealed /
// sealing / sealed / abnormal), the level-4 folders still carrying
// a 0.7.0-format seal (legacy_sealed), the template revision, and
// — once a seal record exists — each version folder's expanded
// target prefix, computed with the very same EffectiveTemplate +
// Expand the upload pipeline uses.

import (
	"fmt"
	"strings"

	"version-relay/internal/seal"
)

// ScriptFolderTarget is one version folder's expanded target.
type ScriptFolderTarget struct {
	Name         string `json:"name"`
	TargetPrefix string `json:"target_prefix"`
}

// ScriptTargetsResult is the GET /api/jfrog/targets/expand payload.
// M5 (permPublic condition ②): the field
// set is converged to exactly five content categories — 批次、
// 类型、每个版本文件夹的展开目标路径、模板修订号、类型层封版
// 状态（含旧版封版名单）. Nothing else may ride along: no API
// Key, no JFrog URL, no account name, no storage-root absolute
// path, no operator name. A web-layer test pins the absence.
type ScriptTargetsResult struct {
	Batch            string               `json:"batch"`
	Kind             string               `json:"kind"`
	State            string               `json:"state"` // unsealed | sealing | sealed | abnormal
	TemplateRevision int                  `json:"template_revision"`
	BasePrefix       string               `json:"base_prefix,omitempty"`
	Folders          []ScriptFolderTarget `json:"folders"`
	LegacySealed     []string             `json:"legacy_sealed"`
}

// ScriptTargets answers the §9 read-only expansion for one type
// layer. Folder rows come from the seal record (the same set the
// total manifest groups), so they exist exactly when a seal does;
// an unsealed layer reports its state and legacy seals with an
// empty folder list — the script refuses on state before targets
// ever matter.
func (m *Manager) ScriptTargets(layerRel string) (*ScriptTargetsResult, error) {
	if !seal.IsLayerDir(layerRel) {
		return nil, fmt.Errorf("目标必须是第 3 级类型层目录（业务线/批次/类型）")
	}
	info := m.seals.LayerStatus(layerRel)
	segs := strings.Split(layerRel, "/")
	out := &ScriptTargetsResult{
		Batch:        segs[1],
		Kind:         segs[2],
		State:        info.State,
		Folders:      []ScriptFolderTarget{},
		LegacySealed: []string{},
	}
	for _, ls := range info.Legacy {
		out.LegacySealed = append(out.LegacySealed, ls.Folder)
	}
	if info.Record == nil {
		return out, nil
	}
	if m.repo == "" {
		return nil, fmt.Errorf("%w: 未配置 jfrog.repo_name，JFrog 一键上传未启用", ErrNotReady)
	}
	targets, err := m.targets.Get()
	if err != nil {
		return nil, err
	}
	tmpl := targets.EffectiveTemplate(segs[2])
	base, err := Expand(tmpl, segs[1], segs[2])
	if err != nil {
		return nil, fmt.Errorf("生效目标模板不合法：%w", err)
	}
	out.TemplateRevision = targets.Revision
	out.BasePrefix = base
	for _, fd := range info.Record.Folders {
		out.Folders = append(out.Folders, ScriptFolderTarget{
			Name:         fd.Name,
			TargetPrefix: base + fd.Name + "/",
		})
	}
	return out, nil
}
