package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kpenfound/agentcore/agent/agenttest"
)

func TestTimingSeparatesConcurrentResumesAndRefusesUnlaunchedTurns(t *testing.T) {
	bin := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then echo '2.1.321 (Claude Code)'; exit; fi
cat >/dev/null
echo '{"type":"system","subtype":"init","session_id":"same","claude_code_version":"2.1.321"}'
echo '{"type":"result","subtype":"success","session_id":"same"}'
`)
	r := Runner{ClaudeBin: bin, SessionsDir: realTempDir(t)}
	req := grantAll(Request{
		Name: "same", ResumeID: "same", Profile: Profile{Name: "builder"}, Workspace: fakeWorkspace{dir: realTempDir(t)},
		Env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://already-configured.invalid"},
	})
	reports := make(chan InvocationTiming, 2)
	req.OnTiming = func(report InvocationTiming) { reports <- report }
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			res, err := r.Run(t.Context(), req)
			if err != nil || res == nil || res.IsError || res.ClaudeID != "same" {
				t.Errorf("run: %+v, %v", res, err)
			}
		})
	}
	wg.Wait()
	close(reports)
	var ids []string
	for report := range reports {
		ids = append(ids, report.ID)
		assertTimingSession(t, report, AgentClaude, TimingHost, "2.1.321", TimingSucceeded)
		if report.ModelCoverage.Level != TimingUnknown || report.ToolCoverage.Level != TimingUnknown {
			t.Errorf("silent configured exporter yielded coverage: %+v", report)
		}
	}
	if len(ids) != 2 || ids[0] == "" || ids[0] == ids[1] {
		t.Errorf("invocation IDs = %v", ids)
	}
	req.OnTiming = func(report InvocationTiming) { t.Errorf("unlaunched timing report: %+v", report) }
	req.Grants = nil
	if _, err := r.Run(t.Context(), req); !errors.Is(err, ErrNoGrants) {
		t.Errorf("ungranted run: %v", err)
	}
	r.ClaudeBin = filepath.Join(t.TempDir(), "absent")
	req = grantAll(req)
	if _, err := r.Run(t.Context(), req); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("absent executable: %v", err)
	}
	if _, err := json.Marshal(req); err != nil {
		t.Fatalf("request callback entered JSON: %v", err)
	}
}

func assertTimingSession(t *testing.T, r InvocationTiming, backend string, place TimingPlacement, version string, outcome TimingOutcome) {
	t.Helper()
	if r.ID == "" || r.Backend != backend || r.Placement != place || r.Version != version || r.Outcome != outcome ||
		r.SessionCoverage.Level != TimingComplete || !r.Session.established() ||
		r.Session.StartedAt.Location() != time.UTC || r.Session.EndedAt.Location() != time.UTC {
		t.Errorf("unexpected session timing: %+v", r)
	}
}

func TestTimingReportsPreparedConfinedLaunch(t *testing.T) {
	l := newConfinedLayout(t)
	agent := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then echo '2.1.321 (Claude Code)'; exit; fi
cat >/dev/null
echo '{"type":"result","subtype":"success"}'
`)
	r := Runner{ClaudeBin: agent, Confiner: &fakeConfiner{}, SystemPaths: []Mount{{Path: l.system, Access: ReadOnly}}}
	session, err := NewHostNone(r).Prepare(t.Context(), l.grants())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Release(context.Background())
	req := l.turn()
	calls := 0
	req.OnTiming = func(report InvocationTiming) {
		calls++
		assertTimingSession(t, report, AgentClaude, TimingConfinedHost, "2.1.321", TimingSucceeded)
	}
	if res, err := session.Run(t.Context(), req); err != nil || res.IsError || calls != 1 {
		t.Fatalf("run: %+v, %v, reports %d", res, err, calls)
	}
}

