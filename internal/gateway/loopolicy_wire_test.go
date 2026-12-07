package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
)

// neverStopTestGroup is a group of one model under the never-stop rules.
func neverStopTestGroup(t *testing.T, serve http.Handler) {
	t.Helper()
	up := httptest.NewServer(serve)
	t.Cleanup(up.Close)
	if err := provider.Save(provider.Provider{ID: "ns", Name: "NS", Key: "k", Models: []string{"x"}, Chat: up.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	if err := provider.SaveGroup(provider.Group{ID: "ns", Name: "NS", Members: []string{"ns/x"}, Routing: provider.Ordered, NeverStop: true}); err != nil {
		t.Fatal(err)
	}
}

// A never-stop group never hands the agent a walk's error: a failed member
// is retried in place and rotated to the tail while the agent is there,
// and the handler returns only when the agent goes away. The error is held
// back, not written.
func TestNeverStopRetriesUntilTheAgentGoesAway(t *testing.T) {
	fresh(t)
	var tries atomic.Int64
	neverStopTestGroup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tries.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":{"message":"boom"}}`)
	}))
	InstallLoopPolicy(&LoopPolicy{
		NeverGroup: func(g LoopGroup) bool { return g.NeverStop },
		Decide: func(in FailInput) Decision {
			if in.WindowFails == 1 {
				return Decision{Action: ActRetrySame, Wait: time.Millisecond}
			}
			return Decision{Action: ActRotateTail, Wait: time.Millisecond}
		},
	})
	t.Cleanup(func() { InstallLoopPolicy(nil) })
	s := New()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"group/ns","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(rec, req)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for tries.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if tries.Load() < 3 {
		cancel()
		<-done
		t.Fatalf("the walk stopped after %d tries; the agent must be the only exit", tries.Load())
	}
	// nothing of the failures reached the agent while the loop went on
	if rec.Body.Len() != 0 {
		t.Fatalf("a held error reached the agent: %s", rec.Body.String())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not return after the agent went away")
	}
}

