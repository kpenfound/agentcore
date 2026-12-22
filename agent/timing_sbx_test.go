package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kpenfound/agentcore/agent/agenttest"
	"github.com/kpenfound/agentcore/vcs"
)

const timingFixtureEnv = "AGENTCORE_TEST_TIMING_FIXTURE"
const timingBridgeID = "fixture-mcp-bridge"
const timingFakeStderr = "codex stderr without a newline"

func TestTimingSbxQualifiesOsmiaGrants(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the observer runs in a Linux guest")
	}
	for _, writable := range []bool{true, false} {
		role := "reviewer"
		if writable {
			role = "builder"
		}
		t.Run(role, func(t *testing.T) {
			runTimingSbxFixture(t, "normal", role, writable, func(report InvocationTiming, started, returned time.Time) {
				if !report.ValidateSession() || report.SessionCoverage.Level != TimingPartial {
					t.Fatalf("session did not qualify: %+v", report)
				}
				e := report.SessionEvidence
				t.Logf("session %s max inflation %dms (start %dms, exit %dms)", report.Session.EndedAt.Sub(report.Session.StartedAt), *e.MaxDurationInflationMS, *e.Start.MaxEarlyMS, *e.End.MaxLateMS)
				if report.Session.StartedAt.Before(started) || !report.Session.EndedAt.Before(returned.Add(-100*time.Millisecond)) {
					t.Errorf("session %+v includes post-exit output drain before %v", report.Session, returned)
				}
				assertSbxFixtureCalls(t, report)
			})
		})
	}
}

func TestTimingSbxRejectsShortAndDelayedExitBrackets(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the observer runs in a Linux guest")
	}
	for _, mode := range []string{"short", "delayed"} {
		t.Run(mode, func(t *testing.T) {
			runTimingSbxFixture(t, mode, "builder", true, func(report InvocationTiming, _, _ time.Time) {
				if report.ValidateSession() || report.SessionCoverage.Level != TimingUnknown {
					t.Fatalf("unsafe timing qualified: %+v", report)
				}
				e := report.SessionEvidence
				if e.Observed == nil || e.Observed.Launch.StartedAt.IsZero() || e.Observed.Exit.EndedAt.IsZero() {
					t.Fatalf("independent readings were lost: %+v", report)
				}
				t.Logf("rejected %s launch %+v exit %+v reasons %v", mode, e.Observed.Launch, e.Observed.Exit, report.SessionCoverage.Reasons)
				if mode == "delayed" {
					if !slices.Contains(report.SessionCoverage.Reasons, TimingUncertaintyExceeded) ||
						e.End == nil || e.End.MaxLateMS == nil || *e.End.MaxLateMS < 100 {
						t.Fatalf("missing observed scheduling delay: %+v", report)
					}
					assertSbxFixtureCalls(t, report)
				}
			})
		})
	}
}

func TestTimingSbxInterruptedNativeKeepsLaunchAndCalls(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the observer runs in a Linux guest")
	}
	runTimingSbxFixture(t, "cancel", "builder", true, func(report InvocationTiming, _, _ time.Time) {
		e := report.SessionEvidence
		if report.Outcome != TimingCancelled || report.ValidateSession() || e.Observed == nil ||
			!e.Observed.Launch.Valid() || e.Observed.Exit != (TimingInterval{}) {
			t.Fatalf("interrupted launch evidence was lost: %+v", report)
		}
		for _, kind := range []TimingKind{TimingModel, TimingNativeTool} {
			if !slices.ContainsFunc(report.Calls, func(c CallTiming) bool {
				return c.Kind == kind && c.Interval.Valid()
			}) {
				t.Errorf("%s evidence was lost on hard removal: %+v", kind, report.Calls)
			}
		}
	})
}

