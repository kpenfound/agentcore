package agent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"time"
)

//go:embed timing_sbx.py
var sbxObserver string

const (
	sbxPython         = "/usr/bin/python3"
	timingFramePrefix = "\x1eagentcore-timing:"
	maxTimingFrame    = 4096
)

func (s *sandbox) observeCommand(ctx context.Context, bin string, args []string) (string, []string) {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	nonce := randomHex(16)
	output, err := s.runProbe(probeCtx, sbxPython, []string{"-I", "-c", sbxObserver, "probe", nonce}, nil, nil)
	if err != nil || strings.TrimSpace(string(output)) != nonce {
		return bin, args
	}
	guest := &sbxTiming{id: s.timing.report.ID}
	if _, err := rand.Read(guest.key[:]); err != nil {
		return bin, args
	}
	s.timing.guest = guest
	rollout := ""
	// A reused sandbox can intentionally outlive this invocation.
	if s.created && codexTimingVersion(s.timing.report.Version) {
		rollout = s.timing.report.Version
	}
	mounts := make([]string, 0, len(s.turn.Binds)+1)
	for _, bind := range s.turn.Binds {
		mounts = append(mounts, bind.Destination)
	}
	if s.primary != "" {
		mounts = append(mounts, s.primary)
	}
	mountJSON, _ := json.Marshal(mounts)
	return sbxPython, append([]string{"-I", "-c", sbxObserver, "run", guest.id, rollout, string(mountJSON), bin}, args...)
}

type sbxTimingFrame struct {
	Seq     uint64               `json:"seq"`
	Kind    string               `json:"kind"`
	Status  *int                 `json:"status,omitempty"`
	Bounds  [2]int64             `json:"bounds,omitempty"`
	Reason  TimingReason         `json:"reason,omitempty"`
	Bundle  string               `json:"bundle,omitempty"`
	Event   *codexRawEvent       `json:"event,omitempty"`
	Runtime *codexRuntimePayload `json:"runtime,omitempty"`
}

type sbxTerminalStatus struct {
	code         int
	interruption error
}

type sbxTiming struct {
	runCtx      context.Context
	terminalMu  sync.Mutex
	terminal    *sbxTerminalStatus
	id          string
	key         [32]byte
	stderr      io.Writer
	pending     []byte
	lastSession uint64
	lastRollout uint64
	start, exit TimingInterval
	clock       bool
	notRun      bool
	done        bool
	lost        bool
	conflict    bool
	reason      TimingReason
	bundles     map[string]*codexRolloutReader
	records     int
}

func (g *sbxTiming) authenticate(stdin io.Writer) error {
	_, err := io.WriteString(stdin, hex.EncodeToString(g.key[:])+"\n")
	return err
}

func (g *sbxTiming) terminalStatus() *sbxTerminalStatus {
	if g == nil {
		return nil
	}
	g.terminalMu.Lock()
	defer g.terminalMu.Unlock()
	return g.terminal
}

func (g *sbxTiming) recordTerminal(f sbxTimingFrame) {
	if f.Seq != 1 || f.Status == nil || *f.Status < -64 || *f.Status > 255 || g.runCtx == nil {
		return
	}
	g.terminalMu.Lock()
	defer g.terminalMu.Unlock()
	if g.terminal != nil {
		return
	}
	// Receipt while the host context is live proves that the child exited
	// before interruption, independently of guest clocks and timing quality.
	interruption := g.runCtx.Err()
	if deadline, ok := g.runCtx.Deadline(); interruption == nil && ok && !time.Now().Before(deadline) {
		interruption = context.DeadlineExceeded
	}
	g.terminal = &sbxTerminalStatus{code: *f.Status, interruption: interruption}
}

// Write separates authenticated frames from CLI stderr. False prefixes and
// truncated frames cannot hide a later valid frame or unboundedly buffer stderr.
func (g *sbxTiming) Write(p []byte) (int, error) {
	g.pending = append(g.pending, p...)
	prefix := []byte(timingFramePrefix)
	for len(g.pending) > 0 {
		i := bytes.Index(g.pending, prefix)
		if i != 0 {
			if i < 0 {
				i = max(0, len(g.pending)-len(prefix)+1)
			}
			_, _ = g.stderr.Write(g.pending[:i])
			g.pending = g.pending[i:]
			if len(g.pending) < len(prefix) {
				break
			}
		}
		body := g.pending[len(prefix):]
		next := bytes.IndexByte(body, prefix[0])
		end := bytes.IndexByte(body, '\n')
		switch {
		case next >= 0 && (end < 0 || next < end):
			n := len(prefix) + next
			_, _ = g.stderr.Write(g.pending[:n])
			g.pending = g.pending[n:]
		case end >= 0 && end+len(prefix)+1 <= maxTimingFrame:
			n := len(prefix) + end + 1
			if !g.receive(body[:end]) {
				_, _ = g.stderr.Write(g.pending[:n])
			}
			g.pending = g.pending[n:]
		case len(g.pending) > maxTimingFrame:
			_, _ = g.stderr.Write(g.pending[:len(prefix)])
			g.pending = body
		default:
			return len(p), nil
		}
	}
	return len(p), nil
}

func (g *sbxTiming) flush() {
	_, _ = g.stderr.Write(g.pending)
	g.pending = nil
}

