package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	for _, name := range []string{"a", "server", "Backup_2.daily-x", "...", strings.Repeat("a", 32)} {
		if _, err := s.Add(name); err != nil {
			t.Errorf("Add(%q): %v", name, err)
		}
	}
	for _, name := range []string{"", " ", "a b", "a/b", "é", "a\n", ".", "..", strings.Repeat("a", 33)} {
		_, err := s.Add(name)
		wantCode(t, "Add of a bad name", err, report.NotifyInvalid)
	}
	if list, err := s.List(); err != nil || len(list) != 5 {
		t.Errorf("List = %v, %v, want the 5 good names", list, err)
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

// usedPath is the file of when the tokens at path were last used.
func usedPath(path string) string {
	return filepath.Join(filepath.Dir(path), "notify-tokens-used.json")
}

// Another process can change the tokens at the moment one is used. Keeping when
// that was must not bring back what was removed, nor lose what was added.
func TestTokensChangedDuringACheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "notify-tokens.json")
	c := newClock()
	other := OpenTokens(path, c.now)
	token := addToken(t, other, "server")
	added, during := "", func() {}
	// Check asks the time once it has found the token, before it saves.
	core := OpenTokens(path, func() time.Time { during(); return c.t })
	during = func() {
		during = func() {}
		must(t, other.Remove("server"))
		added = addToken(t, other, "backup")
	}
	core.Check(token)
	if added == "" {
		t.Fatal("nothing changed during the Check")
	}
	if name, ok := core.Check(token); ok {
		t.Errorf("a token removed during a Check still passes, as %q", name)
	}
	if name, ok := core.Check(added); !ok || name != "backup" {
		t.Errorf("a token added during a Check = %q, %v", name, ok)
	}
	list, err := OpenTokens(path, c.now).List()
	must(t, err)
	if len(list) != 1 || list[0].Name != "backup" {
		t.Errorf("the file lists %+v, want backup alone", list)
	}
}

// Add and Remove work on the list as it is now, even if the file looks as it
// did: the same size, and a time no later.
func TestTokensNeverTrustTheFilesTime(t *testing.T) {
	core, c, path := tempTokens(t)
	token := addToken(t, core, "aaa")
	if _, ok := core.Check(token); !ok {
		t.Fatal("the token does not pass")
	}
	before, err := os.Stat(path)
	must(t, err)
	other := OpenTokens(path, c.now)
	must(t, other.Remove("aaa"))
	second := addToken(t, other, "bbb")
	must(t, os.Chtimes(path, before.ModTime(), before.ModTime()))
	if after, err := os.Stat(path); err != nil || after.Size() != before.Size() {
		t.Fatalf("the file's size changed: %v", err)
	}
	if _, ok := core.Check(token); ok {
		t.Error("a removed token passes")
	}
	addToken(t, core, "ccc")
	if _, ok := other.Check(second); !ok {
		t.Error("Add lost a token added elsewhere")
	}
}

func TestTokenLastUsedFile(t *testing.T) {
	s, c, path := tempTokens(t)
	token := addToken(t, s, "server")
	list, err := os.ReadFile(path)
	must(t, err)
	if _, ok := s.Check(token); !ok {
		t.Fatal("the token does not pass")
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, list) {
		t.Error("using a token wrote the token list")
	}
	info, err := os.Stat(usedPath(path))
	must(t, err)
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("the last-used file's mode = %v, want 0600", info.Mode())
	}
	used, err := os.ReadFile(usedPath(path))
	must(t, err)
	if bytes.Contains(used, []byte(token)) || bytes.Contains(used, []byte(hashToken(token))) {
		t.Error("the last-used file holds a token or its whole hash")
	}
	lastUsed := func(s *Tokens) time.Time {
		t.Helper()
		list, err := s.List()
		must(t, err)
		return list[0].LastUsed
	}
	if got := lastUsed(OpenTokens(path, c.now)); !got.Equal(c.t) {
		t.Errorf("last used %v after a restart, want %v", got, c.t)
	}

	// A new token with the name starts afresh.
	must(t, s.Remove("server"))
	again := addToken(t, s, "server")
	for what, s := range map[string]*Tokens{"here": s, "after a restart": OpenTokens(path, c.now)} {
		if got := lastUsed(s); !got.IsZero() {
			t.Errorf("a new token with an old name was last used %v, %s", got, what)
		}
	}

	// A file that is missing or bad means never, and is made good at the next
	// use.
	for _, bad := range []string{"", "null", "[]", "not JSON", `{"server": 1}`, `{"server": null}`} {
		must(t, os.WriteFile(usedPath(path), []byte(bad), 0o600))
		s := OpenTokens(path, c.now)
		if got := lastUsed(s); !got.IsZero() {
			t.Errorf("last used %v with the file %q", got, bad)
		}
		if _, ok := s.Check(again); !ok {
			t.Errorf("the token does not pass with the last-used file %q", bad)
		}
		if got := lastUsed(OpenTokens(path, c.now)); !got.Equal(c.t) {
			t.Errorf("last used %v after a use that replaced %q", got, bad)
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
	hash := hashToken(token)
	record := func(name, second string) string {
		return `{"tokens": [{"name": "server", "hash": "` + hash + `"}, {"name": "` + name + `", "hash": "` + second + `"}]}`
	}
	for i, bad := range []string{
		"", "null", "[]", "not JSON " + token, `{"tokens": 1}`, `{"tokens": [{}]}`, `{"tokens": [null]}`,
		record("", hash), record("a b", hash), record("a/"+token, hash), record(strings.Repeat("a", 33), hash),
		record("backup", ""), record("backup", hash[1:]), record("backup", hash+"0"), record("backup", strings.ToUpper(hash)),
		record("backup", token), record("backup", "g"+hash[1:]),
	} {
		must(t, os.WriteFile(path, []byte(bad), 0o600))
		if _, ok := s.Check(token); ok {
			t.Errorf("a token passes with bad file %d", i)
		}
		_, listErr := s.List()
		_, addErr := s.Add("backup")
		for what, err := range map[string]error{"List": listErr, "Add": addErr, "Remove": s.Remove("server")} {
			wantCode(t, fmt.Sprintf("%s with bad file %d", what, i), err, report.NotifyTokenFile)
			if err != nil && (strings.Contains(err.Error(), token) || strings.Contains(err.Error(), hash[1:])) {
				t.Errorf("%s: the error quotes the file", what)
			}
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != bad {
			t.Errorf("bad file %d was written over", i)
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

// A name that Add has come to refuse doesn't spoil a file that has it: its
// other tokens pass, and it can be removed.
func TestTokensFileWithADottedName(t *testing.T) {
	s, c, path := tempTokens(t)
	token := addToken(t, s, "server")
	data, err := os.ReadFile(path)
	must(t, err)
	old := strings.Replace(string(data), `"tokens": [`, `"tokens": [{"name": "..", "hash": "`+hashToken("old")+`", "created": "2026-12-30T12:00:00Z"},`, 1)
	must(t, os.WriteFile(path, []byte(old), 0o600))
	s = OpenTokens(path, c.now)
	if name, ok := s.Check(token); !ok || name != "server" {
		t.Errorf("Check = %q, %v", name, ok)
	}
	must(t, s.Remove(".."))
	list, err := s.List()
	must(t, err)
	if len(list) != 1 || list[0].Name != "server" {
		t.Errorf("List = %+v, want server alone", list)
	}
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
