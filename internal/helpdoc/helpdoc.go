// Package helpdoc holds the built-in introduction and user manual.
//
// There are two editions, kept apart: public (no login) and member
// (signed in). docs/manual/tools/build.mjs generates both from
// docs/manual/*.md; nothing here is edited by hand. Files are served from
// a fixed list by exact name — no path is ever joined from a request.
//
// The text is in the repository. Pictures and PDFs are not (the gate
// allows no binary files): a release build puts them into assets/ first,
// checked against assets.sha256. A build without them shows text only.
package helpdoc

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

//go:embed public/page.html member/page.html source.sha256 assets.sha256 all:assets
var files embed.FS

// Edition is one of the two sets of files.
type Edition struct {
	Page  string            // the page body: table of contents and article
	files map[string][]byte // images and guide.pdf, by exact name
}

var (
	// Public is what everyone may read.
	Public = load("public")
	// Member needs a session. Its page links the public images too.
	Member = load("member")
)

var reFigure = regexp.MustCompile(`(?s)<figure><img src="/help/([a-z]+/[^"]+)".*?</figure>\n?`)

func load(dir string) Edition {
	e := Edition{files: map[string][]byte{}}
	for name := range listed() {
		if base, ok := strings.CutPrefix(name, dir+"/"); ok {
			if b, err := files.ReadFile("assets/" + name); err == nil {
				e.files[base] = b
			}
		}
	}
	e.Page = reFigure.ReplaceAllStringFunc(text(dir+"/page.html"), func(fig string) string {
		if _, err := fs.Stat(files, "assets/"+reFigure.FindStringSubmatch(fig)[1]); err != nil {
			return "" // no picture in this build: no broken image either
		}
		return fig
	})
	return e
}

func text(name string) string {
	b, err := files.ReadFile(name)
	if err != nil {
		panic(err) // embedded at build time
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// listed is assets.sha256: checksum by "<edition>/<file>".
func listed() map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(text("assets.sha256"), "\n") {
		if sum, name, ok := strings.Cut(line, "  "); ok {
			m[name] = sum
		}
	}
	return m
}

// CheckAssets reports whether this build carries every picture and PDF,
// unchanged, and nothing else. The release build must; see
// docs/manual/README.md.
func CheckAssets() error { return checkAssets(files, listed()) }

func checkAssets(files fs.FS, listed map[string]string) error {
	var errs []error
	_ = fs.WalkDir(files, "assets", func(p string, d fs.DirEntry, err error) error {
		name := strings.TrimPrefix(p, "assets/")
		if err == nil && !d.IsDir() && name != ".gitignore" && listed[name] == "" {
			errs = append(errs, fmt.Errorf("多出清单里没有的 %s", name))
		}
		return err
	})
	for name, want := range listed {
		b, err := fs.ReadFile(files, "assets/"+name)
		if err != nil {
			errs = append(errs, fmt.Errorf("缺 %s", name))
			continue
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != want {
			errs = append(errs, fmt.Errorf("%s 和清单不一致", name))
		}
	}
	return errors.Join(errs...)
}

// Listed reports whether assets.sha256 names a file of an edition.
func Listed(name string) bool { return listed()[name] != "" }

// File returns one image or the PDF with its content type.
func (e Edition) File(name string) (data []byte, contentType string, ok bool) {
	data, ok = e.files[name]
	if strings.HasSuffix(name, ".pdf") {
		return data, "application/pdf", ok
	}
	return data, "image/webp", ok
}

// SourceSHA256 is the checksum of the texts both editions were built from.
func SourceSHA256() string { return strings.TrimSpace(text("source.sha256")) }
