// Package neverstop is the "永不间断路由组" plugin: the never-stop loop
// rules for routing groups that ask for them (a group's NeverStop, or
// every group once this plugin's all-groups setting is on).
//
// 业务逻辑（用户令 2026-12-07，详见 docs/design/2026-12-07-never-stop.md）：
//
//   - 两类模型：
//       ① 永久免费（provider.AlwaysFree 用户指定 / 本插件自动探测打标）：
//          NVIDIA NIM、kado 一类永远免费——出错即队尾轮转，换一个继续，
//          绝不为它挂起、绝不为它 rest；
//       ② 有积分/套餐：额度内出错继续轮流重试，把可用额度用完；60s 窗口
//          内连续失败 2 次排到队尾等自然轮回；额度耗尽挂起至恢复点
//          （厂商词解析 / 次日 09:00 / +24h），后台每小时探测，恢复即继续。
//   - 动态退避：30s/60s/90s 三挡，按每个模型真实会话首 token 时间定档；
//     模型最慢观测值反向收敛为退避上限（见 gateway.BackoffFromMax）。
//   - 永不放弃：所有失败路径只有"重试/轮转/挂起等恢复"三种动作；循环唯一
//     出口是客户端断开——`passing()` 的 lastRetries/rateRetries、patience
//     的 replanRounds、groupBudget 三层"耗尽即放弃"在 never-stop 组上不生效。
//   - 7×24：后台 goroutine 每 creditProbeHours 探测被挂起的额度、每
//     freeDetectDays 之外的例行 tick 做永久免费自动探测（长期干净运行 →
//     提议打标），hold/检测状态落盘，重启不丢。
//
// 接线：Apply 安装 gateway.LoopPolicy（gateway.InstallLoopPolicy），serve
// 循环对 never-stop 组的每个失败 try 调用它。策略的纯函数核心与单测在
// internal/gateway/loopolicy.go。
package neverstop

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/pluginrt"
	"github.com/yetone/magpie/internal/provider"
)

// Settings are the plugin's settings, at their defaults.
type Settings struct {
	// AllGroups runs every group under the never-stop rules, not only the
	// ones whose NeverStop is set.
	AllGroups bool `json:"allGroups" title:"Every group never stops" description:"Run the never-stop loop rules on every routing group, not only the groups that ask for it (NeverStop)"`
	// CreditProbeHours is how often a held allowance is probed again: the
	// user's "积分探测后台默默 1 小时请求一次".
	CreditProbeHours int `json:"creditProbeHours" title:"Allowance probe every" description:"Hours between silent probes of an exhausted allowance, so a group renews the moment it can" enum:"1,2,6,12,24" min:"1" max:"24"`
	// FreeDetectDays is how long a provider must run clean (no allowance
	// failure, no money failure) before its models are proposed as
	// permanent-free. 0 turns the detector off.
	FreeDetectDays int `json:"freeDetectDays" title:"Free detection after" description:"Days of clean running before a provider's models are marked permanent-free automatically; 0 turns the detector off" enum:"0,3,7,14,30" min:"0" max:"30"`
}

// defaults are the settings a fresh install gets.
var defaults = Settings{CreditProbeHours: 1, FreeDetectDays: 7}

func init() {
	pluginrt.Register(pluginrt.Manifest{
		ID: "neverstop", API: "^1", Requires: []string{"providers", "gateway"},
		Name: "Never-stop routing", Sub: "路由组永不间断：失败轮转队尾、额度耗尽等恢复、永久免费模型 7×24; routing groups that never give up",
		Opens:     "groups",
		One:       "1 never-stop group", Many: "{n} never-stop groups",
		InUse:     inUse,
		Settings:  defaults,
		Apply:     apply,
	})
}

// inUse counts the groups running under the never-stop rules.
func inUse() (int, error) {
	n := 0
	for _, g := range provider.Groups() {
		if g.NeverStop {
			n++
		}
	}
	return n, nil
}

