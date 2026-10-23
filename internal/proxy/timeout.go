package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// errUpstreamTimeout is matched (via errors.Is) by every timeout the proxy
// imposes on an upstream, so callers can tell "we gave up" from "it failed".
var errUpstreamTimeout = errors.New("upstream timeout")

// upstreamTimeout reports which limit fired.
type upstreamTimeout struct {
	kind  string // "idle" or "total"
	after time.Duration
}

func (e *upstreamTimeout) Error() string {
	return fmt.Sprintf("upstream %s timeout after %s", e.kind, e.after)
}

func (e *upstreamTimeout) Unwrap() error { return errUpstreamTimeout }

// attempt bounds one upstream exchange with the proxy's own deadlines, on top of
// the client's context.
//
// Without them a stalled upstream is waited on forever: the request holds its
// concurrency slot, and with MAX_CONCURRENT set a handful of stalls freeze the
// proxy. Two limits apply:
//
//   - idle: the longest silence tolerated between bytes from the upstream. It
//     resets on every read, so a slow but live stream is never cut.
//   - total: a hard cap on the whole exchange, headers and body.
//
// The idle clock covers the wait for response headers only when the caller arms
// it up front (streaming requests). A non-streaming generation legitimately
// sends nothing until it is complete, so there only the total cap can bound the
// wait, and the idle clock starts once headers arrive.
type attempt struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	idle   time.Duration
	timer  *time.Timer
	stop   context.CancelFunc // releases the total deadline; nil without one
}

// newAttempt derives an attempt context from parent. armIdle starts the idle
// clock immediately (before headers); otherwise call arm once headers arrive.
func newAttempt(parent context.Context, idle, total time.Duration, armIdle bool) *attempt {
	ctx, cancel := context.WithCancelCause(parent)
	a := &attempt{ctx: ctx, cancel: cancel, idle: idle}
	if total > 0 {
		a.ctx, a.stop = context.WithTimeoutCause(ctx, total, &upstreamTimeout{kind: "total", after: total})
	}
	if armIdle {
		a.arm()
	}
	return a
}

// arm starts or restarts the idle clock. Reads happen on one goroutine, so arm
// is never called concurrently with itself; the timer callback only cancels.
func (a *attempt) arm() {
	if a.idle <= 0 {
		return
	}
	if a.timer == nil {
		a.timer = time.AfterFunc(a.idle, func() {
			a.cancel(&upstreamTimeout{kind: "idle", after: a.idle})
		})
		return
	}
	a.timer.Reset(a.idle)
}

// done releases the attempt's timers and context. Safe to call more than once.
func (a *attempt) done() {
	if a.timer != nil {
		a.timer.Stop()
	}
	if a.stop != nil {
		a.stop()
	}
	a.cancel(context.Canceled)
}

// timedOut returns the proxy timeout that ended the attempt, or nil when it
// ended any other way (success, client cancel, transport error).
func (a *attempt) timedOut() *upstreamTimeout {
	var t *upstreamTimeout
	if errors.As(context.Cause(a.ctx), &t) {
		return t
	}
	return nil
}

// watchedBody keeps an attempt's idle clock running while the response body is
// read, and turns the bare "context canceled" a fired timeout produces into an
// error that says which limit fired.
type watchedBody struct {
	io.ReadCloser
	a         *attempt
	onTimeout func(*upstreamTimeout)
	reported  bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.a.arm()
	}
	if err != nil && err != io.EOF {
		if t := b.a.timedOut(); t != nil {
			if !b.reported {
				b.reported = true
				b.onTimeout(t)
			}
			return n, t
		}
	}
	return n, err
}

func (b *watchedBody) Close() error {
	err := b.ReadCloser.Close()
	b.a.done()
	return err
}
