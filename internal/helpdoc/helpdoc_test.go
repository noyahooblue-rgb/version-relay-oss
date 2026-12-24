package helpdoc

import (
	"os"
	"strings"
	"testing"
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
