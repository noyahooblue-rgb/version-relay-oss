package jfrog

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Version folders pushed side by side (plan D1).
//
// One file uses one connection, and a version folder is often one or
// two big packages plus a few small files. Pushed folder after folder,
// the last big package travels alone while the other connections idle.
// Where each connection has its own speed limit (measured on site: one
// connection 1 MB/s, four together 4 MB/s) that is most of the time. So
// the folders of a task share its connections (connpool.go): the
// biggest files of all folders go first, the small ones fill in. The
// task as a whole never has more than connections() transfers running.
// Where the network as a whole is the limit, this is not slower.
//
// The refusal to overwrite and the check afterwards are per folder and
// do not change. A file may wait minutes for its connection, so the
// remote is looked at again when it gets one (lookAgain).

// ParallelFolders values (config jfrog.parallel_folders).
const (
	ParallelAuto = ""    // the default: side by side
	ParallelOn   = "on"  // side by side
	ParallelOff  = "off" // one folder after another
)

// uploadFolders is phase 3 of runTask: the folders the precheck
// cleared. It returns once no transfer is running any more.
func (m *Manager) uploadFolders(id, layerAbs string, classes []remoteClass, pending []bool) pfResult {
	var todo []int
	for idx, p := range pending {
		if p {
			todo = append(todo, idx)
		}
	}
	var pool *connPool
	biggest := map[int]int64{}
	if len(todo) > 1 && m.ParallelFolders != ParallelOff {
		pool = newConnPool(m.connections())
		// The folder with the biggest file first: it takes longest.
		for _, idx := range todo {
			for _, rel := range classes[idx].Missing {
				biggest[idx] = max(biggest[idx], classes[idx].local[rel].Size)
			}
		}
		sort.SliceStable(todo, func(i, j int) bool { return biggest[todo[i]] > biggest[todo[j]] })
		m.logTask(id, fmt.Sprintf("%d 个版本文件夹同时推，大文件先传，合计最多 %d 个文件同时传", len(todo), pool.limit))
	}
	var (
		mu  sync.Mutex
		res = pfDone
		wg  sync.WaitGroup
	)
	run := func(idx int, share *connShare) {
		defer share.close()
		r := m.processFolder(id, layerAbs, idx, classes[idx], share)
		mu.Lock()
		defer mu.Unlock()
		if r == pfShutdown || r == pfStopped && res == pfDone {
			res = r
		}
	}
	for _, idx := range todo {
		var share *connShare
		if pool != nil {
			share = pool.admit(biggest[idx])
		}
		mu.Lock()
		if res == pfDone {
			if m.aborted() {
				res = pfShutdown // stay non-terminal; restart marks interrupted
			} else if m.stopRequested(id) {
				res = pfStopped
			}
		}
		stop := res != pfDone
		mu.Unlock()
		if stop {
			share.close()
			break
		}
		if pool == nil {
			run(idx, nil)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			run(idx, share)
		}()
	}
	wg.Wait()
	return res
}

// A file of at least bigFile gets a CLI call of its own when folders
// run side by side; the smaller ones share calls of about smallGroup
// bytes and at most smallGroupFiles files.
var bigFile int64 = 8 * mib

const (
	smallGroup      = 32 * mib
	smallGroupFiles = 50
)

// splitCalls divides one folder's files into CLI calls of one
// connection each, biggest call first.
func splitCalls(batch []string, manifest map[string]fileCheck) [][]string {
	files := bySizeDesc(batch, manifest)
	var calls [][]string
	n := 0
	for n < len(files) && manifest[files[n]].Size >= bigFile {
		calls = append(calls, files[n:n+1:n+1])
		n++
	}
	small := files[n:]
	if len(small) == 0 {
		return calls
	}
	groups := max(int((callBytes(small, manifest)+smallGroup-1)/smallGroup), (len(small)+smallGroupFiles-1)/smallGroupFiles, 1)
	parts := make([][]string, groups)
	for i, rel := range small {
		parts[i%groups] = append(parts[i%groups], rel)
	}
	calls = append(calls, parts...)
	sort.SliceStable(calls, func(i, j int) bool { return callBytes(calls[i], manifest) > callBytes(calls[j], manifest) })
	return calls
}

func callBytes(rels []string, manifest map[string]fileCheck) int64 {
	var n int64
	for _, rel := range rels {
		n += manifest[rel].Size
	}
	return n
}

// bySizeDesc returns rels biggest first (ties keep their order).
func bySizeDesc(rels []string, manifest map[string]fileCheck) []string {
	out := append([]string(nil), rels...)
	sort.SliceStable(out, func(i, j int) bool { return manifest[out[i]].Size > manifest[out[j]].Size })
	return out
}

