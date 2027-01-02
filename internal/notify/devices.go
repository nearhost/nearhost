package notify

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/nearhost/nearhost/internal/report"
)

// Subscription is where a browser takes pushes, and the keys they are
// encrypted with. The endpoint is a secret address: anyone holding it can try
// to push to the device.
type Subscription struct {
	Endpoint string `json:"endpoint"`
	Auth     string `json:"auth"`
	P256dh   string `json:"p256dh"`
}

// Mute silences one app of a source, or all of the source.
type Mute struct {
	Source Source `json:"source"`
	App    string `json:"app,omitempty"` // "" with All mutes the whole source
	All    bool   `json:"all,omitempty"`
}

// The rows of Nearhost's own events, which a device can turn off.
const (
	EventRequests = "requests" // something waits for the user's answer
	EventOpened   = "opened"   // an agent opened a port or showed a document
	EventProjects = "projects" // a project was added
	EventProblems = "problems" // a project, server or linked core failed, or recovered
	EventDevices  = "devices"  // a device was paired, or a core linked
)

// EventRows returns every row, in the order to show them.
func EventRows() []string {
	return []string{EventRequests, EventOpened, EventProjects, EventProblems, EventDevices}
}

// Settings are one device's choices. Off lists the event rows turned off.
type Settings struct {
	Off   []string `json:"off"`
	Muted []Mute   `json:"muted"`
}

// PushDevice is what is held for one paired device.
type PushDevice struct {
	DeviceID  string        `json:"-"` // devices.Device.ID
	name      string        // what both cores call it: see Service.subscribed
	Sub       *Subscription `json:"sub,omitempty"` // nil when it takes no pushes
	Key       string        `json:"key,omitempty"` // the public key Sub was made for
	Settings  Settings      `json:"settings"`
	Confirmed time.Time     `json:"confirmed,omitzero"`   // when the app last confirmed a subscription; zero if it never had one
	LastPush  time.Time     `json:"last_push,omitzero"`   // when a push service last took one
	LastError string        `json:"last_error,omitempty"` // why the last push failed, "" if it didn't
	Anyway    bool          `json:"anyway,omitempty"`     // its user asked for pushes here, though this core joined another
	Peer      bool          `json:"-"`                    // it is the other core's, whose IDs are its own
}

// pushData is push.json: the key pair pushes are signed with, and the devices
// by ID.
type pushData struct {
	Public  string                `json:"public,omitempty"`
	Private string                `json:"private,omitempty"`
	Devices map[string]PushDevice `json:"devices,omitempty"`
	Peer    *peerData             `json:"peer,omitempty"` // of the core this one is linked with
}

// chmod is os.Chmod, replaced in tests to act as a file that can't be made
// private.
var chmod = os.Chmod

// PushStore is the push file at one path. Only the running core writes it, so
// once read it is not read again. A file that can't be read is never written
// over: a new key would end every subscription. It is safe for concurrent use.
type PushStore struct {
	path string
	now  func() time.Time

	mu   sync.Mutex
	data *pushData // nil until read
	// seen is what Seen returns, nil until the file is first read. It is
	// apart from mu, which is held while the file is written.
	seen atomic.Pointer[pushSeen]

	onChange func() // see OnChange
}

// pushSeen is the file as last read or written. It is not changed once
// stored.
type pushSeen struct {
	devices map[string]PushDevice
	err     error       // why the file could not be used, or nil
	file    fs.FileInfo // the file that could not be used; nil if there was none to see
}

// OpenPushStore returns the store whose file is at path; now is the clock
// confirmations and pushes are timed by. Nothing is read until it is needed.
func OpenPushStore(path string, now func() time.Time) *PushStore {
	return &PushStore{path: path, now: now}
}

// load reads the file, once it can be. The caller holds s.mu.
func (s *PushStore) load() error {
	if s.data != nil {
		return nil
	}
	// Looked at before the file is read, so that a change made while it is
	// read is taken for one.
	file, _ := os.Stat(s.path)
	data, err := os.ReadFile(s.path)
	var d *pushData
	if err == nil {
		if private := makePrivate(s.path); private != nil {
			err = s.fileError("Nearhost can't stop others reading %s, which holds the push key.", private)
		} else {
			d, err = s.parse(data, nil)
		}
	} else {
		d, err = s.parse(nil, err)
	}
	if err != nil {
		s.seen.Store(&pushSeen{err: err, file: file})
		return err
	}
	s.data = d
	s.seen.Store(&pushSeen{devices: d.Devices})
	return nil
}

