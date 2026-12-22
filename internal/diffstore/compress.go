package diffstore

// rc5 §13: snapshots, reports and blobs are written as zstd (pure Go).
// Level: the design said 3, but klauspost's SpeedDefault (its "level 3")
// came out 6% larger than gzip on a 19 MB text tree; SpeedBetterCompression
// is 5% smaller than gzip and still encodes 3.7x as fast (see PR). Readers look at the magic bytes, so gzip files written by
// an older exe keep working; export-legacy turns zstd files back into
// gzip before 回退.bat puts the old exe back. File names keep the .gz
// suffix so both exes look in the same places.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"sync"

	"github.com/klauspost/compress/zstd"

	"version-relay/internal/atomicfile"
)

var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

var (
	zstdEncOnce sync.Once
	zstdEnc     *zstd.Encoder
	zstdDecOnce sync.Once
	zstdDec     *zstd.Decoder
)

// encoder is shared: EncodeAll is safe for concurrent use.
func encoder() *zstd.Encoder {
	zstdEncOnce.Do(func() {
		zstdEnc, _ = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.SpeedBetterCompression),
			zstd.WithEncoderConcurrency(1),
			zstd.WithZeroFrames(true))
	})
	return zstdEnc
}

// decoder is shared: DecodeAll is safe for concurrent use. Memory is
// capped so a damaged frame header cannot ask for gigabytes.
func decoder() *zstd.Decoder {
	zstdDecOnce.Do(func() {
		zstdDec, _ = zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(0),
			zstd.WithDecoderMaxMemory(1<<31))
	})
	return zstdDec
}

// compressBytes returns raw as one zstd frame.
func compressBytes(raw []byte) []byte {
	return encoder().EncodeAll(raw, make([]byte, 0, len(raw)/3+64))
}

// readCompressed reads a whole gzip or zstd file into memory.
func readCompressed(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return decompressFrom(f)
}

func decompressFrom(r io.Reader) ([]byte, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	head, err := br.Peek(4)
	if err != nil && len(head) < 2 {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if bytes.HasPrefix(head, zstdMagic) {
		raw, err := io.ReadAll(br)
		if err != nil {
			return nil, err
		}
		return decoder().DecodeAll(raw, nil)
	}
	if head[0] == 0x1f && head[1] == 0x8b {
		gr, err := gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
		defer gr.Close()
		return io.ReadAll(gr)
	}
	return nil, errors.New("未知的压缩格式")
}

// writeCompressed writes raw as zstd to path through a temp file and
// returns the bytes written.
func writeCompressed(path string, raw []byte, tmpSuffix string) (int64, error) {
	return writeFileAtomic(path, compressBytes(raw), tmpSuffix)
}

func writeFileAtomic(path string, data []byte, tmpSuffix string) (int64, error) {
	tmp := path + tmpSuffix
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	// No flush: a capture writes a file per SQL text and class, and a
	// flush each time leaves the temp file around long enough for a
	// killed service to strand it (diff-fsck then reports it).
	if err := atomicfile.ReplaceNoSync(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	return int64(len(data)), nil
}

// toGzipFile rewrites a zstd file as gzip in place; gzip files are left
// alone. It reports whether the file was converted.
func toGzipFile(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	head := make([]byte, 4)
	n, _ := io.ReadFull(f, head)
	f.Close()
	if n < 4 || !bytes.Equal(head, zstdMagic) {
		return false, nil
	}
	raw, err := readCompressed(path)
	if err != nil {
		return false, err
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		return false, err
	}
	if err := gw.Close(); err != nil {
		return false, err
	}
	if _, err := writeFileAtomic(path, buf.Bytes(), ".legacy.tmp"); err != nil {
		return false, err
	}
	return true, nil
}
