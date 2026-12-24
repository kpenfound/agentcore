# agentcore

`github.com/kpenfound/agentcore` runs headless coding-agent sessions and the
pieces a factory built on them needs: the session runner and its execution
boundary, an MCP host, a review pipeline, workspaces over git and jj,
operational primitives and a client for Jev, TypeSafe's System One model. [busybees](https://github.com/kpenfound/busybees) is
one consumer; its adapters supply the configuration, tracker mapping and
policy this module leaves to the caller.

```sh
go get github.com/kpenfound/agentcore@latest
```

Build with `go build ./...`. Tests never run on the host: run them inside
Dagger. [CONTRIBUTING.md](CONTRIBUTING.md) has the recipes.

## Execution boundary

`agent.Runner.Run` takes an `agent.Request` with an execution-only `Profile`:
backend, models, effort, tools, prepared MCP entries, sandbox, shell and
environment. The caller selects profiles before running; `Profile.Fallback`
is the profile the session runs on instead when it has no capacity, agent
included, with its own fallback after it: `ops.SelectProfile` walks the
chain for a retry, and the claude backend passes a claude fallback's model as
`--fallback-model` so claude switches to it within the session.

The caller also supplies:

- `EnvironmentPrefix` to strip stale inherited variables, even granted ones, and
  the request's `Env` for session context and credentials. An empty prefix
  strips nothing.
- `ValidOutcomes` on each request and when calling `agent.Report`. A nil set
  accepts any status; an empty, non-nil set accepts none. Validation errors list
  the supplied statuses. Workflow-specific requirements belong to the caller.
- Backend name prefixes, container labels, writable mounts, and optional
  `HostMCP` launch details for a server that runs on the host during a container
  session. A container session without `HostMCP` starts no host server.
- `SandboxDomains` for Claude's network permissions. `VCSAccess` asks for the
  workspace's VCS mounts and the request's `VCSEnv` / `VCSContainerEnv` identity,
  credentials and configuration; the request's `Grants.VCS` must allow it.
  `ContainerEnv` and explicit caller mounts remain caller-controlled.
- `Grants`, the session's complete capabilities (below). A request without
  them does not run.
- An optional `SkillPreparer` and read-only skill cache mounts. Acquisition,
  caching and configuration policy stay with the caller. Claude and Codex
  turns receive `Profile.Skills`; opencode and pi receive none. Claude gets
  each prepared plugin directory as `--plugin-dir`. Codex gets the absolute
  path of each prepared plugin's `skills` directory in one
  `skills/extraRoots/set` request on the session's own `codex app-server`,
  sent after `initialize` and the `initialized` notification and before
  `thread/start` or `thread/resume`, for ordinary, held, restricted and
  resumed turns alike. A Codex turn with skills fails before any thread
  starts when the runner has no `SkillPreparer`, preparation fails, a
  prepared plugin has no `skills` directory (a native plugin may lack one),
  the server answers `skills/extraRoots/set` with an error (a Codex too old
  to know the method answers "method not found"), or the server ends before
  answering. The session result is an error naming the request and carrying
  the server's message, and no `thread/start`, `thread/resume` or `turn/start`
  is sent. A Codex profile without skills never calls the preparer and sends
  no such request.
- An optional `CostCapUSD` on the request (zero is no cap). The runner stops
  the turn once its known cost reaches the cap, and checks
  the final cost when the turn ends; either way the result has `CostCapped`
  set, `ErrorSubtype` `cost_cap`, the cost observed until then in `CostUSD`,
  and a result file. The caller's cancellation returns an error and no
  result. An unknown cost never reaches the cap.

  | Backend  | Session cost                                | Stopped in flight                          |
  |----------|---------------------------------------------|--------------------------------------------|
  | claude   | running total in each `result` event        | by claude itself, given `--max-budget-usd` |
  | opencode | each `step_finish`'s `part.cost`, summed    | after the step that reaches the cap        |
  | pi       | each assistant `message_end`'s cost, summed | after the response that reaches the cap    |
  | codex    | derived from usage and `Runner.TokenPrices` | at the token update that reaches the cap   |

### Measure invocation timing

Set `Request.OnTiming` for Codex on the host, a confined host, or sbx.
The callback receives an `agent.InvocationTiming` before `Runner.Run`,
`Runner.RunRestricted` or a prepared session's `Run` returns, including
interrupted runs that return an error without a `Result`. Each invocation
has an opaque ID, including retries, fallbacks and resumes. Call IDs are
opaque and local to that invocation. Synchronize callbacks that write to
shared state. Claude Code timing is deferred and its telemetry settings
remain under caller and provider control.

```go
req.OnTiming = func(timing agent.InvocationTiming) {
	fmt.Printf("%s %s %s %s\n", timing.ID, timing.Backend,
		timing.Version, timing.SessionCoverage.Level)
}
result, err := runner.Run(ctx, req)
```

Schema 1 uses half-open UTC intervals. Call `timing.ValidateSession()`
before using `timing.Session` as elapsed time. A qualified sbx estimate
has `bounded_estimate` quality and partial session coverage. It encloses
launch to exit and can include up to the reported
`max_duration_inflation_ms` of pre-launch and post-exit observation time.
The limit is 100 ms and 1% of the minimum possible lifetime per
invocation. Short runs and delayed observations can exceed the limit.
An established model or tool execution edge outside the enclosure
invalidates the estimate. Keep the brackets and calls for coverage
reporting and exclude that invocation from elapsed-time breakdowns.
Read rejected or unmatched readings in `SessionEvidence.Observed`.
`Result.StartedAt` and `Result.Duration` describe the broader runner
lifecycle. [Schema 1 examples and deployment checks](agent/testdata/execution-clock/README.md)

In a disposable Linux sbx guest, the optional observer uses
`/usr/bin/python3` (3.9 or newer). It confirms the same native
executable through procfs, observes child status independently of
app-server output, and uses the guest's real-time clock for the
launch and exit brackets. Missing observer capabilities use the
ordinary command. A launcher whose final executable cannot be confirmed
leaves session timing unknown. Host and confined host launches can
report call observations with unknown session timing.

Read session, model and tool coverage separately. Partial call coverage
means the call evidence exists and the full set is unproven. Unknown
coverage means the signal lacks usable evidence. A tool execution duration
without an interval has no position on the session clock. Complete call
coverage and measured zero require authoritative accounting for the full
set, including empty sets. Keep residual time unknown when either call
signal is incomplete.

Codex 0.136.0 and 0.162.1 rollout events can establish intervals for model
attempts, including failures and cancellations. The tool reducer uses
native execution boundaries and verified execution durations. Dispatch,
approval and item timestamps cannot anchor execution. An approved MCP
completion can supply a duration alone. For managed MCP, compare
`CallTiming.MCPCorrelation` to `agent.MCPBridgeCorrelation(timing.ID, bridgeID)`
using the server's `codex_bridge_mcp_call_id` request metadata. Count a
handler interval only after matching it uniquely and verifying its clock
alignment. [Codex 0.136.0 rollout format](https://github.com/openai/codex/tree/rust-v0.136.0/codex-rs/rollout-trace) · [Codex 0.162.1 rollout format](https://github.com/openai/codex/tree/rust-v0.162.1/codex-rs/rollout-trace)

Rollout capture respects a caller-supplied `CODEX_ROLLOUT_TRACE_ROOT` and
reads only its own invocation directory. For sbx this directory is
private guest storage outside the granted mounts. It has no dependency
on a writable session directory. For host and confined host placements,
capture needs a writable session grant. Rollout adds CLI disk I/O and
bounded local parsing. The observer sends only allowlisted timing
metadata in authenticated frames, separate from the app-server
transcript. It removes its directory after extraction. Hard removal
discards guest storage and the runner retains observations already
received. The observer sends the CLI exit status before finalizing
capture. When the runner receives that status before interruption, the
CLI status governs the outcome through cleanup. If final extraction or
frame delivery runs out of time, the runner reports incomplete call
coverage. Without capture, supported app-server item durations can still
supply partial evidence.

Verify the installed executable, launch path and guest clock on each
local and fleet worker. Run an opted-in turn that uses model requests
and native and MCP tools. Inspect the reported timing, coverage and
cleanup. Dagger fixtures exercise the contract with scripted agents.

### Price codex sessions

Set `Runner.TokenPrices` to the prices you pay in USD per million tokens.
Each figure in `agent.TokenPrice` should be finite and nonnegative.

```go
runner.TokenPrices = map[string]agent.TokenPrice{
	"example-model": {Input: 2, CachedInput: 0.20, Output: 8},
}
```

The runner looks up the exact `model` in the `thread/start` or `thread/resume`
answer, using `Profile.Model` only when the answer names none. `Result.Model`
shows the name even if the lookup misses. With a nil or empty table it stays
empty. There are no default prices.

At each token update the runner multiplies this invocation's `Usage.Input`,
`Usage.CacheRead` and `Usage.Output` by `Input`, `CachedInput` and `Output`
respectively, then divides the sum by 1,000,000. It sets `Result.CostUSD`,
`CostKnown` and `CostDerived`. A missing model, price or usage leaves the cost
unknown. `result.json` includes `"cost_derived": true` only for a derived cost.
Other backends ignore the table.

### Token usage

Every `Result` from `Runner.Run`, `Runner.RunRestricted` and an `Enforcer`
session's `Run` carries `Usage`, an `agent.TokenUsage`, and `UsageKnown`. The
four counts are disjoint and mean the same on every backend:

| Field        | JSON          | Counts                                              |
|--------------|---------------|-----------------------------------------------------|
| `Input`      | `input`       | input tokens not served from the prompt cache       |
| `CacheRead`  | `cache_read`  | input tokens read from the prompt cache             |
| `CacheWrite` | `cache_write` | input tokens written to the prompt cache            |
| `Output`     | `output`      | output tokens, reasoning and thinking tokens included |

`Usage.Total()` is the sum of the four. `result.json` holds them beside the
cost:

```json
"cost_usd": 0.25,
"cost_known": true,
"usage": {"input": 1200, "cache_read": 34000, "cache_write": 560, "output": 789},
"usage_known": true
```

The counts cover this invocation only: a resumed turn (`Request.ResumeID`)
reports the tokens it used, never the conversation's running total. A turn
that ends early through a timeout, the cost cap or the agent exiting keeps
the counts its stream reported before it ended. A caller's cancellation
returns no `Result`.

`UsageKnown` is false, with all four counts zero, when:

- the stream reported no usage: claude ended without a `result` event, a
  codex turn received no token update, or an opencode or pi stream finished
  no step;
- claude's `result` event has an error subtype and all-zero usage, which is
  what a crashed Claude Code process emits;
- the turn is a resumed claude turn. Claude Code restores a resumed
  session's saved totals into its `result` event, and the stream does not
  tell this invocation's tokens apart from the restored ones;
- the `result.json` was written without the `usage` fields.

Nothing estimates a missing count. Each backend maps its own figures:

| Backend  | Source in the stream                                         | Mapping |
|----------|--------------------------------------------------------------|---------|
| claude   | the `result` event's `usage`                                 | `input_tokens`, `cache_read_input_tokens`, `cache_creation_input_tokens` and `output_tokens` as `Input`, `CacheRead`, `CacheWrite` and `Output` |
| codex    | each `thread/tokenUsage/updated` for this turn, its `last` breakdown summed | `Input` is `inputTokens` minus `cachedInputTokens`, `CacheRead` is `cachedInputTokens`, `Output` is `outputTokens` (which holds `reasoningOutputTokens`), `CacheWrite` is 0 |
| opencode | each `step_finish`'s `part.tokens`, summed                   | `input`, `cache.read` and `cache.write` as reported (opencode reports `input` without cached tokens), `Output` is `output` plus `reasoning` |
| pi       | each assistant `message_end`'s `usage`, summed               | `input`, `cacheRead`, `cacheWrite` and `output` as reported (pi's `output` holds reasoning) |
| agy      | the terminal `result.usage`, or completed step usage when there is no terminal usage | `Input` is `input_tokens` minus `cache_read_tokens`, `CacheRead` is `cache_read_tokens`, `Output` is `output_tokens` (which includes `thinking_tokens`), `CacheWrite` is 0 |

