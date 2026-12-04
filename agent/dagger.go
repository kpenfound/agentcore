package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// DaggerRole selects one Expertise artifact from a trusted Git workspace.
// Repository is an HTTPS Git URL, Commit is its full Git object ID, and
// Expertise is a DAG link such as dag://reviewer/agent.
type DaggerRole struct {
	Repository string
	Commit     string
	Expertise  string
}

const daggerOutcome = ".agentcore-outcome.json"

var daggerCommit = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func validateDaggerProfile(p Profile) error {
	if p.Sandbox != "" || p.Confine || p.SandboxImage != "" || p.SandboxCPUs != 0 || p.SandboxMemory != "" || len(p.SandboxDomains) != 0 || p.ContainerUseEnvironment != "" || p.Dagger != nil {
		return fmt.Errorf("%w: Dagger agents do not take sandbox settings", ErrUnsupported)
	}
	if len(p.AllowedTools)+len(p.DisallowedTools)+len(p.MCP)+len(p.Skills)+len(p.PiPackages) != 0 || p.VCSAccess || p.Shell != "" || p.Effort != "" || p.MaxTurns != 0 {
		return fmt.Errorf("%w: Dagger agents take their capabilities from the selected expertise", ErrUnsupported)
	}
	if role := p.DaggerRole; role != nil {
		u, err := url.Parse(role.Repository)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !daggerCommit.MatchString(role.Commit) {
			return fmt.Errorf("DaggerRole requires an HTTPS Git repository and a full commit ID")
		}
		if _, err := daggerRoleModule(role.Expertise); err != nil {
			return err
		}
	}
	return nil
}

func daggerRoleModule(link string) (string, error) {
	u, err := url.Parse(link)
	if err == nil && u.Scheme == "dag" && u.Host != "" && u.Path != "" && u.User == nil {
		return u.Host, nil
	}
	if err == nil && u.Scheme == "dag" && u.Query().Get("module") != "" && u.Query().Get("name") != "" {
		return u.Query().Get("module"), nil
	}
	return "", fmt.Errorf("DaggerRole requires a module-qualified DAG expertise link")
}

func checkDaggerRequest(req Request, restricted bool) error {
	if req.Grants == nil {
		return ErrNoGrants
	}
	if err := req.Profile.Validate(); err != nil {
		return err
	}
	if restricted || req.ResumeID != "" || req.HostMCP != nil || req.CallerMCP != nil || req.CostCapUSD != 0 || len(req.ContainerEnv)+len(req.VCSEnv)+len(req.VCSContainerEnv)+len(req.VCSContainerPath) != 0 {
		return fmt.Errorf("%w: Dagger agents do not take resume IDs, ad hoc MCP, VCS credentials or cost caps", ErrUnsupported)
	}
	return nil
}

func (r *Runner) verifyDaggerTurn(req Request, restricted bool) (*Turn, error) {
	if r.held != nil {
		return nil, fmt.Errorf("%w: Dagger requires its own enforcer", ErrUnsupported)
	}
	if err := checkDaggerRequest(req, restricted); err != nil {
		return nil, err
	}
	turn, err := verifyCommon(req)
	if err != nil {
		return nil, err
	}
	if len(req.Grants.Tools) != 1 || req.Grants.Tools[0] != ToolsAll || req.Grants.VCS {
		return nil, fmt.Errorf("%w: Dagger requires %q for the selected expertise and does not receive host VCS access", ErrUnsupported, ToolsAll)
	}
	if len(turn.Mounts) != 1 || turn.Mounts[0].Path != workDir(req) || daggerControlPath(turn.Mounts[0].Path) {
		return nil, fmt.Errorf("%w: Dagger requires one mount at the workspace root", ErrUnsupported)
	}
	turn.Env = (HostBoundary{StripPrefix: r.EnvironmentPrefix}).env(req, turn)
	return turn, nil
}

type daggerBackend struct{}

func (daggerBackend) command(_ context.Context, r *Runner, b Backend, _ Request, _ sessionPaths) (string, []string, string, []envVar, error) {
	return b.executable(r), []string{"session", "--skip-workspace-modules", "--progress=plain"}, "", nil, nil
}

func (daggerBackend) consume(*Runner, io.Reader, io.Writer, *costMeter) (*streamEnd, *RateLimit, error) {
	return nil, nil, fmt.Errorf("Dagger requires the session handshake")
}

