// NeverStop loop policy — the gateway-side decision core of the
// "永不间断路由组" (never-stop routing group) strategy.
//
// 背景（用户令，2026-12-07）：网关的默认循环策略在受控场景是对的（省额度、
// 快速失败），但与"7×24 不间断业务保障"冲突：
//   ① lastRetries=2/rateRetries=3 + groupBudget=540s + patience 240s 三层
//      叠加后，"全部成员失败"即向客户端返回错误——长任务被无辜打断；
//   ② rest 以 key/账户为粒度（restKey 不含 model），单个成员的瞬时失败
//      （NIM 排队 503、内容安全 422）会让同 key 的全部模型停板凳；
//   ③ 429/免费模型被当作账户故障 rest 60s，而 nvidia/kado 系是永久免费，
//      应"出错即队尾轮转、永远继续"。
//
// 本文件定义策略的纯函数核心（无 IO、可 100% 单测）：
//   - 两类模型：Free（永久免费标记）与 Credited（积分/套餐）
//   - Free 模型：任何失败 → 队尾轮转，换下一个继续，永不挂起
//   - Credited 模型：额度内出错 → 同成员动态退避原地重试；60s 窗口内
//     连续失败 2 次 → 排到队尾等自然轮回；额度耗尽（quota/credit）→
//     挂起直到恢复点（错误解析的 reset 时间 / 次日 09:00 / +24h）
//   - 动态退避：30s/60s/90s 三挡，由该模型实测会话返回时间定档；
//     观测最大值反向收敛，避免把慢模型按快模型计时
//   - 全路径无"放弃"分支：唯一出口是客户端断开
//
// 接线：gateway.go serve 循环通过 LoopPolicy 全局钩子查询（见
// loopPolicyFor/DefaultLoopPolicy）；plugins/neverstop 在 Apply 时安装
// 本策略并驱动后台探测（积分 1h 探测 / 永久免费自动打标）。
package gateway

import (
	"math"
	"sync"
	"time"
)

// Action is what the loop does with a candidate that just failed.
type Action int

const (
	// ActDefault leaves the failure to magpie's own rules (policy off).
	ActDefault Action = iota
	// ActRetrySame asks the same candidate again after Wait.
	ActRetrySame
	// ActRotateTail moves the candidate to the tail of the queue and asks
	// the next one now.
	ActRotateTail
	// ActHold takes the candidate out of this request's queue until Until
	// (credit exhausted: wait for the allowance to renew).
	ActHold
)

// String names the action for logs, the Routing page and tests.
func (a Action) String() string {
	switch a {
	case ActRetrySame:
		return "retry-same"
	case ActRotateTail:
		return "rotate-tail"
	case ActHold:
		return "hold"
	}
	return "default"
}

// FailKind is the failure class magpie's failureOf already computed. The
// policy needs only the coarse split it makes its decisions on.
type FailKind int

const (
	// FailOther is a transient failure (5xx, busy, slow, timeout, 429
	// burst) that a moment may mend.
	FailOther FailKind = iota
	// FailQuota is the plan's allowance used up for now.
	FailQuota
	// FailCredit is the account or key out of money.
	FailCredit
	// FailAuth is a sign-in gone or refused: a moment won't fix it.
	FailAuth
	// FailPermanent is a refusal the request will meet again (content
	// safety, model not served to this account): rotating is right, but
	// waiting the candidate is not.
	FailPermanent
)

// ModelStats is what magpie has seen of a model's real conversations: the
// seconds its first token took, most recent first (capped at statsKeep).
// It drives the adaptive backoff (BackoffFor): the observed pace of the
// model is the pace its retry waits for.
type ModelStats struct {
	FirstTokenMs []int64 // last observed first-token times, ms
	MaxSeenMs    int64   // the largest first-token observed, ever (statsKeep window)
}

// statsKeep is how many observations a model's stats keep.
const statsKeep = 32

// Note records a first-token time. Old ones fall off the end.
func (s *ModelStats) Note(ms int64) {
	if ms <= 0 {
		return
	}
	s.FirstTokenMs = append(s.FirstTokenMs, ms)
	if len(s.FirstTokenMs) > statsKeep {
		s.FirstTokenMs = s.FirstTokenMs[len(s.FirstTokenMs)-statsKeep:]
	}
	if ms > s.MaxSeenMs {
		s.MaxSeenMs = ms
	}
}

// p90 is the 90th percentile of the kept first-token times.
func (s *ModelStats) p90() time.Duration {
	n := len(s.FirstTokenMs)
	if n == 0 {
		return 0
	}
	sorted := make([]int64, n)
	copy(sorted, s.FirstTokenMs)
	// insertion sort: n <= statsKeep, and this runs once per decision
	for i := 1; i < n; i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	at := (n*9 + 9) / 10 // ceil(0.9n), 1-based, and never past n
	return time.Duration(sorted[at-1]) * time.Millisecond
}

