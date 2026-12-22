package jfrog

import (
	"fmt"
	"sync"
)

// Version folders pushed side by side (plan D1).
//
// One file uses one connection, and a version folder is often one big
// package plus a few small files, so pushing folder after folder leaves
// three of the task's four connections idle. Where a single connection
// is slower than the network (the self-diagnosis measures one against
// four), several folders at once use the rest. The task as a whole
// never has more than SpecThreads transfers running, exactly as before:
// a folder counts for as many as it can use, so a folder with many
// files still runs alone.
//
// Everything that decides about a folder — the fresh look at the
// remote right before the transfer, the refusal to overwrite, the
// check afterwards — is per folder already and does not change.

// ParallelFolders values (config jfrog.parallel_folders).
const (
	ParallelAuto = ""    // by the last self-diagnosis; without one: off
	ParallelOn   = "on"  // always
	ParallelOff  = "off" // one folder after another
)

// parallelMinGain: four connections must be at least this much faster
// than one before folders run side by side.
const parallelMinGain = 1.3

// useParallelFolders decides for one task and says why.
func (m *Manager) useParallelFolders() (bool, string) {
	switch m.ParallelFolders {
	case ParallelOn:
		return true, "配置为总是同时推"
	case ParallelOff:
		return false, ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var last *SpeedDiag
	for _, t := range m.tasks {
		if d := t.Diag; d != nil && d.State == "done" && d.SingleMBps > 0 && d.QuadMBps > 0 &&
			(last == nil || d.FinishedAt.After(last.FinishedAt)) {
			last = d
		}
	}
	if last == nil || last.QuadMBps < last.SingleMBps*parallelMinGain {
		return false, ""
	}
	return true, fmt.Sprintf("上次自诊断：单连接 %.1f MB/s，四连接 %.1f MB/s", last.SingleMBps, last.QuadMBps)
}

// uploadFolders is phase 3 of runTask: the folders the precheck
// cleared, in order. It returns once no transfer is running any more.
func (m *Manager) uploadFolders(id, layerAbs string, classes []remoteClass, pending []bool) pfResult {
	var todo []int
	for idx, p := range pending {
		if p {
			todo = append(todo, idx)
		}
	}
	parallel, why := false, ""
	if len(todo) > 1 {
		parallel, why = m.useParallelFolders()
	}
	if parallel {
		m.logTask(id, fmt.Sprintf("%d 个版本文件夹同时推（合计最多 %d 个文件同时传）：%s", len(todo), SpecThreads, why))
	}
	var (
		mu    sync.Mutex
		cond  = sync.NewCond(&mu)
		inUse int
		res   = pfDone
		wg    sync.WaitGroup
	)
	for _, idx := range todo {
		need := SpecThreads // alone
		if parallel {
			need = max(1, min(SpecThreads, len(classes[idx].Missing)))
		}
		mu.Lock()
		for inUse+need > SpecThreads {
			cond.Wait()
		}
		inUse += need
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
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := m.processFolder(id, layerAbs, idx, classes[idx])
			mu.Lock()
			defer mu.Unlock()
			inUse -= need
			if r == pfShutdown || r == pfStopped && res == pfDone {
				res = r
			}
			cond.Broadcast()
		}()
	}
	wg.Wait()
	return res
}
