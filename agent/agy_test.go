package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kpenfound/agentcore/agent/agenttest"
	"github.com/kpenfound/agentcore/agent/procs"
)

const agyTestKit = "git+https://github.com/shelajev/agy-sbx-kit.git"
const agyNeon = "gemini-4-neon-high"

// Event shapes and usage follow Google's Antigravity CLI v1.5.30 headless docs.
const agyStream = `{"event":"init","conversation_id":"neon-run","init":{"cwd":"/home/agent/project","tools":["run_command"],"model":"gemini-4-neon-high","permission_mode":"always-proceed"}}
{"event":"step_update","step_update":{"conversation_id":"neon-run","step_index":0,"state":"DONE","step_type":"user_input"}}
{"event":"step_update","step_update":{"conversation_id":"neon-run","step_index":3,"state":"ACTIVE","step_type":"agent_response","text_delta":"Sandbox"}}
{"event":"step_update","step_update":{"conversation_id":"neon-run","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":" ready.\n","usage":{"input_tokens":10302,"output_tokens":582,"thinking_tokens":551,"cache_read_tokens":8113,"total_tokens":10884}}}
{"event":"step_update","step_update":{"conversation_id":"neon-run","step_index":4,"state":"DONE","step_type":"checkpoint","usage":{"input_tokens":116,"output_tokens":7,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":123}}}
`

const agySuccess = agyStream + `{"event":"result","result":{"conversation_id":"neon-run","status":"SUCCESS","response":"Sandbox ready.\n","duration_seconds":6.88,"num_turns":1,"usage":{"input_tokens":10618,"output_tokens":589,"thinking_tokens":551,"cache_read_tokens":8113,"total_tokens":11207}}}
`

func agySandboxFixture(t *testing.T, body string) (Runner, Request) {
	t.Helper()
	sessionDir := realTempDir(t)
	req := grantAll(Request{
		Name:       "agy-neon",
		Profile:    Profile{Agent: AgentAgy, Sandbox: SandboxSbx, Model: agyNeon, Timeout: 15 * time.Second},
		Workspace:  fakeWorkspace{dir: realTempDir(t)},
		SessionDir: sessionDir,
		Prompt:     "Report the workspace status.",
		Env:        map[string]string{"TASK_SESSION_DIR": sessionDir},
	})
	req.Grants.VCS = false
	return Runner{
		AgyBin: agenttest.Script(t, "agy", `printf '%s\n' "$@" > "$TASK_SESSION_DIR/agy-args.txt"
`+body),
		AgyKit: agyTestKit,
		SbxBin: fakeSbx(t),
	}, req
}

func agySandboxRemoved(t *testing.T, r Runner, dir string) {
	t.Helper()
	engine := filepath.Dir(r.SbxBin)
	create := lines(t, filepath.Join(engine, "sbx-create.txt"))
	if got, want := lines(t, filepath.Join(engine, "sbx-rm.txt")), []string{"rm", "--force", create[3]}; !slices.Equal(got, want) {
		t.Errorf("sbx removal = %q, want %q", got, want)
	}
	if got := procs.SandboxName(dir); got != "" {
		t.Errorf("sandbox name still recorded as %q", got)
	}
}

