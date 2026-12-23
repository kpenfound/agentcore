package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kpenfound/agentcore/agent/agenttest"
	"github.com/kpenfound/agentcore/vcs"
)

const daggerTestPatch = `diff --git a/old.txt b/old.txt
deleted file mode 100644
--- a/old.txt
+++ /dev/null
@@ -1 +0,0 @@
-old
diff --git a/new.txt b/new.txt
new file mode 100644
--- /dev/null
+++ b/new.txt
@@ -0,0 +1 @@
+new
`

func TestDaggerRunsSelectedRoleAndAppliesChanges(t *testing.T) {
	req := daggerTestRequest(t)
	req.ValidOutcomes = []string{"done"}
	r := daggerTestRunner(t, req, "IDLE", daggerTestPatch, nil)
	res, err := r.Run(t.Context(), req)
	if err != nil || res.IsError || !res.HasOutcome || res.Outcome.Status != "done" || res.Model != "test-model" || res.Provider != "local" || res.ResultText != "finished" || res.CostKnown {
		t.Fatalf("run: %+v, %v", res, err)
	}
	assertDaggerFile(t, req.workDir(), "new.txt", "new\n")
	assertDaggerFile(t, req.workDir(), "untouched.txt", "caller change\n")
	if _, err := os.Stat(filepath.Join(req.workDir(), "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(req.workDir(), daggerOutcome)); !os.IsNotExist(err) {
		t.Fatalf("outcome belongs to the session, not the checkout: %v", err)
	}
	if data, err := os.ReadFile(res.Transcript); err != nil || !strings.Contains(string(data), "called edit") || strings.Contains(string(data), "test-handshake-token") {
		t.Fatalf("transcript: %s, %v", data, err)
	}
	var stored Result
	data, err := os.ReadFile(filepath.Join(res.SessionDir, ResultFile))
	if err != nil || json.Unmarshal(data, &stored) != nil || stored.ResultText != res.ResultText || !stored.HasOutcome {
		t.Fatalf("persisted result: %s, %v", data, err)
	}
}

func TestDaggerAppliesChangesToPlainDirectoryView(t *testing.T) {
	req := daggerTestRequest(t)
	req.Profile.DaggerRole.Expertise = "dag://editor/agent"
	dir := t.TempDir()
	req.Workspace = vcs.Directory(dir)
	req.Grants.Mounts[0].Path = dir
	for name, contents := range map[string]string{"old.txt": "old\n", "dagger.toml": "untrusted config\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), filepath.Join(dir, "outside-link")); err != nil {
		t.Fatal(err)
	}
	r := daggerTestRunner(t, req, "IDLE", daggerTestPatch, nil)
	res, err := r.Run(t.Context(), req)
	if err != nil || res.IsError || !res.HasOutcome {
		t.Fatalf("run: %+v, %v", res, err)
	}
	assertDaggerFile(t, dir, "new.txt", "new\n")
	assertDaggerFile(t, dir, "dagger.toml", "untrusted config\n")
	for _, name := range []string{"old.txt", ".git"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("unexpected %s in the view: %v", name, err)
		}
	}
}

func TestDaggerDoesNotWriteBackRejectedTurns(t *testing.T) {
	for _, tc := range []struct {
		name, state, subtype, patch string
		access                      Access
		invalidOutcome              bool
	}{
		{"failed agent", "FAILED", "dagger_turn", "", ReadWrite, false},
		{"read-only workspace", "IDLE", "dagger_result", daggerTestPatch, ReadOnly, false},
		{"invalid outcome", "IDLE", "dagger_result", daggerTestPatch, ReadWrite, true},
		{"Dagger config edit", "IDLE", "dagger_result", strings.ReplaceAll(daggerTestPatch, "new.txt", "dagger.toml"), ReadWrite, false},
		{"conflicting deletion", "IDLE", "dagger_result", strings.Replace(daggerTestPatch, "\n-old\n", "\n-before caller edit\n", 1), ReadWrite, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := daggerTestRequest(t)
			req.Grants.Mounts[0].Access = tc.access
			if tc.invalidOutcome {
				req.ValidOutcomes = []string{"different-status"}
			}
			r := daggerTestRunner(t, req, tc.state, tc.patch, nil)
			res, err := r.Run(t.Context(), req)
			if err != nil || !res.IsError || res.ErrorSubtype != tc.subtype || res.HasOutcome {
				t.Fatalf("run: %+v, %v", res, err)
			}
			assertDaggerFile(t, req.workDir(), "old.txt", "old\n")
			assertDaggerFile(t, req.workDir(), "dagger.toml", "untrusted config\n")
			if _, err := os.Stat(filepath.Join(req.workDir(), "new.txt")); !os.IsNotExist(err) {
				t.Fatalf("rejected turn wrote a file: %v", err)
			}
		})
	}
}