Codex counts cache writes inside `inputTokens`, so they stay in `Input`. A
codex update that restates a total the turn already counted, or that names
another turn (`thread/resume` replays earlier turns' updates), adds nothing.
opencode releases before 1.4.0 report an OpenAI-style provider's `output`
with its reasoning already in it, so `Output` counts that reasoning twice.

Claude documents two limits of its `usage` object
([cost tracking](https://code.claude.com/docs/en/agent-sdk/cost-tracking)),
and agentcore reports them as they are. The counts cover the main agent loop
only, so tokens used inside subagents are not included. A cost-capped turn
ends with `error_max_budget_usd`, because the runner passes
`--max-budget-usd` when `CostCapUSD` is set, and its counts leave out the
response that crossed the cap. A turn under either limit has `UsageKnown`
true, with the counts claude reported.

### Run Antigravity Neon in a Docker Sandbox

Use a local Docker Sandboxes installation that accepts workload kits. Select a
kit that installs `agy` on the sandbox user's `PATH` and declares the
`antigravity` managed OAuth binding for a personal Google account. The
community kit shows how to package the workload and declare the binding.
[Community Antigravity kit](https://github.com/shelajev/agy-sbx-kit) ·
[OAuth declaration](https://github.com/shelajev/agy-sbx-kit/blob/main/agy.yaml)

Run the kit once from an operator terminal. Use the same kit reference for the
browser sign-in and for `Runner.AgyKit`. For the community kit, the Git source
is one way to provision it.

```sh
sbx run --name agy-login 'git+https://github.com/shelajev/agy-sbx-kit.git' .
```

Approve the kit's `antigravity` binding, open the URL printed by `agy` in your
browser, and sign in with a Google account eligible for Gemini Neon. Paste
the callback URL or code into the operator terminal when prompted. Docker
Sandboxes keeps the real access and refresh tokens in its host credential
proxy and supplies placeholder values to fresh sandboxes using that binding.
The request needs no login file mount or credential environment variable.
[Docker manages credential injection](https://docs.docker.com/sandboxes/credentials/injection/).

Set the Neon selector in the profile. Give the request `agent.ToolsAll` and
the usual sbx workspace and session directory grants.

```go
runner := agent.Runner{
	AgyKit: "git+https://github.com/shelajev/agy-sbx-kit.git",
}
request.Profile = agent.Profile{
	Agent:   agent.AgentAgy,
	Sandbox: agent.SandboxSbx,
	Model:   "gemini-4-neon-high",
}
result, err := runner.Run(ctx, request)
```

For a prepared session, call
`agent.NewSbx(runner, agent.AgentAgy, "").Prepare(ctx, grants)` and use its
`Run` method. Both paths pass the kit as the first positional argument to
`sbx create`. `SandboxImage` on a direct profile and the template argument
to `NewSbx` set `--template` independently. Each invocation runs a single
headless prompt in a fresh sandbox. The request's `SystemPrompt`, if present,
comes first in that prompt.

The community kit permits tool execution and workspace edits without its own
approval prompts. Docker Sandboxes enforces the host workspace boundary.
Antigravity requires `ToolsAll` and rejects narrowed tool grants, profile
tool lists, caller-supplied MCP and skills, and `RunRestricted`. By default
the CLI uses the permissions configured in the selected kit.

A rejected model selector or failed authentication appears as a failed
`Result`. Read `ResultText`, `stderr.log` when present, and the NDJSON
transcript in the session directory. Agentcore passes the model once and
leaves sign-in to the operator. The fake tests follow the documented
Antigravity CLI v1.5.30 headless protocol and the `gemini-4-neon-high`
selector. Live verification of the kit, OAuth reuse across fresh sandboxes,
and Neon entitlement on the intended account is pending.
[Headless CLI](https://antigravity.google/docs/cli/headless/) ·
[CLI changelog](https://antigravity.google/docs/cli/changelog/) ·
[Model eligibility](https://antigravity.google/docs/models/)

### Run a Dagger agent

Use the released Dagger v1.0.0 CLI and engine. Confirm the CLI with
`dagger version` and the engine with `dagger -m core api call version`.
Configure the provider with `dagger agent` and `/setup`. Dagger owns credentials,
including subscription login and refresh. Set `Profile.Model` to choose a model
for the turn, or leave it empty to use Dagger's default. `Runner.DaggerBin`
overrides the `dagger` executable.

```go
profile := agent.Profile{
    Name:  "editor",
    Agent: agent.AgentDagger,
    DaggerRole: &agent.DaggerRole{
        Repository: "https://github.com/vito/agents",
        Commit:     "f40d418d5c7eb6d7c085d7ec9f68a9e50aebcd57",
        Expertise:  "dag://#Editor.agent",
    },
}
req := agent.Request{
    Name:          "edit-example",
    Profile:       profile,
    Workspace:     vcs.Directory(checkout),
    Prompt:        "Update the documentation example to match the public API.",
    ValidOutcomes: []string{"done", "blocked"},
    Grants: &agent.Grants{
        Env:    []string{"PATH", "HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR"},
        Tools:  []string{agent.ToolsAll},
        Mounts: []agent.Mount{{Path: checkout, Access: agent.ReadWrite}},
    },
}
res, err := runner.Run(ctx, req)
```

Leave `Sandbox` empty. Grant only the workspace root, by absolute path.
For a Git worktree root, the snapshot includes regular tracked files and
unignored untracked files. For a plain directory, it includes regular files
under that directory, without interpreting ignore rules. Neither snapshot
includes VCS metadata or Dagger configuration. A
successful turn can return file additions, edits, and deletions to a
`ReadWrite` workspace. `ReadOnly` rejects a nonempty changeset. A patch that
conflicts with the checkout fails the turn. The runner does not export commits
or copy changes back on model failure, timeout, or cancellation before
write-back.

`DaggerRole` selects one expertise artifact from a trusted Git workspace at a
full commit SHA. At that commit, use the role's link from
`dagger list -a --type=Expertise --format=link`. Omit `DaggerRole` for a turn
without custom expertise.
`ToolsAll` authorizes the selected role's tools. Review the role and its
module dependencies before granting it: the role can have network or module
installation tools and can use credentials configured for those tools in
Dagger. The task checkout does not supply its own roles. Add any CLI settings
needed for your installation to `Grants.Env`, for example `DAGGER_CONFIG` for a
custom config location. This allowlist is for the CLI, not a container bind.

`Result.Model` and `Result.Provider` report what Dagger used. The session
transcript contains Dagger's conversation. A role that can edit the workspace
can report an outcome by writing `.agentcore-outcome.json` with `status` and
an optional `note`. The runner validates and stores it in the session
directory, not in the checkout. Dagger turns do not accept resume IDs,
`RunRestricted`, runner-managed skills, host VCS access, or dollar cost caps.

### Broker a Dagger turn through MCP

Stock Dagger includes built-in tools even with workspace modules disabled.
A brokered turn leaves those tools available but gives the conversation an
empty workspace. It receives one caller-hosted, bearer-authenticated
streamable HTTP MCP server through a Dagger stdio service. The caller owns
the endpoint's authorization and lifetime, and reports outcomes through its
tools. Do not supply `ValidOutcomes` or `DaggerRole` for this turn.

- Give the caller's empty directory as `Workspace` and its sole `ReadOnly`
  mount. Grant `ToolsAll` and `mcp__review` for an MCP server named `review`.
- Set `Profile.MCP["review"]` to `MCPEntry{Type: "http", URL: endpoint.URL,
  BearerTokenEnv: "TURN_TOKEN"}` and `Request.Env["TURN_TOKEN"]` to the
  per-turn token. Grant the variable name. The runner puts the token in a
  Dagger secret for the bridge, not the Dagger CLI environment.
- Allow `DAGGER_CONFIG` and `agent.EnvDaggerEngine`. Point them at the
  operator's Dagger config and dedicated engine. The broker must be reachable
  from that engine. Keep project checkouts, VCS credentials, and unrelated
  services outside the engine and its network.

Set the following in the Dagger user config, with the absolute path to the
caller's empty directory.

```toml
[host_policy]
version = 1

[host_policy.files]
read = ["/absolute/path/to/empty-workspace"]

[host_policy.secrets]
providers = ["llmconfig"]
```

Allow `llmconfig` if the model needs Dagger-managed authentication. Keep
registry and Git credentials disabled. Keep the config and workspace under
the caller's control. A policy with no host socket access cannot use Dagger's
local model tunnel. This mode does not enforce an exact list of built-in tools
or isolate the engine's network.

### Run a restricted agent

`agent.Runner.RunRestricted` is the smaller entry point for a read-only
analysis turn. It accepts the same `Request` and uses the same backend command
builders, stream parsers, timeout and process-group lifecycle as `Run`, but it
owns the capability contract instead of accepting caller grants. The request
may carry only a workspace, prompt, resume id, environment, cost cap and the
profile's agent/model/effort/turn/timeout/fallback settings,
`Profile.Skills` on a Codex profile (primary or fallback), and one
caller-served MCP server, `Request.CallerMCP` (below). It receives no other MCP
server, outcome contract, writable mount, VCS access, plugin or hook, and no
skill except those Codex skills: a Codex skill root adds instruction text, not
tools, MCP servers or hooks, where a Claude plugin directory can carry hooks
and MCP servers, so `Profile.Skills` on a claude, opencode or pi profile is
rejected. The runner's `SkillPreparer` and `SkillMountDirs` serve a turn whose
profile chain names Codex skills, which are registered as in `Run`; the turn
fails if they cannot be. Variables
with the runner's `EnvironmentPrefix` and VCS identity variables are removed. Claude is held to named read-only tools,
empty settings sources and strict empty MCP configuration; Codex is held to its
read-only sandbox, disabled command/network/plugin features and a fail-closed
inventory that disables every inherited MCP server. Restricted Codex also sets
`agents.enabled=false`: disabling multi-agent feature flags alone does not
remove collaboration tools for models that advertise them. Its JavaScript
`functions.exec` host remains available for configured read-only MCP tools.
OpenCode runs in pure mode
as a private agent whose effective configuration is probed before launch: only
read, grep and glob are allowed and every inherited MCP server must resolve
disabled. The turn is refused before that when OpenCode would load a custom
tool (see the OpenCode tools bullet below). Pi loads no extension (including the ordinary MCP adapter), skill,
prompt template or context file and receives only its read, grep, find and ls
tools. Every backend descriptor declares whether it can establish this contract
and whether it supports follow-up; Codex resumes its thread through
`thread/resume`. A capacity failure walks `Profile.Fallback`, applying the same contract to every
attempt and clearing a resume id before crossing to another backend. The
returned `RestrictedResult.Agent`, `RestrictedResult.Model` and
`RestrictedResult.ClaudeID` belong to the backend that answered.

#### A caller's read-only MCP server

`Request.CallerMCP` hands a restricted turn one MCP server that the caller
already serves over streamable HTTP, such as an `mcphost` lease's endpoint:

```go
endpoint, lease, err := mcphost.Start(ctx, srv) // srv's tools declare readOnlyHint: true
if err != nil {
	return err
}
defer lease.Close() // the lease stays the caller's
res, err := runner.RunRestricted(ctx, agent.Request{
	Name:      "lookup-turn",
	Profile:   agent.Profile{Name: "lookup", Agent: agent.AgentClaude},
	Workspace: vcs.Directory(dir),
	Prompt:    prompt,
	CallerMCP: &agent.CallerMCPServer{Name: "lookup", URL: endpoint.URL, BearerToken: endpoint.Token},
})
```

- **Fields.** `Name` is the server name the agent reaches it by, `URL` its
  http or https endpoint (no credentials in the URL) and `BearerToken` the
  token it requires. agentcore starts no process for the server and never
  stops or closes it.
- **Name rules.** `Name` matches `^[A-Za-z][A-Za-z0-9_]{0,31}$`, which is valid as
  a Claude server name (`mcp__<server>__<tool>`) and as a Codex `mcp_servers`
  key, and is not `restricted_read` in any letter case, the name of the
  runner's own read server. A request with any other name, or a URL that is not
  an http(s) URL with a host, is refused before any network call or agent
  process.
- **The check.** Before any agent process starts, `RunRestricted` connects to
  the server with the token, initializes it and lists its tools, once per
  request however many fallback attempts follow. The check ends within
  `agent.CallerMCPCheckTimeout` (20 seconds) and when the caller's context
  ends, and its client session is closed whether it passes, fails, times out or
  is cancelled. The request is refused, and no agent starts, when the server
  cannot be reached or does not answer within the limit, when it lists no
  tools, when a tool name does not match `^[A-Za-z0-9_-]{1,64}$`, or when any
  tool does not carry the annotation `readOnlyHint: true`. A missing annotation
  and `readOnlyHint: false` both count as not read-only. The error names every
  such tool.
- **The locked list.** The tool names the check lists are the only tools of the
  server the turn may call, for the whole turn and for every `Profile.Fallback`
  attempt. The runner does not list the server again: a tool the server adds or
  renames after the check cannot be called in that turn.
- **Backends.** Claude and Codex carry the server
  (`RestrictedCapabilities.CallerMCP` in the backend descriptor). Claude adds
  the server to its strict MCP configuration, which holds nothing else, and
  `mcp__<name>__<tool>` for each locked tool to its allowed tools beside the
  read-only built-ins. Codex adds the server beside `restricted_read` with
  `enabled_tools` set to the locked tools and its tools approved, and every
  inherited server stays disabled; an inherited server with the caller's name
  is replaced. The sandbox, disabled features and tool floor are those of a turn
  without the field. A request whose profile or any fallback runs on OpenCode or
  Pi is refused before any process starts.
- **Token.** The token reaches the agent only through its environment, as
  `CALLER_MCP_TOKEN`; the Claude configuration file and the Codex command line
  hold a reference to that variable, never the value.
- **`Run`.** Ordinary `Run` (and `Complete`) refuses a request that sets
  `CallerMCP`, so the field is never ignored.
- **Declared, not proven.** agentcore checks what the caller declares: it reads
  the annotations the server lists and cannot tell whether a tool really only
  reads. The caller answers for every tool on the server being read-only, and
  for closing its lease or listener when the turn ends. `HostMCP` and
  `Profile.MCP` are still refused, and a request with `CallerMCP` nil is held to
  the floor as before.

MCP entries contain public context in `Env` and credential names in `EnvVars`.
Pass credential values in the request environment. `MCPEntries` can expand
configured environment references before entries are passed to the runner;
prepared entries are not expanded again. `BearerTokenEnv` names the process
variable holding a remote server's bearer token; each backend writes its native
environment reference. `HostMCP` uses this field for its generated token.

Codex receives the session directory through
`-c shell_environment_policy.set.<prefix>SESSION_DIR=...` even without MCP.
Orphan scans use `procs.CodexMarker(prefix)` with the same environment prefix;
`LegacyCodex` can also match a caller's older MCP-based marker. With the default
empty prefix, `procs.Find` needs no marker overrides.

Discovery deletes the stale pid, container id and server pid files it reads,
the cleanup a caller stopping sessions wants. A caller that only inspects
asks through `procs.Finder{ReadOnly: true}`, which reports the same sessions
and leaves every file in place.

An ordinary pi session (`AgentPi`) has no MCP support of its own: the runner loads
`PiMCPAdapter` (`npm:pi-mcp-adapter`) and then `Profile.PiPackages` with
`-e`, writes the MCP entries to `pi-mcp.json` in the session directory, and
passes it as the adapter's `--mcp-config` with `PI_MCP_CONFIG_MODE=exclusive`.
Restricted execution loads neither the adapter nor configured packages.

## Completions in a Docker Sandbox

`agent.Runner.Complete` runs one `claude -p` turn with no tools in a Docker
Sandbox and returns its answer. It is for a caller that wants a model's
text or a schema-checked JSON value, and has no use for an agent that edits
files. `agent.Runner.CheckSandbox` is the quick check a caller runs at startup
to learn whether `sbx` can be used at all.

```go
runner := &agent.Runner{}
if err := runner.CheckSandbox(ctx); err != nil {
	return err // sbx is missing, failed, or did not answer
}
c, err := runner.Complete(ctx, agent.CompletionRequest{
	Name:         "distill-17",
	Model:        "claude-sonnet-5-5",
	SystemPrompt: "Reply with the sentiment of the text.",
	Prompt:       "I love this.",
	Schema:       json.RawMessage(`{"type":"object","properties":{"sentiment":{"type":"string"}},"required":["sentiment"]}`),
	Timeout:      90 * time.Second,
})
var limit *agent.UsageLimitError
var missing *agent.NoStructuredOutputError
switch {
case errors.As(err, &limit):
	// Retry after limit.ResetsAt (zero when the stream gave no time).
case errors.Is(err, context.DeadlineExceeded):
	// The sandbox took too long to start or the turn took too long to end.
case errors.As(err, &missing):
	// The turn ended without structured output: missing.Subtype, missing.Result.
case err != nil:
	return err
default:
	fmt.Println(string(c.StructuredOutput), c.OutputTokens, c.CostUSD, c.SandboxStartup)
}
```

### What a completion is

- **Boundary.** Every completion runs in a Docker Sandbox: `sbx create`, then
  `sbx exec` of `claude -p`, then `sbx rm --force` of the same sandbox,
  whether the turn succeeded, failed, timed out or was cancelled. There is one
  sandbox per call and none is reused. The runner's `SbxBin`, `SbxCheckTimeout`
  and `SessionsDir` apply; `ClaudeBin` names the claude run in the sandbox.
- **Working directory.** A new empty directory under the host's temporary
  directory, which is the only workspace the sandbox is given and the turn's
  working directory. The call removes it, and its own session directory, when
  it returns. No caller directory, session directory or VCS is mounted, and no
  Dagger engine is reachable.
- **Claude's configuration.** No built-in tools (`--tools ""`), no setting
  sources, no skills, an empty strict MCP configuration
  (`--strict-mcp-config --mcp-config '{"mcpServers":{}}'`), no persisted
  session. `--bare` is not used: it never reads the login the sandbox's proxy
  holds. The only tool in a turn is the one Claude Code adds itself to return
  structured output when a schema is given.
- **System prompt.** `CompletionRequest.SystemPrompt` is required and replaces
  Claude Code's default (`--system-prompt`); it is never appended. It travels as
  one command-line argument, so it is limited to `MaxCompletionSystemPrompt`
  bytes. The prompt reaches `claude` on stdin.
- **Credentials.** None is read, forwarded or required. The login is the one
  `sbx secret set` stored, which the sandbox's proxy supplies. The variables
  `ANTHROPIC_*`, `CLAUDE_CODE_OAUTH_*`, every agent's credential variables and
  `CLAUDE_CODE_MAX_OUTPUT_TOKENS` are removed from the environment the `sbx`
  commands run in.
- **Schema.** `Schema` (a JSON object) is passed with `--json-schema`, and
  `Completion.StructuredOutput` is the result event's `structured_output` as raw
  JSON. Without a schema it is nil. Claude Code returns structured output
  through a tool of its own and retries a value that does not match, each of
  which is a turn: a one-shot answer takes two. `MaxTurns` (default
  `DefaultCompletionMaxTurns`, 8) bounds them.
- **Output limit.** `MaxOutputTokens`, when above zero, is set as
  `CLAUDE_CODE_MAX_OUTPUT_TOKENS` in the sandboxed claude's environment. When
  zero, nothing is set. There is no temperature setting: the CLI has none.
- **Other settings.** `Model` is passed as given (`--model`; empty leaves it to
  claude). `CostCapUSD`, when above zero, is passed as `--max-budget-usd`.
  `SandboxTemplate`, `SandboxCPUs` and `SandboxMemory` are `Profile.SandboxImage`,
  `Profile.SandboxCPUs` and `Profile.SandboxMemory`.
- **Result.** `Completion` holds `Text`, `StructuredOutput`, `InputTokens`,
  `OutputTokens`, `CacheCreationTokens` and `CacheReadTokens` (the turn's
  [token usage](#token-usage) `Input`, `Output`, `CacheWrite` and
  `CacheRead`, zero when it is unknown), `CostUSD` and `CostKnown` (claude's own estimate
  at API prices, and whether the event carried one), `Model` (the model the
  stream named as answering; empty when it named none), `Duration` (from `sbx
  exec` starting claude to its end) and `SandboxStartup` (from just before `sbx
  create` to just before `sbx exec`).

### Timeout and cancellation

`CompletionRequest.Timeout` (default `DefaultCompletionTimeout`, five minutes)
is one deadline over the whole call: `sbx create` and the checks around it, and
the turn. The caller's context applies from the first moment as well, so a
context that ends first ends the call. When the deadline passes or the context
ends while `sbx create` is running, `claude` is never started, the sandbox that
may have been made is still removed (a failed create is treated as having made
one), the working directory is removed, and the error matches
`context.DeadlineExceeded` or `context.Canceled` with `errors.Is`. The same
holds while `claude` runs: the sandbox is removed and the process group
killed. `Runner.Run` and `Runner.RunRestricted` keep their own timeout
semantics, which start with `Profile.Timeout` once the sandbox exists.

### Failures

A call that does not return a `Completion` returns one of four kinds of error,
tested in this order, so each failure is exactly one:

1. `*agent.UsageLimitError` (`errors.As`): the stream's last rate-limit event
   was blocking, or the turn failed with a result text naming a session or
   usage limit (the recognition of `Result.SessionLimited`). `ResetsAt` is the
   reset time the event reported, zero when it reported none; `Window` is its
   kind (`five_hour`, `seven_day`) and `Message` claude's own sentence. This
   holds when a schema was given and no `structured_output` came back, and
   when the turn also ran out of time.
2. The context's error (`errors.Is(err, context.DeadlineExceeded)` or
   `context.Canceled`): the deadline passed or the caller cancelled.
3. `*agent.NoStructuredOutputError` (`errors.As`, or `errors.Is(err,
   agent.ErrNoStructuredOutput)`): a schema was given and the turn ended
   without `structured_output`, as a success or as
   `error_max_structured_output_retries`. When the turn failed, `Subtype` and
   `Result` hold the CLI's error subtype and result text and the error text
   names the session, the subtype and the result text.
4. Any other failure: an error naming the session, the CLI's error subtype and
   its result text (`<name> session: <subtype>: <text>`), for a turn that
   ended in an error result, exited non-zero or printed no result.

A request the call cannot run (no system prompt or prompt, a malformed schema,
a negative count or timeout, an invalid sandbox size) is refused with an
ordinary error before any `sbx` command runs.

A failed `sbx create` matches `agent.ErrRegistryRateLimited` with `errors.Is`
when the registry sbx resolves the agent's kit or template from refused it
for its pull rate limit (HTTP 429, `toomanyrequests`): what helps is waiting
for the registry's window, not retrying at once.

### Reusing sandboxes: `Completer`

Every `sbx create` resolves the agent's kit, and pulls the template, from its
registry. A caller making many completions — hundreds an hour — makes one
registry request per call that way, and a few seconds of sandbox startup
each. `Runner.NewCompleter(agent.CompleterOptions{Name, Size,
SandboxTemplate, SandboxCPUs, SandboxMemory, IdleTimeout})` returns a `*agent.Completer`
whose `Complete` has `Runner.Complete`'s contract but keeps its sandboxes
between calls:

```go
completer := runner.NewCompleter(agent.CompleterOptions{Name: "distill", Size: 2, IdleTimeout: 5 * time.Minute})
defer completer.Close(context.Background())
c, err := completer.Complete(ctx, agent.CompletionRequest{ /* as above */ })
```

- A sandbox is created the first time a call finds none free, and each call
  is one `sbx exec` of claude in a free one. At most `Size` (default 1)
  sandboxes are alive, and as many calls run at once; a call beyond that waits
  for one, within its own `Timeout`, which covers that wait, any `sbx create`
  the call needs and the turn. The request's sandbox fields are ignored: the
  options decide them.
- Each call works in a new empty directory made inside the sandbox's
  workspace and removed when it ends, with a session directory of its own on
  the host that the sandbox is not given. Claude runs exactly as for
  `Runner.Complete`, with no tool to read a file or run a command and
  `--no-session-persistence`, so a turn leaves no session behind and nothing
  one call was given reaches the next.
- A sandbox is kept after a call whose turn reported its end, whatever it
  answered (a `NoStructuredOutputError`, a `UsageLimitError` or a failed
  result is the model's outcome). It is removed, and the next call creates a
  fresh one, after any other ending: claude never started, the client exited
  without a result (a sandbox sbx no longer has), or the call timed out or was
  cancelled while claude might still run in it.
- With an `IdleTimeout`, a kept sandbox no call has taken for that long is
  removed (`sbx rm`, its workspace and session directory), and the next call
  creates a fresh one. Each sandbox is a VM holding memory while it is kept,
  so a caller with bursts of calls keeps them warm through a burst and frees
  them between bursts, at one create per sandbox per burst. A sandbox in use
  is never removed this way. Zero keeps sandboxes until `Close`.
- `Close(ctx)` removes the free sandboxes at once and each busy one when its
  call ends, waiting for those calls, and for a removal the idle reaper had
  begun, until `ctx` ends. Calls after it, and
  calls it finds waiting, return `agent.ErrCompleterClosed`. Each sandbox's
  name and workspace are recorded in a session directory of its own while
  they exist, so a process that dies without `Close` leaves them for
  `procs.CleanSandboxes`.

### Checking that sbx works

`Runner.CheckSandbox(ctx)` runs `sbx ls`, which needs the `sbx` CLI installed
and its daemon answering, under a timeout of `Runner.SbxCheckTimeout` (default
`DefaultSandboxCheckTimeout`, 15 seconds) and the context. It creates no
sandbox and makes no model call. It returns nil when `sbx` answers. Otherwise
the error names the `sbx` executable (`Runner.SbxBin`, default `sbx`) and carries
sbx's own message, the error of a missing executable, or the time it waited.

### Testing

`agenttest.Sbx` is the fake `sbx` for both calls. A file named `hang-create`
beside it makes `create` record its arguments and then wait until it is
killed, `hang-ls` does the same for `ls`, and `fail-ls` makes `ls` fail as a
stopped daemon does. A caller points `Runner.SbxBin` at it and `Runner.ClaudeBin`
at an `agenttest.Script` that prints a stream-json `result` event.

## Adding a backend

A new agent CLI joins in one descriptor and one implementation, and every
other list derives from or is held to them. The checklist:

1. **Metadata.** Add the `Backend` to `agent.Backends` (backends.go): `Name`
   (also the value of the `agent` setting and the default executable's
   basename), `Credentials` (the variables the CLI reads its credential
   from), `ProviderEnv` (its configuration and credential variables, `*`
   for a prefix), `ArgvMarker` (whether the command line carries a marker
   the process-table scan finds), a `bin` selector for the runner's
   executable override, and the implementation. `AgentCredentials` and the
   provider environment a caller grants derive from the descriptors.
2. **Ordinary execution.** Give the implementation its `command` (the
   executable comes from `b.executable(r)`, never named directly) and its
   `consume` (the stream reduced to a `streamEnd`, every cost it carries
   reported to the `costMeter` as it is read), and cover both with a
   fixture test in `fixture_test.go`'s style, `backendNamed` for the
   descriptor lookup.
3. **Restricted review execution.** Extend `command`'s `paths.restricted`
   branch to establish the whole read-only floor — no write, run or
   fetch tool, no MCP (inherited servers inventoried and disabled, a
   probe that cannot answer failing the launch), no writable VCS access,
   inherited configuration unable to widen any of it — and cover it in
   `restricted_test.go`: the command line, inherited-configuration
   attacks, the fail-closed probe, and the result fields. A restriction
   that cannot be established is refused before any process starts, never
   silently dropped.
4. **Capability declarations.** Set `Restricted` (`RestrictedCapabilities`):
   `Supported` only when the command builder can establish the complete
   floor, and `FollowUp` when `ResumeID` is meaningful. The pointer is
   nil when a descriptor forgets, which `TestBackendsAreDeclaredCompletely`
   reports; `TestBackendRestrictedCapabilities` pins each declaration. Set
   `WritableTools` for every entry of `agent.Placements` (see
   [Grants](#grants)): `Supported` only where `command` holds a writable
   turn to the granted built-in tools, and a `Remedy` everywhere else.
   `TestEveryBackendDeclaresWritableToolsForEveryPlacement` pins them.
5. **Completeness.** `procs.AgentExecutables` names the executable
   (`TestBackendsMatchProcsExecutables` holds the two together); a
   caller's doctor carries the toolchain check; `sbxWorkload` determines which
   agents can run in a Docker Sandbox; `profile.go`'s per-agent facts (PiPackages,
   SbxTemplates) say what applies; and the repository's review and role
   documentation names the agent where it lists the ones there are.

## Grants

`agent.Grants` lists everything a session may have:

```go
req.Grants = &agent.Grants{
	Env:    []string{"PATH", "HOME", "ANTHROPIC_API_KEY", "LC_*"},
	Tools:  []string{"Read", "Edit", "mcp__tools"},
	Mounts: []agent.Mount{{Path: "/", Access: agent.ReadOnly}, {Path: work, Access: agent.ReadWrite}},
	VCS:    false,
}
```

- `Env` is the complete allowlist of variable names; `NAME*` is a prefix. A
  host variable is inherited only when listed, and a variable the profile or
  request sets must be listed. Without `VCS`, an entry that could match a gh,
  git or SSH-agent variable (`GH_*`, `GITHUB_*`, `GIT_*`, `GCM_*`,
  `SSH_AUTH_SOCK`, ...) is refused.
- `Tools` are built-in tool names, or `agent.ToolsAll`, and `mcp__<server>`
  for each MCP server. The profile's `AllowedTools`, `MCP` and `HostMCP` may
  name less, never more; `DisallowedTools` only narrows. A grant without
  `ToolsAll` is held to the tools it names where the backend's
  `WritableTools` declares the placement supported, and refused with
  `ErrUnsupported` everywhere else (see below).
- `Mounts` are absolute, clean, existing paths, `ReadOnly` or `ReadWrite`,
  judged after their symbolic links are resolved; `Within` confines them all.
  The working directory must lie inside one. Without `VCS`, a writable mount
  inside or holding `.git`, `.hg`, `.jj` or `.svn` is refused.
- `Mount.EmptyRepository` marks a mount whose top holds a git repository as
  `git init --quiet --template=` leaves it. A `SandboxSbx` session admits a
  marked mount writable without `VCS`; every other sandbox refuses it with
  `ErrUnsupported`. The mark is checked whenever a turn is verified, at
  `Prepare` and on every `Run`, and a mount that no longer matches it is
  refused with `ErrNotGranted`. A matching mount holds `.git` as a directory,
  not a file or a symbolic link, with nothing in it but:
  - `HEAD`, naming a branch (`ref: refs/heads/<name>`);
  - `config`, with no `[remote]`, `[include]` or `[includeIf]` section and
    no `core.hooksPath`;
  - `objects` and `refs`, holding directories alone: no objects and no refs.

  So `packed-refs`, `hooks`, an index, `reftable` and any symbolic link are
  refused, and so are `.hg`, `.jj` or `.svn` beside `.git` and a mount inside
  `.git`. The mark grants nothing else of version control: without `VCS`,
  the turn's and the policy's `VCS` stay false, the VCS executables stay
  shadowed and VCS variables stay out of its environment. It shows on the mount in `Policy().Mounts`.

  ```go
  agent.Mount{Path: repo, Access: agent.ReadWrite, EmptyRepository: true}
  ```
- `VCS` grants version control. Without it, a host session finds `gh`, `git`,
  `hg`, `jj` and `svn` shadowed on `PATH` by stand-ins that exit 126, and
  Claude's sandbox settings deny them.
- `DaggerEngine` grants a Dagger engine, `unix://<socket>` or
  `tcp://<host>:<port>`, to a `SandboxSbx` session whose `Profile.Dagger`
  asks for that engine. Every boundary refuses it otherwise: granted to a
  profile that does not ask (`ErrUnsupported`), asked for without the grant
  or with another engine granted (`ErrNotGranted`), or in any other mode
  (`ErrUnsupported`).
- `HostServers` grants a `SandboxSbx` session MCP servers the caller already
  runs on the host's loopback, each by name and port. The server must also
  be granted as `mcp__<name>`. See the sandbox below; every other mode
  refuses the grant with `ErrUnsupported`.

### Built-in tool grants

Each backend declares, for every `agent.Placement` (the sandbox, and for a
host sandbox whether `Profile.Confine` is set), whether an ordinary turn,
one that may write, can be held to the built-in tools its grants name. A
placement declared unsupported is refused before anything starts, with an
`ErrUnsupported` error that names the agent, the placement and the remedy:

```text
builder: grant cannot be enforced: agent "opencode" cannot hold a writable turn to its granted built-in tools in sandbox "claude"; sandbox "claude" runs claude alone; run opencode in sandbox "none", "container" or "sbx"
```

| Agent | `none` | `none` confined | `claude` | `claude` confined | `container` | `sbx` |
|---|---|---|---|---|---|---|
| `claude` | yes | yes | yes | yes | yes | yes |
| `opencode` | yes | yes | no | no | yes | yes |
| `codex` | yes | yes | no | no | yes | yes |
| `pi` | no | no | no | no | no | no |
| `agy` | no | no | no | no | no | no |

- Claude is started with `--tools`.
- Opencode tools carry opencode's own permission names: `bash`,
  `codesearch`, `edit` (every tool that changes a file), `external_directory`
  (the file tools outside the working directory), `glob`, `grep`, `list`,
  `lsp`, `read`, `skill`, `todoread`, `todowrite`, `webfetch` and `websearch`.
  Any other name is refused, and so is `task`: its subagents run under their
  own permissions, not the turn's. The turn runs with `--pure` as a
  generated primary agent, `agentcore-granted`, whose permissions deny `*`, allow
  each granted tool, and allow `<server>_*` for each of the session's MCP
  servers. A server whose `<server>_*` would also match one of opencode's
  own permissions is refused: a server named `external`, whose
  `external_*` matches `external_directory`. Before the model starts, `opencode debug config` runs where the
  turn will run: on the host, under the same confinement, in a container of
  the same image with the same binds, or in the same Docker Sandbox. Every
  inherited MCP server is disabled through `OPENCODE_CONFIG_CONTENT`, and a
  second inventory refuses the turn when the agent is missing, disabled, not
  primary, has any permission other than those or a `tools` map, when an
  inherited server is still enabled, or when one of the session's servers
  is missing, disabled or differs from what the runner wrote in any key
  (command, url, environment, headers, or a key added). A `{env:NAME}`
  reference matches as written or resolved against the turn's
  environment.
  Custom tools refuse the turn before any of that. OpenCode imports every
  `*.js` and `*.ts` file in the `tool/` and `tools/` directories of its
  configuration roots as a tool, even with `--pure`, and it does so before
  any permission applies. A file named after a granted tool, such as
  `read.ts`, takes that tool's permission. OpenCode's roots are
  `$XDG_CONFIG_HOME/opencode` (else `~/.config/opencode`), every
  `.opencode` directory from the working directory up to the worktree,
  `~/.opencode` and `$OPENCODE_CONFIG_DIR`. Where the turn will run, and
  with its environment, the runner starts the opencode executable as its
  Bun runtime (`BUN_BE_BUN=1 opencode --config=/dev/null --no-env-file -e
  <script>`) to list the `tool/` and `tools/` directories of a wider set
  of roots: all of those, `~/.config/opencode` even when
  `$XDG_CONFIG_HOME` is set, and every `.opencode` directory up to `/`.
  It refuses the turn when the list holds any file, whatever its
  extension, when a directory cannot be read, or when the executable does
  not answer with the list. This applies to
  `RunRestricted` and to turns granted named tools; a turn granted `*`
  is not searched and loads whatever custom tools opencode finds.
- Codex tools are named by the Codex control that holds them:

  | Tool | Held by |
  |---|---|
  | `apply_patch` | Codex's file editing. No setting removes it: without it the turn runs in `--sandbox read-only` with `approval_policy="never"`, where every patch is rejected |
  | `shell` | the `shell_tool` feature, which gates every form of Codex's shell (`unified_exec` only chooses the form, and Codex keeps it on whatever its configuration says) |
  | `update_plan` | `tools.update_plan.enabled` |
  | `web_search` | the `web_search` mode, `"live"` when granted and `"disabled"` when not, and the `web_search_request`, `web_search_cached` and `standalone_web_search` features |
  | `view_image` | the `view_image` feature |
  | `image_generation` | the `image_generation` feature |

  Any other name is refused, and so is `shell` without `apply_patch`: the
  read-only sandbox that withholds `apply_patch` would hold the shell too,
  and Codex's shell writes files. The error names the agent, the sandbox,
  the tools and the remedy:

  ```text
  builder: grant cannot be enforced: agent "codex" cannot hold a writable turn to its granted built-in tools in sandbox "container": it withholds "apply_patch" only by making the turn read-only, which would hold "shell" too, and its shell writes files; grant "apply_patch" as well, or leave out "shell"
  ```

  A Codex turn granted `ToolsAll` runs with
  `--dangerously-bypass-approvals-and-sandbox` and none of what follows. A
  turn whose grant names built-in tools is given `approval_policy="never"`,
  `agents.enabled=false`, `orchestrator.mcp.enabled=false` and
  `tools.experimental_request_user_input.enabled=false`, plus
  `tools.update_plan.enabled=false` when `update_plan` is not granted and
  `web_search="disabled"` when `web_search` is not. A turn granted
  `web_search` is given `web_search="live"`: Codex gives a turn no search
  tool unless the mode is set. Before the model starts, `codex features list` and
  `codex mcp list --json` run where the turn will run, the way opencode's
  inventory does. Every feature reported enabled is switched off with
  `-c features.<name>=false` unless a granted tool keeps it, Codex reports
  it `removed` (Codex ignores it), or it gives the model no tool
  (`code_mode_host`, `fast_mode`, `personality`, the shell's form features
  and a few others, `codexNeutralFeatures`), so a feature a newer Codex adds
  is off until it is listed. Every MCP server but the session's own is
  disabled. Both inventories then run again with the whole configuration,
  and the turn is refused when a feature is still enabled, an inherited
  server is still enabled, or one of the session's servers is missing,
  disabled or reached differently from what the runner wrote (its transport
  compared whole: command, arguments, environment, `env_vars`, `cwd`, url,
  bearer variable, headers). Last, `codex app-server` starts where the turn
  will run with the same overrides, and its `config/read` answer, for the
  working directory, is checked for each of the settings above: its origin
  must be the command line (`sessionFlags`), not a managed layer above it,
  and where the answer shows the value, the value must be the one given.
  A held turn still sees Codex's `exec` and `wait` (the JavaScript host
  that calls the other tools), `request_user_input_async`, which the runner
  refuses as an unsupported server request, and `clock`, which reads the
  time.
- Pi needs `ToolsAll`.
- `RunRestricted` fixes its own read-only tools and is not governed by this
  table.

`Runner.Verify(req)` checks a request without starting anything and returns
the `Turn` it would run: its environment, tools and resolved mounts. `Run`
calls it first. `HostBoundary`, `ContainerBoundary` and `SandboxBoundary`
implement the `Boundary` interface. The host enforces nothing of the mounts by itself, so
it refuses what it cannot enforce (`ErrUnsupported`):

| Sandbox | Mounts it needs |
|---|---|
| `none` | `/` read-write, and `VCS`: nothing keeps an unsandboxed process out of VCS metadata |
| `claude` | `/` read-only and the working directory read-write; every other read-write mount and every `Runner.AddDirs` entry, which must be granted read-write, is passed with `--add-dir` |

### Confined host sessions

`Profile.Confine` has the operating system hold a host session, `none` or
`claude`, to its mounts. Neither row of the table applies to it:

```go
req.Profile.Confine = true
req.Grants = &agent.Grants{
	Env:   []string{"PATH", "HOME", "TMPDIR", "ANTHROPIC_API_KEY"},
	Tools: []string{"Read", "Grep", "Bash"},
	Mounts: []agent.Mount{
		{Path: pinned, Access: agent.ReadOnly}, // the working directory
		{Path: sessionDir, Access: agent.ReadWrite},
		{Path: agentHome, Access: agent.ReadWrite},
	},
}
```

- The session reads, writes and executes inside its mounts, by their access,
  and reads the system paths. Everything else is refused by the kernel, for
  the agent and every process it starts, the MCP servers it launches
  included: grant what they need. A read-only mount inside a read-write one
  stays read-only.
- The working directory may be `ReadOnly`.
- The system paths are `HostBoundary.SystemPaths` (`Runner.SystemPaths`), or
  `agent.DefaultSystemPaths()`. On Linux: `/usr` and the directories linked
  into it, the files under `/etc` a program needs to load libraries,
  resolve names and verify certificates, `/proc`, the CPU and cgroup
  information under `/sys`, and `/dev/null`, `/dev/zero`, `/dev/full`,
  `/dev/random`, `/dev/urandom` and `/dev/tty`. On macOS: `/usr`, `/bin`,
  `/sbin`, `/System`, the files under `/etc` a program needs to resolve
  names, verify certificates and know the time, the time zone data, and
  `/dev/null`, `/dev/zero`, `/dev/random`, `/dev/urandom`, `/dev/tty` and
  `/dev/dtracehelper`. No home directory, no temporary directory, and
  nothing of `/opt` or Homebrew: grant the ones the agent needs and point
  `HOME` and `TMPDIR` at them. The runner adds the agent's executable, and
  nothing else it loads (a `node` the executable runs, for one).
- Without `VCS`, the files `gh`, `git`, `hg`, `jj` and `svn` resolve to, in
  the session's `PATH` and in the usual system directories, cannot be read
  or executed: by name, by absolute path, from a shell, through a symbolic
  link or a hard link beside them, or as a copy. Git's directory of
  subcommand programs goes with `git`. A mount that is one of them, or a
  hard link to one, is refused (`ErrNotGranted`). A hard link to one in any
  other directory of a mount or a system path is not found, and neither is
  a VCS executable outside the directories searched. The stand-ins on
  `PATH` stay. With `VCS` nothing is denied, and `/` is not needed for it.
- The session directory (or `Runner.SessionsDir` before it exists) and, for
  a profile with skills, `Runner.SkillMountDirs` must lie inside a mount.
- Under Landlock, a directory that holds a denied executable, or a
  read-only mount inside a read-write one, is allowed entry by entry
  instead of as a whole. It can be listed, and nothing can be created at
  its own level.
- Under Seatbelt, the metadata of any file that is not denied can be read
  (`stat(2)`, as under Landlock), and so can the entries of `/`, which the
  loader lists before any program starts; nothing below `/` comes with it.
  A denied path, and a hard link to a denied executable, cannot even be
  `stat`ed. Hard links are found in every directory above the denied
  executable, up to the mount or system path that allows it.

`Confiner` is what enforces it: `Check` says whether it can, `Start` starts
the process under it. `HostBoundary.Confiner` (`Runner.Confiner`) replaces
the platform's: Landlock on Linux, Seatbelt on macOS (a profile
`/usr/bin/sandbox-exec` applies before it executes the agent) and nothing
anywhere else. A session nothing can confine is refused with
`ErrUnsupported` and never run with less. When `sandbox-exec` cannot apply
the profile it exits with an error and the agent never starts.

| Platform | Confined `none` | Confined `claude` |
|---|---|---|
| Linux, Landlock version 3 or later (kernel 6.2) | enforced | refused: Claude's box is bubblewrap, which needs `mount(2)`, and Landlock refuses every mount |
| Linux without Landlock, or an earlier version, which cannot refuse `truncate(2)` | refused | refused |
| macOS | enforced | enforced: Seatbelt holds `claude` and its box; macOS refuses to apply a second profile inside the first, so Claude's own box may not start |
| macOS without `/usr/bin/sandbox-exec` | refused | refused |
| everything else | refused | refused |

`CONTRIBUTING.md` has the manual check of macOS enforcement, which no test
runs.

`ContainerBoundary` verifies the environment, tools and mounts the same way,
and the container gets its grants and nothing else:

- Binds: every granted mount at its real path and at the path it was
  granted by, `--mount ...,readonly` for `ReadOnly`. `/` is refused, and so
  is a path the engine's `--mount` cannot take (a comma, quote or newline).
- Paths the runner uses must lie inside a grant, or the request is refused
  with `ErrNotGranted`:
  - read-write: `Runner.MountDirs` and the workspace's `VCS()` mounts;
  - any access: the working directory, which is bound `readonly` when it is
    granted `ReadOnly`, the session directory (or `Runner.SessionsDir`
    before it exists) and, for a profile with skills,
    `Runner.SkillMountDirs`.
- Environment: the agent's credential (`AgentCredentials`) from the host
  when granted, the variables the request sets, `ContainerEnv` and, with
  `VCS`, `VCSContainerEnv`, each of which must be granted, then `HOME`. No
  other host variable is inherited, granted or not.
- Without `VCS`, the command runs through `/bin/sh -c` with the stand-ins'
  directory in front of the image's `PATH`. That denies a VCS executable by
  its name. `ContainerBoundary.Masks` are read-only binds laid over paths of
  the image for such a turn; `Runner.Run` sets none, and a `NewContainer`
  session (below) sets one over each VCS executable its image holds.

`SandboxBoundary` (`sandbox = "sbx"`, a Docker Sandbox the `sbx` CLI
creates for the selected agent workload) binds what `ContainerBoundary` binds, each bind a
workspace of `sbx create` at its destination (`:ro` for `ReadOnly`). `/`
is refused, and so is a destination holding a colon, which sbx would read
as the access; the source is never passed to sbx, and commas and quotes
are accepted. It builds the environment the same way with two
differences: no agent credential is forwarded, because the sandbox's proxy
injects the one stored with `sbx secret set`, and no `HOME` of its own is
set, because the sandbox has one; a `HOME` the request sets is passed by
value. Without `VCS` the command runs behind the same `/bin/sh -c`
stand-in wrapper; nothing masks a VCS executable of the template reached
by its path. The runner creates the sandbox before the host server starts,
runs the command through `sbx exec --interactive` with the variables by
name, removes the sandbox with `sbx rm --force` when the session ends, and
records its name in `procs.SandboxNameFile` meanwhile. With
`Profile.Dagger`, it installs the Dagger CLI at `Dagger.Version` with a
setup `sbx exec` once the sandbox exists, forwards a socket engine from a
port on `127.0.0.1` for the session's lifetime, and sets
`EnvDaggerEngine` to the engine's address: at `host.docker.internal`
for a socket or a loopback TCP engine, and as written for a TCP engine on
any other host. `NewSbx` prepares this kind (below).

`Profile.SandboxCPUs` and `Profile.SandboxMemory` size a `sandbox = "sbx"`
session's sandbox. `SandboxCPUs` is a positive number of CPUs and becomes
`sbx create --cpus <n>`; `SandboxMemory` is a positive integer and the unit
`m` or `g` (`512m`, `4g`) and becomes `--memory <value>`. Both go among the
create options, before the agent's name, and each appears only when its own
setting is set. Zero and empty are unset: the create command line is the same
as without the fields, and sbx picks the sizing. agentcore sets no default and
makes no comparison with the host; sbx enforces its own limits (such as the
512 MiB memory minimum) and its create error is returned as any failed create's
is. `Profile.Validate` refuses a negative `SandboxCPUs`, a `SandboxMemory`
that is not a positive integer and `m` or `g`, and either setting on any other
sandbox, with an error naming the field, so a refused profile runs no `sbx`
command: not through `Runner.Run`, and not through a `NewSbx` turn, which is
refused when it runs, after `Prepare`. `CheckSandboxCPUs` and
`CheckSandboxMemory` apply the format checks for a caller that checks its
configuration early. Choosing a `Fallback` profile stays the caller's: each
profile in a chain carries its own `SandboxCPUs` and `SandboxMemory`, the
caller that runs a fallback profile creates its sandbox with those values
alone, and `Validate` checks a profile's own values, not its fallbacks':

```go
primary := agent.Profile{Name: "builder", Sandbox: agent.SandboxSbx, SandboxCPUs: 4, SandboxMemory: "8g"}
primary.Fallback = &agent.Profile{Name: "builder-fallback", Sandbox: agent.SandboxSbx, SandboxCPUs: 2, SandboxMemory: "4g"}
// Running *primary.Fallback creates its sandbox with --cpus 2 --memory 4g.
```

The sandbox reaches the host's loopback as `host.docker.internal`, and the
sbx network policy denies it. The runner allows the sandbox, and no other,
each host port the session needs with `sbx policy allow network --sandbox
<name> localhost:<port>`, after `sbx create` and before any probe or the
agent runs in it, and removes each rule with `sbx policy rm network` before
`sbx rm`. That holds when the session ends, when a later setup step or the
agent fails, and when it is cancelled. A rule sbx refuses stops the session
before anything runs; a rule sbx cannot remove is logged, and `sbx rm`
drops it with the sandbox. The ports are the `HostMCP` server's, a loopback
Dagger engine's, and those of the caller's own servers in
`Grants.HostServers`:

```go
// The caller's server listens on 127.0.0.1:8931 and checks a bearer token.
req.Profile.MCP["tools"] = agent.MCPEntry{Type: "http", URL: "http://127.0.0.1:8931/mcp", BearerTokenEnv: "TOOLS_TOKEN"}
req.Env["TOOLS_TOKEN"] = token
req.Grants = &agent.Grants{
	Env:         []string{"PATH", "TOOLS_TOKEN"},
	Tools:       []string{"Read", "Edit", "mcp__tools"},
	Mounts:      []agent.Mount{{Path: work, Access: agent.ReadWrite}},
	HostServers: []agent.HostServer{{Name: "tools", Port: 8931}},
}
```

The granted entry must be an HTTP entry whose URL names the loopback
(`127.0.0.1`, `::1`, `localhost`) or `host.docker.internal` and the granted
port. The session is given it at `host.docker.internal`, and the token
reaches the sandbox by name like any other variable. An entry on another
port or host, or one that runs a command, is refused before the sandbox is
created. The grant adds nothing else: a granted server the profile has no
entry for gets no rule, and an entry that is not granted is passed as
written and gets none either, so it reaches the host only through a rule
the machine's own policy has. Two servers on one port share one rule. The
runner never starts, stops or dials the caller's listener.

## Enforced turns

`Runner.Run` verifies a request and runs it under whatever its profile asks
for, which on the host may be nothing. An `Enforcer` runs only turns that
something other than the agent holds to their grants. There is one
constructor per sandbox kind, each taking the `Runner` whose fields it uses:

```go
// or NewHostClaude(runner), NewContainer(runner, image),
// NewSbx(runner, agent, template)
enforcer := agent.NewHostNone(runner)
session, err := enforcer.Prepare(ctx, grants)
if err != nil {
	return err // wraps ErrUnsupported where nothing enforces the kind
}
defer session.Release(ctx)
p := session.Policy()
if p.Reads("/home") || p.Writes(pinned) || p.Runs("/usr/bin/git") {
	return errors.New("not the policy this role was meant to have")
}
result, err := session.Run(ctx, request)
```

- `Prepare` checks the grants on their own, with no request, and asks the
  platform whether it can enforce them. `NewHostNone` and `NewHostClaude`
  are confined host sessions (above): the same `Confiner`, the same system
  paths, and the platforms of the table above, so `NewHostClaude` prepares
  on macOS and, on Linux, only with a `Runner.Confiner` that can hold it.
  `NewContainer` binds the mounts as `ContainerBoundary` does. Without
  `VCS` it also runs the image once (`docker run --rm --network none
  --entrypoint /bin/sh <image> -c <script>`, no mounts) to find the files
  `gh`, `git`, `hg`, `jj` and `svn` resolve to in the image's `PATH` and the
  usual system directories, and git's directory of subcommand programs, and
  binds a stand-in that exits 126 over each file and an empty directory over
  that directory. A VCS executable is then denied by absolute path and from
  a shell too. One anywhere else in the image, a hard link to one, or one
  the turn downloads is not found. The stand-ins are the runner's own files
  under the temporary directory, which the engine must be able to bind;
  `Release` removes them. An image the engine cannot look into is not
  prepared. `NewSbx` gives every turn a sandbox of its own for one agent
  (empty is claude), using the workload's default template when the caller's
  template is empty, with the mounts as `SandboxBoundary`
  binds them, the rules for its host ports, and `sbx rm` when the turn
  ends. `Prepare` requires a supported agent workload and a successful
  `sbx version` command. It creates no sandbox. Without `VCS` the VCS
  executables are shadowed on `PATH` and denied by name alone: sbx binds
  directories, not files, so nothing lies over the template's own `git`,
  and the sandbox's user has `sudo` to undo anything done inside the VM.
  VCS stays out of such a turn because it gets no VCS credentials or
  configuration in its environment and no writable VCS metadata. A
  credential the operator stored with `sbx secret set` belongs to the
  sandbox's proxy, which injects it into matching requests; grants cannot
  withhold it.
- `Policy` is what the session enforces: the sandbox kind, the environment
  allowlist, the built-in tools the agent is started with (`nil` is all) and
  the MCP servers it may be given, the mounts, `System` (a host session's
  system paths and the executables of the agents that run on the host), `VCS`,
  the names shadowed on `PATH`, the `Denied` paths, a container's image or
  a sandbox's template, `Binds`, and a sandbox's `Agent`, `SandboxKit`,
  `DaggerEngine` and `HostServers`. It holds names and paths, never a variable's value.
  `Reads(path)`, `Writes(path)`, `Runs(path)` and `Allows(tool)` answer for
  one path or tool: the innermost mount decides, a host session's system
  paths add to it, and a denied path, or on the host a hard link to a denied
  file in a directory that holds a denied path, is not reached. A turn gets
  no more than they say, and under Landlock less in one place: nothing is
  created, removed or renamed at the level of a directory Landlock goes
  around. They do not judge metadata (`stat(2)`) or, under Seatbelt, the
  entries of `/`. A container's `Reads` and `Writes` are judged by its
  mounts. Its `Runs` takes a path as the container sees it and judges it as
  written: cleaned, with no link followed on the host or in the image, it
  runs unless it lies under `Denied`. A name the image links to a denied
  path (`/bin/git` where `/bin` links to `usr/bin`) is said to run, and the
  stand-in over the path it leads to refuses it all the same. A sandbox is
  judged the same way and has no `Denied` paths, so every absolute path
  runs, `/usr/bin/git` included.
- `Run` takes an ordinary `Request`. The grants, the sandbox, the image and
  the confinement are the session's: `Grants` may be nil or equal to the
  prepared ones, the profile's `Sandbox` and `SandboxImage` may be empty or
  name the session's, and `ContainerUseEnvironment` is refused. A host
  session has no image, so it refuses a profile that names one. A host turn
  runs confined whatever `Profile.Confine` says. A sandbox's agent is the
  session's: the profile's `Agent` may be empty or name it. Granted `VCS` is
  the turn's, and a profile that asks for `VCS` that was not granted is
  refused.
  `agent.Admit` is that step alone.
- Before anything starts, `Run` compares the verified turn with the policy:
  tools, mounts, system paths, denied names and paths, binds. A difference
  is refused with `ErrPolicyChanged`. It happens when what the policy was
  read from has changed since `Prepare`: the request sets another `PATH`
  with another `git` on it, a granted symbolic link points elsewhere, an
  agent was installed. A container or sandbox turn adds only a granted mount
  again, under the name a symbolic link gives a directory of the request.
- Tools are held by the agent itself, not by the prompt: `claude` is
  started with `--tools` and `--strict-mcp-config`, opencode as its
  `agentcore-granted` agent and codex with configuration derived from the grant
  (see [Built-in tool grants](#built-in-tool-grants)), and a request for pi
  with anything less than `ToolsAll` is refused.
- A session runs any number of turns. After `Release`, `Run` returns
  `ErrReleased`.

## Workspaces

`agent.Request.Workspace` implements `vcs.Workspace`: `Directory()` is where the
agent runs and `VCS()` optionally describes additional writable container mounts
at host paths, which must be granted read-write. `vcs.Directory(path)` supplies a directory without VCS metadata.
The runner performs no git discovery. A denied profile never reads `VCS()`.

`vcs.Provider` acquires a workspace from caller-defined name/ref/branch values,
releases it, and prunes stale metadata. The caller owns this lifetime: a workspace
may span several sessions and retries. Release it on success, errors and
cancellation, using `context.WithoutCancel` for cleanup after cancellation.
Providers own retention policy and interpret refs; agentcore does neither.

### Replaying revisions

`vcs.Replayer` is an optional capability a provider may implement: it replays
the revisions reachable from `Head` and not from `OldBase` onto `Onto`, in a
workspace the caller retains, and moves no branch. `OldBase` is the boundary
the caller chose, such as the revision a dependent branch was started from,
and must be an ancestor of `Head`; a range holding a merge is refused. A
merge-base is not used: when a parent branch was integrated upstream as a
squash, the merge-base lies below the parent's commits, and replaying from it
brings them back.

```go
r, err := replayer.Replay(ctx, ws, vcs.ReplayRequest{OldBase: parentTip, Head: "child", Onto: "main"})
for err == nil && r.InProgress {
	// r.Conflicts are the paths to resolve in ws.Directory(), sorted.
	resolve(r.Conflicts)
	r, err = replayer.Continue(ctx, ws) // wraps vcs.ErrUnresolved while one remains
}
// r.Candidate is the replayed head; r.Commits pairs each original with it.
// Moving the branch to it, with a compare-and-swap, and publishing it are
// the caller's.
```

A replay stopped on a conflict stays in progress in the workspace, its state
kept in the workspace's VCS metadata. After a restart, `ReplayStatus` reports
it and `Continue` goes on with it; `Abort` drops it and returns the workspace
to where it was. A second `Replay` in the same workspace is refused with
`vcs.ErrReplayInProgress`. A replay runs in the caller's process with the
caller's VCS access: it fetches and pushes nothing, and it is not a session,
so it grants a session nothing.

agentcore implements it for two backends, each over a workspace directory, for a
provider to delegate to:

- `vcs/git.Replayer` detaches the working tree at `Onto` and
  cherry-picks the commits one at a time. Each keeps its original's message,
  author and committer, so the same replay gives the same commit ids, and a
  commit that is or becomes empty is kept, so the commit boundaries stay. It
  refuses a working tree with changes to tracked files, stops with the
  conflict in the index and the working tree, and on `Continue` stages the
  working tree and refuses a conflicted path that still holds a
  `<<<<<<< ` or `>>>>>>> ` line. The state is `core-replay.json` in the
  worktree's git directory. A finished replay leaves the working tree
  detached at the candidate.
- `vcs/jj.Replayer` runs `jj duplicate`, so the originals and every
  bookmark stay. A duplicate is a new change with a change id of its own,
  which is random: `Commits` is what ties it to its original, and no two
  replays are alike. jj records a conflict in the revision, so every
  revision is created; the working copy is put on a new change on top of
  the first that conflicts, and `Continue` squashes the caller's resolution
  into it, jj rebasing the revisions above. The state is `core-replay.json`
  in the workspace's `.jj` directory. A finished replay leaves the working
  copy on a new change on top of the candidate. jj runs with a
  configuration of the replayer's own (`JJ_CONFIG`), not the user's.

A caller implements this contract over its own VCS: for example a git
provider that serializes operations on a main clone and supplies its shared
git directory as a mount, with fetch, push and branch operations kept on the
caller's side. Its session adapter supplies VCS identity and push
configuration through the VCS environment fields. A caller that needs no VCS
supplies a plain directory and denies VCS access.

### Signing commits

`vcs.Signer` creates signed commits from trees the caller has reviewed, with
parents and messages the caller gives, in the caller's process and with the
repository's own identity and signing key. A session that produced the trees
never holds the key. A signing moves no branch and writes no file of a working
tree; pushing the result and moving branches to it are the caller's.

```go
s, err := git.Signer{}.Sign(ctx, vcs.Directory(repo), vcs.SignRequest{
	ID: "publish-42", // the operation, found again after a restart
	Commits: []vcs.CommitSpec{
		{Tree: reviewed[0], Parents: []string{"origin/main"}, Message: msg[0]},
		{Tree: reviewed[1], FollowsPrevious: true, Message: msg[1]},
	},
})
// s.Commits are the signed commits in order; s.Head the last one.
push(s.Head)
err = git.Signer{}.Forget(ctx, vcs.Directory(repo), "publish-42")
```

A commit that `FollowsPrevious` has the commit before it in the request as its
first parent, ahead of its own `Parents`, so a linear history is a first
commit on its base followed by commits that each follow the previous one.
Trees and parents are revisions, recorded resolved to ids. Messages are
written as given: cleanup and sign-off trailers are the caller's.

The signing is recorded under its `ID` as it goes. After an interruption,
`SignStatus` reports the commits created so far, and `Sign` with the same
request returns them and signs only what is missing; a finished signing
returned again is the same commits, signed once. A different request under a
recorded `ID` is refused with `vcs.ErrSigningMismatch`. `Forget` drops the
record once the caller is done with the commits.

A commit is never created unsigned: when the signing program fails, or a
commit comes back without a signature, `Sign` fails with an error wrapping
`vcs.ErrUnsigned`.

`vcs/git.Signer` implements it with `git commit-tree -S` in any git
store: a working tree, a bare repository, or the git store a Jujutsu
repository shares, colocated or under `.jj/repo/store/git`. The author and
committer are the repository's configured identity (`user.name` and
`user.email`, or `author.*` and `committer.*`); an identity that is not
configured is refused, and `GIT_AUTHOR_*` and `GIT_COMMITTER_*` in the
environment are ignored. The signature uses the repository's
`user.signingKey`, `gpg.format` and the program that format names. Commit `i`
of a signing is kept under `refs/core-sign/<id>/<i>`, which is no branch, tag
or bookmark, and the record is `core-sign/<id>.json` in the common git
directory. A commit kept under its ref before the record said so is taken up
after its tree, parents, message and signature are checked. The signer runs
no hook and fetches and pushes nothing.

## Work identity

`work.Ref` carries an opaque string `Key` and caller-defined string `Tags`.
agentcore stores and compares these values without interpreting tracker identity.
`agent.Outcome.Work` records the reported work, and `agent.WriteWork` and
`agent.ReadWork` persist it in a session's `work.json` marker. Keys have a
bounded, case-safe hashed filename representation for bookkeeping stores.

The caller maps its tracker's identity to keys and tags. Tracker environment
parameters and tracker-specific artifacts stay in the caller's adapter.

## Testing

Use `agenttest.Session` and `jevtest.NewServer` to test a caller's workflow
through the real `agent.Runner` and `jev.Judge`. Describe session results in
Go and point the runner at each fixture's `Bin`. Leave `Judge.Provider` nil
and use the endpoint's `Settings` to exercise the HTTP client, retries and
cool-down with a fake credential on loopback.

This example queues accepted drafts for publication and sends a draft to
manual review when Jev is unavailable. Routing and queues belong to the
caller. Put the test in an external test package; import `agent`,
`agent/agenttest`, `jev`, `jev/jevtest`, `jev/systemone` and `vcs` from this
module, plus `context`, `slices`, `testing` and `time`:

```go
func TestDraftWorkflow(t *testing.T) {
	claude := agenttest.Session(t, agent.AgentClaude,
		agenttest.Turn{ResultText: "claude draft", SessionID: "claude-1"},
	)
	codex := agenttest.Session(t, agent.AgentCodex,
		agenttest.Turn{ResultText: "codex draft", SessionID: "codex-1"},
		agenttest.Turn{ResultText: "draft needing manual review", SessionID: "codex-2"},
	)
	accept := jevtest.Result{Response: systemone.Response{Model: "scripted-review", Answers: map[string]systemone.Answer{
		"route": jevtest.Choice("publish", 0.9, 0.9, "review"),
	}}}
	endpoint := jevtest.NewServer(t, accept, accept,
		jevtest.Result{Err: &systemone.Error{Kind: systemone.KindUnavailable}},
	)
	judge := &jev.Judge{Config: endpoint.Settings}
	runner := &agent.Runner{ClaudeBin: claude.Bin, CodexBin: codex.Bin, SessionsDir: t.TempDir()}
	workspace := t.TempDir()
	var published, manualReview []string
	run := func(backend string) {
		t.Helper()
		result, err := runner.Run(context.Background(), agent.Request{
			Name: "draft", Prompt: "Write a draft", Workspace: vcs.Directory(workspace),
			Profile: agent.Profile{Agent: backend, Timeout: 5 * time.Second, VCSAccess: true},
			Grants: &agent.Grants{VCS: true, Tools: []string{agent.ToolsAll}, Mounts: []agent.Mount{
				{Path: "/", Access: agent.ReadWrite},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError {
			t.Fatalf("agent failed: %s", result.ResultText)
		}
		decision := judge.Evaluate(context.Background(), systemone.Request{
			State: result.ResultText,
			Questions: map[string]systemone.Question{"route": systemone.Choice(
				"Publish this draft or send it for review?",
				systemone.Option{Name: "publish"}, systemone.Option{Name: "review"},
			)},
		})
		if decision.Outcome == jev.Accepted && decision.Response.Answers["route"].Choice == "publish" {
			published = append(published, result.ResultText)
		} else {
			manualReview = append(manualReview, result.ResultText)
		}
	}
	run(agent.AgentClaude)
	run(agent.AgentCodex)
	run(agent.AgentCodex)
	if !slices.Equal(published, []string{"claude draft", "codex draft"}) ||
		!slices.Equal(manualReview, []string{"draft needing manual review"}) {
		t.Fatalf("published = %q, manual review = %q", published, manualReview)
	}
	if claude.Record(t).Starts != 1 || codex.Record(t).Starts != 2 {
		t.Fatal("expected one claude session and two codex sessions")
	}
	requests := endpoint.Requests()
	wantStates := []string{"claude draft", "codex draft", "draft needing manual review", "draft needing manual review"}
	if len(requests) != len(wantStates) {
		t.Fatalf("Jev requests = %d, want %d (including one retry)", len(requests), len(wantStates))
	}
	for i, request := range requests {
		if request.State != wantStates[i] {
			t.Fatalf("Jev state %d = %v, want %q", i, request.State, wantStates[i])
		}
	}
}
```

[TestCallerWorkflow](agent/agenttest/sessiontest/workflow_test.go) also scripts
an agent failure and checks that the caller receives `Result.IsError`, with
no Jev request for the failed draft.

`Turn.Usage` scripts the turn's [token usage](#token-usage), emitted in the
backend's own stream format. Its fields match `agent.TokenUsage`:

```go
turn := agenttest.Turn{ResultText: "done", CostUSD: 0.25,
	Usage: &agenttest.Usage{Input: 1200, CacheRead: 34000, CacheWrite: 560, Output: 789}}
f := agenttest.Session(t, agent.AgentClaude, turn)
// ... run the session with ClaudeBin: f.Bin ...
if !result.UsageKnown || result.Usage != agent.TokenUsage(*turn.Usage) {
	t.Fatalf("usage: %+v", result.Usage)
}
```

A turn with nil `Usage` yields `UsageKnown` false. Each backend's rules
apply to the scripted figures: a codex `Result` reports `Input` plus
`CacheWrite` as `Input` and a `CacheWrite` of 0, a resumed claude turn and a
claude `TurnError` with all-zero usage report none, and a codex turn keeps
its usage when it times out or fails.

Session starts consume turns in order and repeat the last; probes consume
none. `Record(t)` separates sessions and probes and exposes arguments,
environment, working directory, prompt and resume id. `Turn` can write
workspace files and an outcome, report failures or wait until stopped.
The executable is standalone and needs no `TestMain` or fixture-specific
environment grant. To test a separately started product, configure its
executable path or put the fixture's `Dir` first on `PATH`.

`NewServer` consumes one `jevtest.Result` per HTTP request, retries included,
and repeats the last. `Requests()` records the model, decoded state, sorted
question ids and whether a bearer credential was sent. It sets a
fixture-owned environment variable for the fake key and closes at test
cleanup; construct it outside parallel tests. Use `jevtest.Provider` when
the test should replace the provider directly instead of exercising HTTP.

These fixtures do not prove that a real CLI accepts the runner's flags or
emits the stream format the runner expects. They do not simulate a model
or call the caller's MCP tools; outcomes are written directly. The session
fixtures do not cover opencode, pi or real kernel confinement
(`Profile.Confine`, `NewHostNone`, `NewHostClaude`). Use `enforcertest` for
caller code built around an `Enforcer`; kernel enforcement needs the checks
described in [CONTRIBUTING.md](CONTRIBUTING.md#testing-rules).

`agenttest` provides fake executable scripts for agents, Docker and a host MCP
server. `agentbin` refuses real agent and engine executables from test binaries.
The container fake records commands and simulates lifecycle operations without
starting Docker. It answers a `NewContainer` session's look into its image
from `image-vcs.txt` beside the script (`f <path>` or `d <path>` a line, no
VCS executables without the file), records that command in
`docker-probe.txt`, and fails it when a file named `fail-probe` is there.
Callers' adapter tests use these same fakes for their environment, identity
and MCP contracts.

`agenttest/enforcertest` is an `agent.Enforcer` that starts no process. It
checks grants and requests with `agent.NewPolicy` and `agent.Admit`, the code
the real enforcers use, and hands each turn to a Go function that plays the
agent:

```go
e := &enforcertest.Enforcer{Sandbox: agent.SandboxNone}
e.Agent = func(ctx context.Context, turn *enforcertest.Turn) (*agent.Result, error) {
	err := turn.WriteFile(filepath.Join(pinned, "x"), nil)
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("the reviewer wrote its pinned revision: %v", err)
	}
	if err := turn.Exec("git"); err == nil {
		t.Error("the reviewer ran git")
	}
	return &agent.Result{ResultText: "done"}, nil
}
```

`Turn.ReadFile`, `WriteFile`, `Exec` and `UseTool` are judged by the
session's policy, and a refusal wraps `fs.ErrPermission`. The fake has no
platform: its policy has no system paths and no denied paths, a denied name
is denied under every path that ends in it, and `Exec` runs nothing.
For `agent.SandboxSbx`, `Image` is the template and `SandboxAgent` the
agent, as `agent.NewSbx` takes them.
`PrepareErr` stands in for a platform that cannot enforce the kind, and
`Sessions`, `Session.Requests` and `Session.Released` say what the caller did.
It is a package of its own because it imports `agent`, whose tests import
`agenttest`.

## MCP host

`mcphost.NewRegistry` accepts arbitrary role names and separate policies for an
empty role and an unknown role: `RejectRole`, `AllTools` or `NoTools`.
`mcphost.AddTool` registers an SDK typed handler, metadata and optional role
scope. With no scope, every known role gets the tool. Duplicate tool names and
unknown scopes panic during registration; hidden and unknown tools receive the
SDK's unknown-tool error. `SchemaFor` adds enums to an inferred input schema.

`Registry.NewServer` takes a role and SDK implementation metadata and returns an
independent server snapshot. Registration copies metadata and scopes. Handlers
receive independently decoded inputs; callers synchronize mutable collaborators.
`Connect` and `Tools` use an in-memory client. `Run` accepts SDK transports,
including stdio, and treats ordinary client closure as success. `ServeHTTP` owns
an already-bound listener, requires a bearer token and closes on cancellation.
The caller owns address announcements and environment variable names.

`Start` serves one server to one turn and returns an `Endpoint` (URL, bound
host and port, bearer token) and a `Lease`. Each call opens its own loopback
port with its own token, so one turn cannot reach another's server.
`Endpoint.Via("host.docker.internal")` is the URL a container uses under
Docker Desktop; on Linux, where a container reaches the host only on the
bridge gateway, use `StartOn` with that address and port 0. `Lease.Close`
stops the server and frees the port; `Lease.Connect` opens a client with the
token. `StartMemory` has the same shape (`StartFunc`) and opens no listener:
its `memory://` endpoint is reached only through `Lease.Connect`, for tests.

```go
ep, lease, err := mcphost.Start(ctx, srv)
if err != nil {
	return err
}
defer lease.Close()
// Point the agent's MCP config at ep.URL, with ep.Token in the turn's environment.
```

`AddDone` registers a generic outcome tool with status and note inputs.
`DoneOptions` supplies the advertised statuses, description, default `work.Ref`
and a reporting callback that validates and records `agent.Outcome`. Empty status
lists leave the schema unrestricted; the callback remains responsible for policy.
`AddDoneTool` accepts a custom typed input and decoder for an existing wire
contract. Each call receives a copy of the default work tags. A caller uses this
adapter to keep its own outcome fields and their defaults, state migration and
outcome requirements outside agentcore.

## Operational primitives

`ops` contains reusable pieces for caller-owned reconcile loops. It does not
poll a tracker, choose a workflow, log, or escalate work:

- `ClassifyFailure`, `RetryPolicy.Decide`, `SelectProfile` and `Sleep` preserve
  reported-outcome precedence, retry counts, delays and fallback selection.
- `Ledger` appends, reads and atomically trims JSONL accounting. Share one
  instance per file to serialize append/trim. `Now` supplies timestamps for
  entries without one; reads skip malformed lines, trims preserve their bytes,
  and a read error never returns partial totals. Schema migration is external.
- `Spend` selects opaque work keys and an inclusive time cutoff. `OverBudget`
  uses a strict threshold with nonpositive limits unlimited. `EvaluateWindow`
  returns reached/crossed/released signals with caller-supplied hysteresis and
  window. `Streaks` counts consecutive crossings per comparable subject.
- `PauseUntil` and `CapacityPause` calculate reset/backoff, extend episodes
  without shortening them and report release once. `Degraded` resets on success
  and reports one threshold crossing per failure streak, with sorted snapshots.
- `Bus` stamps events with an injected clock and drops new events for a full
  subscriber buffer. Work keys and tags, event kinds, roles, phases and outcomes
  carry caller meaning only; each subscriber receives independent work tags.
- `SharedPool` gives all-or-none claims to queued members in FIFO order. Call
  `Pass` after each dispatch pass and `Leave` when a loop stops; release active
  claims normally. Claims must fit the pool. Wake callbacks must not block or
  call back into the pool because they run under its lock.
- `NewWake` creates one coalescing wake per loop. `Wait` services local work
  without resetting the caller's tick source and stops on cancellation. A ready
  tick consumes a pending wake; `Drain` also lets an immediate full pass consume
  it. The caller owns timers, full passes, and how many loops exist.

The caller decides how many loops exist and chooses the budget window,
retention floor, retry configuration, reported-reset cap, budget streak and
degraded threshold. It renders status and logs, maps work to its tracker and
decides what operational signals do.

## Review pipeline

`review.Runner[R].Run` takes an artifact directory, `review.Bundle[R]` and a
supplied diff. Context items retain their source names, content and order;
skipped-source reasons and the generated files the caller took out of the
diff (`Bundle.Excluded`) pass through to the brief, and `Exclude` drops a
finding anchored in one of those files after the judge. `R` is the caller's reference
type, with display text, a URL and an opaque scope for reviewer-note rules.
Its JSON representation is preserved in `brief.json`; it must support decoding
when artifacts are read back. agentcore does not interpret tracker identity.

Supply `Distiller.Agent` and `Angles.Agent` through the small `review.Agent`
interface. `Angles.AgentFor` can select a prepared agent and recorded model for
each angle; timeout, turn-limit and backend settings belong to those agents.
`Settings` enables angles and pins category severities. `Angles.Sized` overrides
size selection. The judge merges findings deterministically, without a session.

`Runner.Compare` supplies text comparison for both duplicate findings and note
rules. Nil disables text matching; overlapping findings in the same file, side
and category still merge. Rule scopes are opaque strings with `*` and empty
values matching any scope. `Runner.Rules` filters findings; `Angles.Rules`
provides the rules included in angle prompts.

The caller owns directory naming and acquisition. `Angles.Prepare` optionally
supplies a working directory; otherwise angles use `Angles.Dir` or an artifact
scratch directory. agentcore writes the diff only into a directory the review owns,
never into `Angles.Dir`. Before the brief is persisted, an error removes the
artifact directory and acquired files in it. Later errors retain the completed
stages for inspection. One failed angle is non-fatal when another succeeds.

Artifacts keep `brief.json`, `angles/<angle>.json`, `findings.json` and
`triage.json`. `ReadArtifact[R]` reads partial artifacts after the brief; the
caller owns interactive triage and publication. Progress callbacks run on the
angle goroutines and must be concurrency-safe. Runs preserve reported session
IDs, turns and costs; the brief preserves its session ID and cost.

## Jev

`jev/systemone` is a client for TypeSafe's System One API, and any endpoint
compatible with it. A request is a state plus typed questions. A `Choice`
picks one of the supplied options, a `Score` rates against levels listed
lowest first, and a `Noul` is the probability that a proposition holds.
`Client.Evaluate` refuses a request outside the API's limits before sending it,
checks that every question got an answer in the shape its kind requires, and
reports each failure as a `*systemone.Error` with a `Kind`. It does not retry.

`jev.Judge` wraps the client for a service. `Settings` default to TypeSafe's
own API (`https://api.typesafe.ai`, model `jev-latest`, the key in
`TYPESAFE_API_KEY`), with `Enabled` off and a timeout of 10 seconds. Requests
go to `<URL>/v1/systemone`. OpenRouter is an explicit alternative:

```go
settings := jev.DefaultSettings()
settings.Enabled = true
settings.URL = "https://openrouter.ai/api"
settings.Model = "~typesafe/jev-latest"
settings.APIKeyEnv = "OPENROUTER_API_KEY"
```

`Evaluate` returns a `Decision` and never an error. Use `Response` only when
`Outcome` is `Accepted`. On a
`Fallback`, `Reason` says why, and the caller takes the path it takes without
Jev:

```go
j := &jev.Judge{Config: func() jev.Settings { return settings }}
d := j.Evaluate(ctx, systemone.Request{
	State: finalResponse,
	Questions: map[string]systemone.Question{
		"done": systemone.Noul("Does the agent claim the task is complete?"),
	},
})
if d.Outcome == jev.Accepted && d.Response.Answers["done"].Noul > 0.9 {
	// ...
}
```

A disabled or nil Judge sends nothing. The Judge reads the key from the
environment variable `APIKeyEnv` names on every call, retries a timeout or an
unavailable provider once, and bounds each request by `Settings.Timeout`. A
rate limit, or three transient failures without a success between them,
starts a cool-down. While it lasts, every evaluation falls back with
`cooling_down` without a request. The first cool-down is 30 seconds, it
doubles each episode up to 15 minutes, and a success resets it. Share one Judge per service so every caller cools down
together. `Status` reports the mode for a status page. Changed settings start
with no cool-down.

The caller decides what to ask, what thresholds make an answer usable, and
where costs (`Response.Usage`) and decisions are recorded. `jev/jevtest` has a
scripted `Provider` with `Factory` for `Judge.Provider`, and answer helpers.
