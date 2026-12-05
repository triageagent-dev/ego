package online

import (
	"strings"
	"sync"
	"time"
)

// Cost is the judge spend of one scored session.
type Cost struct {
	JudgeTokens int64 `json:"judgeTokens"`
	JevCalls    int64 `json:"jevCalls"`
	// day is the UTC day a reservation was booked to (Reserve sets it): Settle takes it off that day's count only.
	day string
}

// BudgetMeter meters judge spend against the daily caps. Before a session is
// scored, Reserve books an estimate (an EWMA of the profile's actual cost,
// or a fixed first guess); Settle replaces it with the actual cost. Spend
// resets at 00:00 UTC. Safe for concurrent use.
type BudgetMeter struct {
	mu       sync.Mutex
	caps     Budget
	day      string
	spent    Cost
	reserved Cost
	estimate map[string]Cost
	// bySender is today's spend and reservations of each sender, for the sender share.
	bySender map[string]*Cost
	// senders is when each sender last had a session reserved: how many send decides the automatic share.
	senders map[string]time.Time
}

// senderMemory is how long a sender counts as one that sends, for the automatic share.
const senderMemory = 7 * 24 * time.Hour

// SenderOf is the sender of a tenant key (sender/label); a key without "/" is the shared token's, sender "".
func SenderOf(tenant string) string {
	if i := strings.Index(tenant, "/"); i >= 0 {
		return tenant[:i]
	}
	return ""
}

// Initial estimates before a profile has been scored once.
const (
	firstJudgeTokens = 4000
	firstJevCalls    = 3
)

func NewBudgetMeter(caps Budget) *BudgetMeter {
	return &BudgetMeter{caps: caps, estimate: map[string]Cost{}, bySender: map[string]*Cost{}, senders: map[string]time.Time{}}
}

func (b *BudgetMeter) rollLocked(now time.Time) {
	day := now.UTC().Format("2006-01-02")
	if day != b.day {
		b.day = day
		b.spent = Cost{}
		for k, c := range b.bySender {
			if c.JudgeTokens == 0 && c.JevCalls == 0 {
				delete(b.bySender, k)
				continue
			}
			*c = Cost{} // a reservation across midnight is released against nothing; Settle keeps it at zero.
		}
		for k, at := range b.senders {
			if now.Sub(at) > senderMemory {
				delete(b.senders, k)
			}
		}
	}
}

// shareLocked is the part of each cap one sender may use now.
func (b *BudgetMeter) shareLocked() float64 {
	if b.caps.SenderShare > 0 {
		return b.caps.SenderShare
	}
	if len(b.senders) > 1 {
		return 0.5
	}
	return 1
}

func (b *BudgetMeter) senderLocked(sender string) *Cost {
	c := b.bySender[sender]
	if c == nil {
		c = &Cost{}
		b.bySender[sender] = c
	}
	return c
}

// Estimate is the expected cost of scoring one session with p.
func (b *BudgetMeter) estimateLocked(p Profile) Cost {
	c, ok := b.estimate[p.Key()]
	if !ok {
		if p.UsesJudge() {
			c.JudgeTokens = firstJudgeTokens
		}
		if p.UsesJev() {
			c.JevCalls = firstJevCalls
		}
	}
	// An estimate of nothing would skip the cap check altogether: sessions that happened to cost nothing must not
	// open the cap to the next one.
	if p.UsesJudge() {
		c.JudgeTokens = max(c.JudgeTokens, 1)
	}
	if p.UsesJev() {
		c.JevCalls = max(c.JevCalls, 1)
	}
	return c
}

// Reserve books the estimate for p if it fits under both caps today, and under the sender's share of them. sender is
// whose session it is; a reservation of the server's own (a person re-scoring a labelled session) passes "" with
// system true and is held to the caps only.
//
// inputTokens is the size of what will be judged (the scored invocations' text, about 4 bytes a token): every judge
// prompt carries it, so the reservation is at least that many tokens per judge call, however cheap the profile's
// earlier sessions were. A large session cannot slip past the caps on the average of small ones.
func (b *BudgetMeter) Reserve(p Profile, sender string, system bool, inputTokens int64, now time.Time) (Cost, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked(now)
	est := b.estimateLocked(p)
	if p.UsesJudge() && inputTokens > 0 {
		est.JudgeTokens = max(est.JudgeTokens, inputTokens*p.JudgeCalls())
	}
	if system {
		return b.reserveLocked(est)
	}
	b.senders[sender] = now
	mine := b.senderLocked(sender)
	share := b.shareLocked()
	over := func(have, est, limit int64) bool {
		return est > 0 && float64(have+est) > share*float64(limit)
	}
	if over(mine.JudgeTokens, est.JudgeTokens, b.caps.JudgeTokensPerDay) || over(mine.JevCalls, est.JevCalls, b.caps.JevCallsPerDay) {
		return Cost{}, false
	}
	got, ok := b.reserveLocked(est)
	if ok {
		mine.JudgeTokens += got.JudgeTokens
		mine.JevCalls += got.JevCalls
		got.day = b.day
	}
	return got, ok
}

