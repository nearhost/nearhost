package control

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"
)

// RetryAfter is err, which the API answers with a Retry-After header: how
// long until the same request may pass, such as an account's lock on
// passwords ending. It reads and unwraps as err.
func RetryAfter(err error, wait time.Duration) error {
	if err == nil {
		return nil
	}
	return &retryLater{err: err, wait: wait}
}

// RetryAfterOf is the wait RetryAfter gave err, or one it wraps.
func RetryAfterOf(err error) (time.Duration, bool) {
	var r *retryLater
	if errors.As(err, &r) {
		return r.wait, true
	}
	return 0, false
}

type retryLater struct {
	err  error
	wait time.Duration
}

func (e *retryLater) Error() string { return e.err.Error() }
func (e *retryLater) Unwrap() error { return e.err }

// setRetryAfter sets Retry-After on w when err says when to try again: whole
// seconds, rounded up, at least one.
func setRetryAfter(w http.ResponseWriter, err error) {
	wait, ok := RetryAfterOf(err)
	if !ok {
		return
	}
	secs := max(int(math.Ceil(wait.Seconds())), 1)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
}