// parse is the push file's content, from what reading it gave: data, or err.
// No file holds nothing yet.
func (s *PushStore) parse(data []byte, err error) (*pushData, error) {
	d := &pushData{}
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, s.fileError("Nearhost can't read %s.", err)
	// Unmarshal takes null without an error, so the object is checked for.
	// Its error is left out: it can quote the file, which holds the private
	// key.
	case !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")), json.Unmarshal(data, d) != nil, !d.keysUsable():
		return nil, s.fileError("Nearhost can't understand %s, so it is left as it is.", nil)
	}
	if d.Devices == nil {
		d.Devices = map[string]PushDevice{}
	}
	return d, nil
}

// ReadPush returns what the push file at path holds for each device, by ID,
// and changes nothing, unlike a PushStore, which makes the file private. It
// is for reading while no core runs.
func ReadPush(path string) (map[string]PushDevice, error) {
	data, err := os.ReadFile(path)
	d, err := OpenPushStore(path, nil).parse(data, err)
	if err != nil {
		return nil, err
	}
	return d.Devices, nil
}

// Seen returns what is held for each device, by ID, as last read or written,
// or why the file could not be used; nothing before the file is first read.
// It is for a status asked for every second: it reads no file and waits for
// no lock. Only while the file could not be used does it look whether the
// file has changed since, and then reads it again, so that the problem goes
// once it is put right. The caller must not change what it returns.
func (s *PushStore) Seen() (map[string]PushDevice, error) {
	v := s.seen.Load()
	if v != nil && v.err != nil && changedSince(s.path, v.file) && s.mu.TryLock() {
		_ = s.load() // what it finds is in seen
		s.mu.Unlock()
		v = s.seen.Load()
	}
	if v == nil {
		return nil, nil
	}
	return v.devices, v.err
}

// changedSince reports whether the file at path is not as it was when then
// described it; then is nil if there was no file to describe.
func changedSince(path string, then fs.FileInfo) bool {
	now, err := os.Stat(path)
	if err != nil || then == nil {
		return (err == nil) != (then != nil)
	}
	// Another file in its place can look the same: a backup copied back with
	// its time, or a second change within one tick of a coarse clock.
	return !os.SameFile(now, then) || !now.ModTime().Equal(then.ModTime()) || now.Size() != then.Size() || now.Mode() != then.Mode()
}

// makePrivate takes away others' access to the file at path, which holds the
// private key. On Windows modes mean nothing.
func makePrivate(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0o077 == 0 {
		return err
	}
	return chmod(path, 0o600)
}

// keysUsable says whether the key pair in d can be kept: both keys are there
// and belong together, or neither is and no subscription was made for one. A
// new pair would end every subscription without anyone seeing.
func (d *pushData) keysUsable() bool {
	if d.Public == "" && d.Private == "" {
		for _, device := range d.Devices {
			if device.Sub != nil {
				return false
			}
		}
		return true
	}
	// Both as webpush.GenerateVAPIDKeys writes them, which webpush can sign
	// with and browsers take.
	private, err := base64.RawURLEncoding.DecodeString(d.Private)
	if err != nil {
		return false
	}
	key, err := ecdh.P256().NewPrivateKey(private)
	if err != nil {
		return false
	}
	public, err := base64.RawURLEncoding.DecodeString(d.Public)
	return err == nil && bytes.Equal(public, key.PublicKey().Bytes())
}

// PushFileAdvice is what to do about a push file that can't be used.
const PushFileAdvice = "Repair the file, or delete it: every device then has to turn notifications on again."

// fileError says push.json can't be used; format takes its path. cause may be
// nil.
func (s *PushStore) fileError(format string, cause error) error {
	return report.Errorf(report.NotifyPushFile, format, s.path).Wrap(cause).
		Then(PushFileAdvice)
}

