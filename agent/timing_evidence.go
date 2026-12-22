package agent

import "time"

const TimingSchemaVersion = 1

type TimingQuality string

const (
	TimingQualityUnknown TimingQuality = "unknown"
	TimingDirect         TimingQuality = "direct"
	TimingBounded        TimingQuality = "bounded_estimate"
)

const (
	timingExecutionUTC = "execution_utc"
	timingExecEvent    = "exec_event"
	timingExitEvent    = "process_exit_event"
	timingSpawnBracket = "spawn_bracket"
	timingExitBracket  = "child_exit_bracket"
	timingInference    = "rollout_inference"
	timingToolRuntime  = "rollout_runtime"
)

type TimingBoundaryEvidence struct {
	Source     string `json:"source"`
	Provenance string `json:"provenance"`
	MaxEarlyMS *int64 `json:"max_early_ms,omitempty"`
	MaxLateMS  *int64 `json:"max_late_ms,omitempty"`
}

type SessionTimingEvidence struct {
	Quality                TimingQuality           `json:"quality"`
	Clock                  string                  `json:"clock,omitempty"`
	ResolutionMS           int64                   `json:"resolution_ms,omitempty"`
	ResolutionNS           int64                   `json:"resolution_ns,omitempty"`
	Start                  *TimingBoundaryEvidence `json:"start,omitempty"`
	End                    *TimingBoundaryEvidence `json:"end,omitempty"`
	MaxDurationInflationMS *int64                  `json:"max_duration_inflation_ms,omitempty"`
	MaxDurationOmissionMS  *int64                  `json:"max_duration_omission_ms,omitempty"`
	Observed               *SessionTimingBrackets  `json:"observed,omitempty"`
}

// SessionTimingBrackets retains independent readings when a pair cannot be used.
type SessionTimingBrackets struct {
	Launch TimingInterval `json:"launch,omitzero"`
	Exit   TimingInterval `json:"exit,omitzero"`
}

func validTimingTime(t time.Time) bool {
	_, offset := t.Zone()
	return offset == 0 && t.After(time.Unix(0, 0)) && !t.After(time.Unix(0, 1<<63-1))
}

// Valid reports whether both endpoints form a wire-representable half-open interval.
func (i TimingInterval) Valid() bool {
	return validTimingTime(i.StartedAt) && validTimingTime(i.EndedAt) && !i.EndedAt.Before(i.StartedAt)
}

// ValidateSession applies schema 1's session qualification rule. Inspect the
// call intervals independently, including when the session fails validation.
func (t InvocationTiming) ValidateSession() bool {
	e := t.SessionEvidence
	if t.SchemaVersion != TimingSchemaVersion || t.Backend != AgentCodex || t.ID == "" ||
		e.Clock != timingExecutionUTC || e.Start == nil || e.End == nil || !t.Session.Valid() {
		return false
	}
	switch e.Quality {
	case TimingDirect:
		resolution := e.ResolutionMS == 1 && e.ResolutionNS == 0 ||
			e.ResolutionMS == 0 && e.ResolutionNS > 0 && e.ResolutionNS < int64(time.Millisecond)
		return t.SessionCoverage.Level == TimingComplete && resolution &&
			e.Start.Source == timingExecEvent && e.Start.Provenance == "observed" &&
			e.End.Source == timingExitEvent && e.End.Provenance == "observed" &&
			absentOrZero(e.Start.MaxEarlyMS) && absentOrZero(e.Start.MaxLateMS) &&
			absentOrZero(e.End.MaxEarlyMS) && absentOrZero(e.End.MaxLateMS) &&
			absentOrZero(e.MaxDurationInflationMS) && absentOrZero(e.MaxDurationOmissionMS)
	case TimingBounded:
		if t.SessionCoverage.Level != TimingPartial || e.ResolutionMS != 1 || e.ResolutionNS != 0 ||
			!estimatedEdge(e.Start, timingSpawnBracket, timingExecEvent, e.Start.MaxEarlyMS) ||
			!estimatedEdge(e.End, timingExitBracket, timingExitEvent, e.End.MaxLateMS) ||
			!absentOrZero(e.Start.MaxLateMS) || !absentOrZero(e.End.MaxEarlyMS) ||
			e.MaxDurationInflationMS == nil || e.MaxDurationOmissionMS == nil || *e.MaxDurationOmissionMS != 0 ||
			t.Session.StartedAt.Nanosecond()%int(time.Millisecond) != 0 ||
			t.Session.EndedAt.Nanosecond()%int(time.Millisecond) != 0 {
			return false
		}
		a, b := *e.Start.MaxEarlyMS, *e.End.MaxLateMS
		if e.Observed != nil && !e.Observed.matches(t.Session, a, b) {
			return false
		}
		inflation := a + b
		minimum := t.Session.EndedAt.UnixMilli() - t.Session.StartedAt.UnixMilli() - inflation
		return inflation > 0 && inflation == *e.MaxDurationInflationMS &&
			inflation <= 100 && minimum > 0 && 100*inflation <= minimum && !t.hasCallOutsideSession()
	default:
		return false
	}
}

// Check only established execution edges on the invocation's clock. An
// individual edge can survive a missing counterpart. Reversed pairs and
// diagnostic observations do not prove either edge of an execution.
func (t InvocationTiming) hasCallOutsideSession() bool {
	for _, c := range t.Calls {
		if c.ID == "" || c.Observed != nil {
			continue
		}
		switch c.Source {
		case timingInference:
			if c.Kind != TimingModel {
				continue
			}
		case timingToolRuntime:
			if c.Kind != TimingNativeTool && c.Kind != TimingMCPTool {
				continue
			}
		default:
			continue
		}
		start, end := c.Interval.StartedAt, c.Interval.EndedAt
		validStart, validEnd := validTimingTime(start), validTimingTime(end)
		if validStart && validEnd && end.Before(start) {
			continue
		}
		if validStart && (start.Before(t.Session.StartedAt) || start.After(t.Session.EndedAt)) ||
			validEnd && (end.Before(t.Session.StartedAt) || end.After(t.Session.EndedAt)) {
			return true
		}
	}
	return false
}

func estimatedEdge(edge *TimingBoundaryEvidence, bracket, direct string, limit *int64) bool {
	if limit == nil || *limit < 0 || *limit > 100 {
		return false
	}
	return edge.Source == bracket && edge.Provenance == "estimated" && *limit > 0 ||
		edge.Source == direct && edge.Provenance == "observed" && *limit == 0
}

func absentOrZero(value *int64) bool {
	return value == nil || *value == 0
}

func (b SessionTimingBrackets) matches(session TimingInterval, earlyMS, lateMS int64) bool {
	return b.Launch.Valid() && b.Exit.Valid() &&
		b.Launch.StartedAt.Equal(session.StartedAt) && b.Exit.EndedAt.Equal(session.EndedAt) &&
		b.Launch.EndedAt.Equal(session.StartedAt.Add(time.Duration(earlyMS)*time.Millisecond)) &&
		b.Exit.StartedAt.Equal(session.EndedAt.Add(-time.Duration(lateMS)*time.Millisecond))
}