func TestTimingSbxCleanupPreservesCLIOutcome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the observer runs in a Linux guest")
	}
	// Hold private deletion after the child has exited. The marker controls
	// when the caller cancels, independently of app-server completion.
	observer := sbxObserver
	t.Cleanup(func() { sbxObserver = observer })
	sbxObserver = strings.Replace(observer, `if __name__ == "__main__":`, `
if sys.argv[1] == "run":
    if os.path.exists("hold-final-scan"):
        scan = Rollout.scan
        def delayed_scan(self, final):
            if final:
                time.sleep(6)
            else:
                scan(self, final)
        Rollout.scan = delayed_scan

    remove = shutil.rmtree
    def delayed_remove(root):
        with open("cleanup-started", "w"):
            pass
        until = time.monotonic() + 5
        while not os.path.exists("cleanup-release") and time.monotonic() < until:
            time.sleep(0.005)
        remove(root)
    shutil.rmtree = delayed_remove

if __name__ == "__main__":`, 1)
	for _, mode := range []string{"cleanup-timeout", "cleanup-cancel-failed", "overrun"} {
		t.Run(mode, func(t *testing.T) {
			runTimingSbxFixture(t, mode, "builder", true, func(report InvocationTiming, _, _ time.Time) {
				observed := report.SessionEvidence.Observed
				if mode == "overrun" {
					if report.Outcome != TimingTimedOut || report.ValidateSession() {
						t.Fatalf("live CLI at deadline: %+v", report)
					}
				} else {
					want := TimingSucceeded
					if mode == "cleanup-cancel-failed" {
						want = TimingFailed
					}
					// Exit status must survive even if procfs cannot
					// establish the native launch for timing.
					if report.Outcome != want || observed != nil && observed.Launch.Valid() && !observed.Exit.Valid() {
						t.Fatalf("exit before interruption: %+v", report)
					}
				}
				assertSbxFixtureCalls(t, report)
				if mode == "cleanup-timeout" && (!slices.Contains(report.ModelCoverage.Reasons, TimingIncompleteSource) ||
					!slices.Contains(report.ToolCoverage.Reasons, TimingIncompleteSource)) {
					t.Fatalf("abandoned final scan did not mark loss: %+v", report)
				}
			})
		})
	}
}

func TestTimingSbxContradictedEnclosureKeepsCalls(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the observer runs in a Linux guest")
	}
	for _, mode := range []string{"late-inference", "early-tool-edge"} {
		t.Run(mode, func(t *testing.T) {
			runTimingSbxFixture(t, mode, "builder", true, func(report InvocationTiming, _, _ time.Time) {
				e := report.SessionEvidence
				if report.ValidateSession() || report.Session != (TimingInterval{}) ||
					report.SessionCoverage.Level != TimingUnknown || e.Quality != TimingQualityUnknown ||
					!slices.Contains(report.SessionCoverage.Reasons, TimingCallOutsideSession) {
					t.Fatalf("contradicted session still qualifies: %+v", report)
				}
				if e.Observed == nil || !e.Observed.Launch.Valid() || !e.Observed.Exit.Valid() {
					t.Fatalf("independent brackets lost: %+v", report)
				}
				claim := report
				claim.SessionEvidence.Quality = TimingBounded
				claim.SessionCoverage = TimingCoverage{Level: TimingPartial}
				claim.Session = TimingInterval{StartedAt: e.Observed.Launch.StartedAt, EndedAt: e.Observed.Exit.EndedAt}
				uncontested := claim
				uncontested.Calls = nil
				if !uncontested.ValidateSession() {
					t.Fatalf("fixture did not produce a qualifying enclosure: %+v", uncontested)
				}
				wire, err := json.Marshal(claim)
				var decoded InvocationTiming
				if err != nil || json.Unmarshal(wire, &decoded) != nil || decoded.ValidateSession() {
					t.Fatalf("received contradictory claim qualified: %s, %v", wire, err)
				}
				var model, native, outside bool
				for _, call := range decoded.Calls {
					model = model || call.Kind == TimingModel && call.Interval.Valid() &&
						!call.Interval.EndedAt.After(claim.Session.EndedAt)
					native = native || call.Kind == TimingNativeTool && call.Interval.Valid()
					if mode == "late-inference" {
						outside = outside || call.Kind == TimingModel && call.Interval.Valid() &&
							call.Interval.EndedAt.After(claim.Session.EndedAt)
					} else {
						outside = outside || call.Kind == TimingNativeTool && call.Interval.EndedAt.IsZero() &&
							call.Interval.StartedAt.Before(claim.Session.StartedAt) && validTimingTime(call.Interval.StartedAt)
					}
				}
				if !model || !native || !outside || len(decoded.Calls) != 5 ||
					report.ModelCoverage.Level != TimingPartial || report.ToolCoverage.Level != TimingPartial {
					t.Fatalf("valid calls and independent coverage must survive: %+v", decoded)
				}
			})
		})
	}
}

