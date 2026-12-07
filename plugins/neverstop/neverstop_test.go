package neverstop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

func TestSettingsRead(t *testing.T) {
	base := defaults
	base.read(map[string]any{})
	if base != defaults {
		t.Fatalf("empty config changed defaults: %+v", base)
	}
	s := defaults
	s.read(map[string]any{"allGroups": true, "creditProbeHours": float64(6), "freeDetectDays": float64(14)})
	if !s.AllGroups || s.CreditProbeHours != 6 || s.FreeDetectDays != 14 {
		t.Fatalf("config not read: %+v", s)
	}
	// a YAML-shaped int (not float64) still parses through the JSON round trip
	s2 := defaults
	b, _ := json.Marshal(map[string]any{"creditProbeHours": 12, "freeDetectDays": 30})
	var m map[string]any
	json.Unmarshal(b, &m)
	s2.read(m)
	if s2.CreditProbeHours != 12 || s2.FreeDetectDays != 30 {
		t.Fatalf("int-shaped config not read: %+v", s2)
	}
	// a zero probe period keeps the default (never probes every 0 hours)
	s3 := defaults
	s3.read(map[string]any{"creditProbeHours": float64(0)})
	if s3.CreditProbeHours != 1 {
		t.Fatalf("zero probe period not defaulted: %+v", s3)
	}
}

func TestProviderOf(t *testing.T) {
	cases := map[string]string{
		"nvidia#key@user/gpt":          "nvidia",
		"nvidia#542582912e/org/model":  "nvidia",
		"nvidia#key@user/org/model":    "nvidia",
		"trae/trails":                  "trae",
		"bare":                         "bare",
	}
	for in, want := range cases {
		if got := providerOf(in); got != want {
			t.Fatalf("providerOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestModelOf(t *testing.T) {
	cases := map[string]string{
		"nvidia#key@user/gpt-6":          "gpt-6",
		"nvidia#542582912e/minimaxai/mm": "minimaxai/mm",
		"trae/kimi-k3":                   "kimi-k3",
		"bare":                           "bare",
	}
	for in, want := range cases {
		if got := modelOf(in); got != want {
			t.Fatalf("modelOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStateHoldHeld(t *testing.T) {
	st := newState(filepath.Join(t.TempDir(), "state.json"))
	now := time.Now()
	if _, _, held := st.held("nvidia#k@u/m", now); held {
		t.Fatal("empty state holds nothing")
	}
	st.hold("nvidia#k@u/m", now.Add(time.Hour), "allowance exhausted")
	until, why, held := st.held("nvidia#k@u/m", now)
	if !held || !until.Equal(now.Add(time.Hour)) || why != "allowance exhausted" {
		t.Fatalf("hold not seen: %v %q %v", held, why, until)
	}
	// a hold in the past stands no more
	if _, _, held := st.held("nvidia#k@u/m", now.Add(2*time.Hour)); held {
		t.Fatal("expired hold still held")
	}
	st.lift("nvidia#k@u/m")
	if _, _, held := st.held("nvidia#k@u/m", now); held {
		t.Fatal("lifted hold still held")
	}
}

func TestStateStatsAndDetector(t *testing.T) {
	st := newState("")
	st.noteSuccess("nvidia#k@u/m", 4200)
	st.noteSuccess("nvidia#k@u/m", 4600)
	if s := st.statsOf("nvidia#k@u/m"); len(s.FirstTokenMs) != 2 {
		t.Fatalf("stats not noted: %+v", s)
	}
	// a clean run started for the provider; an allowance failure resets it
	pid := providerOf("nvidia#k@u/m")
	if d := st.dets[pid]; d == nil || d.Asked != 2 {
		t.Fatalf("detector not fed: %+v", d)
	}
	st.noteFailure("nvidia#k@u/m", gateway.FailQuota)
	if d := st.dets[pid]; d == nil || d.Asked != 0 && !d.CleanSince.IsZero() {
		t.Fatalf("allowance failure did not reset the clean run: %+v", d)
	}
	// a transient failure leaves the detector alone
	st.noteSuccess("nvidia#k@u/m", 1000)
	st.noteFailure("nvidia#k@u/m", gateway.FailOther)
	if d := st.dets[pid]; d.Asked != 1 {
		t.Fatalf("transient failure disturbed the detector: %+v", d)
	}
}

func TestStateFreeOf(t *testing.T) {
	st := newState("")
	// a provider magpie itself marks AlwaysFree needs provider.Find; with no
	// providers.json there is none, so the plugin's own mark is all there is
	st.free["nvidia"] = true
	if !st.freeOf("nvidia#k@u/m") {
		t.Fatal("auto mark not seen")
	}
	if st.freeOf("trae/trails") {
		t.Fatal("unmarked provider reads free")
	}
	if !st.isFreeProvider("nvidia") || st.isFreeProvider("trae") {
		t.Fatal("isFreeProvider wrong")
	}
}

func TestStateSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st := newState(path)
	now := time.Now()
	st.hold("nvidia#k@u/m", now.Add(time.Hour), "allowance exhausted")
	st.free["kado"] = true
	st.dets["kado"] = &detector{Asked: 3}
	st.noteSuccess("trae/trails", 8000)
	st.save()

	back := newState(path)
	back.load()
	if _, why, held := back.held("nvidia#k@u/m", now); !held || why != "allowance exhausted" {
		t.Fatalf("hold not restored: %v %q", held, why)
	}
	if !back.free["kado"] {
		t.Fatal("free mark not restored")
	}
	if back.dets["kado"] == nil || back.dets["kado"].Asked != 3 {
		t.Fatal("detector not restored")
	}
	if s := back.statsOf("trae/trails"); len(s.FirstTokenMs) != 1 {
		t.Fatal("stats not restored")
	}
	// a file that isn't JSON starts fresh, and saving to no path is a no-op
	os.WriteFile(path, []byte("not json"), 0o600)
	broken := newState(path)
	broken.load()
	if len(broken.free) != 0 {
		t.Fatal("broken file read as state")
	}
	newState("").save() // must not panic
}

func TestInUse(t *testing.T) {
	// with no providers.json there is nothing in use; the count is of the
	// groups that ask for never-stop
	n, err := inUse()
	if err != nil {
		t.Fatalf("inUse error: %v", err)
	}
	if n != 0 {
		t.Fatalf("inUse = %d, want 0 (no groups in the sandbox)", n)
	}
}

// gatewayFailQuotoaliases keep the test's kinds next to the real ones.
const (
	gatewayFailQuota = iota + 1
	gatewayFailOther
)