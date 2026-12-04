package agent

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kpenfound/agentcore/agent/agenttest"
	"github.com/kpenfound/agentcore/vcs"
)

func TestHeldDaggerRunsWithOnlyPreparedMCPTools(t *testing.T) {
	for _, supported := range []bool{true, false} {
		name := "scoped engine"
		if !supported {
			name = "engine without scoped tools"
		}
		t.Run(name, func(t *testing.T) {
			req := daggerTestRequest(t)
			req.Profile.DaggerRole = nil
			dir := t.TempDir()
			req.Workspace, req.Grants.Mounts[0].Path = vcs.Directory(dir), dir
			if err := os.WriteFile(filepath.Join(dir, "old.txt"), []byte("view input"), 0o600); err != nil {
				t.Fatal(err)
			}
			req.ValidOutcomes = []string{"done"}
			req.Grants.Tools = []string{"mcp__workflow"}
			server := CallerMCPServer{Name: "workflow", URL: "http://127.0.0.1:40123/mcp", BearerToken: "private-workflow-token"}
			engine := fakeHeldDagger(t, req, server, supported)
			s, err := NewDaggerMCP(engine, server, []string{"file_read", "done"}).Prepare(t.Context(), *req.Grants)
			if !supported {
				if !errors.Is(err, ErrUnsupported) || s != nil {
					t.Fatalf("prepared a session without scoped tools: %v, %v", s, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Release(t.Context()) })
			p := s.Policy()
			if p.Agent != AgentDagger || !p.Allows("mcp__workflow__done") || p.Allows("mcp__workflow__publish") || p.Allows("DangEval") {
				t.Fatalf("policy does not limit tools: %+v", p)
			}
			wider := req
			wider.Profile.DaggerRole = &DaggerRole{}
			if _, err := s.Run(t.Context(), wider); !errors.Is(err, ErrPolicyChanged) {
				t.Fatalf("additional expertise: %v", err)
			}
			res, err := s.Run(t.Context(), req)
			if err != nil || res.IsError || !res.HasOutcome {
				t.Fatalf("result: %+v, %v", res, err)
			}
			if data, err := os.ReadFile(res.Transcript); err != nil || strings.Contains(string(data), server.BearerToken) {
				t.Fatalf("transcript does not keep the token private: %v", err)
			}
		})
	}
}

func fakeHeldDagger(t *testing.T, req Request, server CallerMCPServer, supported bool) Runner {
	t.Helper()
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Query     string
			Variables map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var data string
		switch q := input.Query; {
		case strings.Contains(q, "setSecret("):
			if input.Variables["token"] != server.BearerToken {
				t.Error("wrong MCP credential")
			}
			data = `{"setSecret":{"id":"private-secret-handle"}}`
		case strings.Contains(q, "withOnlyMcpTools("):
			if !supported {
				_, _ = io.WriteString(w, `{"errors":[{"message":"withOnlyMcpTools is not supported"}]}`)
				return
			}
			want := []any{"done", "file_read"}
			tools, _ := input.Variables["tools"].([]any)
			if !slices.Equal(want, tools) || input.Variables["endpoint"] != server.URL || input.Variables["secret"] != "private-secret-handle" || strings.Contains(q, "withWorkspace") {
				t.Error("spawn did not use the held endpoint and tools alone")
			}
			data = `{"llm":{"withSystemPrompt":{"withOnlyMcpTools":{"spawn":"agent"}}}}`
		case strings.Contains(q, "send("):
			if !supported {
				t.Error("prompt sent without a scoped agent")
			}
			data = `{"node":{"send":"message"}}`
		case strings.Contains(q, "{wait}"):
			if err := WriteOutcome(req.SessionDir, Outcome{Status: "done"}); err != nil {
				t.Error(err)
			}
			data = `{"node":{"wait":"agent"}}`
		case strings.Contains(q, "state error"):
			data = `{"node":{"state":"IDLE"}}`
		case strings.Contains(q, "lastReply"):
			data = `{"node":{"snapshot":{"id":"held-result","lastReply":"finished","model":"test-model","provider":"local"}}}`
		default:
			t.Errorf("unrecognized held Dagger request: %s", q)
			http.Error(w, "unexpected query", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"data":`+data+`}`)
	}))
	t.Cleanup(httpServer.Close)
	port := strings.TrimPrefix(httpServer.URL, "http://127.0.0.1:")
	fields := `[]`
	if supported {
		fields = `[{"name":"withOnlyMcpTools"}]`
	}
	bin := agenttest.Script(t, "dagger", `if [ "$1" = --silent ]; then
cat >/dev/null
printf '%s\n' '{"__type":{"fields":`+fields+`}}'
exit
fi
test ! -e old.txt || exit 22
printf '%s\n' '{"port":`+port+`,"session_token":"test-handshake"}'
cat >/dev/null
`)
	return Runner{DaggerBin: bin}
}