// save writes d and then holds it. A change that could not be saved is not
// made: a key or a subscription that a restart would lose must not be used.
// The caller holds s.mu.
func (s *PushStore) save(d pushData) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	if err := writePrivate(s.path, append(data, '\n')); err != nil {
		return err
	}
	was := s.data
	s.data = &d
	s.seen.Store(&pushSeen{devices: d.Devices})
	if s.onChange != nil && was.differs(&d) {
		s.onChange()
	}
	return nil
}

// put saves device as the one with its ID. The caller holds s.mu and has
// loaded the file.
func (s *PushStore) put(device PushDevice) error {
	d := *s.data
	d.Devices = maps.Clone(d.Devices)
	d.Devices[device.DeviceID] = device
	return s.save(d)
}

// device is what is held for deviceID, sharing nothing with the store. The
// caller holds s.mu and has loaded the file.
func (s *PushStore) device(deviceID string) PushDevice {
	d := s.data.Devices[deviceID]
	d.DeviceID = deviceID
	if d.Sub != nil {
		sub := *d.Sub
		d.Sub = &sub
	}
	d.Settings = d.Settings.clone()
	return d
}

// clone copies v, with empty lists where it has none so that they are [] in
// JSON.
func (v Settings) clone() Settings {
	return Settings{
		Off:   append([]string{}, v.Off...),
		Muted: append([]Mute{}, v.Muted...),
	}
}

// keys returns the key pair, making and saving it the first time. The caller
// holds s.mu.
func (s *PushStore) keys() (public, private string, err error) {
	if err := s.load(); err != nil {
		return "", "", err
	}
	if s.data.Public != "" {
		return s.data.Public, s.data.Private, nil
	}
	d := *s.data
	if d.Private, d.Public, err = webpush.GenerateVAPIDKeys(); err != nil {
		return "", "", fmt.Errorf("make the push keys: %w", err)
	}
	if err := s.save(d); err != nil {
		return "", "", err
	}
	return d.Public, d.Private, nil
}

// Keys returns the pair pushes are signed with, making it on first use. The
// private key is a secret: it must not reach an error or a log.
func (s *PushStore) Keys() (public, private string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys()
}

// PublicKey returns the key a browser subscribes with, making the pair on
// first use.
func (s *PushStore) PublicKey() (string, error) {
	public, _, err := s.Keys()
	return public, err
}

// AdoptKeys takes another core's key pair in place of this one's. Every
// subscription was made for the old pair, so each is dropped, and with it the
// choice to take pushes here anyway; the devices' settings stay. A pair that
// can't be used is refused, and nothing is changed. Its error says nothing of
// the keys.
func (s *PushStore) AdoptKeys(public, private string) error {
	if public == "" || private == "" || !(&pushData{Public: public, Private: private}).keysUsable() {
		return errors.New("the push keys are not a pair that can be used")
	}
	return s.replaceKeys(public, private)
}

// RenewKeys makes a new key pair, and drops what AdoptKeys does.
func (s *PushStore) RenewKeys() error {
	private, public, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		return fmt.Errorf("make the push keys: %w", err)
	}
	return s.replaceKeys(public, private)
}

// replaceKeys saves the pair, with no subscription to the one before it, the
// other core's devices' included.
func (s *PushStore) replaceKeys(public, private string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return err
	}
	d := pushData{Public: public, Private: private, Devices: make(map[string]PushDevice, len(s.data.Devices))}
	for id, device := range s.data.Devices {
		device.unsubscribe()
		device.LastError, device.Anyway = "", false
		d.Devices[id] = device
	}
	return s.save(d)
}

// Subscribe keeps sub as where deviceID takes pushes, made for the current
// key, and counts as the app confirming it. A new endpoint starts without the
// old one's error.
func (s *PushStore) Subscribe(deviceID string, sub Subscription) error {
	return s.subscribe(deviceID, sub, false)
}

// SubscribeAnyway is Subscribe for a device whose user asked for pushes from
// this core though it joined another. That is kept until the keys change.
func (s *PushStore) SubscribeAnyway(deviceID string, sub Subscription) error {
	return s.subscribe(deviceID, sub, true)
}

