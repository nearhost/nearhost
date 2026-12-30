package notify

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

func tempTokens(t *testing.T) (*Tokens, *clock, string) {
	t.Helper()
	c := newClock()
	path := filepath.Join(t.TempDir(), "data", "notify-tokens.json")
	return OpenTokens(path, c.now), c, path
}

func addToken(t *testing.T, s *Tokens, name string) string {
	t.Helper()
	token, err := s.Add(name)
	must(t, err)
	return token
}

func wantCode(t *testing.T, what string, err error, code report.Code) {
	t.Helper()
	if m, ok := report.As(err); !ok || m.Code != code {
		t.Errorf("%s: %v, want a %s error", what, err, code)
	}
}

func TestTokenNames(t *testing.T) {
	s, _, _ := tempTokens(t)
	for _, name := range []string{"a", "server", "Backup_2.daily-x", strings.Repeat("a", 32)} {
		if _, err := s.Add(name); err != nil {
			t.Errorf("Add(%q): %v", name, err)
		}
	}
	for _, name := range []string{"", " ", "a b", "a/b", "é", "a\n", strings.Repeat("a", 33)} {
		_, err := s.Add(name)
		wantCode(t, "Add of a bad name", err, report.NotifyInvalid)
	}
	if list, err := s.List(); err != nil || len(list) != 4 {
		t.Errorf("List = %v, %v, want the 4 good names", list, err)
	}
}

func TestTokenAddCheckRemove(t *testing.T) {
	s, c, path := tempTokens(t)
	if list, err := s.List(); err != nil || len(list) != 0 {
		t.Fatalf("List with no file = %v, %v", list, err)
	}
	if _, ok := s.Check(""); ok {
		t.Error("no token passes")
	}
	token, other := addToken(t, s, "server"), addToken(t, s, "backup")
	if !regexp.MustCompile(`^nhs_[A-Za-z0-9_-]{43}$`).MatchString(token) || token == other {
		t.Error("a token is not nhs_ and 43 base64url characters of its own")
	}
	_, err := s.Add("server")
	wantCode(t, "a second Add", err, report.NotifyTokenExists)
	for want, tok := range map[string]string{"server": token, "backup": other} {
		if name, ok := s.Check(tok); !ok || name != want {
			t.Errorf("Check of %s's token = %q, %v", want, name, ok)
		}
	}
	for _, bad := range []string{"", token[:len(token)-1], token + "x", " " + token, strings.TrimPrefix(token, "nhs_"), hashToken(token)} {
		if name, ok := s.Check(bad); ok {
			t.Errorf("a wrong token passed as %q", name)
		}
	}

	data, err := os.ReadFile(path)
	must(t, err)
	for _, tok := range []string{token, other} {
		if bytes.Contains(data, []byte(tok)) || bytes.Contains(data, []byte(strings.TrimPrefix(tok, "nhs_"))) {
			t.Error("the file holds a token")
		}
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("the file's mode = %v, %v, want 0600", info.Mode(), err)
	}
	// A new store, as after a restart, knows them.
	if name, ok := OpenTokens(path, c.now).Check(token); !ok || name != "server" {
		t.Errorf("Check after a restart = %q, %v", name, ok)
	}

	must(t, s.Remove("server"))
	if _, ok := s.Check(token); ok {
		t.Error("a removed token passes")
	}
	if _, ok := s.Check(other); !ok {
		t.Error("the other token went too")
	}
	wantCode(t, "a second Remove", s.Remove("server"), report.NotifyTokenUnknown)
	if again := addToken(t, s, "server"); again == token {
		t.Error("a name added again got its old token")
	}
}

// nearhost notify token changes the file from another process.
func TestTokensChangedByAnotherProcess(t *testing.T) {
	core, c, path := tempTokens(t)
	first := addToken(t, core, "server")
	cli := OpenTokens(path, c.now)
	second := addToken(t, cli, "backup")
	if name, ok := core.Check(second); !ok || name != "backup" {
		t.Errorf("a token added elsewhere: %q, %v", name, ok)
	}
	must(t, cli.Remove("server"))
	if _, ok := core.Check(first); ok {
		t.Error("a token removed elsewhere passes")
	}
	must(t, os.Remove(path))
	if _, ok := core.Check(second); ok {
		t.Error("a token passes after the file was deleted")
	}
}

