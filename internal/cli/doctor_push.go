package cli

import (
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// pushFiles are the paths of the files notifications are kept in that doctor
// reads.
type pushFiles struct{ push, tokens, devices, link string }

// systemPushFiles are the files in the data directory.
func systemPushFiles() (files pushFiles, err error) {
	if files.push, err = config.PushPath(); err != nil {
		return files, err
	}
	if files.tokens, err = config.NotifyTokensPath(); err != nil {
		return files, err
	}
	if files.devices, err = config.DevicesPath(); err != nil {
		return files, err
	}
	files.link, err = config.LinkPath()
	return files, err
}

// checkPush reports how notifications reach the paired devices, and whether
// senders' tokens can be checked. A running core says how pushes go; status
// is asked only of one that answered. With none running the files are read,
// and left as they are. cfg may be nil.
func checkPush(b doctorBackend, cfg *config.Config, answered bool, status func() (control.Status, error)) []check {
	var files pushFiles
	haveFiles := false
	if b.pushFiles != nil {
		f, err := b.pushFiles()
		files, haveFiles = f, err == nil // the config check says there is no home
	}
	var push *control.PushStatus
	var networked, linked bool
	var checks []check
	switch {
	case answered:
		st, err := status()
		if err != nil {
			checks = append(checks, problem("Push", levelWarn, report.DoctorNotChecked,
				"not checked: "+printable(err.Error()), "run `nearhost doctor` again"))
		}
		push, networked = st.Push, st.Network != nil && st.Network.On
		linked = st.Link != nil && st.Link.Linked
	case haveFiles:
		records, err := notify.ReadPush(files.push)
		push = pushStatusOf(records, err, devicesAt(files.devices).List)
		networked = cfg == nil || cfg.NetworkOn() // unread, it can't be said to be off
		_, linked, _ = link.Read(files.link)      // the link has rows of its own
	}
	checks = append(checks, pushRows(push, networked)...)
	if haveFiles {
		var err error
		if linked {
			// The other core is told of every device here, subscribed or not.
			_, err = devicesAt(files.devices).List()
		} else if push == nil && len(checks) == 0 {
			// Nobody uses push, or who is paired couldn't be read, by this process
			// or by the core.
			err = unknownDevices(files)
		}
		if err != nil {
			checks = append(checks, problem("Push", levelWarn, report.DoctorNotChecked,
				"not checked: "+printable(err.Error()), "correct the file, then run `nearhost doctor` again"))
		}
	}
	// The core says nothing of the token file: senders on the network just
	// get a 401. So it is read here, core or no core.
	if haveFiles {
		if _, err := notify.OpenTokens(files.tokens, time.Now).List(); err != nil {
			checks = append(checks, problem("Token file", levelFail, codeOf(err, report.NotifyTokenFile),
				printable(err.Error()), notify.TokenFileAdvice))
		}
	}
	return checks
}

// unknownDevices is why it can't be said whose the subscriptions in the files
// are, or nil when it can, or when there are none.
func unknownDevices(files pushFiles) error {
	records, err := notify.ReadPush(files.push)
	if err != nil {
		return nil // the push file has a row of its own
	}
	for _, d := range records {
		if devicePushOf(d) != nil {
			_, err := devicesAt(files.devices).List()
			return err
		}
	}
	return nil
}

// pushStatusOf is how pushes to the paired devices go, from what the push
// file holds or err, why it can't be used; nil when there is nothing to say.
// paired lists the devices, and is asked only when the file holds any.
func pushStatusOf(records map[string]notify.PushDevice, err error, paired func() ([]devices.Device, error)) *control.PushStatus {
	if err != nil {
		return &control.PushStatus{Problem: err.Error(), Devices: []control.DevicePush{}}
	}
	if len(records) == 0 {
		return nil
	}
	list, err := paired()
	if err != nil {
		return nil // no device can be named, or signs in
	}
	st := &control.PushStatus{}
	for _, d := range list {
		if p := devicePushOf(records[d.ID]); p != nil {
			p.Name = d.Name
			st.Devices = append(st.Devices, *p)
		}
	}
	if st.Devices == nil {
		return nil
	}
	return st
}

// pushRows are doctor's rows for push, on a core that is networked or not.
// Push is optional, so a device that takes none, and lost no subscription,
// has no row.
func pushRows(push *control.PushStatus, networked bool) []check {
	if push == nil {
		return nil
	}
	if push.Problem != "" {
		return []check{problem("Push file", levelFail, report.NotifyPushFile, printable(push.Problem), notify.PushFileAdvice)}
	}
	var rows []check
	subscribed := false
	for _, d := range push.Devices {
		if !d.Subscribed && d.LastError == "" {
			continue
		}
		subscribed = subscribed || d.Subscribed
		rows = append(rows, pushRow(d))
	}
	if subscribed && !networked {
		off := problem("Push", levelWarn, report.NotifyPushOff, "networked mode is off, so no device is pushed to",
			"turn on networked mode with a network section in the config: see "+networkDocs)
		rows = append([]check{off}, rows...)
	}
	return rows
}

// pushRow is the row of one device. A push that failed after the last one
// accepted leaves its LastError, which an accepted one clears, and so does a
// new subscription.
func pushRow(d control.DevicePush) check {
	device := printable(d.Name)
	name := "Push to " + device
	// "Accepted" is all that is known: a push service can accept a push that
	// no device gets.
	detail := "confirmed " + ago(time.Since(d.Confirmed))
	if !d.LastPush.IsZero() {
		detail += ", last push accepted " + ago(time.Since(d.LastPush))
	}
	if d.LastError == "" {
		if d.LastPush.IsZero() {
			detail += ", no push accepted yet"
		}
		return check{name: name, detail: detail}
	}
	fix := "open the Nearhost app on " + device
	if d.Subscribed {
		fix += ". This warning clears with the next push that is accepted"
	} else {
		fix += " and turn notifications on again"
	}
	return problem(name, levelWarn, report.NotifyPushFailed, detail+", latest push failed: "+printable(d.LastError), fix)
}
