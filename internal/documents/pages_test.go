package documents

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The pages that say a file can't be read name it with nothing hidden.
func TestPagesShowHiddenCharacters(t *testing.T) {
	for name, page := range map[string]func(http.ResponseWriter, *http.Request, string, string){"missing": missingPage, "changing": changingPage} {
		rec := httptest.NewRecorder()
		page(rec, httptest.NewRequest("GET", "/d/t/x.md", nil), "apollo", "/srv/a\u200bb.md")
		if body := rec.Body.String(); !strings.Contains(body, "/srv/a&lt;U&#43;200B&gt;b.md on apollo") {
			t.Errorf("%s: the page lacks the name:\n%s", name, body)
		}
	}
}
