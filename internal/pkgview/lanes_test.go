package pkgview

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const mib = 1 << 20

func noise(n int, seed int64) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

type fixture struct {
	*Manager
	dir     string
	tmp     string
	unpacks atomic.Int64 // temp files asked for
	noDisk  atomic.Bool
	served  func(key string) // called when someone's big package gets its turn
}

// newFixture: 1 MB of memory, 4 MB preview limit, so that small files
// exercise the paths big packages take.
func newFixture(t *testing.T, opt Options) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir()}
	f.tmp = filepath.Join(f.dir, "pkgtmp")
	opt.TempDir = f.tmp
	if opt.MaxNested == 0 {
		opt.MaxNested = 4 * mib
	}
	opt.DiskOK = func(int64) error {
		f.unpacks.Add(1)
		if f.served != nil {
			f.served(f.holder(laneBig))
		}
		if f.noDisk.Load() {
			return errors.New("disk full")
		}
		return nil
	}
	m, err := NewManager(filepath.Join(f.dir, "idx"), opt)
	if err != nil {
		t.Fatal(err)
	}
	m.limits.MaxInMemArchiveBytes = mib
	f.Manager = m
	t.Cleanup(m.Close)
	return f
}

func (f *fixture) write(t *testing.T, name string, entries map[string][]byte) string {
	t.Helper()
	p := filepath.Join(f.dir, name)
	if err := os.WriteFile(p, makeTestZip(t, entries), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *fixture) tempFiles(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir(f.tmp)
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}

func who(key string) Client { return Client{Key: key} }

func (f *fixture) build(t *testing.T, disk string) *Index {
	t.Helper()
	idx, err := f.GetOrBuild(context.Background(), who("demo"), filepath.Base(disk), disk, true)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func find(idx *Index, p string) *Entry {
	for i := range idx.Entries {
		if idx.Entries[i].Path == p {
			return &idx.Entries[i]
		}
	}
	return nil
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("等不到：%s", what)
		}
	}
}

// queued counts requests waiting in a lane.
func (f *fixture) queued(which int) int {
	f.queue.mu.Lock()
	defer f.queue.mu.Unlock()
	return len(f.queue.lanes[which].waiting)
}

func (f *fixture) idle() bool {
	f.queue.mu.Lock()
	defer f.queue.mu.Unlock()
	return f.queue.lanes[laneNormal].running == 0 && f.queue.lanes[laneBig].running == 0
}

// holder is the person who has a slot of a lane.
func (f *fixture) holder(which int) string {
	f.queue.mu.Lock()
	defer f.queue.mu.Unlock()
	for key := range f.queue.lanes[which].byKey {
		return key
	}
	return ""
}