// ReserveJudge books a judge call that belongs to no profile (the findings pass) under the same daily token cap.
// name keys its own running estimate, so a call that costs more than the first guess is learned.
func (b *BudgetMeter) ReserveJudge(name string, now time.Time) (Cost, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked(now)
	est, ok := b.estimate[name]
	if !ok {
		est = Cost{JudgeTokens: firstJudgeTokens}
	}
	return b.reserveLocked(est)
}

// SettleJudge is Settle for ReserveJudge: tokens is the actual spend, nil to release the reservation only.
func (b *BudgetMeter) SettleJudge(name string, reserved Cost, tokens *int64, now time.Time) {
	var actual *Cost
	if tokens != nil {
		actual = &Cost{JudgeTokens: *tokens}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.settleLocked(name, reserved, actual, now)
}

func (b *BudgetMeter) reserveLocked(est Cost) (Cost, bool) {
	if est.JudgeTokens > 0 && b.spent.JudgeTokens+b.reserved.JudgeTokens+est.JudgeTokens > b.caps.JudgeTokensPerDay {
		return Cost{}, false
	}
	if est.JevCalls > 0 && b.spent.JevCalls+b.reserved.JevCalls+est.JevCalls > b.caps.JevCallsPerDay {
		return Cost{}, false
	}
	b.reserved.JudgeTokens += est.JudgeTokens
	b.reserved.JevCalls += est.JevCalls
	return est, true
}

// Settle releases a reservation and books the actual cost, to the sender as Reserve did. A nil actual (the session
// was not scored after all) only releases.
func (b *BudgetMeter) Settle(p Profile, sender string, system bool, reserved Cost, actual *Cost, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !system {
		b.rollLocked(now)
		// Looked up after the roll, which may drop the sender's entry. A reservation of an earlier day was already
		// cleared with that day, whichever call rolled it.
		mine := b.senderLocked(sender)
		if reserved.day == b.day {
			mine.JudgeTokens -= reserved.JudgeTokens
			mine.JevCalls -= reserved.JevCalls
		}
		if actual != nil {
			mine.JudgeTokens += actual.JudgeTokens
			mine.JevCalls += actual.JevCalls
		}
		mine.JudgeTokens, mine.JevCalls = max(mine.JudgeTokens, 0), max(mine.JevCalls, 0)
	}
	b.settleLocked(p.Key(), reserved, actual, now)
}

func (b *BudgetMeter) settleLocked(key string, reserved Cost, actual *Cost, now time.Time) {
	b.reserved.JudgeTokens -= reserved.JudgeTokens
	b.reserved.JevCalls -= reserved.JevCalls
	b.rollLocked(now)
	if actual == nil {
		return
	}
	b.spent.JudgeTokens += actual.JudgeTokens
	b.spent.JevCalls += actual.JevCalls
	prev, ok := b.estimate[key]
	if !ok {
		b.estimate[key] = *actual
		return
	}
	const a = 0.2
	b.estimate[key] = Cost{
		JudgeTokens: int64(float64(prev.JudgeTokens)*(1-a) + float64(actual.JudgeTokens)*a),
		JevCalls:    int64(float64(prev.JevCalls)*(1-a) + float64(actual.JevCalls)*a + 0.5),
	}
}

// Restore sets today's spend after a restart (from online_scores): the total, each sender's part of it, and the
// senders seen in the last week with when.
func (b *BudgetMeter) Restore(spent Cost, bySender map[string]Cost, seen map[string]time.Time, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked(now)
	b.spent = spent
	b.bySender = map[string]*Cost{}
	for s, c := range bySender {
		mine := b.senderLocked(s)
		mine.JudgeTokens += c.JudgeTokens
		mine.JevCalls += c.JevCalls
	}
	for s, at := range seen {
		if now.Sub(at) <= senderMemory && at.After(b.senders[s]) {
			b.senders[s] = at
		}
	}
}

// BudgetStatus is the meter's state for /api/online/status.
type BudgetStatus struct {
	Day      string `json:"day"`
	Caps     Budget `json:"caps"`
	Spent    Cost   `json:"spent"`
	Reserved Cost   `json:"reserved"`
	// SenderShare is the part of each cap one sender may use now.
	SenderShare float64 `json:"senderShare"`
}

func (b *BudgetMeter) Status(now time.Time) BudgetStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked(now)
	return BudgetStatus{Day: b.day, Caps: b.caps, Spent: b.spent, Reserved: b.reserved, SenderShare: b.shareLocked()}
}
