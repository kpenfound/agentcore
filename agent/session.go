// Package agent runs one headless coding-agent session. Callers supply execution
// profiles, environment, MCP servers and outcome policy.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kpenfound/agentcore/agent/agentbin"
	"github.com/kpenfound/agentcore/agent/procs"
	"github.com/kpenfound/agentcore/vcs"
)

// Request describes one session to run.
type Request struct {
	// Name identifies the session in logs, e.g. "builder-task-12-r1".
	Name    string
	Profile Profile
	// ValidOutcomes is nil to accept any status; an empty non-nil set accepts none.
	ValidOutcomes []string
	// HostMCP optionally starts a caller-owned stdio server on the host for
	// container and sandbox sessions.
	HostMCP *HostMCP
	// ContainerEnv overrides Env only inside a container or a sandbox.
	ContainerEnv map[string]string
	// Workspace supplies the working directory and optional VCS resources.
	Workspace vcs.Workspace
	// VCSEnv and VCSContainerEnv are caller-owned identity, credentials and
	// configuration, injected only when the profile allows VCS access.
	VCSEnv          map[string]string
	VCSContainerEnv map[string]string
	// VCSContainerPath are caller-owned directories put in front of the
	// image's PATH inside a container or a sandbox, only when the profile
	// allows VCS access: wrappers such as a gh that fetches its own
	// credentials. Each must be inside a directory the box mounts. On the
	// host the caller sets PATH in Env itself.
	VCSContainerPath []string
	// SystemPrompt supplies additional session instructions. Antigravity
	// receives them at the start of the single user prompt.
	SystemPrompt string
	// Prompt is the task given to the session.
	Prompt string
	// Env are extra environment variables.
	Env map[string]string
	// SessionDir is the per-session directory. When empty one is created;
	// callers that want to reference it in prompts create it first with
	// Runner.NewSessionDir.
	SessionDir string
	// Grants are the session's complete capabilities. Run verifies the
	// request against them before it starts anything and refuses a request
	// without them.
	Grants *Grants
	// ResumeID, when set, is the agent's own id of an earlier session
	// (Result.ClaudeID) whose conversation this one continues, so a later
	// round of the same role starts with the previous round's context
	// instead of relearning the codebase. Claude, opencode, pi and codex
	// (through thread/resume) honour it. The caller owns the id's
	// lifetime, and an id the agent no longer knows ends two ways: claude,
	// opencode and codex fail the launch before saying anything — for
	// codex, an error response to thread/resume, including JSON-RPC
	// -32600 ("no rollout found for thread id <id>"), ends the session as
	// an error with no fallback to thread/start — which the caller's
	// retry runs fresh, while pi starts a new session under that id with
	// no earlier context.
	ResumeID string
	// CostCapUSD stops a session once its known cost reaches this many
	// dollars. A session that ends with a known cost at or over the cap
	// is reported as capped too (Result.CostCapped). Zero is no cap.
	// For codex the runner derives the cost at each token update when
	// Runner.TokenPrices prices the model. An unknown cost never caps a turn.
	CostCapUSD float64
	// OnTiming receives Codex timing observations before Run returns.
	// If only a wrapper dispatch is known, session coverage is unknown.
	OnTiming func(InvocationTiming) `json:"-"`
	// CallerMCP is the one MCP server a restricted turn may use, which the
	// caller serves over streamable HTTP. Only RunRestricted accepts it, on
	// claude and codex profiles (RestrictedCapabilities.CallerMCP): Run
	// refuses a request that sets it. See CallerMCPServer.
	CallerMCP *CallerMCPServer
	// callerTools are the tool names RunRestricted's check listed on the
	// CallerMCP server: the only ones of it the turn may call, for every
	// attempt of the turn.
	callerTools []string
}

