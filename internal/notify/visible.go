package notify

import "time"

const (
	// visibleFor is how long an app that said it is visible is believed.
	visibleFor = 45 * time.Second
	// showWithin is how long a visible app has to say it showed a
	// notification. A phone that locked a moment ago still looks visible, so
	// one that says nothing is pushed to.
	showWithin = 3 * time.Second
)

// wait names the time given to one device to show one notification.
type wait struct{ device, id string }

// SetVisible says whether the app on the device is open and in view. An app
// that stays so says it again within visibleFor. One that is hidden no longer
// has time to show anything: what it was given is pushed at once.
func (s *Service) SetVisible(deviceID string, visible bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.o.Now()
	for id, seen := range s.visible {
		if now.Sub(seen) > visibleFor {
			delete(s.visible, id)
		}
	}
	if visible {
		s.visible[deviceID] = now
		return
	}
	delete(s.visible, deviceID)
	for w := range s.waits {
		if w.device == deviceID {
			s.endWait(w, false)
		}
	}
}

// Shown says that the app on the device showed the notification with id. It
// counts only while the device is given time to, so not after a push.
func (s *Service) Shown(deviceID, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endWait(wait{deviceID, id}, true)
}

// endWait ends w, if it hasn't ended, telling it whether the notification was
// shown. The caller holds s.mu.
func (s *Service) endWait(w wait, shown bool) {
	if ch, ok := s.waits[w]; ok {
		delete(s.waits, w)
		ch <- shown // it has room, and w can't be ended twice
	}
}

// expectShown starts a wait for the device to show the notification with id.
// It returns nil when the app there is not visible.
func (s *Service) expectShown(deviceID, id string) chan bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen, ok := s.visible[deviceID]
	if !ok || s.o.Now().Sub(seen) > visibleFor {
		return nil
	}
	ch := make(chan bool, 1)
	s.waits[wait{deviceID, id}] = ch
	return ch
}

// wasShown gives t showWithin to show the notification with id, and reports
// whether it did.
func (s *Service) wasShown(t target, id string) bool {
	select {
	case shown := <-t.shown:
		return shown
	case <-time.After(showWithin):
	case <-s.ctx.Done():
	}
	s.mu.Lock()
	s.endWait(wait{t.device.DeviceID, id}, false)
	s.mu.Unlock()
	return <-t.shown // true if it was shown just before the wait ended
}
