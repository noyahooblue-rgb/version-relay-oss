package upload

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"version-relay/internal/store"
	"version-relay/internal/zipseg"
)

const partsTarget = "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-1.1/app-1.1.war"

func partsManager(t *testing.T) (*Manager, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(filepath.Join(dir, "tmp"), filepath.Join(dir, "trash"), st, nil, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, st, root
}

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func listOf(b []byte, chunk int) string {
	h := sha256.New()
	for i := 0; i < len(b); i += chunk {
		s := sha256.Sum256(b[i:min(i+chunk, len(b))])
		h.Write(s[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func randomBytes(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func TestPartsUploadLandsVerified(t *testing.T) {
	m, _, root := partsManager(t)
	var sunk Digests
	m.SetHashSink(func(_, _ string, d Digests) { sunk = d })
	const cs = 1000
	data := randomBytes(1, 2500)
	meta, err := m.InitParts("u", partsTarget, 2500, 7, cs, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Chunk(meta.ID, "u", 0, data[:cs]); err == nil {
		t.Fatal("chunk without a digest accepted")
	}
	bad := bytes.Clone(data[:cs])
	bad[5] ^= 1
	if _, err := m.ChunkParts(meta.ID, "u", 0, bad, 0, hexSum(data[:cs])); !errors.Is(err, ErrChunkDigest) {
		t.Fatalf("damaged chunk: %v", err)
	}
	for i := range 3 {
		c := data[i*cs : min((i+1)*cs, 2500)]
		if meta, err = m.ChunkParts(meta.ID, "u", i, c, 0, hexSum(c)); err != nil {
			t.Fatal(err)
		}
	}
	// A different file's list never lands, and does not end the session.
	if _, _, err := m.CompleteParts(meta.ID, "u", listOf(randomBytes(2, 2500), cs), false); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("foreign list: %v", err)
	}
	if _, err := m.Complete(meta.ID, "u", false); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("no list: %v", err)
	}
	if _, _, err := m.CompleteParts(meta.ID, "u", listOf(data, cs), false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(partsTarget)))
	if !bytes.Equal(got, data) || sunk.SHA256 != hexSum(data) || sunk.SHA1 == "" {
		t.Fatalf("landed %d bytes, digests %+v", len(got), sunk)
	}
}

// After a restart the bitmap may be ahead of the disk (power loss).
// Complete notices, asks for exactly the damaged chunk again, and lands.
func TestPartsRestartResendsDamagedChunkOnly(t *testing.T) {
	m, st, root := partsManager(t)
	const cs = 1000
	data := randomBytes(3, 3000)
	meta, err := m.InitParts("u", partsTarget, 3000, 7, cs, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		c := data[i*cs : (i+1)*cs]
		if _, err = m.ChunkParts(meta.ID, "u", i, c, 0, hexSum(c)); err != nil {
			t.Fatal(err)
		}
	}
	m.Close()
	part := m.partPath(meta.ID)
	raw, _ := os.ReadFile(part)
	clear(raw[cs : 2*cs])
	if err := os.WriteFile(part, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	m2, err := New(m.tmpDir, m.trashDir, st, nil, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m2.Close)
	if again, err := m2.InitParts("u", partsTarget, 3000, 7, cs, ""); err != nil || again.ID != meta.ID || len(again.Sums) != 192 {
		t.Fatalf("not resumed: %v", err)
	}
	if other, err := m2.InitParts("u", partsTarget, 3000, 8, cs, ""); err != nil || other.ID == meta.ID {
		t.Fatalf("a file with another time stamp resumed the session: %v", err)
	}
	if _, _, err := m2.CompleteParts(meta.ID, "u", listOf(data, cs), false); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("damaged temp file: %v", err)
	}
	st2, _ := m2.Status(meta.ID, "u")
	if st2.Bitmap != "101" {
		t.Fatalf("bitmap = %s", st2.Bitmap)
	}
	c := data[cs : 2*cs]
	if _, err := m2.ChunkParts(meta.ID, "u", 1, c, 0, hexSum(c)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m2.CompleteParts(meta.ID, "u", listOf(data, cs), false); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(partsTarget))); !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
}

// A temp file cut short by a power loss is a set of missing chunks, not
// a dead session.
func TestPartsRestartShortTempFile(t *testing.T) {
	m, st, root := partsManager(t)
	const cs = 1000
	data := randomBytes(4, 3500)
	meta, err := m.InitParts("u", partsTarget, 3500, 7, cs, "")
	if err != nil {
		t.Fatal(err)
	}
	send := func(m *Manager, i int) {
		t.Helper()
		c := data[i*cs : min((i+1)*cs, len(data))]
		if _, err := m.ChunkParts(meta.ID, "u", i, c, 0, hexSum(c)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 4 {
		send(m, i)
	}
	m.Close()
	if err := os.Truncate(m.partPath(meta.ID), 1500); err != nil {
		t.Fatal(err)
	}
	m2, err := New(m.tmpDir, m.trashDir, st, nil, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m2.Close)
	if _, _, err := m2.CompleteParts(meta.ID, "u", listOf(data, cs), false); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("short temp file: %v", err)
	}
	if again, _ := m2.Status(meta.ID, "u"); again.Bitmap != "1000" {
		t.Fatalf("bitmap = %s", again.Bitmap)
	}
	for i := 1; i < 4; i++ {
		send(m2, i)
	}
	if _, _, err := m2.CompleteParts(meta.ID, "u", listOf(data, cs), false); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(partsTarget))); !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
}

// All chunks came in order, Complete asked for an overwrite
// confirmation, then a chunk changed: the digests filed for the landed
// file must be those of the new content.
func TestPartsChunkChangedAfterComplete(t *testing.T) {
	m, _, root := partsManager(t)
	var sunk Digests
	m.SetHashSink(func(_, _ string, d Digests) { sunk = d })
	abs := filepath.Join(root, filepath.FromSlash(partsTarget))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("earlier"), 0o644); err != nil {
		t.Fatal(err)
	}
	const cs = 1000
	data := randomBytes(5, 2500)
	meta, err := m.InitParts("u", partsTarget, 2500, 7, cs, "")
	if err != nil {
		t.Fatal(err)
	}
	send := func(i int) {
		t.Helper()
		c := bytes.Clone(data[i*cs : min((i+1)*cs, len(data))])
		if _, err := m.ChunkParts(meta.ID, "u", i, c, 0, hexSum(c)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		send(i)
	}
	if _, _, err := m.CompleteParts(meta.ID, "u", listOf(data, cs), false); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("first complete: %v", err)
	}
	data[cs+3] ^= 1
	send(1)
	if _, _, err := m.CompleteParts(meta.ID, "u", listOf(data, cs), true); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(abs)
	want := Digests{SHA256: hexSum(got), SHA1: fmt.Sprintf("%x", sha1.Sum(got)), MD5: fmt.Sprintf("%x", md5.Sum(got))}
	if !bytes.Equal(got, data) || sunk != want {
		t.Fatalf("filed %+v, the file on disk has %+v", sunk, want)
	}
}

// The same with a declared whole-file digest: the changed content is
// refused and the existing file stays.
func TestChunkChangedAfterCompleteRefused(t *testing.T) {
	m, root, _ := newMgr(t)
	abs := filepath.Join(root, filepath.FromSlash(partsTarget))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("earlier"), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := uploadAll(t, m, "u", partsTarget, randomBytes(6, 2500), 1000)
	if _, err := m.Complete(meta.ID, "u", false); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("first complete: %v", err)
	}
	if _, err := m.Chunk(meta.ID, "u", 1, randomBytes(7, 1000)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Complete(meta.ID, "u", true); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("changed content: %v", err)
	}
	if got, _ := os.ReadFile(abs); string(got) != "earlier" {
		t.Fatalf("existing file replaced (%d bytes)", len(got))
	}
}

