package helpdoc

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// A build either has all pictures and PDFs or none; the release build
// (VR_HELP_REQUIRED=1) must have them.
func TestAssets(t *testing.T) {
	err := CheckAssets()
	if err == nil {
		return
	}
	if os.Getenv("VR_HELP_REQUIRED") == "1" {
		t.Fatalf("正式包必须带齐帮助页的图片和 PDF：\n%v", err)
	}
	if len(Public.files)+len(Member.files) > 0 {
		t.Fatalf("assets/ 里的文件不齐或不对，请重新放一遍：\n%v", err)
	}
	if strings.Contains(Public.Page+Member.Page, "<img") {
		t.Fatal("没有图片时页面不应留下坏图")
	}
}

func TestCheckAssetsFindsMissingChangedAndExtra(t *testing.T) {
	sum := sha256.Sum256([]byte("a"))
	list := map[string]string{"public/a.webp": hex.EncodeToString(sum[:])}
	good := fstest.MapFS{"assets/.gitignore": {}, "assets/public/a.webp": {Data: []byte("a")}}
	if err := checkAssets(good, list); err != nil {
		t.Fatal(err)
	}
	for want, fsys := range map[string]fstest.MapFS{
		"缺 public/a.webp":   {"assets/.gitignore": {}},
		"不一致":               {"assets/public/a.webp": {Data: []byte("b")}},
		"多出清单里没有的 public/b": {"assets/public/a.webp": {Data: []byte("a")}, "assets/public/b": {}},
	} {
		if err := checkAssets(fsys, list); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}
