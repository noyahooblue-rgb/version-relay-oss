package pkgview

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"strings"

	"version-relay/internal/fsopen"
	"version-relay/internal/textenc"
)

// CheckReport compares what a reader sees of one package with what the
// package holds. It carries numbers and reasons only, no names, so that
// the output of `pkgcheck` can leave the site.
type CheckReport struct {
	Listed      int // files shown
	Actual      int // files in the package and the archives opened in it
	LibJars     int
	NamesGBK    int
	NamesBad    int            // names with bytes that no encoding explains
	SameName    int            // files that share their name with another one
	NotExpanded map[string]int // reason -> archives left closed
	Notes       map[string]int // what a listing says is missing from it
	Tried       int            // files taken out as a test
	Failed      int
}

// OK: everything is listed under its real name and what was tried could be taken out.
func (r CheckReport) OK() bool {
	return r.Listed == r.Actual && r.Failed == 0 && r.NamesBad == 0 && len(r.Notes) == 0
}

// checkSamples files are taken out of each package.
const checkSamples = 40

// Check builds the listing of a package anew and compares it with the
// archives themselves, read a second time and counted without the code
// that builds listings.
func (m *Manager) Check(ctx context.Context, diskPath string) (CheckReport, error) {
	r := CheckReport{NotExpanded: map[string]int{}, Notes: map[string]int{}}
	fi, err := os.Stat(diskPath)
	if err != nil {
		return r, err
	}
	who := Client{Key: "pkgcheck"}
	idx, err := m.buildIndex(ctx, who.ticket(), diskPath, diskPath, fi, false)
	if err != nil {
		return r, err
	}
	r.NamesGBK, r.NamesBad = idx.Names.GBK, idx.Names.Bad
	for _, notes := range idx.Notes {
		for _, n := range notes {
			r.Notes[n]++
		}
	}

	f, err := fsopen.Open(diskPath)
	if err != nil {
		return r, err
	}
	defer f.Close()
	if err := r.count(f, fi.Size()); err != nil {
		return r, err
	}
	seen := map[string]bool{}
	var plain, special []Entry
	for _, e := range idx.Entries {
		if e.IsDir {
			continue
		}
		r.Listed++
		if seen[e.Path] {
			r.SameName++
			continue
		}
		seen[e.Path] = true
		switch {
		case e.InLib:
			r.LibJars++
		case e.NotExpanded:
			r.NotExpanded[e.NotExpandedReason]++
		case e.Expanded:
			if err := m.countNested(ctx, &r, who, diskPath, e); err != nil {
				return r, err
			}
		}
		if e.Blocked {
			continue
		}
		if strings.IndexFunc(e.Path, func(c rune) bool { return c > 126 || c == '%' }) >= 0 {
			special = append(special, e)
		} else {
			plain = append(plain, e)
		}
	}
	// Half of the samples go to names that are not plain ASCII.
	for _, list := range [][]Entry{special, plain} {
		step := max(1, len(list)*2/checkSamples)
		for i := 0; i < len(list); i += step {
			if err := ctx.Err(); err != nil {
				return r, err
			}
			r.Tried++
			if !m.canTakeOut(ctx, who, diskPath, list[i]) {
				r.Failed++
			}
		}
	}
	return r, nil
}

func (r *CheckReport) count(ra io.ReaderAt, size int64) error {
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return ErrNotArchive
	}
	names, _ := textenc.ZipNames(zr.File)
	for i, zf := range zr.File {
		if !textenc.IsDir(zf, names[i]) {
			r.Actual++
		}
	}
	return nil
}

func (m *Manager) countNested(ctx context.Context, r *CheckReport, who Client, diskPath string, e Entry) error {
	rc, _, err := m.OpenEntry(ctx, Request{Client: who, RelPath: diskPath, DiskPath: diskPath, Inner: e.Path})
	if err != nil {
		return err
	}
	defer rc.Close()
	tmp, err := os.CreateTemp(m.spool.dir, "count-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	n, err := io.Copy(tmp, rc)
	if err != nil {
		return err
	}
	return r.count(tmp, n)
}

func (m *Manager) canTakeOut(ctx context.Context, who Client, diskPath string, e Entry) bool {
	rc, got, err := m.OpenEntry(ctx, Request{Client: who, RelPath: diskPath, DiskPath: diskPath, Inner: e.Path})
	if err != nil {
		return false
	}
	defer rc.Close()
	n, err := io.Copy(io.Discard, rc) // archive/zip checks the CRC itself
	return err == nil && uint64(n) == e.Size && got.Name == e.Name
}