func TestAgyNeonInFreshSandbox(t *testing.T) {
	for _, mode := range []string{"direct", "prepared"} {
		t.Run(mode, func(t *testing.T) {
			r, req := agySandboxFixture(t, "cat <<'NDJSON'\n"+agySuccess+"NDJSON\n")
			var streamed bytes.Buffer
			r.Stream = &streamed
			ro := realTempDir(t)
			req.Grants.Mounts = append(req.Grants.Mounts, Mount{Path: ro, Access: ReadOnly})
			run := r.Run
			var template string
			if mode == "prepared" {
				template = "local/agy-template:1"
				s, err := NewSbx(r, AgentAgy, template).Prepare(t.Context(), *req.Grants)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := s.Release(context.Background()); err != nil {
						t.Error(err)
					}
				})
				if p := s.Policy(); p.Agent != AgentAgy || p.SandboxKit != agyTestKit || p.Image != template {
					t.Fatalf("prepared policy = %+v", p)
				}
				req.Profile.Agent, req.Profile.Sandbox = "", ""
				req.Grants = nil
				run = s.Run
			}
			res, err := run(t.Context(), req)
			if err != nil || res.IsError || res.ExitCode != 0 || res.Agent != AgentAgy || res.ClaudeID != "neon-run" || res.NumTurns != 1 || res.ResultText != "Sandbox ready.\n" {
				t.Fatalf("result = %+v, %v", res, err)
			}
			wantUsage := TokenUsage{Input: 2505, CacheRead: 8113, Output: 589}
			if !res.UsageKnown || res.Usage != wantUsage || res.CostKnown {
				t.Errorf("usage = %+v (known %v), want %+v with unknown cost", res.Usage, res.UsageKnown, wantUsage)
			}
			dir := req.SessionDir
			data, err := os.ReadFile(filepath.Join(dir, ResultFile))
			if err != nil {
				t.Fatal(err)
			}
			var persisted Result
			if err := json.Unmarshal(data, &persisted); err != nil || persisted.ResultText != res.ResultText || !persisted.UsageKnown || persisted.Usage != wantUsage {
				t.Errorf("persisted result = %+v, %v", persisted, err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, TranscriptFile)); err != nil || string(got) != agySuccess || streamed.String() != agySuccess {
				t.Errorf("transcript = %q, stream = %q, error = %v", got, streamed.String(), err)
			}
			wantArgs := []string{"-p", req.Prompt, "--output-format", "stream-json", "--disable-slash-commands", "--model", agyNeon}
			if got := lines(t, filepath.Join(dir, "agy-args.txt")); !slices.Equal(got, wantArgs) {
				t.Errorf("agy args = %q, want %q", got, wantArgs)
			}
			create := lines(t, filepath.Join(filepath.Dir(r.SbxBin), "sbx-create.txt"))
			wantCreate := []string{"create", "--no-progress", "--name", create[3], "--skills", "off"}
			if template != "" {
				wantCreate = append(wantCreate, "--template", template)
			}
			workspaces := []string{dir, ro + ":ro"}
			slices.Sort(workspaces)
			wantCreate = append(wantCreate, agyTestKit, req.workDir())
			wantCreate = append(wantCreate, workspaces...)
			if !slices.Equal(create, wantCreate) {
				t.Errorf("sbx create = %q, want %q", create, wantCreate)
			}
			execArgs := lines(t, filepath.Join(dir, "sbx-exec-args.txt"))
			wantExec := []string{"exec", "--interactive", "--workdir", req.workDir(), "--env", "TASK_SESSION_DIR"}
			if len(execArgs) < len(wantExec) || !slices.Equal(execArgs[:len(wantExec)], wantExec) || slices.Contains(execArgs, "--tty") || !slices.Contains(execArgs, create[3]) {
				t.Errorf("sbx exec = %q, want prefix %q and sandbox %q without a TTY", execArgs, wantExec, create[3])
			}
			if strings.Count(strings.Join(execArgs, "\n"), "--env\n") != 1 {
				t.Errorf("sbx exec forwards variables beyond the request: %q", execArgs)
			}
			agySandboxRemoved(t, r, dir)
		})
	}
}

func TestAgySandboxReportsHeadlessFailures(t *testing.T) {
	for _, tc := range []struct {
		name, model, message, subtype string
		terminal                      bool
		exit                          int
	}{
		{"authentication required", agyNeon, "authentication required", "exit_1", false, 1},
		{"invalid model", "does-not-exist-model", "invalid model selection", "error", true, 1},
		{"unavailable model", agyNeon, "model unavailable for this account", "error", true, 1},
		{"terminal failure with zero exit", agyNeon, "sign-in expired", "error", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf("echo %q >&2\n", tc.message)
			if tc.terminal {
				body += fmt.Sprintf("echo '{\"event\":\"result\",\"result\":{\"status\":\"ERROR\",\"response\":\"\",\"error\":%q,\"num_turns\":0}}'\n", tc.message)
			}
			body += fmt.Sprintf("exit %d\n", tc.exit)
			r, req := agySandboxFixture(t, body)
			req.Profile.Model = tc.model
			req.Profile.Fallback = &Profile{Agent: AgentAgy, Model: "gemini-4-carbon-high"}
			res, err := r.Run(t.Context(), req)
			if err != nil || !res.IsError || res.ExitCode != tc.exit || res.ErrorSubtype != tc.subtype || res.ResultText != tc.message || res.UsageKnown {
				t.Fatalf("result = %+v, %v", res, err)
			}
			if got := lines(t, filepath.Join(req.SessionDir, "stderr.log")); !slices.Equal(got, []string{tc.message}) {
				t.Errorf("stderr = %q, want %q", got, tc.message)
			}
			if got := lines(t, filepath.Join(req.SessionDir, "agy-args.txt")); !slices.Equal(got, []string{"-p", req.Prompt, "--output-format", "stream-json", "--disable-slash-commands", "--model", tc.model}) {
				t.Errorf("agy args = %q, want one pinned headless prompt", got)
			}
			if got := lines(t, filepath.Join(filepath.Dir(r.SbxBin), "sbx-exec.txt")); len(got) != 1 {
				t.Errorf("sbx exec calls = %q, want one attempt", got)
			}
			agySandboxRemoved(t, r, req.SessionDir)
		})
	}
}