func (s *PushStore) subscribe(deviceID string, sub Subscription, anyway bool) error {
	if err := checkSubscription(sub); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	public, _, err := s.keys()
	if err != nil {
		return err
	}
	d := s.device(deviceID)
	if d.Sub == nil || d.Sub.Endpoint != sub.Endpoint {
		d.LastError = ""
	}
	d.Sub, d.Key, d.Confirmed, d.Anyway = &sub, public, s.now(), d.Anyway || anyway
	return s.put(d)
}

// change saves the device with deviceID after f has altered it. f returns
// false to leave the file alone.
func (s *PushStore) change(deviceID string, f func(*PushDevice) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return err
	}
	d := s.device(deviceID)
	if !f(&d) {
		return nil
	}
	return s.put(d)
}

// unsubscribe drops the subscription, keeping the device's settings and when
// it last had one.
func (d *PushDevice) unsubscribe() {
	d.Sub, d.Key = nil, ""
}

// Unsubscribe stops pushes to deviceID, keeping its settings. It forgets why
// the last push failed, which no longer matters, and that the device's user
// wanted pushes here anyway, as turning them off takes that back.
func (s *PushStore) Unsubscribe(deviceID string) error {
	return s.change(deviceID, func(d *PushDevice) bool {
		if d.Sub == nil && d.LastError == "" && !d.Anyway {
			return false
		}
		d.unsubscribe()
		d.LastError, d.Anyway = "", false
		return true
	})
}

// Gone drops deviceID's subscription after its push service said endpoint is
// no more, and keeps that as the device's LastError. A subscription made
// since, at another endpoint, is left.
func (s *PushStore) Gone(deviceID, endpoint string) error {
	return s.change(deviceID, func(d *PushDevice) bool {
		if d.Sub == nil || d.Sub.Endpoint != endpoint {
			return false
		}
		d.unsubscribe()
		d.LastError = "The push service ended this device's subscription."
		return true
	})
}

// Result records how a push to endpoint went: err is "" when the push service
// took it. A result for an endpoint the device has since left says nothing
// about it, and is dropped.
func (s *PushStore) Result(deviceID, endpoint string, err string) error {
	return s.change(deviceID, func(d *PushDevice) bool {
		if d.Sub == nil || d.Sub.Endpoint != endpoint {
			return false
		}
		d.LastError = err
		if err == "" {
			d.LastPush = s.now()
		}
		return true
	})
}

// Forget drops everything held for deviceID, which is no longer paired.
func (s *PushStore) Forget(deviceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return err
	}
	if _, ok := s.data.Devices[deviceID]; !ok {
		return nil
	}
	d := *s.data
	d.Devices = maps.Clone(d.Devices)
	delete(d.Devices, deviceID)
	return s.save(d)
}

// Prune forgets every device held that is not among those paired returns, and
// none when that is an error. It calls paired with the store locked, so a
// device that pairs and subscribes meanwhile is not taken for one that is
// not paired; paired must not use the store.
func (s *PushStore) Prune(paired func() ([]string, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return err
	}
	if len(s.data.Devices) == 0 {
		return nil
	}
	ids, err := paired()
	if err != nil {
		return err
	}
	d := *s.data
	d.Devices = maps.Clone(d.Devices)
	maps.DeleteFunc(d.Devices, func(id string, _ PushDevice) bool { return !slices.Contains(ids, id) })
	if len(d.Devices) == len(s.data.Devices) {
		return nil
	}
	return s.save(d)
}

// The most a device's settings may hold, as its app sends them and push.json
// keeps them for every device.
const (
	maxMutes  = 100
	maxSource = 255 // characters of a source's name; a host name has no more
)

// checkSettings refuses, with a notify.invalid error, rows there are not and
// more or longer mutes than a device can need.
func checkSettings(v Settings) error {
	rows := EventRows()
	left := slices.Clone(rows)
	for _, row := range v.Off {
		i := slices.Index(left, row)
		if i < 0 {
			return report.Errorf(report.NotifyInvalid, "The events turned off must be some of %s, each once.", strings.Join(rows, ", "))
		}
		left = slices.Delete(left, i, i+1)
	}
	return checkMutes(v.Muted)
}

