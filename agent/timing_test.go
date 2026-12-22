package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
			r := Runner{CodexBin: timingCodex(t, false, "0.136.0")}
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
	r := Runner{CodexBin: timingCodex(t, true, "0.162.1"), SbxBin: fakeSbx(t)}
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
	wantMeasured := []string{"model_request:cancelled:12ms", "model_request:failed:5ms", "model_request:succeeded:8ms", "native_tool:succeeded:6ms"}
	wantPartial := []string{"mcp_tool:failed:2", "mcp_tool:succeeded:3", "mcp_tool:succeeded:9", "model_request:"}
	if report.Version == "0.136.0" {
		wantMeasured = append(wantMeasured, "native_tool:succeeded:4ms")
		slices.Sort(wantMeasured)
	} else {
		wantPartial = append(wantPartial, "native_tool:succeeded:4")
	}
	if !slices.Equal(measured, wantMeasured) {
		t.Errorf("measured calls = %v, want %v", measured, wantMeasured)
	}
	if !slices.Equal(partial, wantPartial) {
		t.Errorf("partial calls = %v, want %v", partial, wantPartial)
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

func timingCodex(t *testing.T, pause bool, version string) string {
	t.Helper()
	after := "cat <<'RECORDED'\n" + codexRecordedTurn[len(codexRecordedTurn)-1] + "\nRECORDED\ncat >/dev/null\n"
	if pause {
		// Read the interrupt, then block in the agent until cmd.Cancel
		// removes its sandbox. EOF is delivered only after the client dies.
		after = "touch \"$TIMING_READY\"\nread -r interrupt\nexec sleep 60\n"
	}
	return agenttest.Script(t, "codex", `
if [ "$1" = --version ]; then echo 'codex-cli `+version+`'; exit; fi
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
runtime() {
    payload=$8
    printf '{"call_id":"%s",%s\n' "$4" "${payload#?}" > "$root/payloads/$7.json"
    event "$1" "$2" "$3" '"type":"tool_call_runtime_'$5'","tool_call_id":"'$4'","status":"'$6'","runtime_payload":{"raw_payload_id":"raw_payload:'$7'","path":"payloads/'$7'.json","kind":{"type":"tool_runtime_event"}}'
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
event 1 thread-abc turn-1 '"type":"tool_call_started","tool_call_id":"runtime-mcp","model_visible_call_id":"exec-wire","kind":{"type":"other","name":"PRIVATE-TOOL"}'
runtime 2 thread-abc turn-1 exec-wire started '' 2 '{"invocation":{"server":"test","tool":"test"}}'
event 30 "" "" '"type":"mcp_tool_call_correlation_assigned","tool_call_id":"exec-wire","mcp_call_id":"mcp-bridge-id"'
runtime 40 thread-abc turn-1 exec-wire ended completed 3 '{"invocation":{"server":"test","tool":"test"},"duration":{"secs":0,"nanos":9000000},"result":{"Ok":{}}}'
runtime 3 thread-abc turn-1 cancelled started '' 4 '{"invocation":{"server":"test","tool":"test"}}'
runtime 41 thread-abc turn-1 cancelled ended failed 5 '{"invocation":{"server":"test","tool":"test"},"duration":{"secs":0,"nanos":0},"result":{"Err":"PRIVATE"}}'
runtime 4 child child-turn skipped started '' 6 '{"invocation":{"server":"test","tool":"test"}}'
runtime 42 child child-turn skipped ended failed 7 '{"invocation":{"server":"test","tool":"test"},"duration":{"secs":0,"nanos":0},"result":{"Err":"PRIVATE"}}'
runtime 43 child child-turn failed-execution ended failed 8 '{"invocation":{"server":"test","tool":"test"},"duration":{"secs":0,"nanos":2000000},"result":{"Err":"PRIVATE"}}'
event 5 child child-turn '"type":"tool_call_runtime_started","tool_call_id":"unknown-runtime"'
event 39 child child-turn '"type":"tool_call_runtime_ended","tool_call_id":"unknown-runtime","status":"completed"'
event 4 child child-turn '"type":"tool_call_started","tool_call_id":"nested-native","kind":{"type":"exec_command"}'
runtime 5 child child-turn nested-native started '' 9 '{"source":"unified_exec_startup","process_id":"one","started_at_ms":'"$((ms+5))"'}'
native_end=11
if [ '`+version+`' = 0.162.1 ]; then native_end=25; fi
runtime "$native_end" child child-turn nested-native ended completed 10 '{"source":"unified_exec_startup","process_id":"one","status":"completed","completed_at_ms":'"$((ms+native_end))"',"duration":{"secs":0,"nanos":6000000}}'
runtime 8 thread-abc turn-1 cmd ended completed 11 '{"source":"agent","status":"completed","completed_at_ms":'"$((ms+8))"',"duration":{"secs":0,"nanos":4000000}}'
event 14 thread-abc turn-1 '"type":"tool_call_started","tool_call_id":"denied","kind":{"type":"exec_command"}'
runtime 16 thread-abc turn-1 denied ended cancelled 12 '{"source":"agent","status":"declined","completed_at_ms":'"$((ms+16))"',"duration":{"secs":0,"nanos":0}}'
event 44 thread-abc turn-1 '"type":"codex_turn_ended","status":"completed"'
} > "$root/trace.jsonl"
sed -n '8p' "$root/trace.jsonl" >> "$root/trace.jsonl.replay"
cat "$root/trace.jsonl.replay" >> "$root/trace.jsonl"
sleep 0.06
cat <<'ITEMS'
{"method":"item/completed","params":{"item":{"type":"mcpToolCall","id":"mcp-bridge-id","status":"completed","durationMs":9},"threadId":"thread-abc","turnId":"turn-1"}}
{"method":"item/completed","params":{"item":{"type":"dynamicToolCall","id":"client-wait","status":"failed","success":false,"durationMs":700},"threadId":"thread-abc","turnId":"turn-1"}}
{"method":"item/started","params":{"item":{"type":"mcpToolCall","id":"cancelled","status":"inProgress"},"threadId":"thread-abc","turnId":"turn-1","startedAtMs":1}}
{"method":"item/completed","params":{"item":{"type":"mcpToolCall","id":"cancelled","status":"failed","durationMs":0},"threadId":"thread-abc","turnId":"turn-1","completedAtMs":1111}}
{"method":"item/completed","params":{"item":{"type":"commandExecution","id":"cmd","status":"completed","durationMs":4},"threadId":"thread-abc","turnId":"turn-1"}}
{"method":"item/completed","params":{"item":{"type":"commandExecution","id":"denied","status":"declined","durationMs":0},"threadId":"thread-abc","turnId":"turn-1"}}
ITEMS
cat <<'RECORDED'
`+strings.Join(codexRecordedTurn[:len(codexRecordedTurn)-1], "\n")+"\nRECORDED\n"+after)
}

type timingStreamGate struct {
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (g *timingStreamGate) Write(p []byte) (int, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.resume
	return len(p), nil
}

func TestTimingExitPrecedesBlockedStreamConsumer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux process state to establish exit while the stream is blocked")
	}
	for _, placement := range []TimingPlacement{TimingHost, TimingSbx} {
		t.Run(string(placement), func(t *testing.T) {
			dir := realTempDir(t)
			pidFile := filepath.Join(dir, "cli.pid")
			bin := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then echo '2.1.353 (Claude Code)'; exit; fi
printf '%s\n' "$$" > "$CLI_PID_FILE"
echo '{"type":"result","subtype":"success"}'
`)
			gate := &timingStreamGate{entered: make(chan struct{}), resume: make(chan struct{})}
			release := sync.OnceFunc(func() { close(gate.resume) })
			defer release()
			r := Runner{ClaudeBin: bin, Stream: gate}
			req := Request{Name: "slow-consumer", SessionDir: dir, Workspace: fakeWorkspace{dir: realTempDir(t)},
				Profile: Profile{Name: "builder"}, Env: map[string]string{"CLI_PID_FILE": pidFile, "TASK_SESSION_DIR": dir}}
			if placement == TimingSbx {
				req.Profile.Sandbox = SandboxSbx
				r.SbxBin = fakeSbx(t)
			}
			reports := make(chan InvocationTiming, 1)
			req.OnTiming = func(report InvocationTiming) { reports <- report }
			done := make(chan error, 1)
			go func() {
				_, err := r.Run(t.Context(), grantAll(req))
				done <- err
			}()
			select {
			case <-gate.entered:
			case err := <-done:
				t.Fatalf("run ended before writing to the stream: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("stream did not receive the CLI result")
			}
			pid, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, "CLI exit with the stream still blocked", func() bool {
				stat, err := os.ReadFile(filepath.Join("/proc", strings.TrimSpace(string(pid)), "stat"))
				return os.IsNotExist(err) || strings.HasPrefix(string(stat[strings.LastIndexByte(string(stat), ')')+1:]), " Z ")
			})
			// Hold the real stream open beyond the separately observed exit.
			time.Sleep(300 * time.Millisecond)
			releasedAt := time.Now()
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var report InvocationTiming
			select {
			case report = <-reports:
			default:
				t.Fatal("run returned before the timing callback")
			}
			assertTimingSession(t, report, AgentClaude, placement, "2.1.353", TimingSucceeded)
			if !report.Session.EndedAt.Before(releasedAt.Add(-150 * time.Millisecond)) {
				t.Errorf("CLI exit %v includes the blocked stream through %v", report.Session.EndedAt, releasedAt)
			}
		})
	}
}

func TestTimingDistinguishesWrapperFailureFromEarlyCLIExit(t *testing.T) {
	for _, placement := range []TimingPlacement{TimingConfinedHost, TimingSbx} {
		for _, outcome := range []string{"exec-failure", "early-exit", "profile-rejection"} {
			if placement == TimingSbx && outcome == "profile-rejection" {
				continue
			}
			t.Run(string(placement)+"/"+outcome, func(t *testing.T) {
				cli := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then echo '2.1.353 (Claude Code)'; exit; fi
exit 127
`)
				if outcome == "exec-failure" {
					if err := os.WriteFile(cli, []byte("#!/nonexistent-agentcore-interpreter\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				l := newConfinedLayout(t)
				req := l.turn()
				req.Env["TASK_SESSION_DIR"] = l.session
				r := Runner{ClaudeBin: cli}
				if placement == TimingSbx {
					req.Profile.Sandbox = SandboxSbx
					r.SbxBin = fakeSbx(t)
				} else {
					req.Profile.Confine = true
					wrapper := "shift 2\nexec \"$@\"\n"
					if outcome == "profile-rejection" {
						wrapper = "echo 'profile rejected' >&2\nexit 127\n"
					}
					r.Confiner = seatbeltConfiner{bin: agenttest.Script(t, "sandbox-exec", wrapper)}
					r.SystemPaths = []Mount{{Path: "/usr/bin", Access: ReadOnly}, {Path: "/bin", Access: ReadOnly}}
				}
				var reports []InvocationTiming
				req.OnTiming = func(report InvocationTiming) { reports = append(reports, report) }
				res, err := r.Run(t.Context(), grantAll(req))
				if err != nil || res == nil || !res.IsError || res.ExitCode != 127 {
					t.Fatalf("run = %+v, %v", res, err)
				}
				if outcome == "early-exit" {
					if len(reports) != 1 {
						t.Fatalf("launched CLI reports = %+v", reports)
					}
					assertTimingSession(t, reports[0], AgentClaude, placement, "2.1.353", TimingFailed)
					return
				}
				for _, report := range reports {
					if !report.Session.StartedAt.IsZero() || !report.Session.EndedAt.IsZero() || report.SessionCoverage.Level != TimingUnknown {
						t.Errorf("failure before CLI start acquired a session interval: %+v", report)
					}
				}
			})
		}
	}
}

func TestTimingSkipsOtherBackendsContainersAndOptOut(t *testing.T) {
	for _, mode := range []string{"other-backend", "container", "opt-out"} {
		t.Run(mode, func(t *testing.T) {
			dir := realTempDir(t)
			body := `
if [ "$1" = --version ]; then
    touch "$TASK_SESSION_DIR/unexpected-version-probe"
fi
echo '{"type":"result","subtype":"success"}'
`
			r := Runner{ClaudeBin: agenttest.Script(t, "claude", body), PiBin: agenttest.Script(t, "pi", body+`
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop"}}'
`)}
			req := Request{Name: mode, SessionDir: dir, Workspace: fakeWorkspace{dir: realTempDir(t)},
				Profile: Profile{Name: "builder"}, Env: map[string]string{"TASK_SESSION_DIR": dir},
				OnTiming: func(r InvocationTiming) { t.Errorf("excluded run produced a timing report: %+v", r) }}
			switch mode {
			case "other-backend":
				req.Profile.Agent = AgentPi
			case "container":
				req.Profile.Sandbox = SandboxContainer
				req.Profile.SandboxImage = "img"
				r.DockerBin = fakeDocker(t, "img")
			case "opt-out":
				req.OnTiming = nil
			}
			res, err := r.Run(t.Context(), grantAll(req))
			if err != nil || res == nil || res.IsError {
				t.Fatalf("excluded run = %+v, %v", res, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "unexpected-version-probe")); !os.IsNotExist(err) {
				t.Errorf("excluded run performed a version probe: %v", err)
			}
			assertTimingStorageRemoved(t, dir)
		})
	}
}

func TestTimingRecoversAnExitAfterALostLaunchMarker(t *testing.T) {
	timing := &invocationTiming{report: InvocationTiming{ID: "fixture"}}
	report := []byte("CLI stderr\x1efixture start \x1efixture end 1700000000001\x1eafter")
	stderr := timing.readClock(report)
	if got := string(stderr); got != "CLI stderr\x1efixture start after" {
		t.Errorf("remaining stderr = %q", got)
	}
	if !timing.report.Session.StartedAt.IsZero() || !timing.report.Session.EndedAt.Equal(time.UnixMilli(1700000000001)) {
		t.Errorf("independent boundaries = %+v", timing.report.Session)
	}
}

func TestTimingCodexKeepsUnverifiedVersionUnknown(t *testing.T) {
	bin := agenttest.Script(t, "codex", `
if [ "$1" = --version ]; then echo 'codex-cli 0.162.2'; exit; fi
`+codexAppServerHandshake("thread-abc", "turn-1")+
		"cat <<'RECORDED'\n"+strings.Join(codexRecordedTurn, "\n")+"\nRECORDED\ncat >/dev/null\n")
	r := Runner{CodexBin: bin, SessionsDir: realTempDir(t)}
	var report InvocationTiming
	req := grantAll(Request{Name: "unsupported-version", Workspace: fakeWorkspace{dir: realTempDir(t)},
		Profile: codexRole("gpt-5"), OnTiming: func(value InvocationTiming) { report = value }})
	res, err := r.Run(t.Context(), req)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("run = %+v, %v", res, err)
	}
	assertTimingSession(t, report, AgentCodex, TimingHost, "0.162.2", TimingSucceeded)
	if !slices.Contains(report.ModelCoverage.Reasons, TimingUnsupportedVersion) ||
		report.ModelCoverage.Level != TimingUnknown || report.ToolCoverage.Level != TimingUnknown || len(report.Calls) != 0 {
		t.Errorf("unsupported version produced call timing: %+v", report)
	}
}