// testZip builds a package: equal seeds give equal members, stamp sets
// every time stamp, and lib/inner.jar is a zip stored uncompressed.
func testZip(t *testing.T, stamp time.Time, seeds []int64) []byte {
	t.Helper()
	build := func(add func(w *zip.Writer)) []byte {
		var b bytes.Buffer
		w := zip.NewWriter(&b)
		w.RegisterCompressor(zip.Deflate, func(o io.Writer) (io.WriteCloser, error) { return flate.NewWriter(o, 6) })
		add(w)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	put := func(w *zip.Writer, name string, method uint16, data []byte) {
		f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method, Modified: stamp})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	return build(func(w *zip.Writer) {
		for i, s := range seeds {
			put(w, fmt.Sprintf("classes/C%d.class", i), zip.Deflate, randomBytes(s, 3000+i*37))
		}
		put(w, "lib/inner.jar", zip.Store, build(func(w *zip.Writer) {
			for i := range 5 {
				put(w, fmt.Sprintf("I%d.class", i), zip.Deflate, randomBytes(int64(900+i), 5000))
			}
		}))
	})
}

// clientRefs does what the browser does: it cuts the chunk's reusable
// ranges out and returns the body to send.
func clientRefs(t *testing.T, file []byte, members []zipseg.Member, have []bool, start, end int64) ([]byte, int) {
	t.Helper()
	var table, lit []byte
	pos, n := start, 0
	for i, mb := range members {
		if !have[i] {
			continue
		}
		d, err := zipseg.DataOffset(bytes.NewReader(file), mb.Header)
		if err != nil {
			t.Fatal(err)
		}
		a, b := max(d, pos), min(d+int64(mb.CSize), end)
		if b-a < zipseg.MinSize {
			continue
		}
		lit = append(lit, file[pos:a]...)
		for _, v := range []int64{a - start, int64(i), a - d, b - a} {
			table = binary.LittleEndian.AppendUint32(table, uint32(v))
		}
		pos = b
		n++
	}
	return append(table, append(lit, file[pos:end]...)...), n
}

