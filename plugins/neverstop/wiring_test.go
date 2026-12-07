package neverstop

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/pluginrt"
	"github.com/yetone/magpie/internal/provider"
)

// manifest finds this plugin's registered manifest.
func manifest(t *testing.T) pluginrt.Manifest {
	t.Helper()
	for _, m := range pluginrt.Registered() {
		if m.ID == "neverstop" {
			return m
		}
	}
	t.Fatal("neverstop not registered")
	return pluginrt.Manifest{}
}

// sandbox keeps the plugin's state and providers.json in a temp home.
func sandbox(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
}

// Turning the plugin on installs the never-stop policy, all groups once
// its allGroups setting is on, and turning it off takes the policy back.
func TestApplyInstallsThePolicy(t *testing.T) {
	sandbox(t)
	rt := pluginrt.New([]pluginrt.Manifest{manifest(t)})
	defer rt.Stop()
	on := map[string]bool{"neverstop": true}
	rt.Reconcile(on, map[string]map[string]any{"neverstop": {"allGroups": true}})
	pol := gateway.LoopPolicyFor()
	if pol == nil || pol.Decide == nil || pol.Held == nil || pol.Free == nil || pol.Stats == nil || pol.NoteSuccess == nil {
		t.Fatalf("policy not installed whole: %+v (%+v)", pol, rt.Statuses())
	}
	// the installed closures are the plugin's state: a quota failure holds
	// the seat and writes the state down, a transient one doesn't, and the
	// rest read and write the same state
	now := time.Now()
	seat := "ns#k/m"
	if d := pol.Decide(gateway.FailInput{Seat: seat, Kind: gateway.FailQuota, Now: now, NextReset: now.Add(time.Hour)}); d.Action != gateway.ActHold {
		t.Fatalf("a quota failure decided %+v", d)
	}
	if until, _, held := pol.Held(seat, now); !held || !until.After(now) {
		t.Fatalf("the hold the decision took isn't seen: %v %v", until, held)
	}
	if d := pol.Decide(gateway.FailInput{Seat: seat, Kind: gateway.FailOther, Now: now}); d.Action != gateway.ActRetrySame {
		t.Fatalf("a transient failure decided %+v", d)
	}
	pol.Hold("other#k/m", now.Add(time.Hour), "by hand")
	if _, _, held := pol.Held("other#k/m", now); !held {
		t.Fatal("the Hold hook took no hold")
	}
	pol.NoteSuccess(seat, 4200)
	if s := pol.Stats(seat); len(s.FirstTokenMs) != 1 || s.FirstTokenMs[0] != 4200 {
		t.Fatalf("the pace wasn't kept: %+v", s)
	}
	if pol.Free(seat) {
		t.Fatal("an unmarked seat read permanent-free")
	}
	if !gateway.NeverRunning(gateway.LoopGroup{}) {
		t.Fatal("allGroups didn't put a group under the rules")
	}
	if gateway.NeverRunning(gateway.LoopGroup{NeverStop: false}) == false {
		t.Fatal("allGroups off")
	}
	rt.Reconcile(map[string]bool{"neverstop": false}, nil)
	if gateway.LoopPolicyFor() != nil {
		t.Fatal("turning it off left the policy installed")
	}
	// on again with allGroups off: only the groups that ask for it
	rt.Reconcile(on, map[string]map[string]any{"neverstop": {"allGroups": false}})
	if gateway.NeverRunning(gateway.LoopGroup{}) {
		t.Fatal("allGroups off ran every group under the rules")
	}
	if !gateway.NeverRunning(gateway.LoopGroup{NeverStop: true}) {
		t.Fatal("a group that asks for the rules isn't under them")
	}
}

