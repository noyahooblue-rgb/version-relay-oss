package jfrog

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// InFlightFile is one file being sent right now (display only; the
// snapshot after the transfer decides what landed).
type InFlightFile struct {
	Rel  string `json:"rel"` // relative to the version folder
	Size int64  `json:"size"`
	// Sent is an estimate from the CLI process's read counter, set
	// only when the call sends this one file at the moment.
	Sent      int64     `json:"sent,omitempty"`
	StartedAt time.Time `json:"started_at"`
	ElapsedMS int64     `json:"elapsed_ms"` // status snapshots only
	Retries   int       `json:"retries,omitempty"`
}

// batchProgress is the live state of one folder's transfer, over all
// the CLI calls (or HTTP workers) that carry it.
type batchProgress struct {
	m       *Manager
	id      string
	idx     int
	folder  string
	total   int
	mu      sync.Mutex
	started int
	done    map[string]bool
	flight  map[string]*InFlightFile
	sizes   map[string]int64
	hits    map[string]bool // content JFrog already holds: read once, not sent
	there   int64           // bytes of files that need not be sent
	thereN  int
	calls   []*callProgress
	refused map[string]bool // rel answered "403 Forbidden"
}

func (m *Manager) newBatchProgress(id string, idx int, folder string, batch []string, manifest map[string]fileCheck) *batchProgress {
	p := &batchProgress{
		m: m, id: id, idx: idx, folder: folder, total: len(batch),
		done: map[string]bool{}, flight: map[string]*InFlightFile{},
		sizes: map[string]int64{}, hits: map[string]bool{}, refused: map[string]bool{},
	}
	for _, rel := range batch {
		p.sizes[rel] = manifest[rel].Size
	}
	if t, ok := m.getCopy(id); ok {
		for _, f := range t.Files {
			if f.Sub == folder && f.ChecksumHit {
				p.hits[strings.TrimPrefix(f.Rel, folder+"/")] = true
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.publish("")
	return p
}

// begin and finish mark one file; publish shows the change.
func (p *batchProgress) begin(rel string) {
	p.started++
	p.flight[rel] = &InFlightFile{Rel: rel, Size: p.sizes[rel], StartedAt: time.Now()}
}

func (p *batchProgress) finish(rel string) {
	if p.flight[rel] != nil {
		delete(p.flight, rel)
		p.done[rel] = true
	}
}

func (p *batchProgress) beginFile(rel string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.begin(rel)
	p.publish(rel)
}

// endFile ends one file; ok is whether it was sent.
func (p *batchProgress) endFile(rel string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ok {
		p.finish(rel)
	} else {
		delete(p.flight, rel)
	}
	p.publish("")
}

// present books the files of a call that are there already and need not
// be sent.
func (p *batchProgress) present(rels, send []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, rel := range rels {
		if !slices.Contains(send, rel) {
			p.done[rel] = true
			p.there += p.sizes[rel]
			p.thereN++
		}
	}
	p.publish("")
}

// hit notes files that JFrog will take by checksum.
func (p *batchProgress) hit(rels []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, rel := range rels {
		p.hits[rel] = true
	}
}

// publish copies the state to the task (memory only). current, if set,
// is the file that began just now. Callers hold p.mu.
func (p *batchProgress) publish(current string) {
	live := -p.there // booked in DoneBytes already
	for rel := range p.done {
		live += p.sizes[rel]
	}
	for _, c := range p.calls {
		live += c.sending
	}
	files := make([]InFlightFile, 0, len(p.flight))
	for _, f := range p.flight {
		files = append(files, *f)
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Size != files[j].Size {
			return files[i].Size > files[j].Size
		}
		return files[i].Rel < files[j].Rel
	})
	p.m.mutateMemory(p.id, func(t *Task) {
		r := &t.Folders[p.idx]
		r.BatchTotal, r.BatchStarted, r.BatchDone = p.total, p.started, len(p.done)-p.thereN // booked as skipped already
		r.LiveBytes, r.InFlight = live, files
		if current != "" {
			r.CurrentFile = current
			r.CurrentFileSize = p.sizes[current]
			r.CurrentFileAttempt = 1
			r.CurrentFileStartedAt = time.Now()
		}
	})
}

// callProgress follows one CLI call through its log lines and the
// operating system's count of bytes the process has read.
//
// The CLI reads a file once for its checksums and, unless JFrog already
// holds the content, a second time while sending it. Reading for the
// checksums is far faster than sending, so what the process has read
// beyond the finished files and one pass over the files in flight is
// what it has sent of the latter.
type callProgress struct {
	p       *batchProgress
	threads map[string]string // CLI thread tag -> rel in flight
	byLocal map[string]string
	settled int64 // reads that belong to finished files and lost attempts
	read    int64
	sending int64
}

func (p *batchProgress) newCall(byLocal map[string]string) *callProgress {
	c := &callProgress{p: p, threads: map[string]string{}, byLocal: byLocal}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, c)
	return c
}

// retryLine is the CLI's warning after a failed attempt ("[Warn]
// [Thread 2] Attempt 0 - Failure occurred while uploading to <url> -
// <error>"). It then sends the file again from its first byte.
const retryLine = "Failure occurred while uploading to"

// lastAttempt marks the warning after which the CLI gives up.
var lastAttempt = fmt.Sprintf("Attempt %d ", SpecRetries)

func (c *callProgress) onLine(line string) {
	p := c.p
	tag := threadTag(line)
	i := strings.Index(line, uploadingLinePrefix)
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := c.threads[tag]
	switch {
	case i >= 0:
		rel, ok := c.byLocal[specLocalKey(strings.TrimSpace(line[i+len(uploadingLinePrefix):]))]
		if !ok {
			return
		}
		if tag != "" {
			if cur != "" {
				c.settle(cur)
			}
			c.threads[tag] = rel
		}
		p.begin(rel)
		p.publish(rel)
	case cur == "":
	case strings.Contains(line, retryLine):
		f := p.flight[cur]
		if f == nil {
			return
		}
		// What this file had sent is lost: count it again from here.
		_, toSend, _ := c.inFlight()
		lost := int64(0)
		if toSend > 0 {
			lost = int64(float64(c.sending) * float64(f.Size) / float64(toSend))
		}
		c.settled += lost
		c.sending -= lost
		f.Sent = 0
		if strings.Contains(line, lastAttempt) {
			p.publish("") // that was the last attempt
			return
		}
		f.Retries++
		p.publish("")
		p.m.noteRetry(p.id, p.folder+"/"+cur, f.Retries, line)
	case explicit403Forbidden(line):
		p.refused[cur] = true
	}
}

// settle books a finished file's reads.
func (c *callProgress) settle(rel string) {
	size := c.p.sizes[rel]
	c.settled += size
	if !c.p.hits[rel] {
		c.settled += size
		c.sending = max(c.sending-size, 0) // counted as finished from here on
	}
	c.p.finish(rel)
}

// inFlight sums the call's files in flight: their sizes, the part that
// has to be sent, and the file itself when it is the only one.
func (c *callProgress) inFlight() (size, toSend int64, only *InFlightFile) {
	n := 0
	for _, rel := range c.threads {
		f := c.p.flight[rel]
		if f == nil {
			continue
		}
		n++
		only = f
		size += f.Size
		if !c.p.hits[rel] {
			toSend += f.Size
		}
	}
	if n != 1 {
		only = nil
	}
	return size, toSend, only
}

// onRead takes the process's read counter.
func (c *callProgress) onRead(n int64) {
	p := c.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if n <= c.read {
		return
	}
	c.read = n
	size, toSend, only := c.inFlight()
	// Never the full size: only the end of the call says a file is done.
	sent := min(n-c.settled-size, toSend-1)
	if sent <= c.sending {
		return
	}
	c.sending = sent
	if only != nil {
		only.Sent = sent
	}
	p.publish("")
}

// end closes the call. ok: the CLI reported success for every file.
func (c *callProgress) end(ok bool) {
	p := c.p
	p.mu.Lock()
	defer p.mu.Unlock()
	c.sending = 0
	for _, rel := range c.threads {
		if ok {
			p.finish(rel)
		} else {
			delete(p.flight, rel)
		}
	}
	p.publish("")
}

// noteRetry records that a file is being sent again from its start.
// The CLI's text carries the JFrog address, so only its cause is kept.
func (m *Manager) noteRetry(id, fullRel string, n int, line string) {
	cause := "JFrog 返回服务器错误"
	if _, errText, ok := strings.Cut(line[strings.Index(line, retryLine)+len(retryLine):], " - "); ok {
		cause = transferErrText(errText)
	}
	m.mutate(id, func(t *Task) {
		for i := range t.Files {
			if t.Files[i].Rel == fullRel {
				t.Files[i].Retries = n
				t.Files[i].RetryCause = cause
				m.logLocked(t, "文件 "+fullRel+" 传输中断（"+cause+"），从头重传")
				break
			}
		}
	})
}

// transferErrText names the cause of a broken transfer without addresses.
func transferErrText(msg string) string {
	low := strings.ToLower(msg)
	for _, s := range []string{"eof", "connection reset", "forcibly closed", "broken pipe", "aborted", "wsasend", "wsarecv"} {
		if strings.Contains(low, s) {
			return "连接被对方或中间的网络设备断开"
		}
	}
	return netErrText(msg)
}
