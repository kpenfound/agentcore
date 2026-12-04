package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kpenfound/agentcore/agent/agentbin"
)

// NewDaggerMCP prepares native Dagger turns whose only tools are the named
// tools of one caller-owned MCP server. The server's tools mediate all access
// to the granted view. The engine receives no workspace mount or snapshot.
func NewDaggerMCP(r Runner, server CallerMCPServer, tools []string) Enforcer {
	return daggerMCPEnforcer{r: r, server: server, tools: slices.Clone(tools)}
}

// DaggerMCPEnforcer prepares the same MCP-only boundary as NewDaggerMCP.
func (r Runner) DaggerMCPEnforcer(name, endpoint, token string, tools []string) Enforcer {
	return NewDaggerMCP(r, CallerMCPServer{Name: name, URL: endpoint, BearerToken: token}, tools)
}

type daggerMCPEnforcer struct {
	r      Runner
	server CallerMCPServer
	tools  []string
}

type daggerMCPBinding struct {
	url, token string
	tools      []string
}

func (e daggerMCPEnforcer) Prepare(ctx context.Context, g Grants) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !callerMCPNamePattern.MatchString(e.server.Name) || !slices.Equal(g.Tools, []string{"mcp__" + e.server.Name}) || g.VCS {
		return nil, fmt.Errorf("%w: a held Dagger turn grants only one named MCP server, and no VCS access", ErrUnsupported)
	}
	if err := validateDaggerMCPServer(e.server); err != nil {
		return nil, err
	}
	tools := slices.Clone(e.tools)
	slices.Sort(tools)
	if len(tools) == 0 || len(slices.Compact(tools)) != len(e.tools) || slices.ContainsFunc(tools, func(s string) bool { return !callerMCPToolPattern.MatchString(s) }) {
		return nil, fmt.Errorf("%w: a held Dagger turn requires distinct, exact MCP tool names", ErrUnsupported)
	}
	policy, err := NewPolicy("", g)
	if err != nil {
		return nil, err
	}
	policy.Agent = AgentDagger
	policy.MCPTools = tools
	r := e.r
	r.held = &held{policy: policy}
	r.daggerMCP = &daggerMCPBinding{url: e.server.URL, token: e.server.BearerToken, tools: tools}
	if err := r.CheckDaggerMCP(ctx); err != nil {
		return nil, err
	}
	return &session{grants: cloneGrants(g), r: r}, nil
}

func validateDaggerMCPServer(server CallerMCPServer) error {
	u, err := url.Parse(server.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w: held Dagger MCP requires HTTP on 127.0.0.1", ErrUnsupported)
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return fmt.Errorf("%w: held Dagger MCP requires an explicit port", ErrUnsupported)
	}
	if server.BearerToken == "" || strings.ContainsAny(server.BearerToken, "\r\n\x00") {
		return fmt.Errorf("%w: held Dagger MCP requires a valid bearer token", ErrUnsupported)
	}
	return nil
}

func (s *session) runDaggerMCP(ctx context.Context, req Request) (*Result, error) {
	if req.Profile.Agent != AgentDagger || req.Profile.DaggerRole != nil {
		return nil, fmt.Errorf("%w: a held Dagger turn cannot change backend or load additional expertise", ErrPolicyChanged)
	}
	if req.Grants != nil && !equalGrants(*req.Grants, s.grants) {
		return nil, fmt.Errorf("%w: held Dagger grants changed", ErrPolicyChanged)
	}
	grants := cloneGrants(s.grants)
	req.Grants = &grants
	return s.r.Run(ctx, req)
}

func (r *Runner) verifyDaggerMCP(req Request, restricted bool) (*Turn, error) {
	if err := checkDaggerRequest(req, restricted); err != nil {
		return nil, err
	}
	grant, err := NewPolicy("", *req.Grants)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(grant.Mounts, r.held.policy.Mounts) || findMount(grant.Mounts, workDir(req)) == nil {
		return nil, fmt.Errorf("%w: the prepared Dagger view changed", ErrPolicyChanged)
	}
	for _, v := range sessionVars(req, false) {
		if !envGranted(grant.Env, v.name) {
			return nil, fmt.Errorf("%w: variable %s is outside the environment allowlist", ErrNotGranted, v.name)
		}
	}
	return &Turn{Mounts: grant.Mounts, Env: daggerControlEnv()}, nil
}

