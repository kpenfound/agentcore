package agent

// TokenUsage is the tokens one turn used, in four disjoint counts that mean
// the same on every backend. Each backend's parser states how its own
// figures map onto them.
type TokenUsage struct {
	// Input is the input tokens not served from the prompt cache.
	Input int64 `json:"input"`
	// CacheRead is the input tokens read from the prompt cache.
	CacheRead int64 `json:"cache_read"`
	// CacheWrite is the input tokens written to the prompt cache.
	CacheWrite int64 `json:"cache_write"`
	// Output is the output tokens, reasoning and thinking tokens included.
	Output int64 `json:"output"`
}

// Total is the turn's tokens: the sum of the four counts.
func (u TokenUsage) Total() int64 {
	return u.Input + u.CacheRead + u.CacheWrite + u.Output
}

// valid says whether every count is one: a negative count says nothing
// about what was used.
func (u TokenUsage) valid() bool {
	return u.Input >= 0 && u.CacheRead >= 0 && u.CacheWrite >= 0 && u.Output >= 0
}

func (u TokenUsage) add(v TokenUsage) TokenUsage {
	return TokenUsage{
		Input:      u.Input + v.Input,
		CacheRead:  u.CacheRead + v.CacheRead,
		CacheWrite: u.CacheWrite + v.CacheWrite,
		Output:     u.Output + v.Output,
	}
}

// usageMeter is the tokens a running turn is known to have used so far. A
// backend's parser reports every count its stream carries that it can
// attribute to this turn, in the form the backend reports it (add for one
// step's counts, set for the turn's counts so far), and the runner takes
// the meter's figures for the Result however the stream ended, so a turn
// stopped part way keeps what was reported until then. A stream that
// reports nothing leaves the usage unknown: nothing is estimated.
type usageMeter struct {
	// resumed says the turn continues an earlier conversation
	// (Request.ResumeID), for a parser whose backend may report the
	// conversation's figures rather than this turn's on a resumed launch.
	resumed bool
	usage   TokenUsage
	known   bool
}

// add records the counts of one step, for a backend that reports each
// step's counts on its own.
func (m *usageMeter) add(u TokenUsage) {
	if !u.valid() {
		return
	}
	m.usage, m.known = m.usage.add(u), true
}

// set records the turn's counts so far, for a backend whose report covers
// the whole turn.
func (m *usageMeter) set(u TokenUsage) {
	if !u.valid() {
		return
	}
	m.usage, m.known = u, true
}