// Result is what a finished session produced.
type Result struct {
	Name       string        `json:"name"`
	Role       string        `json:"role"`
	SessionDir string        `json:"session_dir"`
	Transcript string        `json:"transcript"`
	StartedAt  time.Time     `json:"started_at"`
	Duration   time.Duration `json:"duration"`
	ExitCode   int           `json:"exit_code"`
	// Signal is the signal that terminated the agent, or 0 when it exited
	// of its own accord. Go reports an ExitCode of -1 for a signalled
	// process and the signal is the only part that says why, so both are
	// recorded: the number here, its name in ErrorSubtype ("signal_killed").
	Signal int `json:"signal,omitempty"`
	// ClaudeID is the id the agent gave the session: claude's, opencode's
	// or pi's session id, or codex's thread id. The JSON name stays
	// claude_session_id for older readers of result.json. Agent is the
	// backend that gave it (AgentClaude when the profile named none), the
	// only one that can resume it.
	ClaudeID     string  `json:"claude_session_id,omitempty"`
	Agent        string  `json:"agent,omitempty"`
	ResultText   string  `json:"result_text,omitempty"`
	Model        string  `json:"model,omitempty"`
	Provider     string  `json:"provider,omitempty"`
	IsError      bool    `json:"is_error"`
	ErrorSubtype string  `json:"error_subtype,omitempty"`
	NumTurns     int     `json:"num_turns"`
	CostUSD      float64 `json:"cost_usd"`
	// CostKnown says whether the agent reported a cost or the runner
	// derived one from codex's Usage and Runner.TokenPrices. Claude reports
	// cost only in its result event. Opencode and pi report each step's
	// cost as it ends, so a stopped session keeps the cost of finished steps.
	CostKnown bool `json:"cost_known"`
	// CostDerived says the runner computed CostUSD from tokens and prices.
	CostDerived bool `json:"cost_derived,omitempty"`
	// CostCapped says the known cost reached Request.CostCapUSD: the
	// runner stopped the session for it, or it ended with a final cost at
	// or over the cap. ErrorSubtype is SubtypeCostCap, and CostUSD is the
	// cost observed until then. A caller's cancellation is never this.
	CostCapped bool `json:"cost_capped,omitempty"`
	// Usage is the tokens this turn used, as the backend's stream reported
	// them, and UsageKnown whether the stream reported usage the runner can
	// attribute to this invocation. A stream that reported none, a claude
	// result event zeroed by a crash and a resumed claude turn leave it
	// unknown, with zero counts: nothing estimates them. A turn that ended
	// early keeps the counts reported until then. Each backend's parser
	// states how its figures map onto the four counts.
	Usage      TokenUsage `json:"usage"`
	UsageKnown bool       `json:"usage_known"`
	TimedOut   bool       `json:"timed_out"`
	Outcome    Outcome    `json:"outcome"`
	HasOutcome bool       `json:"has_outcome"`
	// RateLimit is the last rate-limit event of the session's stream, or
	// nil when it carried none.
	RateLimit *RateLimit `json:"rate_limit,omitempty"`
	// Diagnostics are failures the agent reported that ResultText may not
	// mention, one line each: an MCP server that did not start, or an MCP
	// tool call that failed. Codex reports them; other backends leave it
	// empty.
	Diagnostics []string `json:"diagnostics,omitempty"`
}

// RateLimit is what claude last said about the account's capacity: the
// rate_limit_info of the final "rate_limit_event" of a session's stream.
type RateLimit struct {
	// Status is rate_limit_info.status. Only "allowed" and
	// "allowed_warning" are known to mean the session may keep going;
	// anything else is treated as blocking, because the blocked value has
	// never been observed here and must not be guessed at.
	Status string `json:"status,omitempty"`
	// Type is rate_limit_info.rateLimitType ("five_hour", "seven_day").
	Type string `json:"type,omitempty"`
	// ResetsAt is when the window rolls, from rate_limit_info.resetsAt.
	// Zero when the event carried none.
	ResetsAt time.Time `json:"resets_at,omitempty"`
}

// blocking reports whether the event says the session may not proceed. An
// event with no status at all is a parse artifact rather than a signal and
// never blocks; the result text is the second trigger that covers it.
func (rl *RateLimit) blocking() bool {
	return rl != nil && rl.Status != "" && rl.Status != "allowed" && rl.Status != "allowed_warning"
}

// sessionLimitPhrases mark the message a session reports when the account
// itself is out of capacity ("You've hit your session limit · resets
// 11:50pm (America/Detroit)"). They are deliberately narrower than the
// scheduler's rate-limit phrases: a throttled or overloaded API is worth
// retrying, an exhausted account is not.
var sessionLimitPhrases = []string{"session limit", "usage limit"}

// SessionLimited answers the only question the scheduler asks of a finished
// session's capacity report: did it die on the account-wide claude limit,
// and when does that limit reset? It says yes when the last rate-limit
// event was blocking, or when a session that failed without reporting an
// outcome has a result text naming a session or usage limit. The reset time
// is the one the last event carried and is zero when there was none — the
// human-readable sentence is never scraped for it.
func (r *Result) SessionLimited() (time.Time, bool) {
	var resets time.Time
	if r.RateLimit != nil {
		resets = r.RateLimit.ResetsAt
	}
	if r.RateLimit.blocking() {
		return resets, true
	}
	// The result text is the session's own prose. It names the limit only
	// when the session had nothing else to report, so a session that ran
	// and reported an outcome is never read this way: an agent whose work is
	// the session limit must not pause the factory by writing about it.
	if r.HasOutcome || !r.IsError {
		return time.Time{}, false
	}
	msg := strings.ToLower(r.ResultText)
	for _, p := range sessionLimitPhrases {
		if strings.Contains(msg, p) {
			return resets, true
		}
	}
	return time.Time{}, false
}