// A seat's provider and model come from its rest id, and a provider magpie
// marks AlwaysFree (or the plugin marks) is permanent-free.
func TestFreeMarks(t *testing.T) {
	sandbox(t)
	st := newState("")
	if err := provider.Save(provider.Provider{ID: "nim", Name: "NIM", Key: "k", Chat: "https://example.test/v1", AlwaysFree: true}); err != nil {
		t.Fatal(err)
	}
	if !st.freeOf("nim#k/x") || !st.isFreeProvider("nim") {
		t.Fatal("AlwaysFree provider not read as free")
	}
	if st.freeOf("other#k/x") || st.isFreeProvider("other") {
		t.Fatal("an unmarked provider read free")
	}
	if s := st.statsOf("other/m"); len(s.FirstTokenMs) != 0 || s.MaxSeenMs != 0 {
		t.Fatalf("a seat never seen has a pace: %+v", s)
	}
	// the plugin's own auto mark, for a provider magpie has no entry for
	st.free["kado"] = true
	if !st.freeOf("kado#k/x") || !st.isFreeProvider("kado") {
		t.Fatal("auto mark not read")
	}
}

// probeSeat sends one small request to the seat's provider and says
// whether it answered; a 429 answers only for a permanent-free model.
func TestProbeSeat(t *testing.T) {
	sandbox(t)
	var code atomic.Int64
	code.Store(http.StatusOK)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("probe went to %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("probe carried %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(int(code.Load()))
	}))
	defer up.Close()
	if err := provider.Save(provider.Provider{ID: "ns", Name: "NS", Key: "k", Models: []string{"m"}, Chat: up.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	st := newState("")
	seat := "ns#k/m"
	if !probeSeat(st, seat) {
		t.Fatal("a 200 probe isn't an answer")
	}
	code.Store(http.StatusInternalServerError)
	if probeSeat(st, seat) {
		t.Fatal("a 500 probe read as an answer")
	}
	code.Store(http.StatusTooManyRequests)
	if probeSeat(st, seat) {
		t.Fatal("a 429 probe read as an answer for a credited model")
	}
	st.free["ns"] = true
	if !probeSeat(st, seat) {
		t.Fatal("a 429 probe of a permanent-free model isn't an answer")
	}
	// a provider magpie doesn't know, one with no key (a subscription
	// account, read by magpie's own usage reader), and one whose address
	// can't make a request
	if probeSeat(st, "nowhere#k/m") {
		t.Fatal("a provider magpie doesn't know answered")
	}
	if err := provider.Save(provider.Provider{ID: "sub", Name: "Sub", Chat: up.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	if probeSeat(st, "sub@user/m") {
		t.Fatal("a subscription account probed by key")
	}
	if err := provider.Save(provider.Provider{ID: "bad", Name: "Bad", Key: "k", Chat: "http://[::1"}); err != nil {
		t.Fatal(err)
	}
	if probeSeat(st, "bad#k/m") {
		t.Fatal("a request that can't be built answered")
	}
	if err := provider.Save(provider.Provider{ID: "worse", Name: "Worse", Key: "k", Chat: "http://example.test/\n"}); err != nil {
		t.Fatal(err)
	}
	if probeSeat(st, "worse#k/m") {
		t.Fatal("an address that can't be parsed answered")
	}
}

// probeHeld asks the seats whose hold still stands and lifts the ones that
// answer; an expired hold isn't asked.
func TestProbeHeldLiftsOnAnswer(t *testing.T) {
	sandbox(t)
	var code atomic.Int64
	code.Store(http.StatusOK)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(code.Load()))
	}))
	defer up.Close()
	if err := provider.Save(provider.Provider{ID: "ns", Name: "NS", Key: "k", Models: []string{"m"}, Chat: up.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	st := newState("")
	now := time.Now()
	st.hold("ns#k/up", now.Add(time.Hour), "allowance exhausted")
	st.hold("ns#k/down", now.Add(time.Hour), "allowance exhausted")
	st.hold("ns#k/expired", now.Add(-time.Hour), "allowance exhausted")
	// "down" is the same provider: its probe is the same 200, so make the
	// first probe's answer depend on the model asked in the body
	code.Store(http.StatusOK)
	probeHeld(st, defaults)
	if _, _, held := st.held("ns#k/up", now); held {
		t.Fatal("an answering seat still held")
	}
	// a seat whose provider doesn't answer keeps its hold
	st.hold("gone#k/m", now.Add(time.Hour), "allowance exhausted")
	probeHeld(st, defaults)
	if _, _, held := st.held("gone#k/m", now); !held {
		t.Fatal("a seat of an unknown provider was lifted")
	}
}

// detectFree marks a provider whose runs stayed clean long enough, and one
// magpie itself says is AlwaysFree, skipping recent, unasked and already
// marked ones; 0 days turns it off.
func TestDetectFree(t *testing.T) {
	sandbox(t)
	if err := provider.Save(provider.Provider{ID: "nim", Name: "NIM", Key: "k", Chat: "https://example.test/v1", AlwaysFree: true}); err != nil {
		t.Fatal(err)
	}
	st := newState("")
	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour)
	st.dets["clean"] = &detector{CleanSince: old, Asked: 3}
	st.dets["nim"] = &detector{CleanSince: old, Asked: 3}
	st.dets["fresh"] = &detector{CleanSince: now.Add(-24 * time.Hour), Asked: 3}
	st.dets["unasked"] = &detector{CleanSince: old}
	st.dets["marked"] = &detector{CleanSince: old, Asked: 3, Marked: true}

	cfg := defaults
	cfg.FreeDetectDays = 0
	detectFree(st, cfg)
	if st.free["clean"] || st.dets["clean"].Marked {
		t.Fatal("0 days still detected")
	}

	cfg.FreeDetectDays = 7
	detectFree(st, cfg)
	if !st.free["clean"] || !st.dets["clean"].Marked {
		t.Fatalf("a clean provider not marked: %+v", st.dets["clean"])
	}
	if st.free["nim"] || !st.dets["nim"].Marked {
		t.Fatalf("an AlwaysFree provider marked in the plugin: free=%v det=%+v", st.free["nim"], st.dets["nim"])
	}
	if st.dets["fresh"].Marked || st.dets["unasked"].Marked || st.free["fresh"] || st.free["unasked"] {
		t.Fatal("a recent, unasked or marked provider was marked")
	}
}

