package jfrog

import (
	"fmt"
	"sort"
	"sync"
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
// Everything that decides about a folder — the fresh look at the
// remote right before the transfer, the refusal to overwrite, the
// check afterwards — is per folder already and does not change.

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
	if len(todo) > 1 && m.ParallelFolders != ParallelOff {
		pool = newConnPool(m.connections())
		// The folder with the biggest file first: it takes longest.
		biggest := map[int]int64{}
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
			share = pool.admit()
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
const (
	bigFile         = 8 * mib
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