// hold occupies one slot until the returned func runs.
func (f *fixture) hold(t *testing.T, which int, key string) func() {
	t.Helper()
	rel, _, err := f.queue.acquire(context.Background(), which, who(key).ticket(), time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func TestBigNestedArchiveGoesThroughTempFile(t *testing.T) {
	f := newFixture(t, Options{})
	want := noise(2*mib, 1)
	inner := makeTestZip(t, map[string][]byte{"big.bin": want, "a.txt": []byte("甲")})
	disk := f.write(t, "p.zip", map[string][]byte{"app.jar": inner})

	idx := f.build(t, disk)
	if e := find(idx, "app.jar"); e == nil || !e.Expanded {
		t.Fatalf("超过内存上限的内层包应当展开: %+v", e)
	}
	if f.tempFiles(t) != 1 {
		t.Fatalf("应当留下 1 个临时文件，实际 %d", f.tempFiles(t))
	}
	rc, ent, err := f.OpenEntry(context.Background(), Request{Client: who("a"), DiskPath: disk, Inner: "app.jar!/big.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.idle() {
		t.Fatal("发送期间不应占着名额")
	}
	got, err := io.ReadAll(rc)
	if err != nil || sha256.Sum256(got) != sha256.Sum256(want) || ent.Size != uint64(len(want)) {
		t.Fatalf("内容不对: %d 字节, err=%v", len(got), err)
	}
	_ = rc.Close()
	// Another file from the same archive needs no second unpacking.
	n := f.unpacks.Load()
	pv, _, err := f.PreviewEntry(context.Background(), Request{Client: who("b"), DiskPath: disk, Inner: "app.jar!/a.txt"})
	if err != nil || pv.Content != "甲" {
		t.Fatalf("预览失败: %+v %v", pv, err)
	}
	if f.unpacks.Load() != n {
		t.Fatal("10 分钟内再点同一个包不应重新解开")
	}
	f.Close()
	if f.tempFiles(t) != 0 {
		t.Fatal("停服务后不应留下临时文件")
	}
}

func TestPreviewLimitCountsEveryLevel(t *testing.T) {
	f := newFixture(t, Options{})
	deep := makeTestZip(t, map[string][]byte{"x.bin": noise(5*mib/2, 2)})
	mid := makeTestZip(t, map[string][]byte{"deep.jar": deep, "m.txt": []byte("m")})
	disk := f.write(t, "p.zip", map[string][]byte{"mid.jar": mid, "deep.jar": deep})
	idx := f.build(t, disk)
	if e := find(idx, "mid.jar"); !e.Expanded {
		t.Fatalf("单层没超上限，应当展开: %+v", e)
	}
	if e := find(idx, "deep.jar"); !e.Expanded {
		t.Fatalf("旁边的包单独算: %+v", e)
	}
	e := find(idx, "mid.jar!/deep.jar")
	if e.Expanded || !strings.Contains(e.NotExpandedReason, "4 MB") {
		t.Fatalf("两层合计超过上限，不应展开: %+v", e)
	}
	_, _, err := f.OpenEntry(context.Background(), Request{DiskPath: disk, Inner: "mid.jar!/deep.jar!/x.bin"})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestStoredNestedArchiveHasNoLimit(t *testing.T) {
	f := newFixture(t, Options{})
	inner := makeTestZip(t, map[string][]byte{"x.bin": noise(5*mib, 3)})
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: "in.jar", Method: zip.Store})
	_, _ = w.Write(inner)
	_ = zw.Close()
	disk := filepath.Join(f.dir, "s.zip")
	if err := os.WriteFile(disk, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if e := find(f.build(t, disk), "in.jar"); !e.Expanded {
		t.Fatalf("未压缩存放的内层包不受上限限制: %+v", e)
	}
	// Reading from it unpacks nothing, so it does not queue either.
	defer f.hold(t, laneNormal, "x")()
	defer f.hold(t, laneNormal, "y")()
	rc, _, err := f.OpenEntry(context.Background(), Request{DiskPath: disk, Inner: "in.jar!/x.bin"})
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if f.unpacks.Load() != 0 {
		t.Fatal("不应写临时文件")
	}
}

// A nested archive whose header lies about its size, or whose bytes are
// damaged, is reported as damaged and leaves no temp file behind.
func TestLyingNestedSize(t *testing.T) {
	inner := makeTestZip(t, map[string][]byte{"x.bin": noise(2*mib, 4)})
	for name, delta := range map[string]int{"少报": -100, "多报": 100} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, Options{})
			raw := makeTestZip(t, map[string][]byte{"in.jar": inner})
			at := bytes.LastIndex(raw, []byte("PK\x01\x02"))
			binary.LittleEndian.PutUint32(raw[at+24:], uint32(len(inner)+delta))
			disk := filepath.Join(f.dir, "l.zip")
			if err := os.WriteFile(disk, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			if e := find(f.build(t, disk), "in.jar"); e.Expanded || !e.NotExpanded {
				t.Fatalf("大小造假不应展开: %+v", e)
			}
			if f.tempFiles(t) != 0 {
				t.Fatal("半成品没有删掉")
			}
		})
	}
}