func TestTokenLastUsedOnceAMinute(t *testing.T) {
	s, c, path := tempTokens(t)
	token := addToken(t, s, "server")
	start := c.t
	lastUsed := func() time.Time {
		t.Helper()
		list, err := OpenTokens(path, c.now).List()
		must(t, err)
		return list[0].LastUsed
	}
	list, err := s.List()
	must(t, err)
	if !slices.Equal(list, []TokenInfo{{Name: "server", Created: start}}) {
		t.Errorf("List = %+v, want it never used", list)
	}
	for _, step := range []struct {
		after time.Duration
		want  time.Time
	}{
		{time.Second, start.Add(time.Second)},
		{59 * time.Second, start.Add(time.Second)},
		{time.Second, start.Add(61 * time.Second)},
	} {
		c.t = c.t.Add(step.after)
		if _, ok := s.Check(token); !ok {
			t.Fatal("the token does not pass")
		}
		if got := lastUsed(); !got.Equal(step.want) {
			t.Errorf("last used %v, want %v", got, step.want)
		}
	}
}

func TestTokenPassesWhenLastUsedCannotBeSaved(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a folder can't be made read-only here")
	}
	s, _, path := tempTokens(t)
	token := addToken(t, s, "server")
	dir := filepath.Dir(path)
	must(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if name, ok := s.Check(token); !ok || name != "server" {
		t.Errorf("Check = %q, %v", name, ok)
	}
	if err := s.Remove("server"); err == nil {
		t.Error("Remove that could not be saved gave no error")
	}
	if _, ok := s.Check(token); !ok {
		t.Error("a token whose removal failed no longer passes")
	}
}

// With a file it can't understand no token passes, and it is never written
// over.
func TestTokensFileThatCannotBeRead(t *testing.T) {
	s, _, path := tempTokens(t)
	token := addToken(t, s, "server")
	good, err := os.ReadFile(path)
	must(t, err)
	for _, bad := range []string{"", "null", "[]", "not JSON " + token, `{"tokens": 1}`} {
		must(t, os.WriteFile(path, []byte(bad), 0o600))
		if _, ok := s.Check(token); ok {
			t.Errorf("a token passes with the file %.10q", bad)
		}
		_, listErr := s.List()
		_, addErr := s.Add("backup")
		for what, err := range map[string]error{"List": listErr, "Add": addErr, "Remove": s.Remove("server")} {
			wantCode(t, what, err, report.NotifyTokenFile)
			if err != nil && strings.Contains(err.Error(), token) {
				t.Errorf("%s: the error quotes the file", what)
			}
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != bad {
			t.Errorf("the file %.10q was written over", bad)
		}
	}
	must(t, os.WriteFile(path, good, 0o600))
	if _, ok := s.Check(token); !ok {
		t.Error("the token does not pass once the file is repaired")
	}

	// A folder in its place can't be read at all.
	must(t, os.Remove(path))
	must(t, os.Mkdir(path, 0o700))
	if _, ok := s.Check(token); ok {
		t.Error("a token passes with no file to read")
	}
	_, err = s.List()
	wantCode(t, "List of a folder", err, report.NotifyTokenFile)
}

// What a sender's JSON may hold.
func TestInputJSON(t *testing.T) {
	var in Input
	must(t, json.Unmarshal([]byte(`{"id": "1", "title": "t", "body": "b", "link": "/x", "priority": "high", "app": "a", "key": "k"}`), &in))
	if want := (Input{ID: "1", Title: "t", Body: "b", Link: "/x", Priority: High, App: "a", Key: "k"}); in != want {
		t.Errorf("Input = %+v, want %+v", in, want)
	}
}

func TestTakesLink(t *testing.T) {
	for link, want := range map[string]bool{
		"https://device.example.com/?user_code=ABCD-EFGH": true, "/projects": true, "": false,
		"mailto:a@example.com": false, "https://user@example.com/": false, "//example.com": false,
		"https://example.com/" + strings.Repeat("a", 2048): false,
	} {
		if got := TakesLink(link); got != want {
			t.Errorf("TakesLink(%.40q) = %v, want %v", link, got, want)
		}
		if _, err := Clean(Input{Title: "t", Link: link}); link != "" && (err == nil) != want {
			t.Errorf("Clean and TakesLink differ on %.40q: %v", link, err)
		}
	}
}