func runTimingSbxFixture(t *testing.T, mode, role string, writable bool, check func(InvocationTiming, time.Time, time.Time)) {
	t.Helper()
	l := newSbxLayout(t)
	work, access := l.work, ReadWrite
	if !writable {
		work, access = filepath.Join(l.session, "scratch"), ReadOnly
		if err := os.Mkdir(work, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ready, release := filepath.Join(work, "ready"), filepath.Join(work, "release")
	if mode == "cleanup-timeout" {
		if err := os.WriteFile(filepath.Join(work, "hold-final-scan"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tools := []string{}
	if writable {
		tools = []string{"apply_patch", "shell", "update_plan"}
	}
	config, origins := codexConfigAnswer(tools)
	server := newHostListener(t, "fixture-mcp-secret")
	bin, _ := agenttest.CodexAppServer(t, agenttest.CodexAppServerScript{
		ThreadID: "fixture-thread", TurnID: "fixture-turn",
		ConfigResult:     map[string]any{"config": config, "origins": origins},
		InitializeResult: map[string]any{"userAgent": "codex/0.162.1"},
		Pause:            &agenttest.CodexAppServerPause{ReadyFile: ready, ReleaseFile: release},
		Actions: []agenttest.CodexAppServerAction{
			{Notify: &agenttest.CodexAppServerMessage{Method: "item/completed", Params: map[string]any{
				"threadId": "fixture-thread", "turnId": "fixture-turn", "item": map[string]any{
					"type": "mcpToolCall", "id": timingBridgeID, "durationMs": 25, "status": "completed",
				},
			}}},
			{Notify: &agenttest.CodexAppServerMessage{Method: "turn/completed", Params: map[string]any{
				"threadId": "fixture-thread", "turn": map[string]any{"id": "fixture-turn", "status": "completed"},
			}}},
		},
	})
	t.Setenv(timingFixtureEnv, mode)
	t.Setenv("TIMING_FIXTURE_DIR", work)
	r := Runner{CodexBin: bin, SbxBin: fakeSbx(t)}
	// Model disposal of guest-local storage when an actual interruption
	// runs sbx rm. The fake otherwise only records that command.
	if mode == "cancel" || mode == "overrun" {
		script := string(mustReadTimingFixture(t, r.SbxBin))
		script = strings.Replace(script, "\nrm)\n", `
rm)
  if [ -f "$TIMING_FIXTURE_DIR/raw-path" ]; then
    raw="$(cat "$TIMING_FIXTURE_DIR/raw-path")"
    case "$raw" in /tmp/.agentcore-codex-*) rm -rf -- "$raw" ;; esac
  fi
`, 1)
		if err := os.WriteFile(r.SbxBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	g := Grants{
		Mounts: []Mount{{Path: l.work, Access: access}, {Path: l.session, Access: ReadOnly}},
		Env:    []string{"TASK_SESSION_DIR", "HOST_TOKEN", "LC_CTYPE"}, VCS: writable,
		Tools:       append(tools, "mcp__tools"),
		HostServers: []HostServer{{Name: "tools", Port: server.port}},
	}
	if !writable {
		g.Mounts = append(g.Mounts, Mount{Path: work, Access: ReadWrite})
	}
	s, err := NewSbx(r, AgentCodex, "osmia:latest").Prepare(t.Context(), g)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Release(t.Context()) })
	var reports []InvocationTiming
	req := Request{
		Name: role, Workspace: vcs.Directory(work), SessionDir: l.session,
		Profile: Profile{Name: role, Timeout: 15 * time.Second, MCP: map[string]MCPEntry{
			"tools": {Type: "http", URL: fmt.Sprintf("http://host.docker.internal:%d/mcp", server.port), BearerTokenEnv: "HOST_TOKEN"},
		}}, Env: map[string]string{"TASK_SESSION_DIR": l.session, "HOST_TOKEN": "fixture-mcp-secret", "LC_CTYPE": "C"},
		OnTiming: func(report InvocationTiming) {
			reports = append(reports, report)
			if path, err := os.ReadFile(filepath.Join(work, "raw-path")); err == nil {
				if _, err := os.Stat(string(path)); !os.IsNotExist(err) {
					t.Errorf("rollout directory still present at callback: %v", err)
				}
			}
		},
	}
	if mode == "cleanup-timeout" || mode == "overrun" {
		req.Profile.Timeout = 4 * time.Second
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("fixture worker revoked")
	if mode == "cancel" {
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(filepath.Join(work, "trace-complete")); err == nil {
					cancel(cause)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	if strings.HasPrefix(mode, "cleanup-") {
		released := make(chan struct{})
		defer func() {
			cancel(nil)
			<-released
		}()
		go func() {
			defer close(released)
			for ctx.Err() == nil {
				if _, err := os.Stat(filepath.Join(work, "cleanup-started")); err == nil {
					if mode == "cleanup-cancel-failed" {
						cancel(cause)
						time.Sleep(150 * time.Millisecond)
					} else {
						// The child ran for about two seconds. Hold cleanup
						// beyond the four-second profile deadline.
						time.Sleep(2500 * time.Millisecond)
					}
					if err := os.WriteFile(filepath.Join(work, "cleanup-release"), nil, 0o600); err != nil {
						t.Error(err)
					}
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	started := time.Now()
	result, err := s.Run(ctx, req)
	returned := time.Now()
	if mode == "cleanup-timeout" && returned.Sub(started) >= 8*time.Second {
		t.Fatal("the runner waited for the abandoned final scan")
	}
	if mode == "overrun" && (returned.Sub(started) >= 9*time.Second ||
		!bytes.Contains(mustReadTimingFixture(t, filepath.Join(l.session, TranscriptFile)), []byte("turn/completed"))) {
		t.Fatal("the profile deadline did not stop a live CLI after RPC completion")
	}
	if mode == "cancel" {
		if !errors.Is(err, cause) || result != nil {
			t.Fatalf("cancelled run = %+v, %v", result, err)
		}
		if _, err := os.Stat(filepath.Join(l.session, ResultFile)); !os.IsNotExist(err) {
			t.Fatalf("cancelled run wrote a result: %v", err)
		}
		mustReadTimingFixture(t, filepath.Join(filepath.Dir(r.SbxBin), "sbx-rm.txt"))
	} else {
		if err != nil || result == nil {
			t.Fatalf("run = %+v, %v, reports = %+v", result, err, reports)
		}
		var stored Result
		if err := json.Unmarshal(mustReadTimingFixture(t, filepath.Join(l.session, ResultFile)), &stored); err != nil {
			t.Fatal(err)
		}
		for _, got := range []*Result{result, &stored} {
			switch mode {
			case "overrun":
				if !got.TimedOut || !got.IsError || got.ExitCode != -1 || got.ErrorSubtype != "timeout" {
					t.Fatalf("live CLI escaped its deadline: %+v", got)
				}
			case "cleanup-cancel-failed":
				if got.TimedOut || !got.IsError || got.ExitCode != 23 || got.ErrorSubtype != "exit_23" {
					t.Fatalf("cleanup hid failed CLI status: %+v", got)
				}
			default:
				if got.TimedOut || got.IsError != (mode == "short") {
					t.Fatalf("run = %+v, reports = %+v", got, reports)
				}
			}
		}
	}
	if len(reports) != 1 {
		t.Fatalf("expected one callback: %+v", reports)
	}
	report := reports[0]
	check(report, started, returned)
	wire, err := json.Marshal(report)
	var decoded InvocationTiming
	if err != nil || json.Unmarshal(wire, &decoded) != nil || decoded.ValidateSession() != report.ValidateSession() {
		t.Fatalf("report round trip failed: %s, %v", wire, err)
	}
	if result != nil && mode != "short" {
		stderr, err := os.ReadFile(filepath.Join(l.session, "stderr.log"))
		if err != nil || string(stderr) != timingFakeStderr {
			t.Fatalf("agent stderr = %q, %v", stderr, err)
		}
		for _, data := range [][]byte{wire, mustReadTimingFixture(t, result.Transcript), stderr} {
			if bytes.Contains(data, []byte("PRIVATE-DIAGNOSTIC")) || bytes.Contains(data, []byte(timingFramePrefix)) {
				t.Fatalf("observer data leaked: %q", data)
			}
		}
		rawDir := string(mustReadTimingFixture(t, filepath.Join(work, "raw-path")))
		if !strings.HasPrefix(rawDir, "/tmp/.agentcore-codex-") || inside(l.session, rawDir) || inside(l.work, rawDir) {
			t.Errorf("rollout was written in a granted mount: %q", rawDir)
		}
		if _, err := os.Stat(rawDir); !os.IsNotExist(err) {
			t.Errorf("rollout directory cleanup: %v", err)
		}
	}
	create := string(mustReadTimingFixture(t, filepath.Join(filepath.Dir(r.SbxBin), "sbx-create.txt")))
	if !strings.Contains(create, l.session+":ro\n") || !strings.Contains(create, l.work+map[bool]string{true: "\n", false: ":ro\n"}[writable]) {
		t.Errorf("unexpected grants on sbx create: %s", create)
	}
}

func mustReadTimingFixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertSbxFixtureCalls(t *testing.T, report InvocationTiming) {
	t.Helper()
	var model, native, mcp, reversed bool
	for _, call := range report.Calls {
		switch call.Kind {
		case TimingModel:
			model = model || call.Interval.Valid()
			reversed = reversed || call.Observed != nil && call.Interval == (TimingInterval{})
		case TimingNativeTool:
			native = call.Interval.Valid() && call.ReportedDurationMS != nil && *call.ReportedDurationMS == 14
		case TimingMCPTool:
			mcp = !call.Interval.Valid() && call.ReportedDurationMS != nil && *call.ReportedDurationMS == 25 &&
				call.MCPCorrelation == MCPBridgeCorrelation(report.ID, timingBridgeID)
		}
	}
	if !model || !native || !mcp || !reversed || len(report.Calls) != 4 ||
		report.ModelCoverage.Level != TimingPartial || report.ToolCoverage.Level != TimingPartial {
		t.Fatalf("missing sanitized call evidence: %+v", report)
	}
}

func runTimingFakeCodex(mode string) int {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("codex-cli 0.162.1")
		return 0
	}
	if os.Getenv("LC_CTYPE") != "C" {
		fmt.Fprintln(os.Stderr, "fixture did not inherit the requested locale")
		return 3
	}
	if mode == "short" {
		// Let the observer confirm exec before leaving without an RPC response.
		time.Sleep(12 * time.Millisecond)
		return 2
	}
	work := os.Getenv("TIMING_FIXTURE_DIR")
	written := make(chan error, 1)
	go func() {
		for count := 0; count < 500; count++ {
			if _, err := os.Stat(filepath.Join(work, "ready")); err == nil {
				err := writeTimingFakeRollout(work, mode)
				if mode == "cancel" && err == nil {
					written <- os.WriteFile(filepath.Join(work, "trace-complete"), nil, 0o600)
					return
				}
				if releaseErr := os.WriteFile(filepath.Join(work, "release"), nil, 0o600); err == nil {
					err = releaseErr
				}
				written <- err
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		written <- fmt.Errorf("fixture never started its turn")
	}()
	code := agenttest.RunCodexAppServer()
	if err := <-written; err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	fmt.Fprint(os.Stderr, timingFakeStderr)
	if mode == "cleanup-cancel-failed" {
		return 23
	}
	if mode == "overrun" {
		// The RPC has finished and stdin is closed, but the CLI is alive.
		time.Sleep(30 * time.Second)
		return 3
	}
	if mode == "normal" {
		// A descendant keeps output open after the CLI exits.
		drain := exec.Command("/bin/sh", "-c", "sleep .25")
		drain.Stdout = os.Stdout
		drain.Stderr = os.Stderr
		if err := drain.Start(); err != nil {
			return 3
		}
	}
	if mode == "delayed" {
		// Suspend the observer until well after this CLI has exited.
		pid := os.Getppid()
		resume := exec.Command("/bin/sh", "-c", "sleep .2; kill -CONT \"$1\"", "fixture", fmt.Sprint(pid))
		if err := resume.Start(); err != nil || syscall.Kill(pid, syscall.SIGSTOP) != nil {
			return 3
		}
	}
	return code
}

func writeTimingFakeRollout(work, mode string) error {
	root := os.Getenv("CODEX_ROLLOUT_TRACE_ROOT")
	if root == "" {
		return fmt.Errorf("fixture missing private rollout storage")
	}
	if err := os.WriteFile(filepath.Join(work, "raw-path"), []byte(root), 0o600); err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil || info.Mode().Perm() != 0o700 {
		return fmt.Errorf("fixture rollout storage is not private")
	}
	dir := filepath.Join(root, "trace-fixture")
	if err := os.MkdirAll(filepath.Join(dir, "payloads"), 0o700); err != nil {
		return err
	}
	f, err := os.Create(filepath.Join(dir, "trace.jsonl"))
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	seq := 0
	event := func(at int64, kind string, p map[string]any) {
		seq++
		p["type"] = kind
		p["ignored"] = "PRIVATE-DIAGNOSTIC"
		_ = enc.Encode(map[string]any{
			"schema_version": 1, "seq": seq, "wall_time_unix_ms": at, "rollout_id": "fixture-thread",
			"thread_id": "fixture-thread", "codex_turn_id": "fixture-turn", "payload": p,
		})
	}
	runtimeEvent := func(call string, at int64, ordinal int, kind string, p map[string]any) error {
		p["call_id"] = call
		p["ignored"] = "PRIVATE-DIAGNOSTIC"
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		name := fmt.Sprintf("payloads/%d.json", ordinal)
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			return err
		}
		event(at, kind, map[string]any{"tool_call_id": call, "status": "completed", "runtime_payload": map[string]any{
			"raw_payload_id": fmt.Sprintf("raw_payload:%d", ordinal), "path": name, "kind": map[string]any{"type": "tool_runtime_event"},
		}})
		return nil
	}
	modelStart := time.Now().UnixMilli()
	event(modelStart, "rollout_started", map[string]any{"root_thread_id": "fixture-thread"})
	event(modelStart, "codex_turn_started", map[string]any{})
	event(modelStart, "inference_started", map[string]any{"inference_call_id": "observed"})
	time.Sleep(20 * time.Millisecond)
	nativeStart := time.Now().UnixMilli()
	event(nativeStart, "inference_completed", map[string]any{"inference_call_id": "observed"})
	event(nativeStart, "inference_started", map[string]any{"inference_call_id": "reversed"})
	event(modelStart, "inference_completed", map[string]any{"inference_call_id": "reversed"})
	if err := runtimeEvent("native", nativeStart, 1, "tool_call_runtime_started", map[string]any{
		"source": "unified_exec_startup", "process_id": "opaque", "started_at_ms": nativeStart,
	}); err != nil {
		return err
	}
	time.Sleep(14 * time.Millisecond)
	if err := runtimeEvent("native", time.Now().UnixMilli(), 2, "tool_call_runtime_ended", map[string]any{
		"source": "unified_exec_startup", "duration": map[string]any{"secs": 0, "nanos": 14000000},
	}); err != nil {
		return err
	}
	if mode == "late-inference" {
		event(modelStart, "inference_started", map[string]any{"inference_call_id": "late"})
		event(modelStart+60000, "inference_completed", map[string]any{"inference_call_id": "late"})
	}
	if mode == "early-tool-edge" {
		if err := runtimeEvent("early", nativeStart, 3, "tool_call_runtime_started", map[string]any{
			"source": "unified_exec_startup", "process_id": "opaque", "started_at_ms": modelStart - 60000,
		}); err != nil {
			return err
		}
	}
	event(time.Now().UnixMilli(), "tool_call_started", map[string]any{"tool_call_id": "mcp", "kind": map[string]any{"type": "mcp"}})
	event(time.Now().UnixMilli(), "mcp_tool_call_correlation_assigned", map[string]any{"tool_call_id": "mcp", "mcp_call_id": timingBridgeID})
	event(time.Now().UnixMilli(), "codex_turn_ended", map[string]any{})
	// Keep the scripted CLI alive long enough for its measured millisecond
	// brackets to satisfy the shared relative error budget.
	time.Sleep(2 * time.Second)
	return nil
}