// An archive held in memory moves to a temp file before the work waits
// for the big lane: memory is only used together with a slot.
func TestMemoryIsNotHeldWhileWaiting(t *testing.T) {
	f := newFixture(t, Options{})
	// Stored content compresses well one level up: the outer archive fits
	// into memory, the one inside it does not.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{"t.txt": []byte("到底了"), "z.log": bytes.Repeat([]byte("demo line\n"), 150_000)} {
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		_, _ = w.Write(data)
	}
	_ = zw.Close()
	small := makeTestZip(t, map[string][]byte{"big.jar": buf.Bytes()})
	disk := f.write(t, "p.zip", map[string][]byte{"small.jar": small})
	release := f.hold(t, laneBig, "other")
	done := make(chan error, 1)
	go func() {
		pv, _, err := f.PreviewEntry(context.Background(), Request{Client: who("a"), DiskPath: disk, Inner: "small.jar!/big.jar!/t.txt"})
		if err == nil && pv.Content != "到底了" {
			err = errors.New("内容不对: " + pv.Content)
		}
		done <- err
	}()
	waitFor(t, "排队等大包通道", func() bool { return f.queued(laneBig) == 1 && f.idleNormal() })
	if f.tempFiles(t) != 1 {
		t.Fatal("等待时内存里的那层应当已移到临时文件")
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBigPackageDoesNotBlockSmallOnes(t *testing.T) {
	f := newFixture(t, Options{})
	big := f.write(t, "big.zip", map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"a.txt": []byte("大"), "x": noise(2*mib, 6)})})
	small := f.write(t, "small.zip", map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"a.txt": []byte("小")})})
	release := f.hold(t, laneBig, "other")
	done := make(chan error, 3)
	for _, k := range []string{"a", "b", "c"} {
		go func() {
			_, _, err := f.PreviewEntry(context.Background(), Request{Client: who(k), RelPath: "big.zip", DiskPath: big, Inner: "in.jar!/a.txt"})
			done <- err
		}()
	}
	waitFor(t, "大包排队", func() bool { return f.queued(laneBig) == 1 && f.idleNormal() })
	if st := f.EntryStatus("big.zip", "in.jar!/a.txt"); st.State != "building" {
		t.Fatalf("状态 = %+v", st)
	}
	pv, _, err := f.PreviewEntry(context.Background(), Request{Client: who("d"), DiskPath: small, Inner: "in.jar!/a.txt"})
	if err != nil || pv.Content != "小" {
		t.Fatalf("大包在排队时小包应当照常打开: %v", err)
	}
	n := f.unpacks.Load()
	release()
	for range 3 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got := f.unpacks.Load() - n; got != 1 {
		t.Fatalf("三个人打开同一个大包应当只解一次，实际 %d", got)
	}
}

func (f *fixture) idleNormal() bool {
	f.queue.mu.Lock()
	defer f.queue.mu.Unlock()
	return f.queue.lanes[laneNormal].running == 0
}

func TestTemporaryReasonIsNotStored(t *testing.T) {
	f := newFixture(t, Options{})
	disk := f.write(t, "p.zip", map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"x": noise(2*mib, 7)})})
	f.noDisk.Store(true)
	idx := f.build(t, disk)
	if e := find(idx, "in.jar"); e.Expanded || !strings.Contains(e.NotExpandedReason, "临时空间不够") {
		t.Fatalf("%+v", e)
	}
	if _, err := os.Stat(f.indexFilePath("p.zip")); !os.IsNotExist(err) {
		t.Fatal("暂时的原因不应存进目录文件")
	}
	f.noDisk.Store(false)
	idx.retryAt = time.Now().Add(-time.Second)
	if e := find(f.build(t, disk), "in.jar"); !e.Expanded {
		t.Fatalf("1 分钟后应当重试成功: %+v", e)
	}
	if _, err := os.Stat(f.indexFilePath("p.zip")); err != nil {
		t.Fatal("完整的目录应当存下来")
	}
}