// Runner executes sessions.
type Runner struct {
	// ClaudeBin is the claude executable. Default "claude".
	ClaudeBin string
	// CodexBin is the codex executable, run for a role whose agent is
	// codex. Default "codex".
	CodexBin string
	// TokenPrices prices codex sessions by exact model name. With a nonempty
	// table, Result.Model names the model from thread/start or thread/resume,
	// or Profile.Model when the answer names none, even if it has no price.
	TokenPrices map[string]TokenPrice
	// OpenCodeBin is the opencode executable, run for a role whose agent
	// is opencode. Default "opencode".
	OpenCodeBin string
	// PiBin is the pi executable, run for a role whose agent is pi.
	// Default "pi".
	PiBin string
	// DaggerBin overrides the Dagger CLI for AgentDagger sessions.
	DaggerBin string
	// AgyBin overrides the agy executable inside the AgentAgy sandbox.
	AgyBin string
	// AgyKit is the sbx workload kit reference for AgentAgy. The kit supplies
	// agy and the managed OAuth binding for an Antigravity Google account.
	AgyKit string
	// DockerBin is the container engine a container session is run with,
	// and the one a SandboxSbx session's docker-container Dagger engine is
	// reached through (Dagger.Engine). Default ContainerEngine.
	DockerBin string
	// SbxBin is the Docker Sandboxes CLI a SandboxSbx session is run with.
	// Default SandboxCLI.
	SbxBin string
	// SbxCheckTimeout bounds CheckSandbox. Default DefaultSandboxCheckTimeout.
	SbxCheckTimeout time.Duration
	// ContainerListen is the address the caller-supplied MCP server listens on
	// for a container or sandbox session. Empty picks the address the box
	// reaches the host by (see containerListen and sandboxListen).
	ContainerListen string
	SessionsDir     string
	// EnvironmentPrefix is removed from the inherited host environment.
	EnvironmentPrefix string
	// NamePrefix prefixes backend titles and container names.
	NamePrefix string
	// ContainerLabel identifies containers during orphan inspection.
	ContainerLabel         string
	ContainerHome          string
	ContainerUseRepository string
	// MountDirs are directories a container or sandbox session writes; each must be
	// granted read-write.
	MountDirs []string
	// Skills prepares generic skill plugin directories.
	Skills SkillPreparer
	// SkillMountDirs hold the prepared skills; a container or sandbox session or a
	// confined host session with skills must be granted them.
	SkillMountDirs []string
	// AddDirs are extra directories claude may write (the state dir). Each
	// must be granted read-write.
	// Codex, which runs without a sandbox, needs no such list, and neither
	// does opencode, whose --auto approves writing outside the worktree,
	// nor pi, which has no approvals to ask.
	AddDirs []string
	// Confiner enforces a confined host session (Profile.Confine); nil
	// selects this platform's. SystemPaths are what such a session reaches
	// beyond its mounts; nil selects DefaultSystemPaths.
	Confiner    Confiner
	SystemPaths []Mount
	// held is set by a Session for its turns: what Prepare reported, which
	// every turn is checked against before anything starts.
	held *held
	// completing is set on the copy of the runner Complete and CheckSandbox
	// work with: the host environment its sbx commands run in is stripped of
	// agent credentials (hostEnv), and its sandbox is given the call's empty
	// directory alone (r.boundary).
	completing bool
	timing     *invocationTiming
	// Stream, when set, receives every stream-json line (debug output).
	Stream io.Writer
	Logger *slog.Logger
}

// Run executes the session and returns its result. An error is returned
// only when the session could not be started, produced no usable result, or
// was stopped by its context being cancelled — that one also leaves no
// result file, so the session directory reads as an interrupted session;
// a session that ran but reported failure returns a Result with IsError set.
func (r *Runner) Run(ctx context.Context, req Request) (*Result, error) {
	return r.run(ctx, req, false)
}

// run is the lifecycle shared by ordinary and restricted execution.
func (r *Runner) run(ctx context.Context, req Request, restricted bool) (*Result, error) {
	return r.runTurn(ctx, req, turnKind{restricted: restricted})
}

// turnKind is what sets one turn of the shared lifecycle apart: a restricted
// turn (RunRestricted), or a completion (Complete), whose state the
// lifecycle fills in as it goes.
type turnKind struct {
	restricted bool
	completion *completionTurn
}