// Backoff tiers — the user's three gears, chosen by the model's own pace.
const (
	BackoffFast   = 30 * time.Second // a model whose first token is quick
	BackoffMiddle = 60 * time.Second
	BackoffSlow   = 90 * time.Second // the ceiling: the slowest tier waits a minute and a half
)

// BackoffFor picks the retry wait for a model from what its conversations
// really took: the tier whose name is its pace. A model never seen starts
// at the fast tier (30s) — the gears rise from there as its pace is
// learned — and the ceiling (BackoffSlow) also caps the sync from the
// largest wait ever seen (BackoffFromMax), so one slow morning moves the
// wait up a gear at most.
func BackoffFor(s ModelStats) time.Duration {
	p := s.p90()
	switch {
	case p == 0:
		return BackoffFast
	case p <= 15*time.Second:
		return BackoffFast
	case p <= 45*time.Second:
		return BackoffMiddle
	}
	return BackoffSlow
}

// BackoffFromMax is the wait a model's slowest observed first token argues
// for: half the largest wait, floored at the fast tier and capped by
// BackoffSlow. It is the "反向同步" of the user's ask: the longest real
// wait a model made us sit through sets its backoff ceiling, so a model
// that took 150s to start isn't retried every 30s into the same wall.
func BackoffFromMax(s ModelStats) time.Duration {
	if s.MaxSeenMs <= 0 {
		return 0 // nothing observed: the gear alone stands
	}
	half := time.Duration(s.MaxSeenMs/2) * time.Millisecond
	if half < BackoffFast {
		half = BackoffFast
	}
	return min(half, BackoffSlow)
}

// FailInput is what the loop hands the policy about a failed candidate.
type FailInput struct {
	// Seat is the candidate's rest id ("provider@user/model"), the key the
	// policy keeps its stats, holds and windows under.
	Seat string
	Kind FailKind
	// Free is the permanent-free mark: nvidia / kado class models that
	// serve forever (user-marked provider.AlwaysFree or auto-detected).
	Free bool
	// WindowFails is how many times this candidate failed in a row in
	// this request (FailWindow counts them; a retry's wait may outlast
	// any clock window).
	WindowFails int
	// RetryAfter is a vendor's Retry-After for this failure, 0 when none.
	RetryAfter time.Duration
	// ResetAt is when the allowance renews as the vendor's words said,
	// zero when the body said nothing (the caller then falls back to
	// nextReset).
	ResetAt time.Time
	// Stats is the model's conversation pace.
	Stats ModelStats
	// Now is the decision time.
	Now time.Time
	// NextReset is the fallback renewal for a Credited model out of
	// allowance: the next 09:00 local after Now.
	NextReset time.Time
}

// Decision is the policy's answer.
type Decision struct {
	Action Action
	// Wait is how long ActRetrySame waits first.
	Wait time.Duration
	// Until is when an ActHold candidate may be asked again.
	Until time.Time
	// Why is for the Routing page and the logs.
	Why string
}

// windowRotateAt is the consecutive-failure count inside one request that
// rotates the candidate to the tail: the user's "60s 连续失败 2 次就排队
// 队尾等待" — the 60s ask is met by the request's own walk (a retry's wait
// is the model's pace, so the window is the request, not a clock).
const windowRotateAt = 2

// Decide is the never-stop rule, as one function:
//
//	free model          → any failure rotates to the tail at once
//	                     (永久免费：出错即队尾轮转，换一个继续；它没有额度
//	                     可耗尽，绝不为它 hold)
//	quota / credit      → hold until the allowance renews; never dropped
//	                     (积分用完：等恢复，绝不断开；后台每小时探测)
//	auth                → hold for a day (a sign-in needs a human; the
//	                     request is not ended on it while others remain)
//	permanent refusal   → rotate to the tail immediately (waiting won't
//	                     change what the vendor refused)
//	transient, 1st time → retry the same after the adaptive backoff
//	transient, 2nd in   → rotate to the tail, wait the queue's turn
//	60s window
//
// Every branch keeps the candidate in play: ActHold's Until is a renewal
// time, not a drop, and the loop's only exit is the client going away.
func Decide(in FailInput) Decision {
	if in.Free {
		return Decision{Action: ActRotateTail, Why: "permanent-free model: rotated on failure, the queue goes on"}
	}
	switch in.Kind {
	case FailQuota, FailCredit:
		until := in.ResetAt
		if until.IsZero() {
			until = in.NextReset
		}
		if until.IsZero() || !until.After(in.Now) {
			// no vendor word and no clock: the default renewal (24h).
			until = in.Now.Add(24 * time.Hour)
		}
		return Decision{Action: ActHold, Until: until, Why: "allowance exhausted: held until it renews"}
	case FailAuth:
		return Decision{Action: ActHold, Until: in.Now.Add(24 * time.Hour), Why: "sign-in gone: held for a day"}
	case FailPermanent:
		return Decision{Action: ActRotateTail, Why: "vendor refuses this request: rotated, another member tries"}
	}
	wait := BackoffFor(in.Stats)
	if m := BackoffFromMax(in.Stats); m > wait {
		wait = m // the model's slowest wait argues for the longer tier
	}
	if in.RetryAfter > 0 && in.RetryAfter > wait {
		wait = min(in.RetryAfter, BackoffSlow*2) // a vendor's word wins, twice the ceiling at most
	}
	if in.WindowFails >= windowRotateAt {
		return Decision{Action: ActRotateTail, Wait: wait, Why: "failed twice in the window: queued at the tail"}
	}
	return Decision{Action: ActRetrySame, Wait: wait, Why: "transient failure: retried in place after the model's own pace"}
}

