package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// TimingPlacement names the execution clock used by an invocation.
type TimingPlacement string

const (
	TimingHost         TimingPlacement = "host"
	TimingConfinedHost TimingPlacement = "confined_host"
	TimingSbx          TimingPlacement = "sbx"
	TimingContainer    TimingPlacement = "container"
)

// TimingInterval has independently observed UTC boundaries. When both are
// present, the interval is half-open [StartedAt, EndedAt).
type TimingInterval struct {
	StartedAt time.Time `json:"started_at,omitzero"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
}

func (i TimingInterval) established() bool {
	return !i.StartedAt.IsZero() && !i.EndedAt.IsZero() && !i.EndedAt.Before(i.StartedAt)
}

type TimingCoverageLevel string

const (
	TimingUnknown  TimingCoverageLevel = "unknown"
	TimingPartial  TimingCoverageLevel = "partial"
	TimingComplete TimingCoverageLevel = "complete"
)

type TimingReason string

const (
	TimingMissingBoundary    TimingReason = "missing_boundary"
	TimingUnavailable        TimingReason = "source_unavailable"
	TimingNoEvidence         TimingReason = "no_evidence"
	TimingUnprovenCoverage   TimingReason = "coverage_unproven"
	TimingUnsupportedVersion TimingReason = "unsupported_version"
	TimingUnknownVersion     TimingReason = "unknown_version"
	TimingIncompleteSource   TimingReason = "incomplete_source"
	TimingRetryInclusive     TimingReason = "retry_inclusive"
	TimingCleanupFailed      TimingReason = "cleanup_failed"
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
	// TimingUnclassifiedTool is execution with missing tool type metadata.
	TimingUnclassifiedTool TimingKind = "unclassified_tool"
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
	ID                 string         `json:"id"`
	Kind               TimingKind     `json:"kind"`
	Interval           TimingInterval `json:"interval"`
	ReportedDurationMS *int64         `json:"reported_duration_ms,omitempty"`
	Outcome            TimingOutcome  `json:"outcome,omitempty"`
}

// InvocationTiming belongs to one CLI launch. LogicalRequests carries Claude
// spans that can include retries and gaps. Use Calls for individual attempts.
type InvocationTiming struct {
	ID              string          `json:"id"`
	Backend         string          `json:"backend"`
	Placement       TimingPlacement `json:"placement"`
	Version         string          `json:"version,omitempty"`
	Outcome         TimingOutcome   `json:"outcome"`
	Session         TimingInterval  `json:"session"`
	SessionCoverage TimingCoverage  `json:"session_coverage"`
	ModelCoverage   TimingCoverage  `json:"model_coverage"`
	ToolCoverage    TimingCoverage  `json:"tool_coverage"`
	Calls           []CallTiming    `json:"calls,omitempty"`
	LogicalRequests []CallTiming    `json:"logical_requests,omitempty"`
}

type invocationTiming struct {
	report  InvocationTiming
	started bool
	storage *timingStorage
	claude  *claudeTiming
	codex   *codexTiming
}

func newInvocationTiming(backend string, profile Profile) *invocationTiming {
	report := InvocationTiming{ID: randomHex(16), Backend: backend, Placement: TimingHost}
	switch {
	case profile.Sandbox == SandboxSbx:
		report.Placement = TimingSbx
	case profile.Sandbox == SandboxContainer:
		report.Placement = TimingContainer
	case profile.Confine:
		report.Placement = TimingConfinedHost
	}
	return &invocationTiming{report: report}
}

var (
	claudeVersion     = regexp.MustCompile(`^v?([0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5})(?: \(Claude Code\))?$`)
	codexVersion      = regexp.MustCompile(`^(?:codex(?:-cli)?[ /])?v?([0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5})$`)
	codexAgentVersion = regexp.MustCompile(`^codex(?:[-_][a-z_-]+)?/([0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5})(?: |$)`)
)

func timingVersion(pattern *regexp.Regexp, value string) string {
	if parts := pattern.FindStringSubmatch(strings.TrimSpace(value)); len(parts) == 2 {
		return parts[1]
	}
	return ""
}

func timingVersionAtLeast(version string, major, minor, patch int) bool {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return false
	}
	for i, want := range []int{major, minor, patch} {
		got, err := strconv.Atoi(parts[i])
		if err != nil {
			return false
		}
		if got != want {
			return got > want
		}
	}
	return true
}

func (t *invocationTiming) prepare(ctx context.Context, paths sessionPaths, sbx *sandbox, bin string, env []string) []envVar {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if t.report.Backend == AgentClaude || t.report.Backend == AgentCodex {
		output, _ := paths.probe(probeCtx, bin, []string{"--version"}, nil, nil)
		pattern := codexVersion
		if t.report.Backend == AgentClaude {
			pattern = claudeVersion
		}
		t.report.Version = timingVersion(pattern, string(output))
	}
	switch t.report.Backend {
	case AgentClaude:
		if !timingVersionAtLeast(t.report.Version, 2, 1, 321) || t.report.Placement == TimingContainer ||
			claudeTimingConflict(env, sbx, probeCtx) {
			return nil
		}
		var vars []envVar
		t.claude, vars = startClaudeTiming(probeCtx, sbx)
		return vars
	case AgentCodex:
		t.codex = &codexTiming{}
		if t.report.Placement != TimingContainer && timingVersionAtLeast(t.report.Version, 0, 136, 0) &&
			!hasTimingEnv(env, "CODEX_ROLLOUT_TRACE_ROOT") {
			t.storage = newTimingStorage(paths, sbx, t.report.ID)
		}
		if t.storage != nil {
			if sbx != nil {
				// The wrapper reads the host's marker before enabling rollout
				// tracing and removes its private variables from the agent's env.
				return []envVar{{"AGENTCORE_TIMING_ROLLOUT", t.storage.path}, {"AGENTCORE_TIMING_MARKER", t.report.ID}}
			}
			return []envVar{{"CODEX_ROLLOUT_TRACE_ROOT", t.storage.path}}
		}
	}
	return nil
}

func hasTimingEnv(env []string, name string) bool {
	return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
}

func (t *invocationTiming) finish(callback func(InvocationTiming), result *Result, runErr error) {
	var cleanupErr error
	if t.storage != nil {
		if t.started && t.codex != nil {
			t.codex.readRollout(t.storage)
		}
		cleanupErr = t.storage.close()
	}
	if t.claude != nil {
		t.claude.close()
	}
	if !t.started {
		return
	}
	switch {
	case errors.Is(runErr, context.Canceled):
		t.report.Outcome = TimingCancelled
	case result != nil && result.TimedOut:
		t.report.Outcome = TimingTimedOut
	case result != nil && result.CostCapped:
		t.report.Outcome = TimingCostCapped
	case runErr != nil || result == nil || result.IsError:
		t.report.Outcome = TimingFailed
	default:
		t.report.Outcome = TimingSucceeded
	}

	t.report.SessionCoverage = TimingCoverage{Level: TimingComplete}
	if !t.report.Session.established() {
		t.report.SessionCoverage = TimingCoverage{Level: TimingUnknown, Reasons: []TimingReason{TimingMissingBoundary}}
		if !t.report.Session.StartedAt.IsZero() && !t.report.Session.EndedAt.IsZero() {
			t.report.Session.EndedAt = time.Time{}
		}
	}
	var model, tool []TimingReason
	switch {
	case t.claude != nil:
		model, tool = t.claude.collect(t)
	case t.codex != nil:
		model, tool = t.codex.collect(t)
	default:
		model, tool = []TimingReason{TimingUnavailable}, []TimingReason{TimingUnavailable}
	}
	if cleanupErr != nil {
		model = append(model, TimingCleanupFailed)
		tool = append(tool, TimingCleanupFailed)
	}
	t.report.ModelCoverage = t.coverage(TimingModel, model)
	t.report.ToolCoverage = t.coverage(TimingNativeTool, tool)
	callback(t.report)
}

func (t *invocationTiming) sandboxClock(stderr []byte, exited bool) []byte {
	started, interval, remaining := sandboxInterval(stderr, t.report.ID)
	// A successful sbx exec can establish that the agent ran even when
	// the client lost the clock markers.
	t.started = t.started || started || exited
	t.report.Session = interval
	return remaining
}

func (t *invocationTiming) coverage(kind TimingKind, reasons []TimingReason) TimingCoverage {
	coverage := TimingCoverage{Level: TimingUnknown}
	if t.report.Version == "" {
		reasons = append(reasons, TimingUnknownVersion)
	} else if t.report.Backend == AgentClaude && !timingVersionAtLeast(t.report.Version, 2, 1, 321) ||
		t.report.Backend == AgentCodex && !timingVersionAtLeast(t.report.Version, 0, 136, 0) {
		reasons = append(reasons, TimingUnsupportedVersion)
	}
	for _, call := range t.report.Calls {
		if (call.Kind == TimingModel) == (kind == TimingModel) {
			coverage.Level = TimingPartial
			if !call.Interval.established() {
				reasons = append(reasons, TimingMissingBoundary)
				break
			}
		}
	}
	if kind == TimingModel && len(t.report.LogicalRequests) != 0 {
		coverage.Level = TimingPartial
		reasons = append(reasons, TimingRetryInclusive)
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

func (t *invocationTiming) addCall(call CallTiming, logical bool) {
	start, end := t.report.Session.StartedAt.Truncate(time.Millisecond), t.report.Session.EndedAt
	i := &call.Interval
	if !start.IsZero() && !i.EndedAt.IsZero() && i.EndedAt.Before(start) ||
		!end.IsZero() && !i.StartedAt.IsZero() && i.StartedAt.After(end) {
		return
	}
	if !start.IsZero() && i.StartedAt.Before(start) {
		i.StartedAt = time.Time{}
	}
	if !end.IsZero() && i.EndedAt.After(end) {
		i.EndedAt = time.Time{}
	}
	if !i.StartedAt.IsZero() && !i.EndedAt.IsZero() && i.EndedAt.Before(i.StartedAt) {
		*i = TimingInterval{}
	}
	call.ID = randomHex(16)
	if logical {
		t.report.LogicalRequests = append(t.report.LogicalRequests, call)
	} else {
		t.report.Calls = append(t.report.Calls, call)
	}
}

func milliseconds(value int64) time.Time {
	if value <= 0 || value > 253402300799999 {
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

func resolvedTimingDir(paths sessionPaths, sbx *sandbox) string {
	dir, err := filepath.EvalSymlinks(paths.dir)
	if err != nil || !writable(paths.turn.Mounts, dir) {
		return ""
	}
	if sbx == nil {
		return dir
	}
	var best Bind
	for _, bind := range paths.turn.Binds {
		if len(bind.Destination) > len(best.Destination) && inside(bind.Destination, dir) {
			best = bind
		}
	}
	if best.Source == best.Destination && best.Access == ReadWrite {
		return dir
	}
	return ""
}

func newTimingStorage(paths sessionPaths, sbx *sandbox, id string) *timingStorage {
	parent := resolvedTimingDir(paths, sbx)
	if parent == "" {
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
	storage := &timingStorage{path: path, dir: dir, parent: parentRoot}
	if sbx != nil {
		if err := os.WriteFile(filepath.Join(path, "marker"), []byte(id+"\n"), 0o600); err != nil {
			_ = storage.close()
			return nil
		}
	}
	return storage
}