// lookMaxAge: a look at the remote younger than this still holds when a
// transfer starts.
var lookMaxAge = 2 * time.Second

// lookAgain looks at the remote of a folder that has just got a
// connection for rels, unless it did so a moment ago: while they waited
// somebody else may have put files there. It returns the ones to send
// and marks the ones that are there with our content as skipped. A
// different file under one of the names is returned in differ, with the
// remote it was seen in: nothing may be sent over it. A failed look
// sends nothing either. Folders one after another do not wait and need
// no second look.
func (m *Manager) lookAgain(id string, idx int, fr FolderResult, rels []string, manifest map[string]fileCheck, share *connShare) (send, differ []string, err error) {
	if share == nil {
		return rels, nil, nil
	}
	if time.Since(share.seenAt) > lookMaxAge {
		ctx, cancel := m.taskCallCtx(id, m.SearchTimeout)
		remote, err := m.snapshotFolder(ctx, fr.TargetPrefix)
		// The folder's own files in flight arrive at any time.
		for i := 0; i < 5 && errors.Is(err, errRemoteChanged); i++ {
			remote, err = m.snapshotFolder(ctx, fr.TargetPrefix)
		}
		cancel()
		if err != nil {
			return nil, nil, fmt.Errorf("传前再次查询远端失败，没有上传: %w", err)
		}
		share.remote, share.seenAt = remote, time.Now()
	}
	var there []string
	for _, rel := range rels {
		re, ok := share.remote[rel]
		switch {
		case !ok:
			send = append(send, rel)
		case tripleEqual(manifest[rel], re):
			there = append(there, rel)
		default:
			differ = append(differ, rel)
		}
	}
	if len(there) > 0 {
		m.markPresent(id, idx, fr, there)
	}
	return send, differ, nil
}

// markPresent books files that JFrog turned out to hold already.
func (m *Manager) markPresent(id string, idx int, fr FolderResult, rels []string) {
	m.mutate(id, func(t *Task) {
		r := &t.Folders[idx]
		for i := range t.Files {
			f := &t.Files[i]
			if f.Sub != fr.Name || f.State != FilePending || !slices.Contains(rels, strings.TrimPrefix(f.Rel, fr.Name+"/")) {
				continue
			}
			f.State = FileSkipped
			r.Skipped++
			r.DoneBytes += f.Size
			t.DoneBytes += f.Size
			m.logLocked(t, "文件 "+f.Rel+" 传前再查时远端已有相同内容，按已存在计")
		}
	})
}

// blockDifferent ends a folder because the remote holds different files
// under the names rels.
func (m *Manager) blockDifferent(id string, idx int, fr FolderResult, rels []string, manifest map[string]fileCheck, remote map[string]remoteEntry) {
	local, rem := map[string]fileCheck{}, map[string]remoteEntry{}
	names := make([]string, 0, len(rels))
	for i, rel := range rels {
		local[rel], rem[rel] = manifest[rel], remote[rel]
		if i < 5 {
			names = append(names, fr.Name+"/"+rel)
		} else if i == 5 {
			names = append(names, fmt.Sprintf("等 %d 个", len(rels)))
		}
	}
	m.setBlockedReason(id, idx, remoteClass{State: ClassBlocked, Different: rels, local: local, remote: rem},
		fmt.Sprintf("远端已存在同名文件，已拒绝覆盖：%s 的远端内容与本地不一致，已拦截不上传；%s",
			strings.Join(names, "、"), blockedNote))
}

// markRepeated marks files of a call that is about to start whose
// content this task has sent before: JFrog takes them by checksum, so
// their time is no transfer rate. It returns them.
func (m *Manager) markRepeated(id string, fr FolderResult, rels []string, manifest map[string]fileCheck, share *connShare) (hits []string) {
	if share == nil {
		return nil
	}
	hit, maybe, seen := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, rel := range rels {
		c := newConnCall([]string{rel}, manifest)
		if len(c.sha1) == 0 {
			continue
		}
		h := c.sha1[0]
		hit[rel], maybe[rel] = share.already(h)
		// Twice in this call: the second one goes by checksum, too.
		if seen[h] {
			maybe[rel] = !hit[rel]
		}
		seen[h] = true
		if hit[rel] {
			hits = append(hits, rel)
		}
	}
	m.mutateMemory(id, func(t *Task) {
		for i := range t.Files {
			f := &t.Files[i]
			if rel := strings.TrimPrefix(f.Rel, fr.Name+"/"); f.Sub == fr.Name {
				f.ChecksumHit = f.ChecksumHit || hit[rel]
				f.MaybeHit = f.MaybeHit || maybe[rel]
			}
		}
	})
	return hits
}