func (g *sbxTiming) receive(body []byte) bool {
	signature, encoded, ok := bytes.Cut(body, []byte{'.'})
	if !ok || len(signature) != 2*sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, g.key[:])
	_, _ = mac.Write(encoded)
	digest, err := hex.DecodeString(string(signature))
	if err != nil || !hmac.Equal(digest, mac.Sum(nil)) {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(string(encoded))
	var f sbxTimingFrame
	if err != nil || json.Unmarshal(payload, &f) != nil || f.Seq == 0 {
		g.lost, g.conflict = true, true
		return true
	}
	if f.Kind == "terminal" {
		g.recordTerminal(f)
		return true
	}
	last := &g.lastSession
	switch f.Kind {
	case "event", "loss", "done":
		last = &g.lastRollout
	}
	if f.Seq <= *last {
		return true
	}
	if f.Seq != *last+1 {
		if last == &g.lastSession {
			g.conflict = true
		} else {
			g.lost = true
		}
	}
	*last = f.Seq
	switch f.Kind {
	case "start":
		g.setBounds(&g.start, f.Bounds)
	case "exit":
		g.setBounds(&g.exit, f.Bounds)
	case "clock":
		g.clock = true
	case "not_run":
		g.notRun = true
	case "session_unknown":
		switch f.Reason {
		case TimingUnavailable, TimingMissingBoundary, TimingClockUnverified:
			if g.reason != TimingClockUnverified {
				g.reason = f.Reason
			}
		}
	case "loss":
		g.lost = true
	case "done":
		g.done = true
	case "event":
		g.addEvent(f)
	default:
		g.conflict = true
	}
	return true
}

func (g *sbxTiming) setBounds(edge *TimingInterval, values [2]int64) {
	i := TimingInterval{StartedAt: milliseconds(values[0]), EndedAt: milliseconds(values[1])}
	if !i.Valid() || *edge != (TimingInterval{}) && *edge != i {
		g.conflict = true
	}
	if *edge == (TimingInterval{}) {
		*edge = i
	}
}

func (g *sbxTiming) addEvent(f sbxTimingFrame) {
	if f.Bundle == "" || f.Event == nil || g.records >= codexRecordLimit {
		g.lost = true
		return
	}
	if g.bundles == nil {
		g.bundles = make(map[string]*codexRolloutReader)
	}
	reader := g.bundles[f.Bundle]
	if reader == nil {
		if len(g.bundles) >= 64 {
			g.lost = true
			return
		}
		reader = newCodexRolloutReader()
		g.bundles[f.Bundle] = reader
	}
	g.records++
	if f.Runtime != nil {
		f.Event.runtimePayload = f.Runtime
	}
	reader.add(*f.Event)
}

func (g *sbxTiming) collect(t *invocationTiming) {
	r := &t.report
	e := &r.SessionEvidence
	if g.start != (TimingInterval{}) || g.exit != (TimingInterval{}) {
		e.Observed = &SessionTimingBrackets{Launch: g.start, Exit: g.exit}
	}
	if g.start.Valid() {
		width := g.start.EndedAt.UnixMilli() - g.start.StartedAt.UnixMilli()
		e.Start = &TimingBoundaryEvidence{Source: timingSpawnBracket, Provenance: "estimated", MaxEarlyMS: &width}
	}
	if g.exit.Valid() {
		width := g.exit.EndedAt.UnixMilli() - g.exit.StartedAt.UnixMilli()
		e.End = &TimingBoundaryEvidence{Source: timingExitBracket, Provenance: "estimated", MaxLateMS: &width}
	}
	reason := g.reason
	switch {
	case !g.start.Valid() || !g.exit.Valid():
		if reason == "" {
			reason = TimingMissingBoundary
		}
	case !g.clock || g.conflict || g.notRun || reason == TimingClockUnverified:
		reason = TimingClockUnverified
	default:
		e.Clock = timingExecutionUTC
		e.ResolutionMS = 1
		inflation, omission := *e.Start.MaxEarlyMS+*e.End.MaxLateMS, int64(0)
		e.MaxDurationInflationMS = &inflation
		e.MaxDurationOmissionMS = &omission
		e.Quality = TimingBounded
		r.Session = TimingInterval{StartedAt: g.start.StartedAt, EndedAt: g.exit.EndedAt}
		r.SessionCoverage = TimingCoverage{Level: TimingPartial}
		if !r.ValidateSession() {
			e.Quality = TimingQualityUnknown
			r.Session = TimingInterval{}
			reason = TimingUncertaintyExceeded
		}
	}
	if reason != "" {
		reasons := []TimingReason{reason}
		if reason != TimingMissingBoundary && (!g.start.Valid() || !g.exit.Valid()) {
			reasons = append(reasons, TimingMissingBoundary)
		}
		r.SessionCoverage = TimingCoverage{Level: TimingUnknown, Reasons: reasons}
	}
	// Match against the same invocation-local aliases used by the guest.
	c := t.codex
	for _, reader := range g.bundles {
		bundle := reader.finish()
		if c.scope.thread == "" || bundle.root != g.alias(c.scope.thread) {
			continue
		}
		if c.rollout != nil {
			c.rollout = nil
			g.lost = true
			break
		}
		c.rollout = &bundle
	}
	c.incomplete = c.incomplete || g.lost || !g.done || g.reason == TimingClockUnverified
	if c.rollout == nil {
		return
	}
	c.scope = g.scopeAlias(c.scope)
	history := make(map[string]bool, len(c.history))
	for id := range c.history {
		history[g.alias(id)] = true
	}
	c.history = history
	items := make(map[codexItemKey]codexItemTiming, len(c.items))
	for key, item := range c.items {
		items[codexItemKey{g.scopeAlias(key.codexScope), g.alias(key.id)}] = item
	}
	c.items = items
}

func (g *sbxTiming) scopeAlias(s codexScope) codexScope {
	return codexScope{g.alias(s.thread), g.alias(s.turn)}
}

func (g *sbxTiming) alias(id string) string {
	if id == "" {
		return ""
	}
	mac := hmac.New(sha256.New, g.key[:])
	_, _ = io.WriteString(mac, "alias\x00"+id)
	return hex.EncodeToString(mac.Sum(nil)[:16])
}
