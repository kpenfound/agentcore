package agent

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// TimingPlacement names the execution clock used by an invocation.
type TimingPlacement string

const (
	TimingHost         TimingPlacement = "host"
	TimingConfinedHost TimingPlacement = "confined_host"
	TimingSbx          TimingPlacement = "sbx"
)

// TimingInterval has independently observed UTC boundaries. When both are
// present, the interval is half-open [StartedAt, EndedAt).
type TimingInterval struct {
	StartedAt time.Time `json:"started_at,omitzero"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
}

type TimingCoverageLevel string

const (
	TimingUnknown  TimingCoverageLevel = "unknown"
	TimingPartial  TimingCoverageLevel = "partial"
	TimingComplete TimingCoverageLevel = "complete"
)

type TimingReason string

const (
	TimingMissingBoundary     TimingReason = "missing_boundary"
	TimingUnavailable         TimingReason = "source_unavailable"
	TimingNoEvidence          TimingReason = "no_evidence"
	TimingUnprovenCoverage    TimingReason = "coverage_unproven"
	TimingUnsupportedVersion  TimingReason = "unsupported_version"
	TimingUnknownVersion      TimingReason = "unknown_version"
	TimingIncompleteSource    TimingReason = "incomplete_source"
	TimingCleanupFailed       TimingReason = "cleanup_failed"
	TimingClockUnverified     TimingReason = "clock_unverified"
	TimingUncertaintyExceeded TimingReason = "uncertainty_exceeded"
	TimingCallOutsideSession  TimingReason = "call_outside_session"
)

type TimingCoverage struct {
	Level   TimingCoverageLevel `json:"level"`
	Reasons []TimingReason      `json:"reasons,omitempty"`
}

type TimingKind string

const (
	TimingModel      TimingKind = "model_request"
	TimingNativeTool TimingKind = "native_tool"
	TimingMCPTool    TimingKind = "mcp_tool"
)

type TimingOutcome string

const (
	TimingSucceeded  TimingOutcome = "succeeded"
	TimingFailed     TimingOutcome = "failed"
	TimingCancelled  TimingOutcome = "cancelled"
	TimingTimedOut   TimingOutcome = "timed_out"
	TimingCostCapped TimingOutcome = "cost_capped"
)

// CallTiming describes one observed execution or attempt. A reported duration
// can exist on its own. Only the interval supplies time on the session clock.
type CallTiming struct {
	ID                 string          `json:"id"`
	Kind               TimingKind      `json:"kind"`
	Interval           TimingInterval  `json:"interval"`
	ReportedDurationMS *int64          `json:"reported_duration_ms,omitempty"`
	Outcome            TimingOutcome   `json:"outcome,omitempty"`
	Source             string          `json:"source,omitempty"`
	MCPCorrelation     string          `json:"mcp_correlation,omitempty"`
	Observed           *TimingInterval `json:"observed,omitempty"`
}

// InvocationTiming reports evidence from one dispatched Codex invocation.
type InvocationTiming struct {
	SchemaVersion   int                   `json:"schema_version"`
	SessionEvidence SessionTimingEvidence `json:"session_evidence"`
	ID              string                `json:"id"`
	Backend         string                `json:"backend"`
	Placement       TimingPlacement       `json:"placement"`
	Version         string                `json:"version,omitempty"`
	Outcome         TimingOutcome         `json:"outcome"`
	Session         TimingInterval        `json:"session"`
	SessionCoverage TimingCoverage        `json:"session_coverage"`
	ModelCoverage   TimingCoverage        `json:"model_coverage"`
	ToolCoverage    TimingCoverage        `json:"tool_coverage"`
	Calls           []CallTiming          `json:"calls,omitempty"`
}

type invocationTiming struct {
	report     InvocationTiming
	dispatched bool
	storage    *timingStorage
	guest      *sbxTiming
	codex      *codexTiming
}

func newInvocationTiming(backend string, profile Profile, turn *Turn) *invocationTiming {
	if backend != AgentCodex || profile.Sandbox == SandboxContainer {
		return nil
	}
	report := InvocationTiming{SchemaVersion: TimingSchemaVersion, ID: randomHex(16), Backend: backend, Placement: TimingHost}
	switch {
	case profile.Sandbox == SandboxSbx:
		report.Placement = TimingSbx
	case turn.Confinement != nil:
		report.Placement = TimingConfinedHost
	}
	return &invocationTiming{report: report}
}

var (
	codexVersion      = regexp.MustCompile(`^(?:codex(?:-cli)?[ /])?v?([0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5})$`)
	codexAgentVersion = regexp.MustCompile(`^codex(?:[-_][a-z_-]+)?/([0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5})(?: |$)`)
)

func timingVersion(pattern *regexp.Regexp, value string) string {
	if parts := pattern.FindStringSubmatch(strings.TrimSpace(value)); len(parts) == 2 {
		return parts[1]
	}
	return ""
}

func (t *invocationTiming) prepare(ctx context.Context, paths sessionPaths, sbx *sandbox, bin string, env []string) []envVar {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	output, err := paths.probe(probeCtx, bin, []string{"--version"}, nil, nil)
	if err == nil {
		t.report.Version = timingVersion(codexVersion, string(output))
	}
	t.codex = &codexTiming{}
	if sbx != nil {
		return nil
	}
	if codexTimingVersion(t.report.Version) && !hasTimingEnv(env, "CODEX_ROLLOUT_TRACE_ROOT") {
		t.storage = newTimingStorage(paths)
	}
	if t.storage == nil {
		return nil
	}
	return []envVar{{"CODEX_ROLLOUT_TRACE_ROOT", t.storage.path}}
}

func hasTimingEnv(env []string, name string) bool {
	return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
}

func (t *invocationTiming) finish(callback func(InvocationTiming), result *Result, runErr error) {
	var cleanupErr error
	if t.storage != nil {
		if t.dispatched {
			t.codex.readRollout(t.storage, t.report.Version)
		}
		cleanupErr = t.storage.close()
	}
	if !t.dispatched {
		return
	}
	if t.report.Outcome == "" {
		switch {
		case result != nil && result.TimedOut:
			t.report.Outcome = TimingTimedOut
		case result != nil && result.CostCapped:
			t.report.Outcome = TimingCostCapped
		case runErr != nil || result == nil || result.IsError:
			t.report.Outcome = TimingFailed
		default:
			t.report.Outcome = TimingSucceeded
		}
	}

	t.report.SessionEvidence.Quality = TimingQualityUnknown
	t.report.SessionCoverage = TimingCoverage{Level: TimingUnknown, Reasons: []TimingReason{TimingMissingBoundary}}
	if t.guest != nil {
		if t.guest.notRun && t.guest.lastSession == 1 && !t.guest.conflict {
			return
		}
		t.guest.collect(t)
	} else {
		t.report.SessionCoverage.Reasons = append(t.report.SessionCoverage.Reasons, TimingUnavailable)
	}
	model, tool := t.codex.collect(t)
	if t.report.SessionEvidence.Quality == TimingBounded && t.report.hasCallOutsideSession() {
		t.report.Session = TimingInterval{}
		t.report.SessionEvidence.Quality = TimingQualityUnknown
		t.report.SessionCoverage = TimingCoverage{Level: TimingUnknown, Reasons: []TimingReason{TimingCallOutsideSession}}
	}
	if cleanupErr != nil {
		model = append(model, TimingCleanupFailed)
		tool = append(tool, TimingCleanupFailed)
	}
	t.report.ModelCoverage = t.coverage(TimingModel, model)
	t.report.ToolCoverage = t.coverage(TimingNativeTool, tool)
	callback(t.report)
}

func (t *invocationTiming) coverage(kind TimingKind, reasons []TimingReason) TimingCoverage {
	coverage := TimingCoverage{Level: TimingUnknown}
	if t.report.Version == "" {
		reasons = append(reasons, TimingUnknownVersion)
	} else if !codexTimingVersion(t.report.Version) {
		reasons = append(reasons, TimingUnsupportedVersion)
	}
	for _, call := range t.report.Calls {
		if (call.Kind == TimingModel) == (kind == TimingModel) {
			coverage.Level = TimingPartial
			if !call.Interval.Valid() {
				reasons = append(reasons, TimingMissingBoundary)
				break
			}
		}
	}
	if coverage.Level == TimingPartial {
		reasons = append(reasons, TimingUnprovenCoverage)
	} else {
		reasons = append(reasons, TimingNoEvidence)
	}
	for _, reason := range reasons {
		if !slices.Contains(coverage.Reasons, reason) {
			coverage.Reasons = append(coverage.Reasons, reason)
		}
	}
	return coverage
}

func (t *invocationTiming) addCall(call CallTiming) {
	for _, edge := range []*time.Time{&call.Interval.StartedAt, &call.Interval.EndedAt} {
		if !validTimingTime(*edge) {
			*edge = time.Time{}
		}
	}
	if !call.Interval.StartedAt.IsZero() && !call.Interval.EndedAt.IsZero() &&
		(!call.Interval.Valid() || t.guest != nil && t.guest.reason == TimingClockUnverified) {
		observed := call.Interval
		call.Observed = &observed
		call.Interval = TimingInterval{}
	}
	call.ID = randomHex(16)
	t.report.Calls = append(t.report.Calls, call)
}

func milliseconds(value int64) time.Time {
	if value <= 0 || value > (1<<63-1)/int64(time.Millisecond) {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}

func durationMS(value *int64) *int64 {
	if value == nil || *value < 0 || *value > int64((1<<63-1)/time.Millisecond) {
		return nil
	}
	return value
}

func newTimingStorage(paths sessionPaths) *timingStorage {
	parent, err := filepath.EvalSymlinks(paths.dir)
	if err != nil || !writable(paths.turn.Mounts, parent) {
		return nil
	}
	parentRoot, err := os.OpenRoot(parent)
	if err != nil {
		return nil
	}
	path, err := os.MkdirTemp(parent, ".agentcore-timing-")
	if err != nil {
		_ = parentRoot.Close()
		return nil
	}
	dir, err := parentRoot.Open(filepath.Base(path))
	if err != nil {
		_ = parentRoot.RemoveAll(filepath.Base(path))
		_ = parentRoot.Close()
		return nil
	}
	return &timingStorage{path: path, dir: dir, parent: parentRoot}
}