func TestRaisedLimitRebuildsOnlyIncompleteIndexes(t *testing.T) {
	f := newFixture(t, Options{MaxNested: mib + 1})
	whole := f.write(t, "whole.zip", map[string][]byte{"a.txt": []byte("a")})
	part := f.write(t, "part.zip", map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"x": noise(2*mib, 8)})})
	f.build(t, whole)
	if e := find(f.build(t, part), "in.jar"); e.Expanded {
		t.Fatal("应当超过上限")
	}
	g, err := NewManager(f.indexDir, Options{TempDir: filepath.Join(f.dir, "tmp2"), MaxNested: 4 * mib})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	get := func(disk string) *Index {
		idx, err := g.GetOrBuild(context.Background(), who("a"), filepath.Base(disk), disk, true)
		if err != nil {
			t.Fatal(err)
		}
		return idx
	}
	if idx := get(whole); idx.MaxNested != mib+1 {
		t.Fatal("完整的旧目录不应重建")
	}
	if e := find(get(part), "in.jar"); !e.Expanded {
		t.Fatal("上限调大后应当重建")
	}
}

func TestTurnsGoByPerson(t *testing.T) {
	q := newQueue()
	bg := context.Background()
	rel, _, err := q.acquire(bg, laneBig, who("a").ticket(), time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []string
	var wg sync.WaitGroup
	join := func(name string, c Client) {
		q.mu.Lock()
		n := len(q.lanes[laneBig].waiting)
		q.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, _, err := q.acquire(bg, laneBig, c.ticket(), 10*time.Second, nil)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			rel()
		}()
		waitFor(t, "排上队", func() bool {
			q.mu.Lock()
			defer q.mu.Unlock()
			return len(q.lanes[laneBig].waiting) == n+1
		})
	}
	join("后台", Client{Background: true})
	join("a1", who("a"))
	join("a2", who("a"))
	join("a3", who("a"))
	join("b1", who("b"))
	join("c1", who("c"))
	rel()
	wg.Wait()
	if got := strings.Join(order, " "); got != "b1 c1 a1 a2 a3 后台" {
		t.Fatalf("顺序 = %s", got)
	}
	if len(q.waiting) != 0 {
		t.Fatalf("排队人数没有归零: %v", q.waiting)
	}
}

func TestQueueLimits(t *testing.T) {
	q := newQueue()
	rel, _, err := q.acquire(context.Background(), laneBig, who("x").ticket(), time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if _, queued, err := q.acquire(context.Background(), laneBig, who("a").ticket(), 20*time.Millisecond, nil); !errors.Is(err, ErrQueueTimeout) || !queued {
		t.Fatalf("应当排队超时: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range maxWaitingPerKey {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := q.acquire(ctx, laneBig, who("a").ticket(), 10*time.Second, nil); !errors.Is(err, context.Canceled) {
				t.Errorf("离开后应当立刻结束: %v", err)
			}
		}()
	}
	waitFor(t, "排满", func() bool { q.mu.Lock(); defer q.mu.Unlock(); return q.waiting["a"] == maxWaitingPerKey })
	if _, _, err := q.acquire(ctx, laneNormal, who("b").ticket(), time.Second, nil); err != nil {
		t.Fatalf("别人不受影响: %v", err)
	}
	if _, _, err := q.acquire(ctx, laneBig, who("a").ticket(), time.Second, nil); !errors.Is(err, ErrTooManyWaiting) {
		t.Fatalf("一个人最多 %d 个在等: %v", maxWaitingPerKey, err)
	}
	cancel()
	wg.Wait()
	if len(q.waiting) != 0 {
		t.Fatalf("排队人数没有归零: %v", q.waiting)
	}
}

