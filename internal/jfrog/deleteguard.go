package jfrog

import (
	"context"
	"fmt"
	"strings"
)

// DeleteRemoteResult is the JFrog side of the v1.5 delete guard for
// one version folder.
type DeleteRemoteResult struct {
	// Publishing: the layer has a publish pipeline in progress.
	Publishing bool
	// Published: this relay uploaded the folder to its current
	// target (a task folder result with outcome uploaded).
	Published bool
	Target    string
	// Checked: a read-only search ran; RemoteFiles is its count.
	Checked     bool
	RemoteFiles int
}

// DeleteRemoteCheck reports whether a version folder may be deleted
// as far as JFrog is concerned. A published folder is re-checked on
// the spot with a READ-ONLY search of its target prefix; the caller
// refuses unless that search finds 0 files. Nothing is ever written
// to or deleted from JFrog here.
func (m *Manager) DeleteRemoteCheck(ctx context.Context, layerRel, folder string) (DeleteRemoteResult, error) {
	var res DeleteRemoteResult
	if p, ok := m.LatestPipelineForLayer(layerRel); ok && p.State == PublishStatePublishing {
		res.Publishing = true
		return res, nil
	}
	if m.repo == "" || m.targets == nil {
		return res, nil // JFrog not configured: nothing can be published
	}
	targets, err := m.targets.Get()
	if err != nil {
		return res, err
	}
	segs := strings.Split(layerRel, "/")
	if len(segs) != 3 {
		return res, fmt.Errorf("不是类型层路径: %s", layerRel)
	}
	base, err := Expand(targets.EffectiveTemplate(segs[2]), segs[1], segs[2])
	if err != nil {
		return res, fmt.Errorf("生效目标模板不合法：%w", err)
	}
	res.Target = base + folder + "/"
	if src, _, _, _, _, _ := m.sourceFor(res.Target); src != "本站上传" {
		return res, nil
	}
	res.Published = true
	cctx, cancel := m.callCtx(m.SearchTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	files, err := m.cli.SearchPrefix(cctx, res.Target)
	if err != nil {
		return res, err
	}
	for _, f := range files {
		if strings.HasPrefix(f.Path, res.Target) {
			res.RemoteFiles++
		}
	}
	res.Checked = true
	return res, nil
}
