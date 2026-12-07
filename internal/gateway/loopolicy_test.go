package gateway

import (
	"testing"
	"time"
)

func TestBackoffFor(t *testing.T) {
	cases := []struct {
		name string
		in   ModelStats
		want time.Duration
	}{
		{"never seen starts fast (30s probe)", ModelStats{}, BackoffFast},
		{"quick model (2s p90) fast tier", ModelStats{FirstTokenMs: []int64{2000, 2100, 1900}}, BackoffFast},
		{"middle model (30s p90) middle tier", ModelStats{FirstTokenMs: []int64{30000, 31000, 29000}}, BackoffMiddle},
		{"slow model (50s p90) slow tier", ModelStats{FirstTokenMs: []int64{50000, 51000, 49000}}, BackoffSlow},
		{"very slow capped at slow tier", ModelStats{FirstTokenMs: []int64{600000, 610000}}, BackoffSlow},
		{"single observation", ModelStats{FirstTokenMs: []int64{16000}}, BackoffMiddle},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := BackoffFor(c.in); got != c.want {
				t.Fatalf("BackoffFor = %v, want %v", got, c.want)
			}
		})
	}
}

func TestBackoffFromMax(t *testing.T) {
	cases := []struct {
		name string
		in   ModelStats
		want time.Duration
	}{
		{"no observation: the gear alone stands", ModelStats{}, 0},
		{"max 40s → half 20s floored to fast tier", ModelStats{MaxSeenMs: 40000}, BackoffFast},
		{"max 150s → half 75s", ModelStats{MaxSeenMs: 150000}, 75 * time.Second},
		{"max 600s → capped at slow tier", ModelStats{MaxSeenMs: 600000}, BackoffSlow},
		{"max 100s → half 50s", ModelStats{MaxSeenMs: 100000}, 50 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := BackoffFromMax(c.in); got != c.want {
				t.Fatalf("BackoffFromMax = %v, want %v", got, c.want)
			}
		})
	}
}

func TestNextResetAt(t *testing.T) {
	base := time.Date(2026, 12, 7, 14, 30, 0, 0, time.Local)
	got := NextResetAt(base)
	want := time.Date(2026, 12, 8, 9, 0, 0, 0, time.Local)
	if !got.Equal(want) {
		t.Fatalf("NextResetAt(14:30) = %v, want %v", got, want)
	}
	early := time.Date(2026, 12, 7, 8, 0, 0, 0, time.Local)
	got = NextResetAt(early)
	want = time.Date(2026, 12, 7, 9, 0, 0, 0, time.Local)
	if !got.Equal(want) {
		t.Fatalf("NextResetAt(08:00) = %v, want %v (same day)", got, want)
	}
	exact := time.Date(2026, 12, 7, 9, 0, 0, 0, time.Local)
	got = NextResetAt(exact)
	want = time.Date(2026, 12, 8, 9, 0, 0, 0, time.Local)
	if !got.Equal(want) {
		t.Fatalf("NextResetAt(exactly 09:00) = %v, want %v (next day, not now)", got, want)
	}
}

