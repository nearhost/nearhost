// Package herdrmod installs Nearhost's panel for the Herdr desktop app into
// Herdr's mods folder, and keeps it up to date.
//
// The panel's files come embedded from github.com/nearhost/herdr. Nearhost
// writes them into <herdr home>/mods/nearhost with a marker,
// .nearhost-install, that records the version and a SHA-256 of each file
// it wrote. The marker is how Nearhost tells its own panel from a clone
// linked in for development (left alone), from files someone edited by
// hand, and from a folder Nearhost didn't write: it replaces those two only
// when asked to with force.
package herdrmod

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nearhost/herdr"
	"golang.org/x/mod/semver"

	"github.com/nearhost/nearhost/internal/report"
)

// Name is the panel's folder in Herdr's mods folder.
const Name = herdr.Name

// markerName is the file in the panel's folder that records what Nearhost
// wrote.
const markerName = ".nearhost-install"

// Panel is a version of the panel's files.
type Panel struct {
	Files   fs.FS
	Version string
}

// Embedded returns the panel built into this Nearhost.
func Embedded() Panel { return Panel{Files: herdr.FS(), Version: herdr.Version} }

// Home returns Herdr's home folder: $HERDR_APP_HOME when it is an absolute
// path, else ~/.config/herdr-app, which Herdr uses on macOS and Linux.
func Home(getenv func(string) string, userHome string) string {
	if v := getenv("HERDR_APP_HOME"); v != "" && filepath.IsAbs(v) {
		return v
	}
	return filepath.Join(userHome, ".config", "herdr-app")
}

// Kind is what Inspect found in the panel's folder.
type Kind int

const (
	// Missing is no panel folder.
	Missing Kind = iota
	// Installed is a panel Nearhost wrote, unchanged.
	Installed
	// Linked is a symlink, such as a clone linked in for development.
	Linked
	// Changed is a panel Nearhost wrote whose files were changed since.
	Changed
	// Foreign is a folder with no marker, which Nearhost didn't write.
	Foreign
)

// State is the panel's folder as Inspect found it.
type State struct {
	Kind Kind
	// Version is the version Nearhost installed, for Installed and Changed.
	Version string
	// Changed lists, sorted, the files that differ from what Nearhost
	// wrote, or that are gone.
	Changed []string
	// Dir is the panel's folder.
	Dir string
}

type marker struct {
	Version string            `json:"version"`
	Files   map[string]string `json:"files"`
}

func dirOf(herdrHome string) string { return filepath.Join(herdrHome, "mods", Name) }

// Inspect reports what is in the panel's folder in herdrHome.
func Inspect(herdrHome string) (State, error) {
	dir := dirOf(herdrHome)
	st := State{Dir: dir}
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return st, nil
	case err != nil:
		return st, err
	case fi.Mode()&fs.ModeSymlink != 0:
		st.Kind = Linked
		return st, nil
	case !fi.IsDir():
		st.Kind = Foreign
		return st, nil
	}
	m, ok, err := readMarker(dir)
	if err != nil {
		return st, err
	}
	if !ok {
		st.Kind = Foreign
		return st, nil
	}
	st.Kind, st.Version = Installed, m.Version
	for name, sum := range m.Files {
		got, err := hashFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return st, err
		}
		if got != sum {
			st.Changed = append(st.Changed, name)
		}
	}
	if len(st.Changed) > 0 {
		slices.Sort(st.Changed)
		st.Kind = Changed
	}
	return st, nil
}