func (daggerBackend) consumeStdin(runner *Runner, req Request, paths sessionPaths, stdin io.WriteCloser, stdout io.Reader, transcript io.Writer, _ *costMeter) (*streamEnd, *RateLimit, error) {
	defer stdin.Close()
	r := bufio.NewReaderSize(stdout, 4096)
	line, err := r.ReadSlice('\n')
	if err != nil {
		return nil, nil, fmt.Errorf("read Dagger session handshake: %w", err)
	}
	result, err := runDaggerAgent(paths.ctx, req, line, runner.daggerMCP)
	if err != nil {
		return &streamEnd{Result: err.Error(), IsError: true, Subtype: "dagger_turn"}, nil, err
	}
	if err := json.NewEncoder(transcript).Encode(map[string]any{"type": "result", "result": result.Reply, "model": result.Model, "provider": result.Provider, "transcript": result.Transcript}); err != nil {
		return nil, nil, err
	}
	return &streamEnd{Result: result.Reply, NumTurns: 1, Subtype: "success", dagger: result}, nil, nil
}

type daggerSession struct {
	Port  int    `json:"port"`
	Token string `json:"session_token"`
}

func (s daggerSession) query(ctx context.Context, query string, vars map[string]any, dst any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(s.Port)+"/query", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(s.Token, "")
	resp, err := daggerHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var reply struct {
		Data   json.RawMessage
		Errors []struct{ Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return fmt.Errorf("Dagger API HTTP %d: %w", resp.StatusCode, err)
	}
	if len(reply.Errors) != 0 {
		return fmt.Errorf("Dagger API: %s", reply.Errors[0].Message)
	}
	if resp.StatusCode != http.StatusOK || len(reply.Data) == 0 || string(reply.Data) == "null" {
		return fmt.Errorf("Dagger API HTTP %d: no data", resp.StatusCode)
	}
	return json.Unmarshal(reply.Data, dst)
}

var daggerHTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type daggerResult struct {
	Reply, Model, Provider, Transcript string
	Patch                              string
	Outcome                            *Outcome
}

func runDaggerAgent(ctx context.Context, req Request, handshake []byte, scope *daggerMCPBinding) (*daggerResult, error) {
	var s daggerSession
	if err := json.Unmarshal(handshake, &s); err != nil || s.Port < 1 || s.Port > 65535 || s.Token == "" {
		return nil, fmt.Errorf("invalid Dagger session handshake")
	}
	id, workspace, err := s.spawn(ctx, req, scope)
	if err != nil {
		return nil, err
	}
	return s.runTurn(ctx, id, req.Prompt, workspace)
}

func (s daggerSession) spawn(ctx context.Context, req Request, scope *daggerMCPBinding) (string, string, error) {
	if scope != nil {
		id, err := s.spawnScoped(ctx, req, scope)
		return id, "", err
	}
	var base struct {
		CurrentWorkspace struct {
			ID       string
			Snapshot struct{ ID string }
		}
	}
	if err := s.query(ctx, `{currentWorkspace{id snapshot{id}}}`, nil, &base); err != nil {
		return "", "", fmt.Errorf("snapshot Dagger workspace: %w", err)
	}
	workspace := base.CurrentWorkspace.Snapshot.ID
	if workspace == "" || workspace == base.CurrentWorkspace.ID {
		return "", "", fmt.Errorf("Dagger did not return a stable workspace snapshot")
	}
	expertise, err := s.expertise(ctx, req.Profile.DaggerRole)
	if err != nil {
		return "", "", err
	}
	var started struct {
		LLM struct {
			WithWorkspace struct{ WithSystemPrompt struct{ Spawn string } }
		}
	}
	system := req.SystemPrompt
	if req.ValidOutcomes != nil {
		encoded, _ := json.Marshal(req.ValidOutcomes)
		system += "\nFor the workflow outcome, write " + daggerOutcome + ` at the workspace root as JSON with "status" and optional "note". Allowed statuses: ` + string(encoded)
	}
	if err := s.query(ctx, `query($workspace:ID!,$model:String!,$system:String!,$expertise:[ID!]!){llm(model:$model){withWorkspace(workspace:$workspace){withSystemPrompt(prompt:$system){spawn(expertise:$expertise)}}}}`,
		map[string]any{"workspace": workspace, "model": req.Profile.Model, "system": system, "expertise": expertise}, &started); err != nil {
		return "", "", fmt.Errorf("spawn Dagger agent: %w", err)
	}
	id := started.LLM.WithWorkspace.WithSystemPrompt.Spawn
	if id == "" {
		return "", "", fmt.Errorf("Dagger did not return an agent handle")
	}
	return id, workspace, nil
}

func (s daggerSession) runTurn(ctx context.Context, id, prompt, workspace string) (*daggerResult, error) {
	var ack struct{ Node struct{ Send, Wait string } }
	if err := s.query(ctx, `query($id:ID!,$prompt:String!){node(id:$id){... on Agent{send(message:$prompt)}}}`, map[string]any{"id": id, "prompt": prompt}, &ack); err != nil {
		return nil, fmt.Errorf("send Dagger task: %w", err)
	}
	if ack.Node.Send == "" {
		return nil, fmt.Errorf("Dagger did not acknowledge the task")
	}
	if err := s.query(ctx, `query($id:ID!){node(id:$id){... on Agent{wait}}}`, map[string]any{"id": id}, &ack); err != nil {
		return nil, fmt.Errorf("wait for Dagger task: %w", err)
	}
	var settled struct{ Node struct{ State, Error string } }
	if err := s.query(ctx, `query($id:ID!){node(id:$id){... on Agent{state error}}}`, map[string]any{"id": id}, &settled); err != nil {
		return nil, err
	}
	if settled.Node.State != "IDLE" {
		return nil, fmt.Errorf("Dagger agent settled in %q: %s", settled.Node.State, settled.Node.Error)
	}
	if workspace == "" {
		return s.scopedResult(ctx, id)
	}
	return s.collectResult(ctx, id, workspace)
}

func (s daggerSession) expertise(ctx context.Context, role *DaggerRole) ([]string, error) {
	if role == nil {
		return []string{}, nil
	}
	module, err := daggerRoleModule(role.Expertise)
	if err != nil {
		return nil, err
	}
	var source struct {
		Git struct {
			Ref struct{ ID, CommitSHA string }
		}
	}
	if err := s.query(ctx, `query($repo:String!,$commit:String!){git(url:$repo){ref(name:$commit){id commitSHA:commitSha}}}`, map[string]any{"repo": role.Repository, "commit": role.Commit}, &source); err != nil {
		return nil, fmt.Errorf("resolve Dagger expertise repository: %w", err)
	}
	ref := source.Git.Ref
	if ref.ID == "" || !strings.EqualFold(ref.CommitSHA, role.Commit) {
		return nil, fmt.Errorf("Dagger expertise repository did not resolve to %s", role.Commit)
	}
	var data struct {
		Node struct {
			AsWorkspace struct {
				Artifacts struct {
					FilterURI struct{ AsExpertise []struct{ ID string } }
				}
			}
		}
	}
	if err := s.query(ctx, `query($id:ID!,$module:String!,$role:String!){node(id:$id){... on GitRef{asWorkspace{artifacts(include:[$module]){filterUri(uri:$role){asExpertise{id}}}}}}}`, map[string]any{"id": ref.ID, "module": module, "role": role.Expertise}, &data); err != nil {
		return nil, fmt.Errorf("load Dagger expertise %q: %w", role.Expertise, err)
	}
	entries := data.Node.AsWorkspace.Artifacts.FilterURI.AsExpertise
	if len(entries) != 1 || entries[0].ID == "" {
		return nil, fmt.Errorf("Dagger expertise %q must select exactly one artifact; got %d", role.Expertise, len(entries))
	}
	return []string{entries[0].ID}, nil
}

func (s daggerSession) collectResult(ctx context.Context, id, workspace string) (*daggerResult, error) {
	var data struct {
		Node struct {
			Snapshot struct {
				ID, LastReply, Model, Provider, Transcript string
				Workspace                                  struct {
					Glob    []string
					Changes struct {
						Filter struct{ AsPatch struct{ Contents string } }
					}
				}
			}
		}
	}
	if err := s.query(ctx, `query($id:ID!,$workspace:ID!,$outcome:String!){node(id:$id){... on Agent{snapshot{id lastReply model provider transcript workspace{glob(pattern:$outcome) changes(from:$workspace){filter(exclude:[$outcome]){asPatch{contents}}}}}}}}`,
		map[string]any{"id": id, "workspace": workspace, "outcome": daggerOutcome}, &data); err != nil {
		return nil, fmt.Errorf("collect Dagger result: %w", err)
	}
	snapshot := data.Node.Snapshot
	if snapshot.ID == "" {
		return nil, fmt.Errorf("Dagger did not return a final snapshot")
	}
	result := &daggerResult{Patch: snapshot.Workspace.Changes.Filter.AsPatch.Contents, Reply: snapshot.LastReply, Model: snapshot.Model, Provider: snapshot.Provider, Transcript: snapshot.Transcript}
	if slices.Contains(snapshot.Workspace.Glob, daggerOutcome) {
		var output struct {
			Node struct {
				Workspace struct{ File struct{ Contents string } }
			}
		}
		if err := s.query(ctx, `query($id:ID!,$outcome:String!){node(id:$id){... on LLM{workspace{file(path:$outcome){contents}}}}}`, map[string]any{"id": snapshot.ID, "outcome": daggerOutcome}, &output); err != nil {
			return nil, fmt.Errorf("read Dagger outcome: %w", err)
		}
		var o Outcome
		if err := json.Unmarshal([]byte(output.Node.Workspace.File.Contents), &o); err != nil {
			return nil, fmt.Errorf("decode Dagger outcome: %w", err)
		}
		result.Outcome = &o
	}
	return result, nil
}

func applyDaggerResult(ctx context.Context, req Request, paths sessionPaths, result *daggerResult) error {
	if result.Outcome != nil {
		if err := ValidateOutcome(req.Profile.Name, result.Outcome.Status, req.ValidOutcomes); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if result.Patch != "" {
		mount := paths.turn.Mounts[0]
		if mount.Access != ReadWrite {
			return fmt.Errorf("%w: Dagger returned edits to a read-only workspace", ErrNotGranted)
		}
		if err := applyDaggerPatch(ctx, mount.Path, paths.daggerStage, []byte(result.Patch)); err != nil {
			return err
		}
	}
	if result.Outcome != nil {
		return WriteOutcome(paths.dir, *result.Outcome)
	}
	return nil
}

func daggerGit(ctx context.Context, dir string, input []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0"}
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func stageDaggerWorkspace(ctx context.Context, source string) (string, error) {
	root, err := os.OpenRoot(source)
	if err != nil {
		return "", err
	}
	defer root.Close()
	stage, err := os.MkdirTemp("", "agentcore-dagger-")
	if err != nil {
		return "", err
	}
	if err := populateDaggerWorkspace(ctx, root, stage); err != nil {
		_ = os.RemoveAll(stage)
		return "", err
	}
	return stage, nil
}

func daggerControlPath(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		switch strings.ToLower(part) {
		case ".git", ".jj", ".hg", ".svn", "dagger.toml", "dagger.json", "dagger-module.toml", "dagger.lock", daggerOutcome:
			return true
		}
	}
	return false
}

func copyDaggerInputs(ctx context.Context, source *os.Root, stage string) error {
	copyFile := func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("invalid Dagger workspace path %q", name)
		}
		if err := copyDaggerFile(source, stage, name); err != nil {
			return fmt.Errorf("stage %q: %w", name, err)
		}
		return nil
	}
	_, err := source.Lstat(".git")
	if os.IsNotExist(err) {
		return fs.WalkDir(source.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if daggerControlPath(name) {
				if entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if entry.Type().IsRegular() {
				return copyFile(filepath.FromSlash(name))
			}
			return ctx.Err()
		})
	}
	if err != nil {
		return err
	}
	files, err := daggerGit(ctx, source.Name(), nil, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate")
	if err != nil {
		return fmt.Errorf("list Dagger workspace files: %w", err)
	}
	for name := range strings.SplitSeq(string(files), "\x00") {
		if name != "" && !daggerControlPath(name) {
			if err := copyFile(name); err != nil {
				return err
			}
		}
	}
	return nil
}

func populateDaggerWorkspace(ctx context.Context, source *os.Root, stage string) error {
	if err := copyDaggerInputs(ctx, source, stage); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "dagger.toml"), nil, 0o600); err != nil {
		return err
	}
	for _, args := range [][]string{{"init", "--quiet", "--template="}, {"add", "--force", "--all"}, {"-c", "user.name=Agentcore", "-c", "user.email=agentcore@example.invalid", "commit", "--quiet", "--allow-empty", "--message", "Workspace snapshot"}} {
		if _, err := daggerGit(ctx, stage, nil, args...); err != nil {
			return err
		}
	}
	return nil
}

func copyDaggerFile(root *os.Root, dest, name string) error {
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	path := filepath.Join(dest, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()&0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, f)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func applyDaggerPatch(ctx context.Context, dir, stage string, patch []byte) error {
	repository := []string{"--git-dir=" + filepath.Join(stage, ".git"), "--work-tree=" + dir, "apply"}
	stats, err := daggerGit(ctx, dir, patch, append(slices.Clone(repository), "--numstat", "-z", "--")...)
	if err != nil {
		return err
	}
	for row := range strings.SplitSeq(strings.TrimSuffix(string(stats), "\x00"), "\x00") {
		parts := strings.SplitN(row, "\t", 3)
		if len(parts) != 3 || !filepath.IsLocal(parts[2]) || filepath.Clean(parts[2]) != parts[2] || daggerControlPath(parts[2]) {
			return fmt.Errorf("%w: Dagger changeset contains a protected or invalid path: %q", ErrNotGranted, row)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = daggerGit(context.WithoutCancel(ctx), dir, patch, append(repository, "--binary", "--whitespace=nowarn", "--")...)
	return err
}
