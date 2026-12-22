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

const successfulTimingTurn = `
echo '{"method":"item/completed","params":{"item":{"type":"agentMessage","text":"task output"},"threadId":"same","turnId":"turn-1"}}'
echo '{"method":"turn/completed","params":{"threadId":"same","turn":{"id":"turn-1","status":"completed"}}}'
cat >/dev/null
`

func timingCodexCLI(t *testing.T, beforeHandshake, body string) string {
	t.Helper()
	return agenttest.Script(t, "codex", `
if [ "$1" = --version ]; then echo 'codex-cli 0.162.1'; exit; fi
`+beforeHandshake+codexAppServerHandshake("same", "turn-1")+body)
}

func TestTimingSeparatesConcurrentResumesAndRefusesUnlaunchedTurns(t *testing.T) {
	bin := timingCodexCLI(t, "", successfulTimingTurn)
	r := Runner{CodexBin: bin, SessionsDir: realTempDir(t)}
	req := grantAll(Request{
		Name: "same", ResumeID: "same", Profile: codexRole("gpt-5"), Workspace: fakeWorkspace{dir: realTempDir(t)},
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
		assertUnknownTimingSession(t, report, TimingHost, "0.162.1", TimingSucceeded)
		if report.ModelCoverage.Level != TimingUnknown || report.ToolCoverage.Level != TimingUnknown {
			t.Errorf("absent evidence yielded coverage: %+v", report)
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
	r.CodexBin = filepath.Join(t.TempDir(), "absent")
	req = grantAll(req)
	if _, err := r.Run(t.Context(), req); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("absent executable: %v", err)
	}
	r.CodexBin = agenttest.Script(t, "codex", "exit 0")
	if err := os.WriteFile(r.CodexBin, []byte("#!/nonexistent-agentcore-interpreter\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(t.Context(), req); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed exec: %v", err)
	}
	if _, err := json.Marshal(req); err != nil {
		t.Fatalf("request callback entered JSON: %v", err)
	}
}

func assertUnknownTimingSession(t *testing.T, r InvocationTiming, place TimingPlacement, version string, outcome TimingOutcome) {
	t.Helper()
	if r.ID == "" || r.Backend != AgentCodex || r.Placement != place || r.Version != version || r.Outcome != outcome {
		t.Errorf("unexpected session timing: %+v", r)
	}
	if !r.Session.StartedAt.IsZero() || !r.Session.EndedAt.IsZero() ||
		r.SessionCoverage.Level != TimingUnknown || !slices.Contains(r.SessionCoverage.Reasons, TimingMissingBoundary) {
		t.Errorf("expected unknown session boundaries and coverage: %+v", r)
	}
}

func TestTimingReportsPreparedConfinedLaunch(t *testing.T) {
	l := newConfinedLayout(t)
	bin := timingCodex(t, false, "0.136.0")
	r := Runner{CodexBin: bin, Confiner: &fakeConfiner{}, SystemPaths: []Mount{{Path: l.system, Access: ReadOnly}}}
	grants := l.grants()
	grants.Tools = []string{ToolsAll}
	session, err := NewHostNone(r).Prepare(t.Context(), grants)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Release(context.Background())
	req := l.turn()
	req.Profile.Agent = AgentCodex
	calls := 0
	req.OnTiming = func(report InvocationTiming) {
		calls++
		assertUnknownTimingSession(t, report, TimingConfinedHost, "0.136.0", TimingSucceeded)
		assertCodexTiming(t, report)
		assertTimingStorageRemoved(t, l.session)
	}
	if res, err := session.Run(t.Context(), req); err != nil || res.IsError || calls != 1 {
		t.Fatalf("run: %+v, %v, reports %d", res, err, calls)
	}
}

func TestTimingReportsTimeout(t *testing.T) {
	dir := realTempDir(t)
	bin := timingCodexCLI(t, "exec sleep 60\n", "")
	r := Runner{CodexBin: bin}
	var report InvocationTiming
	profile := codexRole("gpt-5")
	profile.Timeout = 200 * time.Millisecond
	req := grantAll(Request{
		Name: "stopped", Workspace: fakeWorkspace{dir: realTempDir(t)}, SessionDir: dir,
		Profile: profile, OnTiming: func(v InvocationTiming) { report = v },
	})
	res, err := r.Run(t.Context(), req)
	if err != nil || res == nil || !res.IsError || !res.TimedOut {
		t.Fatalf("run: %+v, %v", res, err)
	}
	assertUnknownTimingSession(t, report, TimingHost, "0.162.1", TimingTimedOut)
	assertTimingStorageRemoved(t, dir)
}

func TestTimingSandboxPreservesStderrWithAReadOnlySessionMount(t *testing.T) {
	bin := timingCodexCLI(t, `
printf 'agent stderr without a newline' >&2
`, successfulTimingTurn)
	dir := realTempDir(t)
	r := Runner{CodexBin: bin, SbxBin: fakeSbx(t)}
	var report InvocationTiming
	req := grantAll(Request{
		Name: "read-only", Workspace: fakeWorkspace{dir: realTempDir(t)}, SessionDir: dir,
		Profile: Profile{Name: "builder", Agent: AgentCodex, Sandbox: SandboxSbx}, Env: map[string]string{"TASK_SESSION_DIR": dir},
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
	assertUnknownTimingSession(t, report, TimingSbx, "0.162.1", TimingSucceeded)
	raw, err := os.ReadFile(filepath.Join(dir, "stderr.log"))
	if err != nil || string(raw) != "agent stderr without a newline" {
		t.Errorf("stderr = %q, %v", raw, err)
	}
}

func TestTimingSandboxRunsTheOrdinaryTaskWhenTheGuestLacksPython(t *testing.T) {
	bin := timingCodexCLI(t, `
echo launch >> "$TASK_SESSION_DIR/launches"
[ "$TASK_VALUE" = "granted value" ] || exit 99
[ -z "${CODEX_ROLLOUT_TRACE_ROOT-}" ] || exit 99
printf 'task stderr' >&2
`, `
case "$line" in *'"text":"task input"'*) ;; *) exit 99 ;; esac
`+successfulTimingTurn)
	for _, mode := range []string{"ordinary", "timed"} {
		t.Run(mode, func(t *testing.T) {
			dir := realTempDir(t)
			r := Runner{CodexBin: bin, SbxBin: fakeSbx(t)}
			sbxDir := filepath.Dir(r.SbxBin)
			if err := os.WriteFile(filepath.Join(sbxDir, "reject-exec-python"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			req := grantAll(Request{
				Name: mode, Prompt: "task input", SessionDir: dir, Workspace: fakeWorkspace{dir: realTempDir(t)},
				Profile: Profile{Name: "builder", Agent: AgentCodex, Sandbox: SandboxSbx, VCSAccess: true, SandboxImage: "custom-template"},
				Env:     map[string]string{"TASK_SESSION_DIR": dir, "TASK_VALUE": "granted value"},
			})
			var reports []InvocationTiming
			if mode == "timed" {
				req.OnTiming = func(report InvocationTiming) { reports = append(reports, report) }
			}
			res, err := r.Run(t.Context(), req)
			if err != nil || res == nil || res.IsError || res.ExitCode != 0 || res.ResultText != "task output" || res.CostKnown {
				t.Fatalf("run: %+v, %v", res, err)
			}
			for name, want := range map[string]string{"launches": "launch\n", "stderr.log": "task stderr"} {
				if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v", name, got, err)
				}
			}
			if _, err := os.Stat(filepath.Join(sbxDir, "sbx-rm.txt")); err != nil {
				t.Errorf("sandbox removal: %v", err)
			}
			if mode == "timed" {
				if len(reports) != 1 {
					t.Fatalf("reports = %+v, want one", reports)
				}
				assertUnknownTimingSession(t, reports[0], TimingSbx, "0.162.1", TimingSucceeded)
			}
			assertTimingStorageRemoved(t, dir)
		})
	}
}

func TestTimingReportsCodexRestrictedFallback(t *testing.T) {
	primary := agenttest.Script(t, "claude", `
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
	if err != nil || res == nil || len(reports) != 1 {
		t.Fatalf("fallback: %+v, %v, reports %+v", res, err, reports)
	}
	assertUnknownTimingSession(t, reports[0], TimingHost, "0.162.1", TimingSucceeded)
	c := reports[0].Calls
	if len(c) != 1 || c[0].Kind != TimingMCPTool || c[0].ReportedDurationMS == nil || *c[0].ReportedDurationMS != 3 ||
		!c[0].Interval.StartedAt.IsZero() || !c[0].Interval.EndedAt.IsZero() {
		t.Errorf("recorded tools: %+v", c)
	}
	if reports[0].ModelCoverage.Level != TimingUnknown || reports[0].ToolCoverage.Level != TimingPartial {
		t.Errorf("recorded turn coverage: %+v", reports[0])
	}
	transcript, err := os.ReadFile(res.Transcript)
	if err != nil || !strings.Contains(string(transcript), codexRecordedTurn[6]) {
		t.Errorf("transcript missing original notification: %v", err)
	}
}

func TestTimingCodexCorrelatesEarlyItemsOnResume(t *testing.T) {
	const active = "turn-1"
	const thread = "thread-abc"
	for _, mode := range []string{"eof", "error", "reply", "ambiguous", "reply-resolves-ambiguity"} {
		t.Run(mode, func(t *testing.T) {
			inv := newInvocationTiming(AgentCodex, Profile{}, &Turn{})
			inv.codex = &codexTiming{}
			inv.report.Version = "0.162.1"
			inv.dispatched = true
			announce := func(f *codexFakeRPC, thread, turn string) {
				f.notify("turn/started", map[string]any{
					"threadId": thread, "turn": map[string]string{"id": turn, "status": "inProgress"},
				})
			}
			item := codexRecordedTurn[6]
			_, err, transcript := runCodexFakeConversation(t, codexRPCTurn{ResumeID: thread, Prompt: "new task", timing: inv}, func(f *codexFakeRPC) {
				l, _ := f.recv()
				f.respond(l.ID, map[string]any{})
				f.recv()
				l, _ = f.recv()
				if l.Method != "thread/resume" {
					t.Errorf("request = %s, want thread/resume", l.Method)
				}
				f.respond(l.ID, map[string]any{
					"thread": map[string]any{"id": thread, "turns": []map[string]string{{"id": "history"}}},
				})
				l, _ = f.recv()
				if l.Method != "turn/start" {
					t.Errorf("request = %s, want turn/start", l.Method)
				}
				announce(f, thread, "history")
				f.raw(strings.ReplaceAll(item, active, "history"))
				announce(f, "unrelated-thread", active)
				f.raw(strings.ReplaceAll(item, thread, "unrelated-thread"))
				announce(f, thread, active)
				announce(f, thread, active)
				f.raw(item)
				f.raw(item)
				f.raw(strings.ReplaceAll(item, active, "unrelated-turn"))
				f.raw(codexRecordedTurn[3])
				switch mode {
				case "eof":
				case "error":
					f.respondError(l.ID, -32603, "turn response lost")
				case "ambiguous":
					announce(f, thread, "unrelated-turn")
				case "reply", "reply-resolves-ambiguity":
					if mode == "reply-resolves-ambiguity" {
						announce(f, thread, "unrelated-turn")
					}
					f.respond(l.ID, map[string]any{"turn": map[string]string{"id": active}})
					f.raw(item)
					f.raw(codexRecordedTurn[len(codexRecordedTurn)-1])
				}
			})
			success := mode == "reply" || mode == "reply-resolves-ambiguity"
			if (err == nil) != success || !strings.Contains(transcript, item) {
				t.Fatalf("conversation = %v, transcript contains recorded item: %t", err, strings.Contains(transcript, item))
			}
			var report InvocationTiming
			var result *Result
			if success {
				result = &Result{}
			}
			inv.finish(func(v InvocationTiming) { report = v }, result, err)
			if mode == "ambiguous" {
				if len(report.Calls) != 0 || report.ToolCoverage.Level != TimingUnknown {
					t.Errorf("ambiguous timing: %+v", report)
				}
				return
			}
			if report.ToolCoverage.Level != TimingPartial || len(report.Calls) != 1 {
				t.Fatalf("tool timing: %+v", report)
			}
			call := report.Calls[0]
			if call.Kind != TimingMCPTool || call.Outcome != TimingSucceeded || call.ReportedDurationMS == nil ||
				*call.ReportedDurationMS != 3 || !call.Interval.StartedAt.IsZero() || !call.Interval.EndedAt.IsZero() {
				t.Errorf("expected the recorded execution with an unknown interval: %+v", call)
			}
		})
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
			assertUnknownTimingSession(t, report, placement, "0.136.0", TimingSucceeded)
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
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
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
	cause := errors.New("worker revoked the turn")
	cancel(cause)
	got := <-ended
	if got.result != nil || !errors.Is(got.err, cause) {
		t.Fatalf("cancelled run = %+v, %v", got.result, got.err)
	}
	if _, err := os.Stat(filepath.Join(dir, ResultFile)); !os.IsNotExist(err) {
		t.Errorf("cancelled run wrote result: %v", err)
	}
	select {
	case report := <-reported:
		assertUnknownTimingSession(t, report, TimingSbx, "0.162.1", TimingCancelled)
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
		if call.Interval.Valid() {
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
	if err == nil && !strings.Contains(string(serialized), `"session":{}`) {
		t.Errorf("unknown session boundaries entered JSON: %s", serialized)
	}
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
event 1 old-child old-child-turn '"type":"inference_started","inference_call_id":"old-child-call"'
event 0 thread-abc turn-1 '"type":"codex_turn_started"'
event 6 old-child old-child-turn '"type":"inference_completed","inference_call_id":"old-child-call"'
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
event 45 thread-abc next-turn '"type":"codex_turn_started"'
event 46 child child-turn '"type":"inference_started","inference_call_id":"late-child-call"'
event 47 child child-turn '"type":"inference_completed","inference_call_id":"late-child-call"'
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

func TestTimingExitWithDelayedOutputDoesNotSupplyBoundaries(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux process state to establish exit before output drains")
	}
	for _, placement := range []TimingPlacement{TimingHost, TimingSbx} {
		t.Run(string(placement), func(t *testing.T) {
			dir := realTempDir(t)
			pidFile := filepath.Join(dir, "cli.pid")
			release := filepath.Join(dir, "release")
			bin := timingCodexCLI(t, "", `
printf '%s\n' "$$" > "$TASK_SESSION_DIR/cli.pid"
(
    while [ ! -f "$TASK_SESSION_DIR/release" ]; do sleep 0.01; done
`+strings.TrimSuffix(successfulTimingTurn, "cat >/dev/null\n")+`
) </dev/null &
`)
			defer func() { _ = os.WriteFile(release, nil, 0o600) }()
			r := Runner{CodexBin: bin}
			req := Request{Name: "delayed-output", SessionDir: dir, Workspace: fakeWorkspace{dir: realTempDir(t)},
				Profile: codexRole("gpt-5"), Env: map[string]string{"TASK_SESSION_DIR": dir}}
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
			eventually(t, "CLI exit while its child holds stdout open", func() bool {
				pid, err := os.ReadFile(pidFile)
				if err != nil {
					return false
				}
				stat, err := os.ReadFile(filepath.Join("/proc", strings.TrimSpace(string(pid)), "stat"))
				return os.IsNotExist(err) || strings.HasPrefix(string(stat[strings.LastIndexByte(string(stat), ')')+1:]), " Z ")
			})
			select {
			case err := <-done:
				t.Fatalf("run returned before its child sent the terminal event: %v", err)
			default:
			}
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			select {
			case report := <-reports:
				assertUnknownTimingSession(t, report, placement, "0.162.1", TimingSucceeded)
			default:
				t.Fatal("run returned before the timing callback")
			}
		})
	}
}

func TestTimingDoesNotTreatWrapperStartAsCLILaunch(t *testing.T) {
	for _, sandbox := range []string{SandboxSbx, SandboxNone} {
		for _, outcome := range []string{"exec-failure", "early-exit", "profile-rejection"} {
			if sandbox == SandboxSbx && outcome == "profile-rejection" {
				continue
			}
			t.Run(sandbox+"/"+outcome, func(t *testing.T) {
				cli := timingCodexCLI(t, "exit 127\n", "")
				if outcome == "exec-failure" {
					if err := os.WriteFile(cli, []byte("#!/nonexistent-agentcore-interpreter\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				l := newConfinedLayout(t)
				req := l.turn()
				req.Profile.Agent = AgentCodex
				req.Profile.Sandbox = sandbox
				req.Env["TASK_SESSION_DIR"] = l.session
				r := Runner{CodexBin: cli}
				placement := TimingConfinedHost
				if sandbox == SandboxSbx {
					placement = TimingSbx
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
				version := "0.162.1"
				if outcome != "early-exit" {
					version = ""
				}
				if sandbox == SandboxSbx && outcome == "exec-failure" {
					if len(reports) != 0 {
						t.Fatalf("known exec failure reported an invocation: %+v", reports)
					}
					return
				}
				if len(reports) != 1 {
					t.Fatalf("reports = %+v, want one with unknown boundaries", reports)
				}
				assertUnknownTimingSession(t, reports[0], placement, version, TimingFailed)
				if len(reports[0].Calls) != 0 {
					t.Errorf("wrapper exit produced calls: %+v", reports[0])
				}
				assertTimingStorageRemoved(t, l.session)
			})
		}
	}
}

func TestTimingSkipsOtherBackendsContainersAndOptOut(t *testing.T) {
	for _, mode := range []string{"other-backend", "container", "opt-out"} {
		t.Run(mode, func(t *testing.T) {
			dir := realTempDir(t)
			bin := agenttest.Script(t, "codex", `
if [ "$1" = --version ]; then
    touch "$TASK_SESSION_DIR/unexpected-version-probe"
    exit 1
fi
[ -z "${CODEX_ROLLOUT_TRACE_ROOT-}" ] || exit 99
`+codexAppServerHandshake("same", "turn-1")+successfulTimingTurn)
			r := Runner{CodexBin: bin, PiBin: agenttest.Script(t, "pi", `
if [ "$1" = --version ]; then touch "$TASK_SESSION_DIR/unexpected-version-probe"; exit 1; fi
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop"}}'
`)}
			req := Request{Name: mode, SessionDir: dir, Workspace: fakeWorkspace{dir: realTempDir(t)},
				Profile: codexRole("gpt-5"), Env: map[string]string{"TASK_SESSION_DIR": dir},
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
	assertUnknownTimingSession(t, report, TimingHost, "0.162.2", TimingSucceeded)
	if !slices.Contains(report.ModelCoverage.Reasons, TimingUnsupportedVersion) ||
		report.ModelCoverage.Level != TimingUnknown || report.ToolCoverage.Level != TimingUnknown || len(report.Calls) != 0 {
		t.Errorf("unsupported version produced call timing: %+v", report)
	}
}
