package link

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

func testPeer() Peer {
	return Peer{
		Core: "abc234", Machine: "mini", URL: "https://nearhost.mini.example.dev:6327",
		RootPEM: "-----BEGIN CERTIFICATE-----\nMIIBszCCAVmg\n-----END CERTIFICATE-----\n",
		Token:   "token-for-mini", Accepts: "0f0f", Joined: true,
		Linked: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC), Digest: "abcd",
	}
}

func wantCode(t *testing.T, err error, code report.Code) {
	t.Helper()
	m, ok := report.As(err)
	if !ok || m.Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

func wantMode(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != mode {
		t.Errorf("mode = %o, want %o", got, mode)
	}
}

func TestFileSavesAndClears(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "link.json")
	f := OpenFile(path)
	if _, linked, err := f.Peer(); linked || err != nil {
		t.Fatalf("with no file: linked = %v, err = %v", linked, err)
	}
	if err := f.Save(testPeer()); err != nil {
		t.Fatal(err)
	}
	wantMode(t, path, 0o600)
	got, linked, err := OpenFile(path).Peer()
	if err != nil || !linked || !reflect.DeepEqual(got, testPeer()) {
		t.Fatalf("Peer() = %+v, %v, %v", got, linked, err)
	}
	if err := f.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, linked, err := f.Peer(); linked || err != nil {
		t.Fatalf("after Clear: linked = %v, err = %v", linked, err)
	}
	if err := f.Clear(); err != nil {
		t.Fatalf("Clear with no file: %v", err)
	}
}

func TestFileIsKeptPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes mean nothing on Windows")
	}
	path := filepath.Join(t.TempDir(), "link.json")
	f := OpenFile(path)
	if err := f.Save(testPeer()); err != nil {
		t.Fatal(err)
	}
	for _, use := range []func() error{
		func() error { _, _, err := f.Peer(); return err },
		func() error { return f.Save(testPeer()) },
	} {
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := use(); err != nil {
			t.Fatal(err)
		}
		wantMode(t, path, 0o600)
	}
}

func TestFileRefusesAnIncompletePeer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "link.json")
	f := OpenFile(path)
	if err := f.Save(testPeer()); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, strip := range map[string]func(*Peer){
		"no core":  func(p *Peer) { p.Core = "" },
		"no url":   func(p *Peer) { p.URL = "" },
		"no token": func(p *Peer) { p.Token = "" },
	} {
		p := testPeer()
		strip(&p)
		err := f.Save(p)
		if err == nil {
			t.Errorf("%s: saved", name)
		} else if strings.Contains(err.Error(), "token-for-mini") {
			t.Errorf("%s: the error holds the token: %v", name, err)
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
			t.Errorf("%s: the file is now %q, %v", name, after, err)
		}
	}
}

func TestFileDamaged(t *testing.T) {
	for name, content := range map[string]string{
		"empty":     "",
		"cut short": `{"core":"abc234","token":"token-for-mini`,
		"null":      "null",
		"no fields": "{}",
		"no core":   `{"url":"https://nearhost.mini.example.dev","token":"token-for-mini"}`,
		"no url":    `{"core":"abc234","token":"token-for-mini"}`,
		"no token":  `{"core":"abc234","url":"https://nearhost.mini.example.dev"}`,
		"bad time":  `{"core":"abc234","url":"https://x.example.dev","token":"t","linked":"token-for-mini"}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "link.json")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, linked, err := OpenFile(path).Peer()
			if linked {
				t.Error("a damaged file was taken for a link")
			}
			wantCode(t, err, report.LinkFile)
			m, _ := report.As(err)
			if s := report.LogText(m); strings.Contains(s, "token-for-mini") {
				t.Errorf("the error holds the token: %s", s)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != content {
				t.Errorf("the file is now %q, %v", after, err)
			}
		})
	}
}

func TestFileUnreadable(t *testing.T) {
	// A folder in the file's place can be read on no system.
	path := t.TempDir()
	_, linked, err := OpenFile(path).Peer()
	if linked {
		t.Error("linked")
	}
	wantCode(t, err, report.LinkFile)
	if errors.Is(err, fs.ErrNotExist) {
		t.Error("reported as missing")
	}
}