func TestTimingReportsTimeoutAndCostCap(t *testing.T) {
	for _, tc := range []struct {
		body    string
		timeout time.Duration
		outcome TimingOutcome
	}{
		{"exec sleep 60", 200 * time.Millisecond, TimingTimedOut},
		{`echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":0.02}'`, time.Minute, TimingCostCapped},
	} {
		t.Run(string(tc.outcome), func(t *testing.T) {
			bin := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then echo '2.1.321 (Claude Code)'; exit; fi
`+tc.body)
			r := Runner{ClaudeBin: bin, SessionsDir: realTempDir(t)}
			var report InvocationTiming
			req := grantAll(Request{
				Name: "stopped", Workspace: fakeWorkspace{dir: realTempDir(t)},
				Profile: Profile{Name: "builder", Timeout: tc.timeout}, CostCapUSD: 0.01,
				OnTiming: func(v InvocationTiming) { report = v },
			})
			res, err := r.Run(t.Context(), req)
			if err != nil || res == nil || !res.IsError || res.TimedOut != (tc.outcome == TimingTimedOut) ||
				res.CostCapped != (tc.outcome == TimingCostCapped) {
				t.Fatalf("run: %+v, %v", res, err)
			}
			if tc.outcome == TimingCostCapped && (!res.CostKnown || res.CostUSD != 0.02) {
				t.Errorf("cost at cap: %+v", res)
			}
			assertTimingSession(t, report, AgentClaude, TimingHost, "2.1.321", tc.outcome)
		})
	}
}

func TestTimingSandboxClockPreservesStderrWithAReadOnlySessionMount(t *testing.T) {
	bin := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then echo '2.1.320 (Claude Code)'; exit; fi
printf 'agent stderr without a newline' >&2
echo '{"type":"result","subtype":"success"}'
`)
	dir := realTempDir(t)
	r := Runner{ClaudeBin: bin, SbxBin: fakeSbx(t)}
	var report InvocationTiming
	req := grantAll(Request{
		Name: "clock", Workspace: fakeWorkspace{dir: realTempDir(t)}, SessionDir: dir,
		Profile: Profile{Name: "builder", Sandbox: SandboxSbx}, Env: map[string]string{"TASK_SESSION_DIR": dir},
		OnTiming: func(v InvocationTiming) { report = v },
	})
	for i := range req.Grants.Mounts {
		if req.Grants.Mounts[i].Path == dir {
			req.Grants.Mounts[i].Access = ReadOnly
		}
	}
	res, err := r.Run(t.Context(), req)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("run: %+v, %v", res, err)
	}
	assertTimingSession(t, report, AgentClaude, TimingSbx, "2.1.320", TimingSucceeded)
	raw, err := os.ReadFile(filepath.Join(dir, "stderr.log"))
	if err != nil || string(raw) != "agent stderr without a newline" {
		t.Errorf("stderr = %q, %v", raw, err)
	}
}

func TestTimingReportsBothRestrictedFallbackLaunches(t *testing.T) {
	primary := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then echo '2.1.320 (Claude Code)'; exit; fi
echo '{"type":"result","subtype":"error","is_error":true,"result":"rate limit reached"}'
`)
	fallback := agenttest.Script(t, "codex", `
if [ "$1" = --version ]; then echo 'codex-cli 0.162.1'; exit; fi
if [ "$1" = mcp ]; then echo '[]'; exit; fi
`+codexAppServerHandshake("thread-abc", "turn-1")+
		"cat <<'RECORDED'\n"+strings.Join(codexRecordedTurn, "\n")+"\nRECORDED\ncat >/dev/null\n")
	r := Runner{ClaudeBin: primary, CodexBin: fallback, SessionsDir: realTempDir(t)}
	profile := Profile{Name: "reviewer", Agent: AgentClaude, Fallback: &Profile{Name: "reviewer", Agent: AgentCodex}}
	var reports []InvocationTiming
	res, err := r.RunRestricted(t.Context(), Request{
		Name: "fallback", Profile: profile, Workspace: fakeWorkspace{dir: realTempDir(t)},
		OnTiming: func(report InvocationTiming) { reports = append(reports, report) },
	})
	if err != nil || res == nil || len(reports) != 2 {
		t.Fatalf("fallback: %+v, %v, reports %+v", res, err, reports)
	}
	assertTimingSession(t, reports[0], AgentClaude, TimingHost, "2.1.320", TimingFailed)
	assertTimingSession(t, reports[1], AgentCodex, TimingHost, "0.162.1", TimingSucceeded)
	if reports[0].ID == reports[1].ID {
		t.Fatal("fallback reused invocation identity")
	}
	c := reports[1].Calls
	if len(c) != 1 || c[0].Kind != TimingMCPTool || c[0].ReportedDurationMS == nil || *c[0].ReportedDurationMS != 3 ||
		!c[0].Interval.StartedAt.IsZero() || !c[0].Interval.EndedAt.IsZero() {
		t.Errorf("recorded tools: %+v", c)
	}
	if reports[1].ModelCoverage.Level != TimingUnknown || reports[1].ToolCoverage.Level != TimingPartial {
		t.Errorf("recorded turn coverage: %+v", reports[1])
	}
	transcript, err := os.ReadFile(res.Transcript)
	if err != nil || !strings.Contains(string(transcript), codexRecordedTurn[6]) {
		t.Errorf("transcript missing original notification: %v", err)
	}
}

func TestTimingCodexKeepsExecutionEvidenceThroughSandboxRemoval(t *testing.T) {
	for _, placement := range []TimingPlacement{TimingHost, TimingSbx} {
		t.Run(string(placement), func(t *testing.T) {
			dir := realTempDir(t)
			req := Request{Name: "timing", Workspace: fakeWorkspace{dir: realTempDir(t)}, SessionDir: dir, Profile: codexRole("gpt-5")}
			r := Runner{CodexBin: timingCodex(t, false)}
			if placement == TimingSbx {
				req.Profile.Sandbox = SandboxSbx
				req.Env = map[string]string{"TASK_SESSION_DIR": dir}
				r.SbxBin = fakeSbx(t)
			}
			var report InvocationTiming
			req.OnTiming = func(v InvocationTiming) {
				report = v
				assertTimingStorageRemoved(t, dir)
				if r.SbxBin != "" {
					if _, err := os.Stat(filepath.Join(filepath.Dir(r.SbxBin), "sbx-rm.txt")); err != nil {
						t.Errorf("callback preceded sandbox removal: %v", err)
					}
				}
			}
			res, err := r.Run(t.Context(), grantAll(req))
			if err != nil || res == nil || res.IsError {
				t.Fatalf("run: %+v, %v", res, err)
			}
			assertTimingSession(t, report, AgentCodex, placement, "0.136.0", TimingSucceeded)
			assertCodexTiming(t, report)
		})
	}
}

func TestTimingCodexReturnsObservedCallsOnExitWithoutAResult(t *testing.T) {
	dir := realTempDir(t)
	ready := filepath.Join(dir, "ready")
	req := grantAll(Request{Name: "interrupted", Workspace: fakeWorkspace{dir: realTempDir(t)}, SessionDir: dir,
		Profile: codexRole("gpt-5"), Env: map[string]string{"TIMING_READY": ready, "TASK_SESSION_DIR": dir}})
	// The fake starts writing an invocation trace and then waits for EOF
	// without answering turn/interrupt. sbx removal precedes killing exec.
	req.Profile.Sandbox = SandboxSbx
	req.Grants = nil
	req = grantAll(req)
	r := Runner{CodexBin: timingCodex(t, true), SbxBin: fakeSbx(t)}
	// Simulate a sandbox that disappears before the runner can extract
	// anything from it. Leave the granted host workspace intact.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reported := make(chan InvocationTiming, 1)
	req.OnTiming = func(report InvocationTiming) { reported <- report }
	type ending struct {
		result *Result
		err    error
	}
	ended := make(chan ending, 1)
	go func() {
		result, err := r.Run(ctx, req)
		ended <- ending{result, err}
	}()
	eventually(t, "rollout recording before cancellation", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
	cancel()
	got := <-ended
	if got.result != nil || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("cancelled run = %+v, %v", got.result, got.err)
	}
	if _, err := os.Stat(filepath.Join(dir, ResultFile)); !os.IsNotExist(err) {
		t.Errorf("cancelled run wrote result: %v", err)
	}
	select {
	case report := <-reported:
		if report.Outcome != TimingCancelled || report.SessionCoverage.Level != TimingUnknown ||
			report.Session.StartedAt.IsZero() || !report.Session.EndedAt.IsZero() {
			t.Errorf("cancelled session timing: %+v", report)
		}
		assertCodexTiming(t, report)
	default:
		t.Fatal("cancelled invocation did not report")
	}
	assertTimingStorageRemoved(t, dir)
	if _, err := os.Stat(filepath.Join(filepath.Dir(r.SbxBin), "sbx-rm.txt")); err != nil {
		t.Errorf("cancelled sandbox was not removed: %v", err)
	}
}

func assertTimingStorageRemoved(t *testing.T, dir string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, ".agentcore-timing-*"))
	if err != nil || len(files) != 0 {
		t.Errorf("private timing directory remains: %v, %v", files, err)
	}
}

func assertCodexTiming(t *testing.T, report InvocationTiming) {
	t.Helper()
	var measured, partial []string
	ids := make(map[string]bool)
	for _, call := range report.Calls {
		if ids[call.ID] || call.ID == "" {
			t.Errorf("nonunique call key in %+v", call)
		}
		ids[call.ID] = true
		if call.Interval.established() {
			measured = append(measured, string(call.Kind)+":"+string(call.Outcome)+":"+call.Interval.EndedAt.Sub(call.Interval.StartedAt).String())
		} else {
			suffix := ""
			if call.ReportedDurationMS != nil {
				suffix = ":" + strconv.FormatInt(*call.ReportedDurationMS, 10)
			}
			partial = append(partial, string(call.Kind)+":"+string(call.Outcome)+suffix)
		}
	}
	slices.Sort(measured)
	slices.Sort(partial)
	if want := []string{"mcp_tool:succeeded:9ms", "model_request:cancelled:12ms", "model_request:failed:5ms", "model_request:succeeded:8ms", "native_tool:succeeded:4ms", "native_tool:succeeded:6ms"}; !slices.Equal(measured, want) {
		t.Errorf("measured calls = %v, want %v", measured, want)
	}
	if want := []string{"mcp_tool:succeeded:3", "model_request:"}; !slices.Equal(partial, want) {
		t.Errorf("partial calls = %v, want %v", partial, want)
	}
	if report.ModelCoverage.Level != TimingPartial || report.ToolCoverage.Level != TimingPartial ||
		!slices.Contains(report.ModelCoverage.Reasons, TimingIncompleteSource) {
		t.Errorf("coverage: %+v", report)
	}
	serialized, err := json.Marshal(report)
	if err != nil || strings.Contains(string(serialized), "PRIVATE") || strings.Contains(string(serialized), "thread-abc") ||
		strings.Contains(string(serialized), "exec-0c1d") {
		t.Errorf("private provider data reached the report: %s, %v", serialized, err)
	}
}

func timingCodex(t *testing.T, pause bool) string {
	t.Helper()
	after := "cat <<'RECORDED'\n" + codexRecordedTurn[len(codexRecordedTurn)-1] + "\nRECORDED\ncat >/dev/null\n"
	if pause {
		// Read the interrupt, then block in the agent until cmd.Cancel
		// removes its sandbox. EOF is delivered only after the client dies.
		after = "touch \"$TIMING_READY\"\nread -r interrupt\nexec sleep 60\n"
	}
	return agenttest.Script(t, "codex", `
if [ "$1" = --version ]; then echo 'codex-cli 0.136.0'; exit; fi
`+codexAppServerHandshake("thread-abc", "turn-1")+`
root="$CODEX_ROLLOUT_TRACE_ROOT/trace-fake-thread"
mkdir -p "$root/payloads"
echo PRIVATE-RAW-TOOL-DATA > "$root/payloads/1.json"
ms=$(date +%s%3N)
seq=0
event() {
    seq=$((seq+1))
    printf '{"schema_version":1,"seq":%s,"wall_time_unix_ms":%s,"rollout_id":"fixture","thread_id":"%s","codex_turn_id":"%s","payload":{%s}}\n' \
      "$seq" "$((ms+$1))" "$2" "$3" "$4"
}
{
event 0 "" "" '"type":"rollout_started","root_thread_id":"thread-abc"'
event 0 thread-abc earlier '"type":"inference_started","inference_call_id":"history"'
event 2 thread-abc earlier '"type":"inference_completed","inference_call_id":"history"'
event 0 thread-abc turn-1 '"type":"codex_turn_started"'
event 1 thread-abc turn-1 '"type":"inference_started","inference_call_id":"one","request_payload":{"path":"payloads/1.json"}'
event 2 child child-turn '"type":"inference_started","inference_call_id":"two"'
event 6 thread-abc turn-1 '"type":"inference_failed","inference_call_id":"one","error":"PRIVATE-ERROR"'
event 7 thread-abc turn-1 '"type":"inference_started","inference_call_id":"retry"'
event 10 child child-turn '"type":"inference_completed","inference_call_id":"two"'
printf 'broken JSON\n'
event 19 thread-abc turn-1 '"type":"inference_cancelled","inference_call_id":"retry"'
event 20 thread-abc turn-1 '"type":"inference_started","inference_call_id":"lost-end"'
event 2 thread-abc turn-1 '"type":"tool_call_started","tool_call_id":"runtime-mcp","model_visible_call_id":"exec-wire","kind":{"type":"other","name":"PRIVATE-TOOL"}'
event 2 "" "" '"type":"mcp_tool_call_correlation_assigned","tool_call_id":"exec-wire","mcp_call_id":"mcp-bridge-id"'
event 4 thread-abc turn-1 '"type":"tool_call_runtime_started","tool_call_id":"runtime-mcp"'
event 13 thread-abc turn-1 '"type":"tool_call_runtime_ended","tool_call_id":"runtime-mcp","status":"completed"'
event 4 child child-turn '"type":"tool_call_started","tool_call_id":"nested-native","kind":{"type":"exec_command"}'
event 5 child child-turn '"type":"tool_call_runtime_started","tool_call_id":"nested-native"'
event 11 child child-turn '"type":"tool_call_runtime_ended","tool_call_id":"nested-native","status":"completed"'
event 8 thread-abc turn-1 '"type":"tool_call_runtime_ended","tool_call_id":"cmd","status":"completed"'
event 14 thread-abc turn-1 '"type":"tool_call_started","tool_call_id":"denied","kind":{"type":"exec_command"}'
event 16 thread-abc turn-1 '"type":"tool_call_runtime_ended","tool_call_id":"denied","status":"cancelled"'
event 22 thread-abc turn-1 '"type":"codex_turn_ended","status":"completed"'
} > "$root/trace.jsonl"
sed -n '8p' "$root/trace.jsonl" >> "$root/trace.jsonl.replay"
cat "$root/trace.jsonl.replay" >> "$root/trace.jsonl"
sleep 0.03
cat <<'ITEMS'
{"method":"item/completed","params":{"item":{"type":"mcpToolCall","id":"mcp-bridge-id","status":"completed","durationMs":99},"threadId":"thread-abc","turnId":"turn-1"}}
{"method":"item/completed","params":{"item":{"type":"commandExecution","id":"cmd","status":"completed","durationMs":4},"threadId":"thread-abc","turnId":"turn-1"}}
{"method":"item/completed","params":{"item":{"type":"commandExecution","id":"denied","status":"declined","durationMs":0},"threadId":"thread-abc","turnId":"turn-1"}}
ITEMS
cat <<'RECORDED'
`+strings.Join(codexRecordedTurn[:len(codexRecordedTurn)-1], "\n")+"\nRECORDED\n"+after)
}
