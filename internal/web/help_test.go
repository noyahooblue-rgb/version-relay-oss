package web

import (
	"crypto/sha256"
	"encoding/hex"
	"html"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"version-relay/internal/helpdoc"
)

func readManual(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../docs/manual/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// The generated help must match its source: change a sentence, run
// docs/manual/tools/build.mjs again.
func TestHelpIsBuiltFromCurrentText(t *testing.T) {
	sum := sha256.Sum256([]byte(readManual(t, "介绍.md") + readManual(t, "使用手册.md")))
	if hex.EncodeToString(sum[:]) != helpdoc.SourceSHA256() {
		t.Fatal("docs/manual 的文字改过，但没有重新生成帮助页：按 docs/manual/README.md 重跑")
	}
}

var (
	reManualHead = regexp.MustCompile(`(?m)^#{2,3} (.+)$`)
	reManualImg  = regexp.MustCompile(`(?m)^!\[.+\]\((.+)\)$`)
	rePublicPart = regexp.MustCompile(`(?s)<!-- 公开 -->.*?<!-- /公开 -->`)
	reHelpBlock  = regexp.MustCompile(`(?s)<(p|li|td|th|h1|h2|h3|figcaption)[^>]*>(.*?)</(?:p|li|td|th|h1|h2|h3|figcaption)>`)
	reTag        = regexp.MustCompile(`<[^>]*>`)
	reNotText    = regexp.MustCompile("[\\s*`|]+|\\]\\([^)]*\\)|[\\[\\]]")
	reHelpLink   = regexp.MustCompile(`/help/(public|member)/([^"]+)`)
)

// manualPlain drops Markdown marks and white space, for comparing.
func manualPlain(s string) string { return reNotText.ReplaceAllString(s, "") }

// Everything not marked public in the source stays out of the public
// edition: headings, pictures, files.
func TestPublicHelpHoldsNothingForMembers(t *testing.T) {
	secret := rePublicPart.ReplaceAllString(readManual(t, "使用手册.md"), "")
	heads := reManualHead.FindAllStringSubmatch(secret, -1)
	imgs := reManualImg.FindAllStringSubmatch(secret, -1)
	if len(heads) < 20 || len(imgs) < 20 {
		t.Fatalf("登录后的内容太少，标记可能写错了: %d 个标题 %d 张图", len(heads), len(imgs))
	}
	raw, err := os.ReadFile("../helpdoc/public/page.html") // as built, pictures included
	if err != nil {
		t.Fatal(err)
	}
	public := string(raw)
	for _, h := range heads {
		if strings.Contains(public, ">"+h[1]+"</h") {
			t.Errorf("公开版里出现了登录后的标题 %q", h[1])
		}
		if !strings.Contains(helpdoc.Member.Page, ">"+h[1]+"</h") {
			t.Errorf("登录版缺标题 %q", h[1])
		}
	}
	for _, m := range imgs {
		if strings.Contains(public, m[1]+".webp") || helpdoc.Listed("public/"+m[1]+".webp") {
			t.Errorf("公开版带了登录后的图 %s", m[1])
		}
		if !helpdoc.Listed("member/" + m[1] + ".webp") {
			t.Errorf("登录版缺图 %s", m[1])
		}
	}
	// Every piece of text on the public page comes from a public part.
	source := manualPlain(readManual(t, "介绍.md") + strings.Join(rePublicPart.FindAllString(readManual(t, "使用手册.md"), -1), "\n"))
	blocks := reHelpBlock.FindAllStringSubmatch(public, -1)
	if len(blocks) < 40 {
		t.Fatalf("只找到 %d 段文字，核对方法可能失效", len(blocks))
	}
	for _, b := range blocks {
		if text := manualPlain(html.UnescapeString(reTag.ReplaceAllString(b[2], ""))); !strings.Contains(source, text) {
			t.Errorf("公开版里有一段不在公开部分的文字: %s", b[2])
		}
	}
	if strings.Contains(public, "/help/member/") {
		t.Error("公开版引用了登录后的文件")
	}
	member, err := os.ReadFile("../helpdoc/member/page.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range reHelpLink.FindAllStringSubmatch(public+string(member), -1) {
		if !helpdoc.Listed(m[1] + "/" + m[2]) {
			t.Errorf("清单里没有 %s", m[0])
		}
	}
}

func TestHelpByIdentity(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)
	const memberOnly = "推送到 JFrog</h2>"
	_, _, hasPDF := helpdoc.Public.File("guide.pdf") // only a release build has pictures and PDFs

	anon := get(t, srv, "/help")
	if anon.Code != http.StatusOK || strings.Contains(anon.Body.String(), memberOnly) || strings.Contains(anon.Body.String(), "/help/member/") ||
		strings.Contains(anon.Body.String(), "/help/public/guide.pdf") != hasPDF {
		t.Fatalf("未登录的帮助页不对: %d", anon.Code)
	}
	in := doAuthGET(t, srv, "/help", ck, "")
	if in.Code != http.StatusOK || !strings.Contains(in.Body.String(), memberOnly) || strings.Contains(in.Body.String(), "/help/member/guide.pdf") != hasPDF {
		t.Fatalf("登录后的帮助页不对: %d", in.Code)
	}
	if cc := in.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("登录后的内容不能进共享缓存: %q", cc)
	}
	for _, name := range []string{"guide.pdf", "seal-confirm.webp", "没有.webp"} {
		rec := get(t, srv, "/help/member/"+name)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login?next=/help" {
			t.Errorf("未登录取 %s = %d %s", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	// Only listed names: the member edition cannot be reached sideways.
	for _, name := range []string{"page.html", ".gitignore", "seal-confirm.webp", "..%2fmember%2fguide.pdf", "..%2fsource.sha256"} {
		if rec := get(t, srv, "/help/public/"+name); rec.Code == http.StatusOK {
			t.Errorf("公开地址取到了 %s", name)
		}
	}
	want := http.StatusNotFound
	if hasPDF {
		want = http.StatusOK
	}
	rec := doAuthGET(t, srv, "/help/member/guide.pdf", ck, "")
	if rec.Code != want || hasPDF && !strings.HasPrefix(rec.Body.String(), "%PDF-") || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("登录后取 PDF = %d %v", rec.Code, rec.Header())
	}
	if rec := get(t, srv, "/help/public/guide.pdf"); rec.Code != want || hasPDF && !strings.HasPrefix(rec.Body.String(), "%PDF-") {
		t.Fatalf("公开 PDF = %d", rec.Code)
	}
}