// Background builds use one normal slot at most, and one that someone
// starts waiting for is served as foreground work.
func TestBackgroundTakesOneSlotUntilWanted(t *testing.T) {
	q := newQueue()
	bg := Client{Background: true}
	rel1, _, err := q.acquire(context.Background(), laneNormal, bg.ticket(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	second := bg.ticket()
	got := make(chan func(), 1)
	go func() {
		rel, _, err := q.acquire(context.Background(), laneNormal, second, time.Second, nil)
		if err != nil {
			t.Error(err)
		}
		got <- rel
	}()
	waitFor(t, "后台排队", func() bool { q.mu.Lock(); defer q.mu.Unlock(); return len(q.lanes[laneNormal].waiting) == 1 })
	rel, queued, err := q.acquire(context.Background(), laneNormal, who("a").ticket(), time.Second, nil)
	if err != nil || queued {
		t.Fatalf("空着的名额应当给前台: %v", err)
	}
	rel()
	if len(got) != 0 {
		t.Fatal("后台不应占第二个名额")
	}
	q.promote(second, "b")
	(<-got)()
	rel1()
	if l := q.lanes[laneNormal]; l.running != 0 || l.runningBG != 0 || len(q.waiting) != 0 {
		t.Fatalf("名额没有还清: %+v %v", l, q.waiting)
	}
}

func TestNewPreviewReplacesOldOne(t *testing.T) {
	f := newFixture(t, Options{})
	disk := f.write(t, "p.zip", map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"a.txt": []byte("a"), "x": noise(2*mib, 9)}), "b.txt": []byte("b")})
	release := f.hold(t, laneBig, "other")
	defer release()
	start := func(c Client, download bool) chan error {
		n := f.queued(laneBig)
		done := make(chan error, 1)
		go func() {
			req := Request{Client: c, DiskPath: disk, Inner: "in.jar!/a.txt"}
			if download {
				rc, _, err := f.OpenEntry(context.Background(), req)
				if err == nil {
					_ = rc.Close()
				}
				done <- err
				return
			}
			_, _, err := f.PreviewEntry(context.Background(), req)
			done <- err
		}()
		if n == 0 {
			waitFor(t, "排队", func() bool { return f.queued(laneBig) == 1 })
		} else {
			time.Sleep(20 * time.Millisecond)
		}
		return done
	}
	page := Client{Key: "a", ID: "1"}
	old := start(page, false)
	download := start(page, true)
	tab := start(Client{Key: "a", ID: "2"}, false)
	stranger := start(Client{Key: "b", ID: "1"}, false)
	if _, _, err := f.PreviewEntry(context.Background(), Request{Client: page, DiskPath: disk, Inner: "b.txt"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-old:
		if !errors.Is(err, ErrSuperseded) {
			t.Fatalf("旧预览 err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("旧预览没有取消")
	}
	// One of the others takes over the unpacking the old preview had begun.
	waitFor(t, "别人接手", func() bool { return f.queued(laneBig) == 1 })
	release()
	for name, c := range map[string]chan error{"下载": download, "另一个标签页": tab, "别人": stranger} {
		if err := <-c; err != nil {
			t.Fatalf("%s不应受影响: %v", name, err)
		}
	}
}

func TestLeavingStopsUnpackingAndDeletesHalf(t *testing.T) {
	var slow atomic.Bool
	entered := make(chan struct{}, 100)
	f := newFixture(t, Options{ShouldYield: func() bool {
		if slow.Load() {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		return slow.Load()
	}})
	disk := f.write(t, "p.zip", map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"x": noise(4*mib-64<<10, 10)})})
	slow.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := f.GetOrBuild(ctx, who("a"), "p.zip", disk, true)
		done <- err
	}()
	waitFor(t, "开始写", func() bool { return f.unpacks.Load() == 1 })
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if f.tempFiles(t) != 0 || !f.idle() {
		t.Fatal("半成品或名额没有收回")
	}
}