// Every member held for its allowance is waited for, not turned into an
// error: once the hold is due, the walk starts over and asks it again.
func TestNeverStopWaitsOutAHoldAndWalksAgain(t *testing.T) {
	fresh(t)
	var tries atomic.Int64
	neverStopTestGroup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tries.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"out of allowance"}}`)
	}))
	var holdUntil atomic.Int64
	InstallLoopPolicy(&LoopPolicy{
		NeverGroup: func(g LoopGroup) bool { return g.NeverStop },
		Decide: func(in FailInput) Decision {
			until := in.Now.Add(500 * time.Millisecond)
			holdUntil.Store(until.UnixNano())
			return Decision{Action: ActHold, Until: until}
		},
		Held: func(seat string, now time.Time) (time.Time, string, bool) {
			ns := holdUntil.Load()
			if ns == 0 {
				return time.Time{}, "", false
			}
			until := time.Unix(0, ns)
			if !until.After(now) {
				return time.Time{}, "", false
			}
			return until, "allowance", true
		},
	})
	t.Cleanup(func() { InstallLoopPolicy(nil) })
	s := New()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"group/ns","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(rec, req)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for tries.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if tries.Load() < 2 {
		cancel()
		<-done
		t.Fatalf("a held walk did not start over: %d tries", tries.Load())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("the held error reached the agent: %s", rec.Body.String())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not return after the agent went away")
	}
}

// neverWriter lets a reply that started through, holds an error back, and
// drops the held one when the walk starts over.
func TestNeverWriterHoldsAnErrorOnly(t *testing.T) {
	rec := httptest.NewRecorder()
	w := newNeverWriter(rec)
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, "hello")
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" || !w.sent {
		t.Fatalf("a started reply did not pass through: %d %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	w = newNeverWriter(rec)
	w.WriteHeader(http.StatusBadGateway)
	io.WriteString(w, "upstream said no")
	if rec.Body.Len() != 0 || !w.held || w.status != http.StatusBadGateway {
		t.Fatalf("an error was not held: %d %q held=%v", rec.Code, rec.Body.String(), w.held)
	}
	w.reset()
	if w.held || w.status != 0 {
		t.Fatalf("reset left an error held: %+v", w)
	}
	if w.Unwrap() != rec {
		t.Fatal("Unwrap doesn't reach the real writer")
	}
	if _, _, err := w.Hijack(); err == nil {
		t.Fatal("a recorder was hijacked")
	}
	if err := w.Push("/x", nil); err == nil {
		t.Fatal("a recorder was pushed to")
	}
	w.Flush() // a recorder's flush is a no-op, and must not panic
}

// neverRestartWait waits for the first hold due, in the policy's gears
// otherwise, and never past the 90s ceiling.
func TestNeverRestartWait(t *testing.T) {
	InstallLoopPolicy(nil)
	cands := []candidate{{p: provider.Provider{ID: "ns", Key: "k"}, model: "x"}}
	if w := neverRestartWait(cands, time.Now()); w != BackoffFast {
		t.Fatalf("with no policy: %v, want %v", w, BackoffFast)
	}

	now := time.Now()
	until := now.Add(10 * time.Minute)
	InstallLoopPolicy(&LoopPolicy{Held: func(seat string, at time.Time) (time.Time, string, bool) {
		return until, "allowance", true
	}})
	t.Cleanup(func() { InstallLoopPolicy(nil) })
	if w := neverRestartWait(cands, now); w != BackoffSlow {
		t.Fatalf("a far hold: %v, want the %v ceiling", w, BackoffSlow)
	}

	// no hold: the member's own pace, 30s until it is learned
	InstallLoopPolicy(&LoopPolicy{Stats: func(seat string) ModelStats {
		return ModelStats{FirstTokenMs: []int64{20000}}
	}})
	if w := neverRestartWait(cands, time.Now()); w != BackoffMiddle {
		t.Fatalf("a 20s model: %v, want %v", w, BackoffMiddle)
	}

	// an empty walk still waits a gear, never zero
	InstallLoopPolicy(&LoopPolicy{})
	if w := neverRestartWait(nil, time.Now()); w != BackoffFast {
		t.Fatalf("an empty walk: %v, want %v", w, BackoffFast)
	}
}

// neverKind maps each class of failure magpie reads onto the policy's
// coarse kinds, and a refusal waiting can't mend onto the permanent one.
func TestNeverKind(t *testing.T) {
	cases := []struct {
		name string
		code int
		body string
		fail string
		kind FailKind
	}{
		{"quota", 429, `{"error":{"message":"Daily request allowance exhausted."}}`, failQuota, FailQuota},
		{"credit", 429, carriedQuotaBody, failCredit, FailCredit},
		{"verify", 401, `{"error":{"code":403,"message":"verify","details":[{"reason":"VALIDATION_REQUIRED","metadata":{"validation_link":"https://accounts.google.com/x"}}]}}`, failVerify, FailAuth},
		{"restricted", 403, `{"error":{"message":"` + provider.WBRestrictedHint + `"}}`, failRestricted, FailAuth},
		{"prompt refusal", 400, `{"error":{"message":"unapproved channel"}}`, failOther, FailPermanent},
		{"protection refusal", 403, `{"error":{"message":"response protection is unavailable"}}`, failOther, FailPermanent},
		{"shape refusal", 400, `{"error":{"message":"Unknown parameter: 'x'."}}`, failOther, FailPermanent},
		{"image size refusal", 400, `{"error":{"message":"Image size exceeds 2 MiB"}}`, failOther, FailPermanent},
		{"transient", 500, `{"error":{"message":"boom"}}`, failOther, FailOther},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := failure(c.code, []byte(c.body)); got != c.fail {
				t.Fatalf("failure = %s, want %s: the case tests it through this class", got, c.fail)
			}
			if got := neverKind(c.code, []byte(c.body)); got != c.kind {
				t.Fatalf("neverKind = %v, want %v", got, c.kind)
			}
		})
	}
}

// neverResetAt reads the vendor's word for when the allowance renews, from
// its Retry-After or its body, and zero when it names neither.
func TestNeverResetAt(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := http.Header{}
	h.Set("Retry-After", "90")
	if got := neverResetAt(h, nil, now); !got.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("Retry-After: %v, want %v", got, now.Add(90*time.Second))
	}
	body := []byte(`{"error":{"resets_in_seconds":120}}`)
	if got := neverResetAt(http.Header{}, body, now); !got.Equal(now.Add(120 * time.Second)) {
		t.Fatalf("body reset: %v, want %v", got, now.Add(120*time.Second))
	}
	if got := neverResetAt(http.Header{}, []byte(`{"error":{"message":"no reset here"}}`), now); !got.IsZero() {
		t.Fatalf("no reset named: %v, want zero", got)
	}
}

// neverHeld asks the installed policy, and without one (or without its
// Held) nothing is held.
func TestNeverHeld(t *testing.T) {
	c := candidate{p: provider.Provider{ID: "ns", Key: "k"}, model: "x"}
	InstallLoopPolicy(nil)
	t.Cleanup(func() { InstallLoopPolicy(nil) })
	if _, _, held := neverHeld(c); held {
		t.Fatal("no policy holds a candidate")
	}
	InstallLoopPolicy(&LoopPolicy{})
	if _, _, held := neverHeld(c); held {
		t.Fatal("a policy without Held holds nothing")
	}
	until := time.Now().Add(time.Hour)
	InstallLoopPolicy(&LoopPolicy{Held: func(seat string, now time.Time) (time.Time, string, bool) {
		if seat != c.restID() {
			t.Errorf("Held asked for %q, want %q", seat, c.restID())
		}
		return until, "allowance", true
	}})
	got, why, held := neverHeld(c)
	if !held || !got.Equal(until) || why != "allowance" {
		t.Fatalf("held: %v %q %v", held, why, got)
	}
}

// neverDecide hands the policy everything the failed try says: the coarse
// kind, its free mark, the consecutive failures (counted before it is
// weighed), the vendor's Retry-After and reset, the model's pace and the
// fallback renewal; and without a policy it says so.
func TestNeverDecide(t *testing.T) {
	c := candidate{p: provider.Provider{ID: "ns", Key: "k"}, model: "x"}
	hw := &holdWriter{status: 429, header: http.Header{}}
	hw.header.Set("Retry-After", "45")
	hw.held.WriteString(`{"error":{"message":"Daily request allowance exhausted.","resets_in_seconds":120}}`)
	now := time.Now()
	win := NewFailWindow()

	InstallLoopPolicy(nil)
	t.Cleanup(func() { InstallLoopPolicy(nil) })
	if _, ok := neverDecide(c, hw, win, now); ok {
		t.Fatal("no policy decided")
	}
	InstallLoopPolicy(&LoopPolicy{})
	if _, ok := neverDecide(c, hw, win, now); ok {
		t.Fatal("a policy without Decide decided")
	}
	if n := win.Count(c.restID()); n != 0 {
		t.Fatalf("a refusal noted the window: %d", n)
	}

	var got FailInput
	var noted FailKind
	decided := 0
	InstallLoopPolicy(&LoopPolicy{
		Decide: func(in FailInput) Decision {
			got = in
			decided++
			return Decision{Action: ActRetrySame, Wait: time.Second}
		},
		Free:        func(seat string) bool { return true },
		Stats:       func(seat string) ModelStats { return ModelStats{MaxSeenMs: 50000} },
		NoteFailure: func(seat string, kind FailKind) { noted = kind },
	})
	d, ok := neverDecide(c, hw, win, now)
	if !ok || d.Action != ActRetrySame || decided != 1 {
		t.Fatalf("decision: %+v, ok=%v, decided=%d", d, ok, decided)
	}
	if got.Seat != c.restID() || got.Kind != FailQuota || !got.Free || got.WindowFails != 1 {
		t.Fatalf("input: %+v", got)
	}
	if got.RetryAfter != 45*time.Second || !got.ResetAt.Equal(now.Add(45*time.Second)) {
		t.Fatalf("waits: retry-after %v, reset %v", got.RetryAfter, got.ResetAt)
	}
	if got.Stats.MaxSeenMs != 50000 || !got.NextReset.Equal(NextResetAt(now)) {
		t.Fatalf("stats or reset: %+v", got)
	}
	if noted != FailQuota {
		t.Fatalf("failure not noted: %v", noted)
	}
	if _, ok := neverDecide(c, hw, win, now); !ok || win.Count(c.restID()) != 2 {
		t.Fatalf("second failure not counted: %d", win.Count(c.restID()))
	}

	// a policy with only Decide: Free, Stats and NoteFailure are nil
	got = FailInput{}
	win = NewFailWindow()
	InstallLoopPolicy(&LoopPolicy{Decide: func(in FailInput) Decision { got = in; return Decision{Action: ActRotateTail} }})
	d, ok = neverDecide(c, hw, win, now)
	if !ok || d.Action != ActRotateTail || got.Free || got.Stats.MaxSeenMs != 0 || got.WindowFails != 1 {
		t.Fatalf("bare policy: decision %+v, input %+v, ok=%v", d, got, ok)
	}
}

// fakeNeverWriter is a writer that can flush, hijack and push, to see
// neverWriter's pass-through and its refusals while an error is held.
type fakeNeverWriter struct {
	*httptest.ResponseRecorder
	flushes, hijacks, pushes int
}

func (f *fakeNeverWriter) Flush() { f.flushes++ }

func (f *fakeNeverWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	f.hijacks++
	return nil, nil, nil
}

func (f *fakeNeverWriter) Push(string, *http.PushOptions) error { f.pushes++; return nil }

// neverWriter passes a reply's status, words, flush, hijack and push
// through, and holds an error back until the walk starts over.
func TestNeverWriterPassesAndHolds(t *testing.T) {
	rec := &fakeNeverWriter{ResponseRecorder: httptest.NewRecorder()}
	w := newNeverWriter(rec)
	// a write with no status line: the reply starts as it would
	if _, err := w.Write([]byte("direct")); err != nil || !w.sent || rec.Body.String() != "direct" {
		t.Fatalf("direct write: %v sent=%v body=%q", err, w.sent, rec.Body.String())
	}
	w.Flush()
	if rec.flushes != 1 {
		t.Fatalf("flush did not pass through: %d", rec.flushes)
	}
	if _, _, err := w.Hijack(); err != nil || rec.hijacks != 1 {
		t.Fatalf("hijack did not pass through: %v %d", err, rec.hijacks)
	}
	if err := w.Push("/x", nil); err != nil || rec.pushes != 1 {
		t.Fatalf("push did not pass through: %v %d", err, rec.pushes)
	}
	// once the reply started, a later status goes out as it is (a stream's
	// error), not held
	w.WriteHeader(http.StatusBadGateway)
	if w.held {
		t.Fatal("a status after the reply started was held")
	}
	w.WriteHeader(http.StatusOK) // a late status, as the real writer takes it

	// an error before any words: held, with its body, and not sent
	rec = &fakeNeverWriter{ResponseRecorder: httptest.NewRecorder()}
	w = newNeverWriter(rec)
	w.WriteHeader(http.StatusBadGateway)
	if _, err := w.Write([]byte("upstream said no")); err != nil {
		t.Fatal(err)
	}
	if !w.held || w.status != http.StatusBadGateway || rec.Body.Len() != 0 {
		t.Fatalf("error not held: held=%v status=%d body=%q", w.held, w.status, rec.Body.String())
	}
	w.Flush()
	if rec.flushes != 0 {
		t.Fatal("a held error was flushed to the agent")
	}
	if _, _, err := w.Hijack(); !errors.Is(err, http.ErrNotSupported) || rec.hijacks != 0 {
		t.Fatalf("a held error was hijacked: %v %d", err, rec.hijacks)
	}
	if err := w.Push("/x", nil); !errors.Is(err, http.ErrNotSupported) || rec.pushes != 0 {
		t.Fatalf("a held error was pushed: %v %d", err, rec.pushes)
	}
	w.reset()
	if w.held || w.status != 0 {
		t.Fatalf("reset left an error held: %+v", w)
	}
	w.Flush()
	if rec.flushes != 1 {
		t.Fatalf("flush after reset: %d", rec.flushes)
	}
	if w.Unwrap() != rec {
		t.Fatal("Unwrap doesn't reach the real writer")
	}
}

// A writer that can't flush, hijack or push says so, as the real one would.
func TestNeverWriterWithoutExtras(t *testing.T) {
	w := newNeverWriter(httptest.NewRecorder())
	w.Flush() // no-op
	if _, _, err := w.Hijack(); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("hijack: %v", err)
	}
	if err := w.Push("/x", nil); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("push: %v", err)
	}
}

// neverRestartWait clamps a wait to at least a second and at most the
// slowest gear, and a hold already due isn't a hold.
func TestNeverRestartWaitClamps(t *testing.T) {
	cands := []candidate{{p: provider.Provider{ID: "ns", Key: "k"}, model: "x"}}
	now := time.Now()
	InstallLoopPolicy(&LoopPolicy{Held: func(seat string, at time.Time) (time.Time, string, bool) {
		return now.Add(200 * time.Millisecond), "allowance", true
	}})
	t.Cleanup(func() { InstallLoopPolicy(nil) })
	if w := neverRestartWait(cands, now); w != time.Second {
		t.Fatalf("a brief hold: %v, want 1s", w)
	}
	InstallLoopPolicy(&LoopPolicy{
		Held: func(seat string, at time.Time) (time.Time, string, bool) {
			return now.Add(-time.Minute), "allowance", true
		},
		Stats: func(seat string) ModelStats { return ModelStats{FirstTokenMs: []int64{50000}} },
	})
	if w := neverRestartWait(cands, now); w != BackoffSlow {
		t.Fatalf("a due hold fell back to the pace: %v, want %v", w, BackoffSlow)
	}
}

// A rotated member's next turn waits its own pace: a queue (here of one)
// that fails fast doesn't hammer the vendor.
func TestNeverStopPacesARotatedMember(t *testing.T) {
	fresh(t)
	var mu sync.Mutex
	var at []time.Time
	neverStopTestGroup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		at = append(at, time.Now())
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":{"message":"boom"}}`)
	}))
	InstallLoopPolicy(&LoopPolicy{
		NeverGroup: func(g LoopGroup) bool { return g.NeverStop },
		Decide:     func(in FailInput) Decision { return Decision{Action: ActRotateTail, Wait: 200 * time.Millisecond} },
	})
	t.Cleanup(func() { InstallLoopPolicy(nil) })
	s := New()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"group/ns","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(rec, req)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(at)
		mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(at) < 2 {
		t.Fatalf("the walk didn't come back to the paced member: %d tries", len(at))
	}
	if gap := at[1].Sub(at[0]); gap < 150*time.Millisecond {
		t.Fatalf("the rotated member was asked again after %v, not its 200ms pace", gap)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("a held error reached the agent: %s", rec.Body.String())
	}
}

// The pace's sleep ends with the agent: a cancel during it returns the
// handler at once, with nothing sent.
func TestNeverStopPacedWaitEndsWithTheAgent(t *testing.T) {
	fresh(t)
	var tries atomic.Int64
	neverStopTestGroup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tries.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":{"message":"boom"}}`)
	}))
	InstallLoopPolicy(&LoopPolicy{
		NeverGroup: func(g LoopGroup) bool { return g.NeverStop },
		Decide:     func(in FailInput) Decision { return Decision{Action: ActRotateTail, Wait: time.Hour} },
	})
	t.Cleanup(func() { InstallLoopPolicy(nil) })
	s := New()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"group/ns","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(rec, req)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for tries.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if tries.Load() < 1 {
		cancel()
		<-done
		t.Fatal("the first try never ran")
	}
	time.Sleep(20 * time.Millisecond) // into the pace's sleep
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the paced sleep outlived the agent")
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("a held error reached the agent: %s", rec.Body.String())
	}
}