// NextResetAt is the next 09:00 local strictly after t.
func NextResetAt(t time.Time) time.Time {
	n := time.Date(t.Year(), t.Month(), t.Day(), 9, 0, 0, 0, t.Location())
	if !n.After(t) {
		n = n.AddDate(0, 0, 1)
	}
	return n
}

// FailWindow counts a candidate's consecutive failures inside one request:
// the loop calls Note when a try fails, Reset when the candidate answers
// (or is rotated to the tail, starting its turn in the queue over). It is
// per request, so it lives on the policy's side, keyed by the candidate's
// seat. The count is consecutive, not clock-windowed: a retry's own wait
// may outlast any window, and "failed twice in a row" is what rotates the
// candidate to the tail whatever the pauses were.
type FailWindow struct {
	mu    sync.Mutex
	count map[string]int
	clock func() time.Time
}

// NewFailWindow makes an empty window counter.
func NewFailWindow() *FailWindow {
	return &FailWindow{count: map[string]int{}, clock: time.Now}
}

// Note records a failure of seat (the candidate's restID).
func (w *FailWindow) Note(seat string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.count[seat]++
}

// Count is the seat's consecutive failures so far.
func (w *FailWindow) Count(seat string) int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.count[seat]
}

// Reset drops the seat's history (it answered, or its hold was lifted).
func (w *FailWindow) Reset(seat string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.count, seat)
}

// LoopPolicy is what the loop consults. A nil policy is magpie's own
// rules; the never-stop plugin installs one for the groups that ask for
// it (group.NeverStop) — and for every group once the user turns the
// plugin on with "all groups".
type LoopPolicy struct {
	// NeverGroup reports whether the group's requests run under the
	// never-stop rules.
	NeverGroup func(g LoopGroup) bool
	// Decide is called for every failed try of a never-stop group; the
	// default action is ActDefault (magpie's own rules).
	Decide func(in FailInput) Decision
	// Stats is the model's conversation pace.
	Stats func(seat string) ModelStats
	// Hold marks a held candidate until t (credit exhausted, auth gone).
	Hold func(seat string, until time.Time, why string)
	// Held reports a seat held past now, and why.
	Held func(seat string, now time.Time) (time.Time, string, bool)
	// Free marks a permanent-free seat (nvidia / kado class).
	Free func(seat string) bool
	// NoteSuccess lets the policy learn a model answered (its pace, and
	// its freedom of charge).
	NoteSuccess func(seat string, firstTokenMs int64)
	// NoteFailure lets the policy learn a model failed for its allowance
	// or its money (a clean run for the permanent-free detector ends).
	NoteFailure func(seat string, kind FailKind)
}

// LoopGroup is the little the policy needs of the group being served.
type LoopGroup struct {
	ID        string
	NeverStop bool
}

// loopPolicy is the installed policy, nil for magpie's own rules.
var loopPolicy struct {
	sync.RWMutex
	p *LoopPolicy
}

// InstallLoopPolicy installs p (nil restores magpie's own rules).
func InstallLoopPolicy(p *LoopPolicy) {
	loopPolicy.Lock()
	defer loopPolicy.Unlock()
	loopPolicy.p = p
}

// LoopPolicyFor is the installed policy, or nil.
func LoopPolicyFor() *LoopPolicy {
	loopPolicy.RLock()
	defer loopPolicy.RUnlock()
	return loopPolicy.p
}

// NeverRunning reports whether g runs under the never-stop rules now.
func NeverRunning(g LoopGroup) bool {
	p := LoopPolicyFor()
	return p != nil && p.NeverGroup != nil && p.NeverGroup(g)
}

// math is referenced only through min; keep the import honest for older
// toolchains that flag unused packages differently.
var _ = math.MaxInt64