func TestDaggerCancellationLeavesWorkspaceAndResultUntouched(t *testing.T) {
	req := daggerTestRequest(t)
	waiting := make(chan struct{})
	r := daggerTestRunner(t, req, "IDLE", daggerTestPatch, waiting)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := r.Run(ctx, req); done <- err }()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("agent finished before waiting: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("agent never reached wait")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not stop")
	}
	assertDaggerFile(t, req.workDir(), "old.txt", "old\n")
	if _, err := os.Stat(filepath.Join(req.SessionDir, ResultFile)); !os.IsNotExist(err) {
		t.Fatalf("canceled turn persisted a result: %v", err)
	}
}

func TestDaggerRejectsUnsupportedCapabilitiesBeforeLaunch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Request)
	}{
		{"another sandbox", func(req *Request) { req.Profile.Sandbox = SandboxContainer }},
		{"tool restriction", func(req *Request) { req.Grants.Tools = []string{"Read"} }},
		{"host VCS", func(req *Request) { req.Grants.VCS = true }},
		{"extra mount", func(req *Request) { req.Grants.Mounts = append(req.Grants.Mounts, req.Grants.Mounts[0]) }},
		{"resume", func(req *Request) { req.ResumeID = "old-session" }},
		{"cost cap", func(req *Request) { req.CostCapUSD = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := daggerTestRequest(t)
			tc.change(&req)
			r := &Runner{DaggerBin: filepath.Join(t.TempDir(), "nonexistent")}
			if _, err := r.Verify(req); !errors.Is(err, ErrUnsupported) {
				t.Errorf("verify: %v", err)
			}
			if _, err := r.Run(t.Context(), req); !errors.Is(err, ErrUnsupported) {
				t.Errorf("run: %v", err)
			}
			if _, err := os.Stat(filepath.Join(req.SessionDir, "prompt.md")); !os.IsNotExist(err) {
				t.Fatalf("rejected turn started: %v", err)
			}
		})
	}
}

func TestDaggerAttachesOnlyTheGrantedBroker(t *testing.T) {
	req := daggerBrokerRequest(t)
	r := daggerTestRunner(t, req, "IDLE", "", nil)
	result, err := r.Run(t.Context(), req)
	if err != nil || result.ResultText != "finished" {
		t.Fatalf("brokered turn: %+v, %v", result, err)
	}
}

