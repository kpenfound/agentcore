package agent

import (
	"errors"
	"fmt"
	"math"
)

// SubtypeCostCap is the ErrorSubtype of a session whose known cost reached
// Request.CostCapUSD, whether the runner stopped it in flight or it ended
// on its own with a final cost at or over the cap.
const SubtypeCostCap = "cost_cap"

// errCostCap is the cause a running turn is cancelled with when its known
// cost reaches the cap, which is what tells that stop apart from the
// caller's cancellation.
var errCostCap = errors.New("session cost cap reached")

// validCostCap refuses a cap that cannot be compared with a cost.
func validCostCap(usd float64) error {
	if usd < 0 || math.IsNaN(usd) || math.IsInf(usd, 0) {
		return fmt.Errorf("cost cap %v: want a finite amount of USD, or 0 for none", usd)
	}
	return nil
}

// TokenPrice is what one model charges, in USD per million tokens.
// Each figure is expected to be finite and not negative.
type TokenPrice struct {
	Input       float64 // input not served from the cache (TokenUsage.Input)
	CachedInput float64 // input read from the cache (TokenUsage.CacheRead)
	Output      float64 // output, reasoning included (TokenUsage.Output)
}

func (price TokenPrice) cost(usage TokenUsage) float64 {
	return (float64(usage.Input)*price.Input +
		float64(usage.CacheRead)*price.CachedInput +
		float64(usage.Output)*price.Output) / 1_000_000
}

// costMeter stops the turn once its reported or derived cost reaches the
// cap. Without a reported cost or priced codex usage the cost stays unknown.
type costMeter struct {
	// model is the codex model looked up in Runner.TokenPrices.
	model string
	// cap is Request.CostCapUSD; zero is no cap.
	cap float64
	// stop cancels the running turn; called once, when the cap is reached.
	stop    func()
	usd     float64
	known   bool
	stopped bool
}

// add records the cost of one step, for a backend that reports each
// step's cost on its own (opencode, pi).
func (m *costMeter) add(usd float64) {
	if !validCost(usd) {
		return
	}
	m.observe(m.usd + usd)
}

// total records the cost so far from claude's result event or codex's
// token usage at the caller's prices.
func (m *costMeter) total(usd float64) {
	if !validCost(usd) {
		return
	}
	m.observe(usd)
}

func (m *costMeter) observe(usd float64) {
	m.usd, m.known = usd, true
	if m.reached() && !m.stopped && m.stop != nil {
		m.stopped = true
		m.stop()
	}
}

// reached reports whether a known cost has reached the cap.
func (m *costMeter) reached() bool {
	return m.cap > 0 && m.known && m.usd >= m.cap
}

// validCost says whether a reported cost is one: a stream value that is
// negative or not a number says nothing about what was spent.
func validCost(usd float64) bool {
	return usd >= 0 && !math.IsInf(usd, 0)
}