// read takes the plugin's settings out of the composed config (a JSON
// round trip keeps a YAML int a float64; the schema validated the values).
// A key the config doesn't hold leaves the default standing, so an empty
// config keeps FreeDetectDays on its default while a plugins.yml that
// sets 0 turns the detector off.
func (s *Settings) read(m map[string]any) {
	if _, ok := m["allGroups"]; ok {
		s.AllGroups, _ = m["allGroups"].(bool)
	}
	if v, ok := m["creditProbeHours"]; ok {
		if n, ok := v.(float64); ok && n > 0 {
			s.CreditProbeHours = int(n)
		}
	}
	if v, ok := m["freeDetectDays"]; ok {
		if n, ok := v.(float64); ok {
			s.FreeDetectDays = int(n)
		}
	}
}

// holdRec is a seat held until its allowance renews.
type holdRec struct {
	Until time.Time `json:"until"`
	Why   string    `json:"why"`
}

// detector is a provider's clean-run evidence for the permanent-free mark.
type detector struct {
	CleanSince time.Time `json:"cleanSince"` // when it last failed for allowance or money
	Asked      int       `json:"asked"`      // probes seen while clean
	Marked     bool      `json:"marked"`     // proposed as permanent-free
}

// saved is what survives a restart.
type saved struct {
	Free  map[string]bool             `json:"free,omitempty"`  // provider id → permanent-free (auto)
	Dets  map[string]*detector        `json:"dets,omitempty"`  // provider id → clean-run detector
	Holds map[string]holdRec          `json:"holds,omitempty"` // seat → hold until it renews
	Stats map[string][]int64          `json:"stats,omitempty"` // seat → last first-token ms (statsKeep)
}

// state is the plugin's memory.
type state struct {
	mu    sync.Mutex
	cfg   Settings
	free  map[string]bool
	dets  map[string]*detector
	holds map[string]holdRec
	stats map[string]*gateway.ModelStats
	path  string // where state is kept between restarts
}

func newState(path string) *state {
	return &state{
		free:  map[string]bool{},
		dets:  map[string]*detector{},
		holds: map[string]holdRec{},
		stats: map[string]*gateway.ModelStats{},
		path:  path,
	}
}

// load reads the saved state; a file that can't be read starts fresh.
func (s *state) load() {
	b, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var v saved
	if json.Unmarshal(b, &v) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, on := range v.Free {
		s.free[k] = on
	}
	for k, d := range v.Dets {
		s.dets[k] = d
	}
	for k, h := range v.Holds {
		if h.Until.After(time.Now()) {
			s.holds[k] = h
		}
	}
	for k, ms := range v.Stats {
		st := &gateway.ModelStats{}
		for _, m := range ms {
			st.Note(m)
		}
		s.stats[k] = st
	}
}

// save writes the state atomically (rename over), best effort.
func (s *state) save() {
	if s.path == "" {
		return
	}
	s.mu.Lock()
	v := saved{Free: s.free, Dets: s.dets, Holds: map[string]holdRec{}, Stats: map[string][]int64{}}
	for k, h := range s.holds {
		if h.Until.After(time.Now()) {
			v.Holds[k] = h
		}
	}
	for k, st := range s.stats {
		if len(st.FirstTokenMs) > 0 {
			v.Stats[k] = append([]int64(nil), st.FirstTokenMs...)
		}
	}
	s.mu.Unlock()
	b, _ := json.Marshal(v) // the state's types all marshal
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, s.path)
	}
}

// hold marks seat held until t.
func (s *state) hold(seat string, until time.Time, why string) {
	s.mu.Lock()
	s.holds[seat] = holdRec{Until: until, Why: why}
	s.mu.Unlock()
}

// held is the seat's hold if it still stands.
func (s *state) held(seat string, now time.Time) (time.Time, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.holds[seat]
	if !ok || !h.Until.After(now) {
		return time.Time{}, "", false
	}
	return h.Until, h.Why, true
}

// lift drops a seat's hold (probed back, or answered).
func (s *state) lift(seat string) {
	s.mu.Lock()
	delete(s.holds, seat)
	s.mu.Unlock()
}