// checkMutes is checkSettings for the mutes alone.
func checkMutes(muted []Mute) error {
	if len(muted) > maxMutes {
		return report.Errorf(report.NotifyInvalid, "A device can mute at most %d senders.", maxMutes)
	}
	for _, m := range muted {
		if !m.Source.Kind.known() {
			return report.Errorf(report.NotifyInvalid, "A muted source's kind must be nearhost, machine or token.")
		}
		if utf8.RuneCountInString(m.Source.Name) > maxSource || utf8.RuneCountInString(m.App) > maxName {
			return report.Errorf(report.NotifyInvalid, "A muted source's name can have at most %d characters, and an app's %d.", maxSource, maxName)
		}
	}
	return nil
}

// SetSettings replaces deviceID's choices. They come from its app, so what
// checkSettings refuses is not kept.
func (s *PushStore) SetSettings(deviceID string, v Settings) error {
	if err := checkSettings(v); err != nil {
		return err
	}
	return s.change(deviceID, func(d *PushDevice) bool {
		d.Settings = v.clone()
		return true
	})
}

// Device returns what is held for deviceID. A device that is not held has no
// subscription and no choices. A file that can't be read is an error, so it
// is not taken for a device with nothing muted.
func (s *PushStore) Device(deviceID string) (PushDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return PushDevice{}, err
	}
	return s.device(deviceID), nil
}

// Subscribed returns the devices in paired that take pushes, in that order,
// and after them those of the other core. It forgets no other device: paired
// was read before the store is locked, so one missing from it may have paired
// and subscribed since. Forget and Prune do that.
func (s *PushStore) Subscribed(paired []string) ([]PushDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return nil, err
	}
	var out []PushDevice
	for _, id := range paired {
		if d := s.device(id); d.Sub != nil {
			out = append(out, d)
		}
	}
	return append(out, s.peerDevices()...), nil
}

// The push services of the browsers: Apple, Mozilla and Microsoft give each
// user a host under their domain, Google has one host.
const googlePush = "fcm.googleapis.com"

var pushDomains = []string{".push.apple.com", ".push.services.mozilla.com", ".notify.windows.com"}

// hostName is a DNS name in ASCII, which takes no port and no IPv6 address. It
// is matched before the name is lower-cased: lower-casing turns İ into i, but
// the HTTP client would dial the name as written, which is another domain.
// (?i) is not used, as it also matches ſ and the Kelvin sign.
var hostName = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)

// CheckEndpoint refuses, with a notify.invalid error, an address that is not
// https on a browser's push service, so that the core can't be made to call
// anything else. The error doesn't repeat the address, which is a secret.
func CheckEndpoint(raw string) error {
	if len(raw) <= maxLink {
		u, err := url.Parse(raw)
		if err == nil && u.Scheme == "https" && u.User == nil && hostName.MatchString(u.Host) {
			host := strings.ToLower(u.Host)
			if host == googlePush || slices.ContainsFunc(pushDomains, func(d string) bool { return strings.HasSuffix(host, d) }) {
				return nil
			}
		}
	}
	return report.Errorf(report.NotifyInvalid, "The push address must be an https address on Apple's, Google's, Mozilla's or Microsoft's push service.")
}

// anotherPushService reports whether raw could be the address of a push service
// that CheckEndpoint doesn't know.
func anotherPushService(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= maxLink && u.Scheme == "https" && u.User == nil && hostName.MatchString(u.Host) && CheckEndpoint(raw) != nil
}

// checkSubscription refuses an endpoint CheckEndpoint does, and keys a push
// could not be encrypted with: p256dh must be a point on P-256 and auth 16
// bytes.
func checkSubscription(sub Subscription) error {
	if err := CheckEndpoint(sub.Endpoint); err != nil {
		return err
	}
	point, err := decodeKey(sub.P256dh)
	if err == nil {
		// NewPublicKey takes only the 65-byte uncompressed form.
		_, err = ecdh.P256().NewPublicKey(point)
	}
	if auth, authErr := decodeKey(sub.Auth); err != nil || authErr != nil || len(auth) != 16 {
		return report.Errorf(report.NotifyInvalid, "The push subscription's keys are not valid.")
	}
	return nil
}

// decodeKey decodes a subscription key as webpush does when it sends: base64
// in either alphabet, padded or not.
func decodeKey(key string) ([]byte, error) {
	if rem := len(key) % 4; rem != 0 {
		key += strings.Repeat("=", 4-rem)
	}
	if b, err := base64.StdEncoding.DecodeString(key); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(key)
}