func TestDecide(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.Local)
	next := NextResetAt(now) // 2026-12-08 09:00
	stats := ModelStats{FirstTokenMs: []int64{20000, 21000, 19000}}

	t.Run("free model rotates on any failure", func(t *testing.T) {
		for _, k := range []FailKind{FailOther, FailQuota, FailCredit, FailPermanent} {
			d := Decide(FailInput{Kind: k, Free: true, Now: now})
			if d.Action != ActRotateTail {
				t.Fatalf("free model %v: action %v, want rotate-tail", k, d.Action)
			}
		}
	})

	t.Run("credited exhaustion holds to the vendor's reset", func(t *testing.T) {
		reset := now.Add(90 * time.Minute)
		d := Decide(FailInput{Kind: FailQuota, ResetAt: reset, NextReset: next, Now: now})
		if d.Action != ActHold || !d.Until.Equal(reset) {
			t.Fatalf("hold = %v/%v, want hold until %v", d.Action, d.Until, reset)
		}
	})

	t.Run("credited exhaustion without a vendor word holds to next 09:00", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailCredit, NextReset: next, Now: now})
		if d.Action != ActHold || !d.Until.Equal(next) {
			t.Fatalf("hold = %v/%v, want hold until %v", d.Action, d.Until, next)
		}
	})

	t.Run("credited exhaustion with nothing at all holds 24h", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailQuota, Now: now})
		want := now.Add(24 * time.Hour)
		if d.Action != ActHold || !d.Until.Equal(want) {
			t.Fatalf("hold = %v/%v, want hold until %v", d.Action, d.Until, want)
		}
	})

	t.Run("stale reset in the past falls back to 24h", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailQuota, ResetAt: now.Add(-time.Hour), NextReset: time.Time{}, Now: now})
		want := now.Add(24 * time.Hour)
		if d.Action != ActHold || !d.Until.Equal(want) {
			t.Fatalf("past reset: hold = %v/%v, want %v", d.Action, d.Until, want)
		}
	})

	t.Run("first transient failure retries the same after the model's pace", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailOther, WindowFails: 1, Stats: stats, Now: now})
		if d.Action != ActRetrySame {
			t.Fatalf("action %v, want retry-same", d.Action)
		}
		// stats p90 ≈ 20.9s → middle tier 60s
		if d.Wait != BackoffMiddle {
			t.Fatalf("wait %v, want %v", d.Wait, BackoffMiddle)
		}
	})

	t.Run("second failure in the 60s window rotates to the tail", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailOther, WindowFails: 2, Stats: stats, Now: now})
		if d.Action != ActRotateTail {
			t.Fatalf("action %v, want rotate-tail", d.Action)
		}
	})

	t.Run("third failure in the window still rotates (never drops)", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailOther, WindowFails: 5, Stats: stats, Now: now})
		if d.Action != ActRotateTail {
			t.Fatalf("action %v, want rotate-tail", d.Action)
		}
	})

	t.Run("a vendor's Retry-After longer than the tier is waited", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailOther, WindowFails: 1, RetryAfter: 75 * time.Second, Stats: stats, Now: now})
		if d.Action != ActRetrySame || d.Wait != 75*time.Second {
			t.Fatalf("retry-after: %v wait %v, want 75s", d.Action, d.Wait)
		}
	})

	t.Run("Retry-After is capped at twice the ceiling", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailOther, WindowFails: 1, RetryAfter: 10 * time.Minute, Stats: stats, Now: now})
		if d.Wait != BackoffSlow*2 {
			t.Fatalf("wait %v, want %v", d.Wait, BackoffSlow*2)
		}
	})

	t.Run("slow model's own max raises the tier", func(t *testing.T) {
		slow := ModelStats{FirstTokenMs: []int64{10000}, MaxSeenMs: 200000} // half=100s → capped 90s
		d := Decide(FailInput{Kind: FailOther, WindowFails: 1, Stats: slow, Now: now})
		if d.Wait != BackoffSlow {
			t.Fatalf("wait %v, want %v", d.Wait, BackoffSlow)
		}
	})

	t.Run("auth gone is held a day, not dropped", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailAuth, Now: now})
		if d.Action != ActHold || !d.Until.Equal(now.Add(24*time.Hour)) {
			t.Fatalf("auth: %v/%v", d.Action, d.Until)
		}
	})

	t.Run("permanent refusal rotates at once even when credited", func(t *testing.T) {
		d := Decide(FailInput{Kind: FailPermanent, WindowFails: 1, Stats: stats, Now: now})
		if d.Action != ActRotateTail {
			t.Fatalf("permanent: action %v, want rotate-tail", d.Action)
		}
	})
}

func TestModelStatsNote(t *testing.T) {
	var s ModelStats
	s.Note(1000)
	s.Note(0)      // ignored
	s.Note(-5)     // ignored
	if len(s.FirstTokenMs) != 1 || s.MaxSeenMs != 1000 {
		t.Fatalf("note filtered: %+v", s)
	}
	for i := 0; i < statsKeep+10; i++ {
		s.Note(int64(100 + i))
	}
	if len(s.FirstTokenMs) != statsKeep {
		t.Fatalf("kept %d observations, want %d", len(s.FirstTokenMs), statsKeep)
	}
	// the oldest fell off: the values ran 100..141, the window keeps the
	// last statsKeep of them, so it starts at 100+(42-32)=110
	if s.FirstTokenMs[0] != 110 {
		t.Fatalf("oldest kept %d, want 110", s.FirstTokenMs[0])
	}
	if s.MaxSeenMs != 1000 {
		t.Fatalf("max %d, want 1000 (the very first note is still the max)", s.MaxSeenMs)
	}
}

