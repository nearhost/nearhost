package documents

import (
	"fmt"
	"net/http"
)

// serveContent answers with f as it is, as ctype, honouring Range, If-Range,
// If-None-Match and HEAD. The entity tag is made of f's modification time and
// size, so a range asked for against a file that has since changed gets the
// whole new file. The caller has set the CSP. A failure once the response has
// begun can't be reported, so it is dropped.
func serveContent(w http.ResponseWriter, r *http.Request, f File, ctype string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, info.ModTime().UnixNano(), info.Size()))
	http.ServeContent(w, r, "", info.ModTime(), f)
	return nil
}