func daggerControlEnv() []string {
	var env []string
	for _, key := range []string{"PATH", "HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "DAGGER_CONFIG", "DAGGER_ENGINE", "_EXPERIMENTAL_DAGGER_RUNNER_HOST"} {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	return env
}

// CheckDaggerMCP checks whether the configured Dagger engine can enforce an
// MCP-only tool list. It sends no model prompt and attaches no MCP endpoint.
func (r *Runner) CheckDaggerMCP(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dir, err := newDaggerControlDir()
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	backend, err := backendFor(AgentDagger)
	if err != nil {
		return err
	}
	cmd := agentbin.CommandContext(ctx, backend.executable(r), "--silent", "api", "query", "--no-load-module")
	if cmd.Err != nil {
		return cmd.Err
	}
	cmd.Dir = dir
	cmd.Env = daggerControlEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	cmd.Stdin = strings.NewReader(`{__type(name:"LLM"){fields{name}}}`)
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: inspect Dagger engine for scoped MCP: %v", ErrUnsupported, err)
	}
	var schema struct {
		Type struct{ Fields []struct{ Name string } } `json:"__type"`
	}
	if json.Unmarshal(out, &schema) != nil || !slices.ContainsFunc(schema.Type.Fields, func(f struct{ Name string }) bool { return f.Name == "withOnlyMcpTools" }) {
		return fmt.Errorf("%w: Dagger engine does not provide LLM.withOnlyMcpTools", ErrUnsupported)
	}
	return nil
}

func (r *Runner) daggerWorkingDir(ctx context.Context, turn *Turn) (string, error) {
	if r.daggerMCP == nil {
		return stageDaggerWorkspace(ctx, turn.Mounts[0].Path)
	}
	return newDaggerControlDir()
}

func newDaggerControlDir() (string, error) {
	dir, err := os.MkdirTemp("", "agentcore-dagger-mcp-")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "dagger.toml"), nil, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func (s daggerSession) spawnScoped(ctx context.Context, req Request, scope *daggerMCPBinding) (string, error) {
	var secret struct{ SetSecret struct{ ID string } }
	if err := s.query(ctx, `query($token:String!){setSecret(name:"turn-mcp",plaintext:$token){id}}`,
		map[string]any{"token": scope.token}, &secret); err != nil || secret.SetSecret.ID == "" {
		return "", fmt.Errorf("could not register the held Dagger MCP credential")
	}
	var started struct {
		LLM struct {
			WithSystemPrompt struct {
				WithOnlyMcpTools struct{ Spawn string }
			}
		}
	}
	if err := s.query(ctx, `query($model:String!,$system:String!,$endpoint:String!,$secret:ID!,$tools:[String!]!){llm(model:$model){withSystemPrompt(prompt:$system){withOnlyMcpTools(endpoint:$endpoint,token:$secret,tools:$tools){spawn}}}}`,
		map[string]any{"model": req.Profile.Model, "system": req.SystemPrompt, "endpoint": scope.url, "secret": secret.SetSecret.ID, "tools": scope.tools}, &started); err != nil {
		return "", fmt.Errorf("spawn held Dagger agent: %w", err)
	}
	if id := started.LLM.WithSystemPrompt.WithOnlyMcpTools.Spawn; id != "" {
		return id, nil
	}
	return "", fmt.Errorf("Dagger did not return a held agent handle")
}

func (s daggerSession) scopedResult(ctx context.Context, id string) (*daggerResult, error) {
	var result struct {
		Node struct {
			Snapshot struct{ ID, LastReply, Model, Provider, Transcript string }
		}
	}
	if err := s.query(ctx, `query($id:ID!){node(id:$id){... on Agent{snapshot{id lastReply model provider transcript}}}}`, map[string]any{"id": id}, &result); err != nil {
		return nil, err
	}
	snapshot := result.Node.Snapshot
	if snapshot.ID == "" {
		return nil, fmt.Errorf("Dagger did not return a final held snapshot")
	}
	return &daggerResult{Reply: snapshot.LastReply, Model: snapshot.Model, Provider: snapshot.Provider, Transcript: snapshot.Transcript}, nil
}