// runTurn is the lifecycle run, RunRestricted and Complete share.
func (r *Runner) runTurn(ctx context.Context, req Request, kind turnKind) (result *Result, runErr error) {
	restricted := kind.restricted
	runner := *r
	r = &runner // per-run defaults must not mutate a shared runner
	if r.Logger == nil {
		r.Logger = slog.Default()
	}
	if err := checkCallerMCPTurn(req, restricted); err != nil {
		return nil, err
	}
	// A tool grant the backend cannot hold the turn to is refused first,
	// with the remedy, ahead of the profile's own consistency: opencode in
	// Claude Code's sandbox is both.
	if err := checkBuiltinTools(req, restricted); err != nil {
		return nil, fmt.Errorf("%s: %w", req.Profile.Name, err)
	}
	if err := req.Profile.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", req.Profile.Name, err)
	}
	if err := validCostCap(req.CostCapUSD); err != nil {
		return nil, fmt.Errorf("%s: %w", req.Profile.Name, err)
	}
	be, err := backendFor(req.Profile.Agent)
	if err != nil {
		return nil, err
	}
	// Grants are verified before anything is written or started: a request
	// that asks for more than it was granted never runs.
	turn, err := r.verify(req, restricted)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", req.Profile.Name, err)
	}
	started := time.Now()
	sessionDir := req.SessionDir
	if sessionDir == "" {
		var err error
		sessionDir, err = r.NewSessionDir(req.Name)
		if err != nil {
			return nil, err
		}
		// Verified again now that the directory the box is given exists.
		req.SessionDir = sessionDir
		if turn, err = r.verify(req, restricted); err != nil {
			_ = os.RemoveAll(sessionDir)
			return nil, fmt.Errorf("%s: %w", req.Profile.Name, err)
		}
	}
	res := &Result{Name: req.Name, Role: req.Profile.Name, SessionDir: sessionDir, StartedAt: started, Agent: req.Profile.Agent}
	if res.Agent == "" {
		res.Agent = AgentClaude
	}

	systemPromptPath := filepath.Join(sessionDir, "system-prompt.md")
	if err := os.WriteFile(systemPromptPath, []byte(req.SystemPrompt), 0o644); err != nil {
		return nil, err
	}
	promptPath := filepath.Join(sessionDir, "prompt.md")
	if err := os.WriteFile(promptPath, []byte(req.Prompt), 0o644); err != nil {
		return nil, err
	}

	paths := sessionPaths{dir: sessionDir, systemPrompt: systemPromptPath, prompt: promptPath, restricted: restricted, completion: kind.completion, skillRoots: new([]string)}
	paths.mcp = maps.Clone(req.Profile.MCP)
	if req.OnTiming != nil {
		r.timing = newInvocationTiming(be.Name, req.Profile, turn)
		if r.timing != nil {
			defer func() { r.timing.finish(req.OnTiming, result, runErr) }()
		}
	}
	var box box
	startupBegan := time.Now()
	switch req.Profile.Sandbox {
	case SandboxContainer:
		box, err = r.startContainer(ctx, req, sessionDir, turn)
	case SandboxSbx:
		if cs := kind.completion; cs != nil && cs.sandbox != "" {
			box = r.reuseSandbox(req, sessionDir, turn, cs.sandbox)
		} else {
			box, err = r.startSandbox(ctx, req, sessionDir, turn)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", req.Profile.Name, err)
	}
	if box != nil {
		defer box.close()
		paths.mcp = box.mcpEntries(paths.mcp)
	}
	paths.turn = turn
	if box != nil {
		paths.probe = box.probe
	} else {
		paths.probe = r.hostProber(req, turn)
	}
	if restricted && be.Restricted != nil && be.Restricted.ReadServer {
		if paths.read, err = startReadServer(req.workDir()); err != nil {
			return nil, fmt.Errorf("%s: %w", req.Profile.Name, err)
		}
		defer paths.read.close()
	}
	bin, args, stdin, extra, err := be.impl.command(ctx, r, be, req, paths)
	if err != nil {
		return nil, err
	}
	env := turn.Env
	if box == nil {
		if env, err = denyExecutables(filepath.Join(sessionDir, deniedBinDir), turn.DeniedExecutables, env); err != nil {
			return nil, err
		}
	}
	if r.timing != nil {
		sbx, _ := box.(*sandbox)
		extra = append(extra, r.timing.prepare(ctx, paths, sbx, bin, environmentWith(env, extra))...)
		if sbx != nil {
			sbx.timing = r.timing
		}
	}
	for _, v := range extra {
		env = append(env, v.name+"="+v.value)
	}
	if box != nil {
		// A fake engine runs the backend on the host. Check that it cannot
		// launch a real agent in tests, while leaving the executable name
		// unchanged for resolution inside a production container.
		if _, err := agentbin.Resolve(bin); err != nil {
			return nil, err
		}
		// The backend's variables reach the box the way the session's
		// own do: by name on the client's command line, with the value in
		// the client's environment.
		box.add(extra)
		bin, args, err = box.command(ctx, bin, args)
		if err != nil {
			return nil, err
		}
		env = box.clientEnv()
		if bin, err = agentbin.Resolve(bin); err != nil {
			return nil, err
		}
	} else {
		// The agent runs on this host: resolved here, where a test binary
		// is kept from running a real one (see agentbin).
		if bin, err = agentbin.Resolve(bin); err != nil {
			return nil, fmt.Errorf("%s: %w", req.Profile.Name, err)
		}
	}

	timeout := req.Profile.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	// The cost cap stops the turn through a context of its own, whose
	// cause is what tells that stop apart from the caller's cancellation.
	capCtx, stopForCost := context.WithCancelCause(ctx)
	defer stopForCost(nil)
	cost := &costMeter{cap: req.CostCapUSD, stop: func() {
		r.Logger.Warn("session cost cap reached", "session", req.Name, "role", req.Profile.Name, "cap_usd", req.CostCapUSD)
		stopForCost(errCostCap)
	}}
	usage := &usageMeter{resumed: req.ResumeID != ""}
	runCtx, cancel := context.WithTimeout(capCtx, timeout)
	defer cancel()

	var guest *sbxTiming
	if r.timing != nil {
		guest = r.timing.guest
		if guest != nil {
			guest.runCtx = runCtx
		}
	}
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Dir = req.workDir()
	paths.ctx = runCtx
	if be.Name == AgentDagger && len(req.Profile.MCP) == 0 {
		stage, err := stageDaggerWorkspace(runCtx, turn.Mounts[0].Path)
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(stage)
		paths.daggerStage = stage
		cmd.Dir = stage
	}
	// A backend that implements stdinBackend converses over stdin rather
	// than being given a single bounded write: it is handed a pipe it
	// writes to and closes itself, on every placement (container.go and
	// sbx.go already run the box's client with stdin kept open).
	stdinBE, hasStdin := be.impl.(stdinBackend)
	var stdinPipe io.WriteCloser
	// stop and done are set only for a stdinBackend that declared itself
	// interruptible for this call's paths (interruptibleStdinBackend): stop
	// is closed by cmd.Cancel, ahead of the kill, so consumeStdin can ask
	// its running turn to end gracefully; done is closed once consumeStdin
	// has returned, the signal that it did, however it did. Left nil for
	// every other backend, cmd.Cancel kills immediately, exactly as before
	// this interface existed.
	var stop, done chan struct{}
	if hasStdin {
		if stdinPipe, err = cmd.StdinPipe(); err != nil {
			return nil, err
		}
		if ib, ok := be.impl.(interruptibleStdinBackend); ok && ib.interruptible(paths) {
			stop, done = make(chan struct{}), make(chan struct{})
			paths.stop = stop
		}
	} else {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if terminal := guest.terminalStatus(); terminal != nil && terminal.interruption == nil {
			// The CLI has exited. Allow bounded timing finalization to
			// finish without an interruption error from os/exec.
			return os.ErrProcessDone
		}
		if stop != nil {
			close(stop)
			select {
			case <-done:
				if guest == nil {
					return nil
				}
				// RPC completion can leave the observed CLI running.
			case <-time.After(cmd.WaitDelay):
				// No turn/completed within the runner's own WaitDelay: the
				// kill below follows exactly as it would have immediately.
			}
		}
		// Kill the whole process group so MCP servers die with the agent.
		// A container or sandbox outlives its client, so it is removed
		// first.
		if box != nil {
			box.remove()
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 10 * time.Second

	transcriptPath := filepath.Join(sessionDir, TranscriptFile)
	transcript, err := os.Create(transcriptPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = transcript.Close() }()
	res.Transcript = transcriptPath

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if guest != nil {
		guest.stderr = &stderr
		cmd.Stderr = guest
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}

	// A confined turn is started by what confines it, and by nothing else:
	// a confiner that cannot enforce the turn leaves it unstarted.
	start := cmd.Start
	if box == nil && turn.Confinement != nil {
		confinement, err := turn.Confinement.withExecutable(bin)
		if err == nil && r.held != nil {
			err = r.held.admitExecutable(bin)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", req.Profile.Name, err)
		}
		confiner := r.Confiner
		if confiner == nil {
			confiner = platformConfiner()
		}
		start = func() error { return confiner.Start(cmd, confinement) }
	}

	if cs := kind.completion; cs != nil {
		// Everything before this point is the sandbox starting: `sbx
		// create`, the checks and the command line built. The turn is what
		// follows.
		cs.startup = time.Since(startupBegan)
		cs.turnBegan = time.Now()
	}
	r.Logger.Info("session start", "session", req.Name, "role", req.Profile.Name, "agent", req.Profile.Agent, "model", req.Profile.Model, "sandbox", req.Profile.Sandbox, "confined", turn.Confinement != nil, "dir", req.workDir())
	if err := start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", filepath.Base(bin), err)
	}
	if r.timing != nil {
		r.timing.dispatched = true
	}
	// Record the pid so orphan cleanup can find the session after a crash.
	if err := procs.WritePID(sessionDir, cmd.Process.Pid); err != nil {
		r.Logger.Warn("write pid file", "session", req.Name, "err", err)
	}
	defer procs.RemovePID(sessionDir)

	var final *streamEnd
	var limit *RateLimit
	var scanErr error
	if hasStdin {
		if guest != nil {
			scanErr = guest.authenticate(stdinPipe)
			if scanErr != nil {
				_ = stdinPipe.Close()
			}
		}
		if scanErr == nil && stdin != "" {
			_, scanErr = io.WriteString(stdinPipe, stdin)
		}
		if scanErr == nil {
			final, limit, scanErr = stdinBE.consumeStdin(r, req, paths, stdinPipe, stdout, transcript, cost, usage)
		}
		if done != nil {
			close(done)
		}
	} else {
		final, limit, scanErr = be.impl.consume(r, stdout, transcript, cost, usage)
	}
	waitErr := cmd.Wait()
	if guest != nil {
		guest.flush()
	}
	res.Duration = time.Since(started)
	if cs := kind.completion; cs != nil {
		cs.turn = time.Since(cs.turnBegan)
		cs.final = final
	}
	if scanErr != nil {
		r.Logger.Warn("session output error", "session", req.Name, "err", scanErr)
	}

	res.RateLimit = limit
	res.CostUSD, res.CostKnown = cost.usd, cost.known
	res.Model = cost.model
	res.CostDerived = cost.known && cost.model != ""
	res.Usage, res.UsageKnown = usage.usage, usage.known
	if final != nil {
		res.ClaudeID = final.SessionID
		res.ResultText = final.Result
		res.IsError = final.IsError
		res.NumTurns = final.NumTurns
		res.Diagnostics = final.Diagnostics
		for _, d := range final.Diagnostics {
			r.Logger.Warn("session diagnostic", "session", req.Name, "diagnostic", d)
		}
		if final.Subtype != "success" {
			res.ErrorSubtype = final.Subtype
			res.IsError = true
		}
	} else {
		// No closing event: the agent never reported how far it had got, so
		// the turns it wrote to the transcript are counted instead. A
		// session that died after four minutes of work would report zero
		// turns otherwise, which reads as a session that did nothing.
		res.NumTurns = CountTurns(transcriptPath)
	}
	var exitErr *exec.ExitError
	interrupted := runCtx.Err()
	terminal := guest.terminalStatus()
	var cliFailed bool
	if terminal != nil {
		interrupted = terminal.interruption
		if interrupted == nil {
			waitErr = nil
			cliFailed = terminal.code != 0
		}
	}
	// A turn the runner stopped for its cost is not the caller's to have
	// stopped: it ended, and is reported below with the cost it reached.
	stoppedForCost := errors.Is(context.Cause(capCtx), errCostCap)
	switch {
	case interrupted == context.DeadlineExceeded:
		res.TimedOut = true
		res.IsError = true
		res.ExitCode = -1
		res.ErrorSubtype = "timeout"
	case interrupted == context.Canceled && (waitErr != nil || terminal != nil || be.Name == AgentDagger) && !stoppedForCost:
		// The caller cancelled the session — a hard stop, or an
		// interrupt around a run outside the loop — and the process group
		// was killed before it finished. No result file is written: its
		// absence is what says a session never finished, and is what lets
		// CheckInterrupted report the directory as interrupted so the next
		// run resumes the work through the ordinary crash-recovery path.
		r.Logger.Warn("session stopped", "session", req.Name, "role", req.Profile.Name)
		if r.timing != nil {
			r.timing.report.Outcome = TimingCancelled
		}
		return nil, fmt.Errorf("session stopped: %w", context.Cause(runCtx))
	case cliFailed, errors.As(waitErr, &exitErr):
		var sig syscall.Signal
		if cliFailed {
			res.ExitCode = terminal.code
			if terminal.code < 0 {
				sig = syscall.Signal(-terminal.code)
				res.ExitCode = -1
			}
		} else {
			res.ExitCode = exitErr.ExitCode()
			sig, _ = terminatingSignal(exitErr.ProcessState)
		}
		res.IsError = true
		if sig != 0 {
			res.Signal = int(sig)
		}
		if res.ErrorSubtype == "" {
			if sig != 0 {
				res.ErrorSubtype = "signal_" + signalName(sig)
			} else {
				res.ErrorSubtype = "exit_" + strconv.Itoa(res.ExitCode)
			}
		}
	case waitErr != nil && !stoppedForCost:
		return nil, fmt.Errorf("%s: %w", filepath.Base(bin), waitErr)
	}
	if !res.TimedOut && cost.reached() {
		// Whether the runner stopped the turn or it ended on its own —
		// claude's own budget stop, or a last event that reached the cap as
		// the process exited — a known final cost at the cap is a capped
		// session.
		res.CostCapped = true
		res.IsError = true
		res.ErrorSubtype = SubtypeCostCap
	}
	if stderr.Len() > 0 {
		_ = os.WriteFile(filepath.Join(sessionDir, "stderr.log"), stderr.Bytes(), 0o644)
	}
	if final == nil && !res.TimedOut {
		res.IsError = true
		if res.ErrorSubtype == "" {
			res.ErrorSubtype = "no_result"
		}
		if res.ResultText == "" {
			res.ResultText = strings.TrimSpace(stderr.String())
		}
	}

	if final != nil && final.dagger != nil {
		res.Model, res.Provider = final.dagger.Model, final.dagger.Provider
	}
	if final != nil && final.dagger != nil && !res.IsError {
		if err := applyDaggerResult(runCtx, req, paths, final.dagger); err != nil {
			res.IsError, res.ErrorSubtype = true, "dagger_result"
			res.Diagnostics = append(res.Diagnostics, err.Error())
		}
	}
	o, ok, err := ReadOutcome(sessionDir)
	if err != nil {
		r.Logger.Warn("outcome unreadable", "session", req.Name, "err", err)
	}
	if ok && ValidateOutcome(req.Profile.Name, o.Status, req.ValidOutcomes) != nil {
		ok = false
	}
	res.Outcome, res.HasOutcome = o, ok

	if data, err := json.MarshalIndent(res, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(sessionDir, ResultFile), data, 0o644)
	}
	r.Logger.Info("session end", "session", req.Name, "turns", res.NumTurns, "cost_usd", res.CostUSD, "cost_capped", res.CostCapped,
		"duration", res.Duration.Round(time.Second), "error", res.IsError, "subtype", res.ErrorSubtype,
		"outcome", res.Outcome.Status)
	return res, nil
}