func TestSpoolRoom(t *testing.T) {
	s, err := newSpool(t.TempDir(), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	s.perKey, s.total = 10, 20
	mk := func(key, owner string, size int64, out bool) *spoolFile {
		t.Helper()
		f, err := s.create(key, owner, size, out)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		s.finish(f, true)
		return f
	}
	refuse := func(key, owner string, size int64, out bool) {
		t.Helper()
		if _, err := s.create(key, owner, size, out); !errors.Is(err, ErrTempSpace) {
			t.Fatalf("%s 应当放不下: %v", key, err)
		}
	}
	a := mk("a", "甲", 8, false)
	refuse("a2", "甲", 3, false) // one person's share
	b := mk("b", "乙", 8, false)
	refuse("c", "丙", 5, false) // everyone's share
	s.unref(a)
	if s.get("a") == nil {
		t.Fatal("没人用也先留着")
	}
	s.unref(a)
	c := mk("c", "丙", 5, false) // drops a at once
	if s.get("a") != nil {
		t.Fatal("a 应当已让出空间")
	}
	s.unref(b)
	s.unref(c)
	d := mk("d", "丁", 9, true)
	refuse("e", "戊", 2, true) // at most half for files being sent
	s.unref(d)
	if es, _ := os.ReadDir(s.dir); len(es) > 3 {
		t.Fatalf("临时文件没删干净: %d", len(es))
	}
}

func TestStartupRemovesOnlyOwnTempFiles(t *testing.T) {
	dir := t.TempDir()
	own := filepath.Join(dir, strings.Repeat("a", 32)+".spool")
	other := filepath.Join(dir, "说明.txt")
	for _, p := range []string{own, other} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := newSpool(dir, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Fatal("上次的临时文件应当清掉")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("不是自己的文件不能动")
	}
}

// Someone who keeps opening different big packages delays another person
// by one package at most.
func TestOnePersonCannotHoldEveryoneUp(t *testing.T) {
	f := newFixture(t, Options{})
	release := f.hold(t, laneBig, "x")
	// Turns are noted when they are given: who gets the answer first also
	// depends on how busy the machine is.
	var mu sync.Mutex
	var order []string
	f.served = func(key string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, key)
	}
	var wg sync.WaitGroup
	open := func(name, key string, seed int64) {
		disk := f.write(t, name, map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"a.txt": []byte("a"), "x": noise(3*mib/2, seed)})})
		n := f.queued(laneBig)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := f.PreviewEntry(context.Background(), Request{Client: who(key), DiskPath: disk, Inner: "in.jar!/a.txt"})
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}()
		waitFor(t, "排队", func() bool { return f.queued(laneBig) == n+1 })
	}
	for i := range 6 {
		open("greedy"+string(rune('a'+i))+".zip", "greedy", int64(100+i))
	}
	open("other.zip", "other", 200)
	release()
	wg.Wait()
	at := len(order)
	for i, k := range order {
		if k == "other" {
			at = i
		}
	}
	if len(order) != 7 || at > 1 {
		t.Fatalf("别人最多多等一个包，实际排在第 %d: %v", at+1, order)
	}
}

// Review of PR 56: a full personal cap must not cost others their cache.
func TestSpoolOwnCapSparesOthers(t *testing.T) {
	s, _ := newSpool(t.TempDir(), 1, nil)
	defer s.close()
	s.perKey, s.total = 10, 40
	for i := range 3 {
		f, err := s.create(fmt.Sprint("b", i), "乙", 3, false)
		if err != nil {
			t.Fatal(err)
		}
		s.finish(f, true)
		s.unref(f)
	}
	a, _ := s.create("a", "甲", 9, true) // 甲正在慢慢下载
	s.finish(a, true)
	defer s.unref(a) // Windows cannot delete the test directory while it is open
	_, err := s.create("a2", "甲", 5, true)
	left := 0
	for i := range 3 {
		if f := s.get(fmt.Sprint("b", i)); f != nil {
			left++
			s.unref(f)
		}
	}
	t.Logf("甲: %v，乙的缓存还剩 %d/3", err, left)
	if left != 3 {
		t.Error("乙的缓存被白白清掉")
	}
}

