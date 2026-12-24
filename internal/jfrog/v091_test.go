package jfrog

import (
	"errors"
	"strings"
	"testing"

	"version-relay/internal/users"
)

// A layer that is publishing answers a second request only when it asks
// for the same versions; for others the caller must not be told that
// they are being published.
func TestPublishBusyWithOtherVersions(t *testing.T) {
	m := &Manager{}
	ps := m.pub()
	const layer = "DEMO-PROJ/DEMO-BATCH/正式版本"
	ps.mu.Lock()
	ps.pipelines["p1"] = &PublishPipeline{ID: "p1", LayerRel: layer, Folders: []string{"V1", "V2"}, State: PublishStatePublishing}
	ps.activeByLayer[layer] = "p1"
	ps.mu.Unlock()

	start := func(folders ...string) (*PublishPipeline, bool, error) {
		return m.StartOneClickPublish(users.Operator{Login: "alice"}, "192.0.2.1", layer, folders)
	}
	if p, existing, err := start("V2", "V1"); err != nil || !existing || p.ID != "p1" {
		t.Fatalf("同样的版本应当返回原任务: %+v %v %v", p, existing, err)
	}
	for _, other := range [][]string{{"V3"}, {"V1"}, {"V1", "V2", "V3"}, nil} {
		p, _, err := start(other...)
		var busy *BusyError
		if !errors.As(err, &busy) || !strings.Contains(err.Error(), "V1、V2") || p.ID != "p1" {
			t.Errorf("请求 %v: %+v %v", other, p, err)
		}
	}
	if !strings.Contains((&BusyError{}).Error(), "全部版本") {
		t.Error("整层发布要说是全部版本")
	}
}

// A file found on JFrog just before sending is booked as skipped; the
// running batch must not count it a second time.
func TestPresentFileCountsOnce(t *testing.T) {
	m := progressManager()
	for i := range m.tasks["t"].Files {
		m.tasks["t"].Files[i].State = FilePending
	}
	man := map[string]fileCheck{"a": {Size: 1000}, "b": {Size: 500}, "hit": {Size: 300}}
	p := m.newBatchProgress("t", 0, "V", []string{"a", "b", "hit"}, man)
	m.markPresent("t", 0, FolderResult{Name: "V"}, []string{"a"})
	p.present([]string{"a", "b"}, []string{"b"})
	p.beginFile("b")
	p.endFile("b", true)
	tk, _ := m.getCopy("t")
	r := tk.Folders[0]
	if n := r.Skipped + r.BatchDone; n != 2 {
		t.Errorf("传完 2 个，页面会显示 %d 个（跳过 %d，本批 %d）", n, r.Skipped, r.BatchDone)
	}
	if b := r.DoneBytes + r.LiveBytes; b != 1500 {
		t.Errorf("字节数 = %d", b)
	}
}

// Files that may have been taken by checksum make the upload look faster
// than it was: no conclusion that the network is at its limit.
func TestUncertainSpeedProvesNoLimit(t *testing.T) {
	for name, d := range map[string]SpeedDiag{
		"合计接近四连接": {UploadMBps: 9, ConnMBps: 2, SingleMBps: 4, QuadMBps: 10},
		"单连接接近下载": {UploadMBps: 3.5, ConnMBps: 3.5, SingleMBps: 4, QuadMBps: 4},
	} {
		sure, unsure := d, d
		judgeSpeed(&sure)
		unsure.Uncertain = true
		judgeSpeed(&unsure)
		if sure.Verdict != DiagNetworkLimit || unsure.Verdict != DiagUncertain {
			t.Errorf("%s: %s / %s（%s）", name, sure.Verdict, unsure.Verdict, unsure.Conclusion)
		}
	}
	d := SpeedDiag{UploadMBps: 1, ConnMBps: 1, SingleMBps: 10, DiskMBps: 200, Uncertain: true}
	if judgeSpeed(&d); d.Verdict != DiagProgram {
		t.Errorf("远低于网络速度时结论不受影响: %s", d.Verdict)
	}
}
