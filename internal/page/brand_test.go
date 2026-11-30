package page

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The served pages carry the magenta palette and the prompt mark. None of the
// old lime-and-green colours or the arch mark may remain in them.
var oldBrand = regexp.MustCompile(`(?i)#(D6F26B|0F1210|161A17|1D221E|2A312B|ECEFE8|C5CCC6|A4ADA5|818A82|F4F5F1|E6E9E0|DDE0D9|1B1F1C|3E463F|5C645D|626B63|4A6200|4D6B00|7C8479|1F261F|3A413B|4A5449|F0F4E6|1F2420|5B635A|4F6B00|C5CBC2|B5BBB2|7A8277|FAFAF6|F0F2EB|D9DDD2|1A1F1B|5A645C)\b|%23(D6F26B|0F1210|ECEFE8)|M14 56V32a18|M18 52V34a14`)

func TestServedPagesHaveNoOldBrand(t *testing.T) {
	files := []string{
		"templates/layout.html",
		"templates/preview.html",
		"../documents/markdown.css",
		"../proxy/home/index.html",
		"../proxy/home/pair.html",
		"../report/htmlview/htmlview.go",
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := oldBrand.FindString(string(b)); m != "" {
			t.Errorf("%s still has the old brand: %s", f, m)
		}
		if strings.Contains(string(b), "<svg") && !strings.Contains(string(b), "M13 17l15 15-15 15") {
			t.Errorf("%s has an svg without the prompt mark chevron", f)
		}
	}
}