// freeOf reports whether seat's provider is permanent-free: the user's
// AlwaysFree word, or this plugin's detector mark.
func (s *state) freeOf(seat string) bool {
	pid := providerOf(seat)
	if p, err := provider.Find(pid); err == nil && p.AlwaysFree {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.free[pid]
}

// isFreeProvider is freeOf by provider id (the detector and the probes).
func (s *state) isFreeProvider(pid string) bool {
	if p, err := provider.Find(pid); err == nil && p.AlwaysFree {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.free[pid]
}

// statsOf is the seat's pace, the loop's backoff gear.
func (s *state) statsOf(seat string) gateway.ModelStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.stats[seat]; ok {
		return *st
	}
	return gateway.ModelStats{}
}

// noteSuccess learns a seat answered: its pace feeds BackoffFor, and its
// provider's clean run feeds the permanent-free detector.
func (s *state) noteSuccess(seat string, firstTokenMs int64) {
	s.mu.Lock()
	st, ok := s.stats[seat]
	if !ok {
		st = &gateway.ModelStats{}
		s.stats[seat] = st
	}
	st.Note(firstTokenMs)
	pid := providerOf(seat)
	d := s.dets[pid]
	if d == nil {
		d = &detector{CleanSince: time.Now()}
		s.dets[pid] = d
	}
	d.Asked++
	s.mu.Unlock()
}

// noteFailure feeds the detector: an allowance or money failure resets the
// clean run (the provider is not permanent-free), anything else leaves it.
func (s *state) noteFailure(seat string, kind gateway.FailKind) {
	if kind != gateway.FailQuota && kind != gateway.FailCredit {
		return
	}
	pid := providerOf(seat)
	s.mu.Lock()
	s.dets[pid] = &detector{} // a clean run starts over
	s.mu.Unlock()
}

// providerOf is the provider id a seat names. A seat is a candidate's
// rest id: a key's "pid#keyid", an account's "pid@user", and either may
// carry "/model" (a NIM model itself holds a slash: "pid#key/org/model").
// Its provider id is what comes before the first of @, / and #.
func providerOf(seat string) string {
	s := seat
	if i := strings.IndexAny(s, "/@"); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	return s
}

// apply is the plugin's Apply: install the policy and start the probes.
func apply(c *pluginrt.Ctx) error {
	st := newState(statePath())
	st.load()
	cfg := defaults
	cfg.read(c.Config)
	st.cfg = cfg

	pol := &gateway.LoopPolicy{
		NeverGroup: func(g gateway.LoopGroup) bool {
			return g.NeverStop || st.cfg.AllGroups
		},
		Decide: func(in gateway.FailInput) gateway.Decision {
			d := gateway.Decide(in)
			switch d.Action {
			case gateway.ActHold:
				seat := in.Seat
				st.hold(seat, d.Until, d.Why)
				st.save()
			case gateway.ActRetrySame, gateway.ActRotateTail:
				// a transient failure resets nothing: the answer or the
				// next probe lifts a hold
			}
			return d
		},
		Stats: func(seat string) gateway.ModelStats { return st.statsOf(seat) },
		Hold:  func(seat string, until time.Time, why string) { st.hold(seat, until, why); st.save() },
		Held:  func(seat string, now time.Time) (time.Time, string, bool) { return st.held(seat, now) },
		Free:  func(seat string) bool { return st.freeOf(seat) },
		NoteSuccess: func(seat string, firstTokenMs int64) {
			st.noteSuccess(seat, firstTokenMs)
		},
	}
	c.OnDispose(func() { gateway.InstallLoopPolicy(nil) })
	gateway.InstallLoopPolicy(pol)

	done := make(chan struct{})
	c.OnDispose(func() { close(done) })
	go probeLoop(st, cfg, done)
	return nil
}

// statePath is where the plugin's state is kept, beside providers.json.
func statePath() string {
	dir := filepath.Dir(provider.Path())
	return filepath.Join(dir, "neverstop-state.json")
}

// probeEvery and saveEvery are vars for tests: a probe an hour (times the
// settings' hours), a state save every ten minutes.
var (
	probeEvery = time.Hour
	saveEvery  = 10 * time.Minute
)

// probeLoop is the background work: silent allowance probes, permanent-free
// detection and state saves, for as long as the plugin is on.
func probeLoop(st *state, cfg Settings, done <-chan struct{}) {
	t := time.NewTicker(probeEvery * time.Duration(max(cfg.CreditProbeHours, 1)))
	defer t.Stop()
	saved := time.NewTicker(saveEvery)
	defer saved.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			probeHeld(st, cfg)
			detectFree(st, cfg)
		case <-saved.C:
			st.save()
		}
	}
}