// A rebuilt package (new time stamps, one class changed) is put
// together from the previous version; only headers and the changed
// class travel, and the result is byte for byte the new file.
func TestPartsReuseEarlierBuild(t *testing.T) {
	m, _, root := partsManager(t)
	seeds := make([]int64, 60)
	for i := range seeds {
		seeds[i] = int64(i + 1)
	}
	old := testZip(t, time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC), seeds)
	oldAbs := filepath.Join(root, filepath.FromSlash("DEMO-PROJ/DEMO-BATCH0/正式版本/DEMO-1.0/app-1.0.war"))
	if err := os.MkdirAll(filepath.Dir(oldAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldAbs, old, 0o644); err != nil {
		t.Fatal(err)
	}
	seeds[30] = 5000
	file := testZip(t, time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC), seeds)
	members, err := zipseg.List(bytes.NewReader(file), int64(len(file)))
	if err != nil || len(members) != 65 {
		t.Fatalf("%d members, %v", len(members), err)
	}
	keys := make([]zipseg.Key, len(members))
	for i, mb := range members {
		keys[i] = mb.Key
	}
	const cs = 50_000
	meta, err := m.InitParts("u", partsTarget, int64(len(file)), 1, cs, "")
	if err != nil {
		t.Fatal(err)
	}
	have, err := m.Known(meta.ID, "u", keys)
	if err != nil {
		t.Fatal(err)
	}
	sent := 0
	for i := range meta.TotalChunks {
		a, b := int64(i)*cs, min(int64(i+1)*cs, int64(len(file)))
		body, n := clientRefs(t, file, members, have, a, b)
		sent += len(body)
		if _, err := m.ChunkParts(meta.ID, "u", i, body, n, hexSum(file[a:b])); err != nil {
			t.Fatalf("chunk %d: %v", i, err)
		}
	}
	if _, _, err := m.CompleteParts(meta.ID, "u", listOf(file, cs), false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(partsTarget)))
	if !bytes.Equal(got, file) {
		t.Fatal("assembled file differs")
	}
	if sent > len(file)/10 {
		t.Errorf("sent %d of %d bytes", sent, len(file))
	}
}

// The source changes or disappears between the lookup and the chunk:
// the chunk is refused, never stored wrong, and can be sent whole.
func TestPartsReuseSourceChanged(t *testing.T) {
	m, _, root := partsManager(t)
	stamp := time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)
	file := testZip(t, stamp, []int64{1, 2, 3})
	src := filepath.Join(root, filepath.FromSlash("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-1.0/app-1.0.war"))
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, file, 0o644); err != nil {
		t.Fatal(err)
	}
	members, _ := zipseg.List(bytes.NewReader(file), int64(len(file)))
	keys := make([]zipseg.Key, len(members))
	for i, mb := range members {
		keys[i] = mb.Key
	}
	size := int64(len(file))
	meta, err := m.InitParts("u", partsTarget, size, 1, size, "")
	if err != nil {
		t.Fatal(err)
	}
	have, err := m.Known(meta.ID, "u", keys)
	if err != nil {
		t.Fatal(err)
	}
	body, n := clientRefs(t, file, members, have, 0, size)
	if n == 0 {
		t.Fatal("nothing reusable")
	}
	changed := bytes.Clone(file)
	changed[2000] ^= 0xff
	if err := os.WriteFile(src, changed, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ChunkParts(meta.ID, "u", 0, body, n, hexSum(file)); !errors.Is(err, ErrChunkDigest) {
		t.Fatalf("changed source: %v", err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ChunkParts(meta.ID, "u", 0, body, n, hexSum(file)); !errors.Is(err, ErrReuse) {
		t.Fatalf("missing source: %v", err)
	}
	// Broken references are refused, not a crash.
	for i := range 16 {
		b := bytes.Clone(body)
		b[i] = 0xff
		if _, err := m.ChunkParts(meta.ID, "u", 0, b, n, hexSum(file)); err == nil {
			t.Fatal("broken reference accepted")
		}
	}
	if st, _ := m.Status(meta.ID, "u"); st.Bitmap != "0" {
		t.Fatal("a refused chunk counts as received")
	}
	if _, err := m.ChunkParts(meta.ID, "u", 0, file, 0, hexSum(file)); err != nil {
		t.Fatal(err)
	}
}

func FuzzZipList(f *testing.F) {
	f.Add([]byte("PK\x05\x06"))
	f.Fuzz(func(t *testing.T, b []byte) {
		ms, _ := zipseg.List(bytes.NewReader(b), int64(len(b)))
		for _, m := range ms {
			_, _ = zipseg.DataOffset(bytes.NewReader(b), m.Header)
		}
	})
}