// Install writes panel p into herdrHome's mods folder, replacing an older
// panel Nearhost wrote. It refuses a linked folder always, and a changed or
// foreign one unless force is set.
//
// Each file is written through a temporary file in its own folder, renamed
// over the old one, so the folder only ever holds whole files. The marker
// is written last: after a failure part way, it still names the old
// version, and installing again finishes the job. Files the old marker
// lists that p no longer has are removed; any other file, such as Herdr's
// own gpui-kit.d.ts and jsconfig.json, is left alone.
func Install(herdrHome string, p Panel, force bool) (State, error) {
	if fi, err := os.Stat(herdrHome); err != nil || !fi.IsDir() {
		return State{}, report.Errorf(report.HerdrNoHome, "Herdr's folder %s isn't there.", herdrHome).
			Because("Nearhost puts its panel in Herdr's mods folder, so Herdr has to be installed and opened once first.").
			Then("Install Herdr from https://herdr.dev and open it, then run this again.").
			Then("If Herdr keeps its folder somewhere else, set HERDR_APP_HOME to that folder.")
	}
	st, err := Inspect(herdrHome)
	if err != nil {
		return st, writeFailed(st.Dir, err)
	}
	st = alreadyNew(st, p)
	if err := refuse(st, force, installing); err != nil {
		return st, err
	}
	old := map[string]string{}
	if m, ok, err := readMarker(st.Dir); err == nil && ok {
		old = m.Files
	}

	next := marker{Version: p.Version, Files: map[string]string{}}
	err = fs.WalkDir(p.Files, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(p.Files, name)
		if err != nil {
			return err
		}
		if err := writeFile(filepath.Join(st.Dir, filepath.FromSlash(name)), data, 0o644); err != nil {
			return err
		}
		next.Files[name] = sum(data)
		return nil
	})
	if err != nil {
		return st, writeFailed(st.Dir, err)
	}
	for name := range old {
		if _, ok := next.Files[name]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(st.Dir, filepath.FromSlash(name))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return st, writeFailed(st.Dir, err)
		}
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return st, err
	}
	if err := writeFile(filepath.Join(st.Dir, markerName), append(data, '\n'), 0o644); err != nil {
		return st, writeFailed(st.Dir, err)
	}
	return Inspect(herdrHome)
}

// alreadyNew drops from a changed panel's list the files that already
// match p: an install that failed part way wrote them, and installing again
// should finish the job rather than call them changed by hand.
func alreadyNew(st State, p Panel) State {
	if st.Kind != Changed {
		return st
	}
	var still []string
	for _, name := range st.Changed {
		want, err := fs.ReadFile(p.Files, name)
		got, gerr := os.ReadFile(filepath.Join(st.Dir, filepath.FromSlash(name)))
		switch {
		case err == nil && gerr == nil && sum(got) == sum(want):
			// Already p's.
		case errors.Is(err, fs.ErrNotExist) && errors.Is(gerr, fs.ErrNotExist):
			// p dropped it and an install already removed it.
		default:
			still = append(still, name)
		}
	}
	st.Changed = still
	if len(still) == 0 {
		st.Kind = Installed
	}
	return st
}

// Uninstall removes the panel's folder from herdrHome. It refuses a linked
// folder always, and a changed or foreign one unless force is set. No
// panel is not an error.
func Uninstall(herdrHome string, force bool) error {
	st, err := Inspect(herdrHome)
	if err != nil {
		return writeFailed(st.Dir, err)
	}
	if st.Kind == Missing {
		return nil
	}
	if err := refuse(st, force, removing); err != nil {
		return err
	}
	if err := os.RemoveAll(st.Dir); err != nil {
		return writeFailed(st.Dir, err)
	}
	return nil
}

// action is what Install or Uninstall would do, in the words its refusals
// use.
type action struct {
	wont   string // "won't overwrite"
	step   string // "To replace them with Nearhost's panel:"
	stepIt string // the same for a whole folder
	forced string // the command that overrides the refusal
}

var (
	installing = action{"won't overwrite", "To replace them with Nearhost's panel:", "To replace it with Nearhost's panel:", "nearhost herdr install --force"}
	removing   = action{"won't remove", "To remove them anyway:", "To remove it anyway:", "nearhost herdr uninstall --force"}
)

// refuse returns the message for a folder Nearhost won't write into: a
// linked one always, and a changed or foreign one without force.
func refuse(st State, force bool, a action) error {
	switch {
	case st.Kind == Linked:
		target, _ := os.Readlink(st.Dir)
		return report.Notef(report.HerdrLinked, "The Herdr panel at %s is a linked clone, so Nearhost leaves it alone.", st.Dir).
			Because("It links to %s. Update it there, or remove the link to let Nearhost install its own.", target)
	case st.Kind == Changed && !force:
		return report.Errorf(report.HerdrChanged, "The Herdr panel was changed by hand: %s.", strings.Join(st.Changed, ", ")).
			Because("Nearhost %s changes made to %s.", a.wont, st.Dir).
			Step(a.step, a.forced)
	case st.Kind == Foreign && !force:
		return report.Errorf(report.HerdrForeign, "%s wasn't installed by Nearhost.", st.Dir).
			Because("Nearhost %s a panel it didn't install.", a.wont).
			Step(a.stepIt, a.forced)
	}
	return nil
}