func TestDaggerBrokerDoesNotReceiveTheTaskCheckout(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *Request){
		"workspace files": func(t *testing.T, req *Request) {
			if err := os.WriteFile(filepath.Join(req.workDir(), "project.txt"), []byte("private"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"workspace write grant": func(_ *testing.T, req *Request) { req.Grants.Mounts[0].Access = ReadWrite },
		"ungranted broker":      func(_ *testing.T, req *Request) { req.Grants.Tools = []string{ToolsAll} },
		"missing bearer":        func(_ *testing.T, req *Request) { delete(req.Env, "TURN_BEARER") },
		"broader host policy": func(t *testing.T, req *Request) {
			f, err := os.OpenFile(req.Env["DAGGER_CONFIG"], os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.WriteString(f, "[host_policy.secrets]\nproviders = [\"env\"]\n")
			if err = errors.Join(err, f.Close()); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := daggerBrokerRequest(t)
			change(t, &req)
			if _, err := (&Runner{}).Verify(req); !errors.Is(err, ErrUnsupported) && !errors.Is(err, ErrNotGranted) {
				t.Fatalf("verify: %v", err)
			}
		})
	}
}

func daggerBrokerRequest(t *testing.T) Request {
	t.Helper()
	dir := t.TempDir()
	config := filepath.Join(t.TempDir(), "dagger.toml")
	policy := fmt.Sprintf("[host_policy]\nversion = 1\n[host_policy.files]\nread = [%q]\n", dir)
	if err := os.WriteFile(config, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	return Request{
		Name: "dagger-review", SessionDir: t.TempDir(), Workspace: vcs.Directory(dir),
		Prompt: "read the review material", SystemPrompt: "use the review tools",
		Profile: Profile{Agent: AgentDagger, Model: "test-model", Timeout: 15 * time.Second,
			MCP: map[string]MCPEntry{"review": {Type: "http", URL: "http://broker.invalid/mcp", BearerTokenEnv: "TURN_BEARER"}}},
		Env:    map[string]string{"TURN_BEARER": "fixture-token", "DAGGER_CONFIG": config, EnvDaggerEngine: "container+podman://review-fixture"},
		Grants: &Grants{Env: []string{"TURN_BEARER", "DAGGER_CONFIG", EnvDaggerEngine}, Tools: []string{ToolsAll, "mcp__review"}, Mounts: []Mount{{Path: dir, Access: ReadOnly}}},
	}
}

func daggerTestRequest(t *testing.T) Request {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	for file, text := range map[string]string{"old.txt": "old\n", "untouched.txt": "caller change\n", ".gitignore": "private.txt\n", "private.txt": "ignored\n", "dagger.toml": "untrusted config\n"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Request{
		Name: "dagger-task", SessionDir: t.TempDir(), Workspace: vcs.Directory(dir),
		Prompt: "do the task", SystemPrompt: "local instructions",
		Profile: Profile{Agent: AgentDagger, Model: "test-model", Timeout: 15 * time.Second,
			DaggerRole: &DaggerRole{Repository: "https://example.invalid/roles", Commit: strings.Repeat("c", 40), Expertise: "dag://#Editor.agent"}},
		Grants: &Grants{Tools: []string{ToolsAll}, Mounts: []Mount{{Path: dir, Access: ReadWrite}}},
	}
}

func daggerTestRunner(t *testing.T, req Request, state, patch string, waiting chan struct{}) *Runner {
	t.Helper()
	// Stand in for the release's session CLI and loopback GraphQL /query endpoint.
	// The engine and model are replaced so this suite stays offline.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/query" {
			t.Errorf("unexpected Dagger session request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if user, password, ok := r.BasicAuth(); !ok || user != "test-handshake-token" || password != "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var input struct {
			Query     string
			Variables map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			http.Error(w, "bad query", 400)
			return
		}
		v := input.Variables
		var data string
		switch q := input.Query; {
		case strings.Contains(q, "directory{asWorkspace{"):
			data = `{"directory":{"asWorkspace":{"id":"empty-workspace"}}}`
		case strings.Contains(q, "currentWorkspace"):
			data = `{"currentWorkspace":{"snapshot":{"id":"workspace"}}}`
		case strings.Contains(q, "commitSha"):
			if v["repo"] != req.Profile.DaggerRole.Repository || v["commit"] != req.Profile.DaggerRole.Commit {
				t.Errorf("role source: %v", v)
			}
			data = fmt.Sprintf(`{"git":{"ref":{"id":"role-ref","commitSHA":%q}}}`, req.Profile.DaggerRole.Commit)
		case strings.Contains(q, "asExpertise"):
			wantInclude := "dag://#Editor.agent"
			if req.Profile.DaggerRole.Expertise == "dag://editor/agent" {
				wantInclude = "editor"
			}
			if v["id"] != "role-ref" || v["include"] != wantInclude || v["role"] != req.Profile.DaggerRole.Expertise {
				t.Errorf("role selection: %v", v)
			}
			data = `{"node":{"asWorkspace":{"artifacts":{"filterUri":{"asExpertise":[{"id":"expertise"}]}}}}}`
		case strings.Contains(q, "setSecret("):
			if v["token"] != req.Env["TURN_BEARER"] {
				t.Error("missing turn credential")
			}
			data = `{"setSecret":{"id":"credential"}}`
		case strings.Contains(q, "asService{"):
			if v["endpoint"] != req.Profile.MCP["review"].URL || v["credential"] != "credential" || v["image"] != daggerMCPImage {
				t.Error("incorrect MCP bridge configuration")
			}
			data = `{"next":{"next":{"next":{"next":{"next":{"next":{"next":{"id":"broker"}}}}}}}}`
		case strings.Contains(q, "spawn(") && len(req.Profile.MCP) != 0:
			if !strings.Contains(q, "withMcpServer(") || v["name"] != "review" || v["service"] != "broker" || v["workspace"] != "empty-workspace" {
				t.Error("agent did not attach the granted broker")
			}
			data = `{"llm":{"withWorkspace":{"withMcpServer":{"withSystemPrompt":{"spawn":"agent"}}}}}`
		case strings.Contains(q, "spawn("):
			roles, _ := v["expertise"].([]any)
			system, _ := v["system"].(string)
			if len(roles) != 1 || roles[0] != "expertise" || v["workspace"] != "workspace" || v["model"] != req.Profile.Model || !strings.Contains(system, req.SystemPrompt) {
				t.Errorf("spawn: %v", v)
			}
			data = `{"llm":{"withWorkspace":{"withSystemPrompt":{"spawn":"agent"}}}}`
		case strings.Contains(q, "send("):
			if v["prompt"] != req.Prompt {
				t.Errorf("prompt: %v", v)
			}
			data = `{"node":{"send":"message"}}`
		case strings.Contains(q, "{wait}"):
			if waiting != nil {
				close(waiting)
				<-r.Context().Done()
				return
			}
			data = `{"node":{"wait":"agent"}}`
		case strings.Contains(q, "state error"):
			data = fmt.Sprintf(`{"node":{"state":%q,"error":"fixture failure"}}`, state)
		case strings.Contains(q, "asPatch"):
			change, _ := json.Marshal(patch)
			glob := `[".agentcore-outcome.json"]`
			if len(req.Profile.MCP) != 0 {
				glob = `[]`
			}
			data = `{"node":{"snapshot":{"id":"finished-snapshot","model":"test-model","provider":"local","lastReply":"finished","transcript":"called edit","workspace":{"glob":` + glob + `,"changes":{"filter":{"asPatch":{"contents":` + string(change) + `}}}}}}}`
		case strings.Contains(q, "file(path:"):
			data = `{"node":{"workspace":{"file":{"contents":"{\"status\":\"done\"}"}}}}`
		default:
			t.Errorf("unexpected query: %s", q)
			http.Error(w, "unknown query", 400)
			return
		}
		_, _ = io.WriteString(w, `{"data":`+data+`}`)
	}))
	t.Cleanup(server.Close)
	port := strings.TrimPrefix(server.URL, "http://127.0.0.1:")
	preflight := `test -f old.txt && test ! -s dagger.toml && test ! -e private.txt && test ! -L outside-link || exit 22`
	if len(req.Profile.MCP) != 0 {
		preflight = `test -z "$(ls -A)" && test -z "${TURN_BEARER+x}" || exit 22`
	}
	bin := agenttest.Script(t, "dagger", preflight+`
printf '%s\n' '{"port":`+port+`,"session_token":"test-handshake-token"}'
cat >/dev/null
`)
	return &Runner{DaggerBin: bin}
}

func assertDaggerFile(t *testing.T, dir, file, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil || string(got) != want {
		t.Fatalf("%s: %q, %v; want %q", file, got, err, want)
	}
}