// terminatingSignal reports the signal that killed a process, if one did.
// Go reports an ExitCode of -1 for a signalled process, which says nothing
// about why it died: SIGKILL from the out-of-memory killer and SIGHUP from
// a closing terminal read very differently. The wait status carries the
// signal, and the runner supports darwin and linux, where it is always a
// syscall.WaitStatus.
func terminatingSignal(st *os.ProcessState) (syscall.Signal, bool) {
	ws, ok := st.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return 0, false
	}
	return ws.Signal(), true
}

// signalName renders a signal for an error subtype: the name the operating
// system gives it, in the snake case the other subtypes use ("killed",
// "hangup", "broken pipe" -> "signal_killed", "signal_hangup",
// "signal_broken_pipe").
func signalName(sig syscall.Signal) string {
	return strings.ReplaceAll(sig.String(), " ", "_")
}

// envVar is one name/value pair.
type envVar struct{ name, value string }

func (r *Runner) env(req Request, _ string) []string {
	env := hostEnv(r.EnvironmentPrefix)
	for _, v := range sessionVars(req, req.Profile.VCSAccess) {
		env = append(env, v.name+"="+v.value)
	}
	return env
}

func hostEnv(prefix string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if prefix == "" || !strings.HasPrefix(kv, prefix) {
			env = append(env, kv)
		}
	}
	return env
}