func writeFailed(dir string, err error) error {
	return report.Errorf(report.HerdrWriteFailed, "Nearhost couldn't write the Herdr panel in %s.", dir).
		Quote(err.Error()).
		Wrap(err)
}

// writeFile writes data to path through a temporary file in the same
// folder, renamed over path.
func writeFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, mode)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// readMarker reads dir's marker; ok is false when there is none, it can't
// be parsed, or it names a file outside dir, which Nearhost never writes.
func readMarker(dir string) (marker, bool, error) {
	b, err := os.ReadFile(filepath.Join(dir, markerName))
	if errors.Is(err, fs.ErrNotExist) {
		return marker{}, false, nil
	}
	if err != nil {
		return marker{}, false, err
	}
	var m marker
	if json.Unmarshal(b, &m) != nil || m.Files == nil {
		return marker{}, false, nil
	}
	for name := range m.Files {
		if !fs.ValidPath(name) || name == "." || name == markerName {
			return marker{}, false, nil
		}
	}
	return m, true, nil
}

func hashFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return sum(b), nil
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// RecordedHome returns the Herdr home that statePath, herdr.json, records
// the panel was installed in, or "" when there is none.
func RecordedHome(statePath string) string {
	data, err := os.ReadFile(statePath)
	if err != nil {
		return ""
	}
	var s struct {
		Home string `json:"home"`
	}
	if json.Unmarshal(data, &s) != nil {
		return ""
	}
	home := filepath.FromSlash(s.Home)
	if !filepath.IsAbs(home) {
		return ""
	}
	return home
}

// newer reports whether version a is newer than b, by semver. A version
// that isn't semver is never newer, so an odd marker is left alone.
func newer(a, b string) bool {
	a, b = "v"+strings.TrimPrefix(a, "v"), "v"+strings.TrimPrefix(b, "v")
	return semver.IsValid(a) && semver.IsValid(b) && semver.Compare(a, b) > 0
}

// CatchUp brings the panel installed in the Herdr home statePath records up
// to p, for a Nearhost that starts after an update. It returns what to log,
// or nil when it did nothing. It never creates a panel or puts an older
// one in place of a newer one, and leaves a linked, foreign or missing one
// alone without a word; a panel changed by hand is left alone with a note.
func CatchUp(statePath string, p Panel) *report.Message {
	home := RecordedHome(statePath)
	if home == "" {
		return nil
	}
	st, err := Inspect(home)
	if err != nil {
		return warnFailed(st.Dir, err)
	}
	st = alreadyNew(st, p)
	switch {
	case st.Kind == Changed:
		return report.Notef(report.HerdrChanged, "The Herdr panel was changed by hand, so it wasn't updated.").
			Because("%s differs from what Nearhost installed: %s.", st.Dir, strings.Join(st.Changed, ", ")).
			Step("To replace it with this Nearhost's panel:", "nearhost herdr install --force")
	case st.Kind != Installed, !newer(p.Version, st.Version):
		return nil
	}
	if _, err := Install(home, p, false); err != nil {
		if m, ok := report.As(err); ok && m.Code == report.HerdrWriteFailed {
			m.Level = report.Warning
			return m
		}
		return warnFailed(st.Dir, err)
	}
	return report.Notef(report.HerdrUpdated, "Updated the Herdr panel to %s.", p.Version)
}

func warnFailed(dir string, err error) *report.Message {
	m, _ := report.As(writeFailed(dir, err))
	m.Level = report.Warning
	return m
}

// pathFile is the file under a Herdr home where the panel finds the nearhost
// executable, which on Windows isn't on Herdr's PATH.
func pathFile(herdrHome string) string {
	return filepath.Join(herdrHome, "data", Name, "nearhost-path")
}

// RecordExecutable writes exe to <herdrHome>/data/nearhost/nearhost-path for
// the panel to run. It does nothing when the file already holds exe.
func RecordExecutable(herdrHome, exe string) error {
	path := pathFile(herdrHome)
	want := exe + "\n"
	if got, err := os.ReadFile(path); err == nil && string(got) == want {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeFile(path, []byte(want), 0o600)
}

// RecordedExecutable is the path RecordExecutable wrote under herdrHome, or
// "" when there is none.
func RecordedExecutable(herdrHome string) string {
	got, err := os.ReadFile(pathFile(herdrHome))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(got))
}

// ForgetExecutable removes the path RecordExecutable wrote under herdrHome,
// if there is one.
func ForgetExecutable(herdrHome string) error {
	if err := os.Remove(pathFile(herdrHome)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