// Review of PR 56: one person taking two large files used to fill both
// normal slots, and other people's small files timed out in the queue.
func TestOnePersonNeverHoldsBothNormalSlots(t *testing.T) {
	f := newFixture(t, Options{MaxNested: 100 * mib, QueueWait: 500 * time.Millisecond, ProcessTimeout: 2 * time.Second, ShouldYield: func() bool { return true }})
	f.limits.MaxInMemArchiveBytes = 64 * mib
	var ds []string
	for i := range 2 {
		ds = append(ds, f.write(t, fmt.Sprintf("g%d.zip", i), map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"big.bin": noise(30*mib, int64(i))})}))
	}
	small := f.write(t, "s.zip", map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"a.txt": []byte("a")})})
	var wg sync.WaitGroup
	for _, d := range ds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := time.Now()
			rc, _, err := f.OpenEntry(context.Background(), Request{Client: who("greedy"), DiskPath: d, Inner: "in.jar!/big.bin"})
			t.Logf("greedy %v %v", time.Since(st), err)
			if err == nil {
				rc.Close()
			}
		}()
	}
	waitFor(t, "one running, one waiting", func() bool {
		f.queue.mu.Lock()
		defer f.queue.mu.Unlock()
		l := &f.queue.lanes[laneNormal]
		return l.running == 1 && len(l.waiting) == 1
	})
	st := time.Now()
	_, _, err := f.PreviewEntry(context.Background(), Request{Client: who("other"), DiskPath: small, Inner: "in.jar!/a.txt"})
	t.Logf("other %v %v", time.Since(st), err)
	if err != nil {
		t.Errorf("小文件预览被一个人的两个大文件拖住: %v", err)
	}
	wg.Wait()
}

// A file above the big-archive size is taken out in the big lane.
func TestBigFileUsesBigLane(t *testing.T) {
	f := newFixture(t, Options{MaxNested: 100 * mib})
	f.limits.MaxInMemArchiveBytes = 2 * mib
	d := f.write(t, "g.zip", map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"big.bin": noise(5*mib, 1)})})
	hold, _, err := f.queue.acquire(context.Background(), laneBig, &ticket{key: "someone"}, time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		rc, _, err := f.OpenEntry(context.Background(), Request{Client: who("a"), DiskPath: d, Inner: "in.jar!/big.bin"})
		if err == nil {
			rc.Close()
		}
		done <- err
	}()
	waitFor(t, "waiting for the big lane without a normal slot", func() bool {
		f.queue.mu.Lock()
		defer f.queue.mu.Unlock()
		return len(f.queue.lanes[laneBig].waiting) == 1 && f.queue.lanes[laneNormal].running == 0
	})
	hold()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Second review of PR 56: with one slot per person, an index build must
// also give way to the same person opening another package.
func TestOwnIndexGivesWayToOwnPreview(t *testing.T) {
	f := newFixture(t, Options{MaxNested: 100 * mib, QueueWait: 500 * time.Millisecond, ProcessTimeout: 2 * time.Second, ShouldYield: func() bool { return true }})
	f.limits.MaxInMemArchiveBytes = 64 * mib
	in := map[string][]byte{}
	for i := range 12 {
		in[fmt.Sprintf("n%d.jar", i)] = makeTestZip(t, map[string][]byte{"x.bin": noise(5*mib, int64(i))})
	}
	big := f.write(t, "big.zip", in)
	small := f.write(t, "s.zip", map[string][]byte{"in.jar": makeTestZip(t, map[string][]byte{"a.txt": []byte("a")})})
	done := make(chan error, 1)
	go func() {
		_, err := f.GetOrBuild(context.Background(), who("me"), "big.zip", big, false)
		done <- err
	}()
	waitFor(t, "building", func() bool {
		f.queue.mu.Lock()
		defer f.queue.mu.Unlock()
		return f.queue.lanes[laneNormal].running == 1
	})
	st := time.Now()
	_, _, err := f.PreviewEntry(context.Background(), Request{Client: who("me"), DiskPath: small, Inner: "in.jar!/a.txt"})
	t.Logf("自己的小文件 %v %v", time.Since(st), err)
	if err != nil {
		t.Error(err)
	}
	t.Log("建目录", <-done, time.Since(st))
}