func TestAgyKeepsProgressWithoutATerminalResult(t *testing.T) {
	r, req := agySandboxFixture(t, "cat <<'NDJSON'\n"+agyStream+"NDJSON\n")
	res, err := r.Run(t.Context(), req)
	wantUsage := TokenUsage{Input: 2305, CacheRead: 8113, Output: 589}
	if err != nil || !res.IsError || res.ErrorSubtype != "no_result" || !res.UsageKnown || res.Usage != wantUsage {
		t.Fatalf("result = %+v, %v, want no_result with usage %+v", res, err, wantUsage)
	}
	if res.NumTurns != 1 {
		t.Errorf("result turns = %d, want 1 completed response", res.NumTurns)
	}
	agySandboxRemoved(t, r, req.SessionDir)
}

func TestAgyRefusesUnenforceableRequestsBeforeSandboxCreation(t *testing.T) {
	for name, change := range map[string]func(*Runner, *Request){
		"missing workload kit": func(r *Runner, _ *Request) { r.AgyKit = "" },
		"non-sbx placement":    func(_ *Runner, req *Request) { req.Profile.Sandbox = SandboxNone },
		"built-in tool grant":  func(_ *Runner, req *Request) { req.Grants.Tools = []string{"read_file"} },
		"profile tool restriction": func(_ *Runner, req *Request) {
			req.Profile.DisallowedTools = []string{"run_command"}
		},
		"caller-provided MCP": func(_ *Runner, req *Request) {
			req.Profile.MCP = map[string]MCPEntry{"tools": {URL: "http://localhost:1234/mcp"}}
			req.Grants.Tools = append(req.Grants.Tools, "mcp__tools")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, req := agySandboxFixture(t, "exit 99\n")
			change(&r, &req)
			if res, err := r.Run(t.Context(), req); res != nil || !errors.Is(err, ErrUnsupported) {
				t.Fatalf("result = %+v, %v, want ErrUnsupported", res, err)
			}
			if req.Profile.Sandbox == SandboxSbx {
				s, err := NewSbx(r, AgentAgy, "").Prepare(t.Context(), *req.Grants)
				if err == nil {
					defer s.Release(t.Context())
					_, err = s.Run(t.Context(), req)
				}
				if !errors.Is(err, ErrUnsupported) {
					t.Errorf("prepared request error = %v, want ErrUnsupported", err)
				}
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(r.SbxBin), "sbx-calls.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("sbx calls file exists or failed to stat: %v", err)
			}
		})
	}
	r, req := agySandboxFixture(t, "exit 99\n")
	if res, err := r.RunRestricted(t.Context(), Request{Workspace: req.Workspace, Profile: Profile{Agent: AgentAgy}}); res != nil || err == nil || !strings.Contains(err.Error(), "cannot establish the read-only restriction") {
		t.Fatalf("restricted result = %+v, %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(r.SbxBin), "sbx-calls.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("sbx calls file exists or failed to stat: %v", err)
	}
}

type agyCancelOnOutput struct{ cancel context.CancelFunc }

func (w agyCancelOnOutput) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

func TestAgySandboxRemovesCancelledTurn(t *testing.T) {
	r, req := agySandboxFixture(t, `echo '{"event":"step_update","step_update":{"conversation_id":"cancelled","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"Sandbox ready."}}'
exec sleep 600
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.Stream = agyCancelOnOutput{cancel}
	res, err := r.Run(ctx, req)
	if res != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled run = %+v, %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(req.SessionDir, ResultFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cancelled result file exists or failed to stat: %v", err)
	}
	if interrupted, running := CheckInterrupted(req.Profile.Name, req.SessionDir, nil); running || interrupted == nil || interrupted.Turns != 1 {
		t.Errorf("interrupted = %+v, running = %t, want 1 completed response", interrupted, running)
	}
	agySandboxRemoved(t, r, req.SessionDir)
}