// NewSessionDir creates a fresh per-session directory under SessionsDir.
func (r *Runner) NewSessionDir(name string) (string, error) {
	if err := os.MkdirAll(r.SessionsDir, 0o755); err != nil {
		return "", err
	}
	prefix := time.Now().Format("20060102-150405") + "-" + sanitize(name) + "-"
	return os.MkdirTemp(r.SessionsDir, prefix)
}

// tee copies every line of a session's stdout to the transcript (and to
// r.Stream when set), handing each one that is a JSON object with a "type"
// to visit along with that type. It is the read loop every backend shares:
// what differs between them is what the lines mean, which is visit's
// business. A line the scanner cannot hold is the end of the stream.
func (r *Runner) tee(stdout io.Reader, transcript io.Writer, visit func(line []byte, typ string)) error {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		_, _ = transcript.Write(line)
		_, _ = transcript.Write([]byte{'\n'})
		if r.Stream != nil {
			_, _ = r.Stream.Write(line)
			_, _ = r.Stream.Write([]byte{'\n'})
		}
		var probe struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line, &probe); err != nil {
			continue
		}
		visit(line, probe.Type)
	}
	return sc.Err()
}

// MCPEntry is one MCP server as a session is given it: an entry of claude's
// --mcp-config file, the source of codex's mcp_servers overrides, or a
// server of opencode's or pi-mcp-adapter's configuration file.
type MCPEntry struct {
	Type    string            `json:"type,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// EnvVars names variables Codex must inherit from its own environment.
	// Claude, OpenCode and pi inherit it already, so this is not a file entry.
	EnvVars []string `json:"-"`
	// BearerTokenEnv names the process variable holding an HTTP bearer token.
	// Backend writers render an environment reference, never the secret value.
	BearerTokenEnv string `json:"-"`
}

// MCPEntries converts configured servers into file entries, expanding $VAR
// references in their environment and headers. Call this once before handing
// prepared entries to the runner.
func MCPEntries(servers map[string]MCPEntry) map[string]MCPEntry {
	out := make(map[string]MCPEntry, len(servers)+1)
	for name, s := range servers {
		typ := s.Type
		if typ == "" && s.Command == "" && s.URL != "" {
			typ = "http"
		}
		env := map[string]string{}
		for k, v := range s.Env {
			env[k] = os.ExpandEnv(v)
		}
		headers := map[string]string{}
		for k, v := range s.Headers {
			headers[k] = os.ExpandEnv(v)
		}
		out[name] = MCPEntry{Type: typ, Command: s.Command, Args: s.Args, Env: env, URL: s.URL, Headers: headers, EnvVars: slices.Clone(s.EnvVars), BearerTokenEnv: s.BearerTokenEnv}
	}
	return out
}

// bearerHeaders preserves public headers and adds a backend-specific token reference.
func bearerHeaders(entry MCPEntry, reference string) map[string]string {
	headers := maps.Clone(entry.Headers)
	if headers == nil {
		headers = map[string]string{}
	}
	headers["Authorization"] = "Bearer " + reference
	return headers
}

// WriteMCPConfig writes the file claude is given as --mcp-config.
func WriteMCPConfig(path string, entries map[string]MCPEntry) error {
	servers := maps.Clone(entries)
	if servers == nil {
		servers = map[string]MCPEntry{}
	}
	out := struct {
		MCPServers map[string]MCPEntry `json:"mcpServers"`
	}{MCPServers: servers}
	for name, entry := range out.MCPServers {
		if entry.BearerTokenEnv != "" {
			entry.Headers = bearerHeaders(entry, "${"+entry.BearerTokenEnv+"}")
			out.MCPServers[name] = entry
		}
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	return b.String()
}

func (r *Runner) namePrefix() string {
	if r.NamePrefix != "" {
		return r.NamePrefix
	}
	return "agent-"
}
func (r *Runner) containerLabel() string {
	if r.ContainerLabel != "" {
		return r.ContainerLabel
	}
	return procs.ContainerLabel
}

func (req Request) workDir() string {
	if req.Workspace == nil {
		return ""
	}
	return req.Workspace.Directory()
}

// box is where an isolated session runs (Profile.isolated): a container or
// a Docker Sandbox. The runner starts it before the backend's command is
// built, wraps that command in the box's client command, runs the client
// on the host, and closes the box when the session ends.
type box interface {
	// mcpEntries are the MCP servers the session is given in the box, from
	// the profile's (a copy the box may change): the caller-supplied
	// server added, and a server on the host at the address the box
	// reaches it by.
	mcpEntries(mcp map[string]MCPEntry) map[string]MCPEntry
	// add lays the backend's variables over the session's.
	add(vars []envVar)
	// command wraps the backend's command line in the client's.
	command(ctx context.Context, bin string, args []string) (string, []string, error)
	// probe runs a command in the box before the session's own (prober).
	probe(ctx context.Context, bin string, args []string, extra []envVar, talk talker) ([]byte, error)
	// clientEnv is the environment the client runs with.
	clientEnv() []string
	// remove stops and removes the box, for a session that is being
	// stopped.
	remove()
	// close stops what the box started and forgets its records.
	close()
}