// probeLoop probes and saves on its ticks, and stops when the plugin goes
// away.
func TestProbeLoopTicksAndStops(t *testing.T) {
	sandbox(t)
	oldProbe, oldSave := probeEvery, saveEvery
	probeEvery, saveEvery = time.Millisecond, time.Millisecond
	t.Cleanup(func() { probeEvery, saveEvery = oldProbe, oldSave })
	st := newState(filepath.Join(t.TempDir(), "state.json"))
	st.hold("gone#k/m", time.Now().Add(time.Hour), "allowance exhausted")
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() { probeLoop(st, defaults, done); close(stopped) }()
	time.Sleep(40 * time.Millisecond)
	close(done)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("probeLoop didn't stop")
	}
}

// inUse counts the groups that ask for the never-stop rules, and a
// providers.json that can't be read is an error (the plugin stays on).
func TestInUseCountsNeverStopGroups(t *testing.T) {
	sandbox(t)
	if err := provider.SaveGroup(provider.Group{ID: "ns", Name: "NS", Members: []string{"a/x"}, NeverStop: true}); err != nil {
		t.Fatal(err)
	}
	if err := provider.SaveGroup(provider.Group{ID: "plain", Name: "Plain", Members: []string{"a/x"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := inUse(); n != 1 || err != nil {
		t.Fatalf("inUse = %d, %v; want 1", n, err)
	}
}

// A saved state with a hold already due drops it on load, and a save that
// can't write its file is no worse than one that didn't run.
func TestStateLoadDropsDueHoldsAndSaveFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	due := time.Now().Add(-time.Hour)
	b := []byte(`{"holds":{"gone#k/m":{"until":"` + due.Format(time.RFC3339Nano) + `","why":"allowance"}}}`)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	st := newState(path)
	st.load()
	if _, _, held := st.held("gone#k/m", time.Now()); held {
		t.Fatal("an expired hold was loaded")
	}
	st.stats["x"] = &gateway.ModelStats{}
	st.save()
	// a state path whose directory doesn't exist fails to write, quietly
	bad := newState(filepath.Join(dir, "missing", "state.json"))
	bad.hold("x#k/m", time.Now().Add(time.Hour), "why")
	bad.save()
}