// probeHeld asks each held seat again, quietly: an answer lifts its hold
// and the group goes on using it (the user's hourly credit probe).
func probeHeld(st *state, cfg Settings) {
	now := time.Now()
	type seat struct{ seat string; until time.Time }
	var held []seat
	st.mu.Lock()
	for k, h := range st.holds {
		if h.Until.After(now) {
			held = append(held, seat{k, h.Until})
		}
	}
	st.mu.Unlock()
	for _, h := range held {
		if probeSeat(st, h.seat) {
			st.lift(h.seat)
			pluginLog("%s answered again, its hold is lifted (%v)", h.seat, h.until)
		}
	}
}

// probeSeat sends one silent minimal request to a seat's provider. It
// reports whether the provider answered at all: a 200 means the allowance
// is there (or the model is free), a 429 for the limit needs no answer.
func probeSeat(st *state, seat string) bool {
	pid := providerOf(seat)
	p, err := provider.Find(pid)
	if err != nil {
		return false
	}
	base := p.Base(provider.Chat)
	if base == "" || p.Key == "" {
		// a subscription account: its allowance is read by magpie's own
		// usage reader, which probes serve themselves for (ReadUsageNow);
		// nothing to ask here
		return false
	}
	body := map[string]any{
		"model":       modelOf(seat),
		"max_tokens":  1,
		"messages":    []map[string]string{{"role": "user", "content": "ping"}},
	}
	b, _ := json.Marshal(body)
	url := strings.TrimRight(base, "/") + "/chat/completions"
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.Key)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	// a 429 that is not money leaves no answer to read: the probe
	// stands when the model itself is permanent-free (a 429 on it is the
	// vendor's limit, which its own retry waits out)
	return resp.StatusCode < 400 || (resp.StatusCode == http.StatusTooManyRequests && st.freeOf(seat))
}

// modelOf is the model a seat names ("pid@user/model" → "model").
// modelOf is the model a seat names: what follows its first slash (a NIM
// model's org/name keeps both halves: "nvidia#key/org/model").
func modelOf(seat string) string {
	if i := strings.IndexByte(seat, '/'); i >= 0 {
		return seat[i+1:]
	}
	return seat
}

// detectFree marks providers whose models ran clean for FreeDetectDays as
// permanent-free candidates (the user's "自动探测标记"): NVIDIA NIM and
// kado serve forever, and a group that rests them for a 429 throws away
// the one member class that never runs out.
func detectFree(st *state, cfg Settings) {
	if cfg.FreeDetectDays <= 0 {
		return
	}
	need := time.Duration(cfg.FreeDetectDays) * 24 * time.Hour
	now := time.Now()
	var marked []string
	st.mu.Lock()
	for pid, d := range st.dets {
		if d.Marked || d.Asked == 0 {
			continue
		}
		if now.Sub(d.CleanSince) < need {
			continue
		}
		if st.isFreeProviderLocked(pid) {
			d.Marked = true
			continue
		}
		st.free[pid] = true
		d.Marked = true
		marked = append(marked, pid)
	}
	st.mu.Unlock()
	for _, pid := range marked {
		pluginLog("%s ran clean for %s, its models are marked permanent-free (rotate on failure, never held)", pid, need)
	}
	st.save()
}

// isFreeProviderLocked is isFreeProvider with the lock held.
func (s *state) isFreeProviderLocked(pid string) bool {
	if p, err := provider.Find(pid); err == nil && p.AlwaysFree {
		return true
	}
	return s.free[pid]
}

// pluginLog writes to magpie's log with the plugin's name (铁律 18).
func pluginLog(format string, args ...any) {
	log.Printf("[neverstop] "+format, args...)
}