func TestModelStatsP90(t *testing.T) {
	var s ModelStats
	if p := s.p90(); p != 0 {
		t.Fatalf("empty p90 = %v, want 0", p)
	}
	s.Note(100)
	if p := s.p90(); p != 100*time.Millisecond {
		t.Fatalf("p90 of one = %v, want 100ms", p)
	}
	for _, ms := range []int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100} {
		s.Note(ms)
	}
	// n=11 (with the 100 noted first): ceil(0.9*11)=10th of the sorted
	// list [10,20,…,100,100] = 100
	if p := s.p90(); p != 100*time.Millisecond {
		t.Fatalf("p90 = %v, want 100ms", p)
	}
}

func TestFailWindow(t *testing.T) {
	w := NewFailWindow()
	if n := w.Count("seat-a"); n != 0 {
		t.Fatalf("fresh window: %d", n)
	}
	w.Note("seat-a")
	if n := w.Count("seat-a"); n != 1 {
		t.Fatalf("after one note: %d, want 1", n)
	}
	w.Note("seat-a")
	if n := w.Count("seat-a"); n != 2 {
		t.Fatalf("second in a row: %d, want 2", n)
	}
	// a different seat is its own count
	if n := w.Count("seat-b"); n != 0 {
		t.Fatalf("other seat: %d, want 0", n)
	}
	// a long pause does not age a failure out: the request's walk is the
	// window, so a 90s retry's second failure still rotates
	w2 := NewFailWindow()
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.Local)
	step := 0
	w2.clock = func() time.Time { step++; return base.Add(time.Duration(step-1) * time.Second) }
	w2.Note("s")
	step += 90
	w2.Note("s")
	if n := w2.Count("s"); n != 2 {
		t.Fatalf("90s apart: %d, want 2 (consecutive, not clock-windowed)", n)
	}
	// Reset drops the seat's history (it answered, or was rotated to the
	// tail and starts its queue turn over)
	w.Note("seat-b")
	w.Reset("seat-b")
	if n := w.Count("seat-b"); n != 0 {
		t.Fatalf("after reset: %d, want 0", n)
	}
	w.Reset("seat-a")
	if n := w.Count("seat-a"); n != 0 {
		t.Fatalf("reset seat-a: %d, want 0", n)
	}
	// a nil window counts nothing and drops nothing (the loop keeps one
	// only for a never-stop group)
	var nilWin *FailWindow
	nilWin.Note("s")
	if n := nilWin.Count("s"); n != 0 {
		t.Fatalf("nil window counted: %d", n)
	}
	nilWin.Reset("s")
}

func TestLoopPolicyInstall(t *testing.T) {
	// nil by default in a fresh binary? Tests share the process: install,
	// check, then restore.
	prev := LoopPolicyFor()
	InstallLoopPolicy(nil)
	if LoopPolicyFor() != nil {
		t.Fatal("nil install not seen")
	}
	p := &LoopPolicy{NeverGroup: func(g LoopGroup) bool { return g.NeverStop }}
	InstallLoopPolicy(p)
	if LoopPolicyFor() != p {
		t.Fatal("install not seen")
	}
	if !NeverRunning(LoopGroup{NeverStop: true}) || NeverRunning(LoopGroup{}) {
		t.Fatal("NeverRunning wrong")
	}
	InstallLoopPolicy(prev)
}

func TestActionString(t *testing.T) {
	cases := map[Action]string{
		ActDefault:    "default",
		ActRetrySame:  "retry-same",
		ActRotateTail: "rotate-tail",
		ActHold:       "hold",
		Action(99):    "default",
	}
	for a, want := range cases {
		if got := a.String(); got != want {
			t.Fatalf("Action(%d).String() = %q, want %q", int(a), got, want)
		}
	}
}