// Never-stop loop: the serve loop's side of the wiring (loopolicy.go is
// the policy's pure core). Two helpers the loop calls:
//
//	neverHeld   — is this candidate held until its allowance renews?
//	neverDecide — what does the policy say about this failed try?
//
// Both consult the installed LoopPolicy (plugins/neverstop installs one);
// a nil policy is magpie's own rules, which the loop reaches for first
// (NeverRunning).
package gateway

import (
	"bufio"
	"net"
	"net/http"
	"time"
)

// neverKind maps a failure magpie classified onto the policy's coarse
// kinds: the policy decides on allowance-exhausted, sign-in gone, a
// refusal the request meets again, and everything else transient.
func neverKind(code int, body []byte) FailKind {
	switch failure(code, body) {
	case failQuota:
		return FailQuota
	case failCredit:
		return FailCredit
	case failAuth, failVerify, failRestricted:
		return FailAuth
	}
	// a content-safety refusal, a model the account's plan doesn't take,
	// a shape the vendor can't read: waiting the same candidate won't
	// change what the vendor said of the request
	if promptRefused(code, body) || protectionRefused(code, body) || shapeRefused(code, body) || imageSizeLimitRefused(code, body) {
		return FailPermanent
	}
	return FailOther
}

// neverResetAt reads a vendor's renewal word for an exhausted allowance:
// its Retry-After, or the reset its body names. Zero when neither does.
// (The plugin's detector and the creditLadder carry the rest.)
func neverResetAt(header http.Header, body []byte, now time.Time) time.Time {
	if d := retryAfter(header, now); d > 0 {
		return now.Add(d)
	}
	if w := resetsAt(body, now); w > 0 {
		return now.Add(w)
	}
	return time.Time{}
}

// neverHeld is the candidate's hold if the policy holds one standing.
func neverHeld(c candidate) (time.Time, string, bool) {
	p := LoopPolicyFor()
	if p == nil || p.Held == nil {
		return time.Time{}, "", false
	}
	return p.Held(c.restID(), time.Now())
}

// neverDecide is the policy's answer for a failed try, with everything it
// asks of it filled from the try. ok is false when no policy is installed
// (magpie's own rules take the failure back).
func neverDecide(c candidate, hw *holdWriter, win *FailWindow, now time.Time) (Decision, bool) {
	p := LoopPolicyFor()
	if p == nil || p.Decide == nil {
		return Decision{}, false
	}
	seat := c.restID()
	// this failure counts before it is weighed: the second in a row
	// rotates the candidate to the tail, whichever side of a retry's
	// wait it fell on
	win.Note(seat)
	in := FailInput{
		Seat:        seat,
		Kind:        neverKind(hw.code(), hw.errBody()),
		Free:        p.Free != nil && p.Free(seat),
		WindowFails: win.Count(seat),
		RetryAfter:  retryAfter(hw.header, now),
		ResetAt:     neverResetAt(hw.header, hw.errBody(), now),
		Stats:       modelStatsOf(p, seat),
		Now:         now,
		NextReset:   NextResetAt(now),
	}
	if p.NoteFailure != nil {
		p.NoteFailure(seat, in.Kind)
	}
	return p.Decide(in), true
}

// modelStatsOf is the seat's pace, the policy's backoff gear.
func modelStatsOf(p *LoopPolicy, seat string) ModelStats {
	if p.Stats == nil {
		return ModelStats{}
	}
	return p.Stats(seat)
}

// winOfAttempt keeps the request's window beside the seat for the trace
// and the logs; the loop's own FailWindow is the counter.
func winOfAttempt(win *FailWindow, _ string) *FailWindow { return win }

// neverWriter holds a walk's error back from the agent: the never-stop
// loop's only exit is the agent going away, so an error response is not
// written until the loop has decided it can't try again — and then it is
// replaced by a restart, not sent. A reply that starts (its 200 and its
// headers) passes straight through: once the agent has words, a failure
// is its stream's error, not a status another try can take back.
type neverWriter struct {
	http.ResponseWriter
	status int
	held   bool // an error response, not written out yet
	sent   bool // the reply's headers went out (a success started)
}

// newNeverWriter wraps w for a never-stop walk.
func newNeverWriter(w http.ResponseWriter) *neverWriter {
	return &neverWriter{ResponseWriter: w}
}

func (w *neverWriter) WriteHeader(code int) {
	if w.sent || !w.held && code < 400 {
		w.sent = true
		w.ResponseWriter.WriteHeader(code)
		return
	}
	// an error: held back for the loop, its body kept beside it
	w.held, w.status = true, code
}

func (w *neverWriter) Write(p []byte) (int, error) {
	if w.held {
		// the error's body, kept with the status: the loop's restart
		// throws it away, as nothing of it reached the agent
		return len(p), nil
	}
	if !w.sent {
		w.sent = true
	}
	return w.ResponseWriter.Write(p)
}

// reset drops a held error, the walk starting over.
func (w *neverWriter) reset() {
	w.held, w.status = false, 0
}

// Flush passes a started reply's flush through; a held error has nothing
// to flush to the agent.
func (w *neverWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok && !w.held {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the real writer.
func (w *neverWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack passes a started reply's hijack through (Codex's websocket),
// never a held error's.
func (w *neverWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok && !w.held {
		return h.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

// Push passes an HTTP/2 push through, as the real writer would.
func (w *neverWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok && !w.held {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

// neverRestartWait is how long a walk that ended in a held error waits
// before it starts over: until the first member held for its allowance is
// due, in the policy's own 30/60/90s gears otherwise, and never longer
// than the ceiling — the walk comes back to it, and the plugin's probe
// lifts a hold the moment the allowance answers.
func neverRestartWait(cands []candidate, now time.Time) time.Duration {
	p := LoopPolicyFor()
	if p == nil {
		return BackoffFast
	}
	var earliest time.Time
	for _, c := range cands {
		if until, _, held := neverHeld(c); held && until.After(now) {
			if earliest.IsZero() || until.Before(earliest) {
				earliest = until
			}
		}
	}
	if !earliest.IsZero() {
		w := earliest.Sub(now)
		if w > BackoffSlow {
			w = BackoffSlow
		}
		if w < time.Second {
			w = time.Second
		}
		return w
	}
	if len(cands) > 0 {
		st := modelStatsOf(p, cands[0].restID())
		// the two gears are 30/60/90s themselves: the longer argues
		return max(BackoffFor(st), BackoffFromMax(st))
	}
	return BackoffFast
}