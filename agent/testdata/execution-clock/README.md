# Execution clock and provider timing evidence

## Interim Osmia and Apiary handoff

Apiary declares the Osmia service on `ilus` with Codex profiles and `sbx`.
The live execution path and active fleet inventory remain unverified. The
manager opened an owner card to identify an existing inventory source or an
operator who can supply it. Production source selection requires that
inventory. Both consumers have yet to acknowledge the same timing contract.

| Path | Repository evidence reported by the manager | Operational evidence needed |
| --- | --- | --- |
| Osmia service | `services/osmia/config/config.toml` declares Codex profiles and `sbx`. The `osmia sandbox build` recipe saves `osmia:latest` and checks for Codex 0.136.0 or later. The turn-scoped Osmia HTTP MCP endpoint is exposed to the guest through the sandbox host. | Confirm the effective profile and placement, worker and guest OS and architecture, template and immutable image identity, and resolved `codex app-server` path, executable identity and installed build. Confirm the effective MCP route, execution clock and policy, process observation and filesystem grants, and private writable storage with cleanup on success, failure and interruption. |
| Fleet | The fleet client loads its local config and runner. The host runner uses the worker's turn endpoint, and the fleet client forwards managed MCP calls to the service. The checked-in fleet result type carries no session or call timing fields. See Osmia's `cmd/osmia/main.go`, `internal/fleet/client.go` and `internal/fleet/fleet.go`. | Confirm the active worker classes or confirm there are none. For each active class, obtain the client revision, deployment facts listed for the service, effective MCP route, and evidence of which timing fields the deployed client can return. |
| Inactive, historical and other placements | Agentcore supports host, Linux Landlock, macOS Seatbelt and `sbx` launch paths. | Distinguish inactive classes from active classes with unknown details. Treat historical reports lacking quality metadata as unknown. |

Use service health and connected-client records to identify effective
placements and active classes. Fill in the remaining fields from deployed
configuration and existing operational observations. A readiness floor,
source checkout, local CLI or fake engine cannot establish the running build
or runtime coverage.

## Codex session source by placement

The current runner has no usable session denominator. The source assessment
of `19d5b0c` records a sample taken before successful process start or guest
spawn, with no upper launch bound and no observed exit. Successful spawn
confirms the child and leaves the start time uncertain.
The Linux probes below establish policy-dependent feasibility.

On Linux, favor a direct execution-clock source if the deployed policy already
provides reliable successful exec and process exit timestamps. Otherwise,
evaluate the existing guest supervisor path in sbx or a process observer on
the execution host. Check availability of `/bin/sh`, `/usr/bin/python3`
and the required process observations under the existing guest grants
before choosing the supervisor. Establish the direct child and successful
exec of the resolved CLI. Use a spawn operation with a verified exec error
channel and an invocation-scoped app-server handshake to disambiguate a
wrapper or intermediate executable where needed. Date launch inside the same
guest or host as the CLI. The sbx client, version and shell probes, wrappers
and exit status on the host do not date the guest CLI. A helper must preserve
existing grants, process interruption and the ordinary launch if timing
cannot be enabled before dispatch. Keep valid call evidence when launch or
exit timing is unavailable.

On a confirmed Landlock worker, validate the observer and storage under the
worker's actual profile. The placement decision for Seatbelt is to use the
established direct `sandbox-exec` launch with the generated profile and keep
unsupported timing unknown. Dagger can verify profile and launch wiring.
macOS kernel enforcement is outside that verification. If an active
Seatbelt worker needs a launch change whose safety depends on real kernel
verification, block that change. The owner must identify a supported
placement or revise the affected delivery requirement. Apply the same
escalation to any required worker without private collection or usable
session timing. An unknown-only report supplies no denominator to Grafana.

## Codex call evidence

The extractor recognizes Codex 0.136.0 and 0.162.1. These are source and
fixture capabilities. Runtime coverage depends on the installed build and
which events survive that invocation.

| Signal | 0.136.0 and 0.162.1 evidence | Coverage limit |
| --- | --- | --- |
| Model requests | Pair rollout inference start with completion, failure or cancellation on the inference call ID. Scope to the current root turn and its subagents. Both rollout writers sample Unix milliseconds from `SystemTime::now()`. | Missing or ambiguous pairs leave the interval unavailable. Token updates, message events and time to first token do not supply a boundary. |
| Native execution | Prefer paired runtime boundaries. The 0.136.0 command runtime end can anchor a matching execution duration. In 0.162.1 the compatibility end can carry an item timestamp. A matching unified-exec startup marker can anchor its runtime duration. App-server command durations can survive with neither execution boundary. | Dispatch and item lifetime can precede execution. Retain a verified duration alone when the execution anchor is missing. |
| MCP execution | The approved-call path measures a duration after approval. Both rollout versions also assign a bridge correlation ID and can propagate it in the outgoing request's `codex_bridge_mcp_call_id` metadata. | MCP compatibility events bracket item lifetime. The correlation record proves neither execution timestamp. The current extractor returns an approved duration without an interval. A managed MCP handler could supply its own body interval if the ID reaches the handler, matches one rollout call and has a bounded mapping to the invocation clock. This would cover that body on that server. Its transport and other executions would remain unknown. No active route or such clock mapping is confirmed. |

Treat refused and cancelled approvals as having no execution evidence.
Deduplicate app-server and rollout observations of the same execution,
preserving separate inference attempts and concurrent and nested calls.
Neither release's best-effort events prove complete accounting or an empty
set of calls. [0.136.0 rollout source](https://github.com/openai/codex/tree/rust-v0.136.0/codex-rs/rollout-trace) · [0.162.1 rollout source](https://github.com/openai/codex/tree/rust-v0.162.1/codex-rs/rollout-trace) · [0.136.0 approved MCP path](https://github.com/openai/codex/blob/rust-v0.136.0/codex-rs/core/src/mcp_tool_call.rs#L304) · [0.162.1 approved MCP path](https://github.com/openai/codex/blob/rust-v0.162.1/codex-rs/core/src/mcp_tool_call.rs#L443)

Verify that the actual app-server and observer use the same execution-side
real-time clock. Bound clock resolution, clock-rate error between samples
and any translation to Unix milliseconds for the whole invocation. A common
UTC epoch, host or filesystem timestamps and a single offset reading cannot
establish this. Reject an observed clock step, loss of clock monitoring or an
unbounded conversion. A Linux candidate uses execution-side real-time
observations checked against a monotonic clock and clock-step detection,
with a bound from that placement's clock policy. Guest fleet or backend
clocks must be verified where the observations are made.

Rollout tracing requires application access to invocation-private writable
storage. For sbx, the current extractor needs a writable same-path host
bind and guest access to the invocation marker. Verify that the raw bundle
stays private on the execution worker and out of transcripts and telemetry,
and that the runner removes it on success, failure and interruption.
Collection adds diagnostic I/O and local parse cost. Missing private
storage or missing events leave the affected measurements unknown. Claude
instrumentation is deferred under the Codex deployment spec.

## Timing contract draft, version 1

Use the same version and example below for the Osmia revision and Apiary
dashboard work. Version 1 proposes `schema_version: 1` and adds
`session_evidence` to the existing `session`, `session_coverage`,
`model_coverage` and `tool_coverage` fields. Implementation, export and both
consumer acknowledgments are pending.

| Consumer | Specification status | Acknowledgment needed |
| --- | --- | --- |
| Osmia | The active spec requires observed boundaries. Its pending revision proposes a different cap and error basis. | Reconcile the per-run cap and error basis in the revision. Confirm the version and field mapping for local callbacks, optional fleet results and OTLP export. |
| Apiary | The approved spec permits qualified estimates. | Confirm the same version, exact admissibility rule, unknown residual rule, and aggregate disclosure of coverage, counts and possible inflation. |

For a bounded estimate, sample before and after direct spawn to obtain
`[s0,s1]`. Preserve the bracket only when the spawn return bounds the exec
and independent evidence confirms execution of the intended CLI. If the
spawn can return before the intended executable starts, use a later
observation that proves it has started as the upper bound and apply the same
error limits. Observe the same process outside the stream reader and before
reaping or PID reuse. On Linux a single observer could query its direct
child with `waitid(WEXITED | WNOHANG | WNOWAIT)`. Use its no-status
return as a liveness observation only if the placement establishes that
it bounds exit or supplies a bound on the delay until exit is observable.
Take the exit lower bound immediately before the last check that still
finds the child alive, and take the exit upper bound immediately after the
first confirmation of termination. A wait alone supplies no exit lower
bound. Missing or delayed observations can invalidate a bracket even on a
clean exit. A polling target supplies no bound on scheduling delay.

Widen both brackets to include worst-case sample resolution, outward
rounding to UTC milliseconds, clock alignment and drift. Call the widened
exit bracket `[e0,e1]`. Accept strictly ordered non-overlapping brackets
with `s1 < e0`. Publish the outer interval `[s0,e1)`. Its maximum
duration inflation is `(s1-s0) + (e1-e0)`. Its maximum duration omission
is zero under the validated bounds. Possible inclusions are time before
exec and between exit and observation, in addition to outward clock
uncertainty. The minimum actual lifetime is `e0-s1`, the outer interval
duration minus maximum inflation.

Cap total inflation at **100 ms and 1% of the minimum actual lifetime**,
with both limits required per invocation. The absolute cap limits each run's
possible excess to a tenth of a second. The relative cap limits accumulated
inflation to 1% of the combined actual lifetime of accepted estimates and
rejects short runs with proportionally large uncertainty. These are proposed
dashboard precision limits. Deployment calibration is pending.
For integer milliseconds, require `inflation_ms <= 100` and
`100 * inflation_ms <= minimum_lifetime_ms`.
Reject missing, overlapping, ambiguous or overly wide brackets and any
clock with insufficient precision or unbounded error. General runner
elapsed time includes activity outside the session and supplies neither
boundary.

| Session quality | Consumer rule |
| --- | --- |
| `direct` | Both boundaries come from named observed sources on the same execution clock. Keep the source resolution. Only this quality can have `complete` session coverage. |
| `bounded_estimate` | Both boundaries come from the validated outer brackets. Preserve the source, both boundary errors, precision and upper and lower duration errors. Use with `partial` session coverage and disclose the estimate count and possible inflation in the aggregate. |
| `unknown` | Preserve any independently verified boundary or call. Exclude the session from the denominator. Treat missing or unrecognized quality as unknown, including historical and older fleet reports. |

Use fixed source and reason values. Proposed source values are
`exec_event`, `process_exit_event`, `spawn_bracket`, `child_exit_bracket`
and `unavailable`. Use `observed`, `estimated` or `unknown` as boundary
provenance. Use bounded reason codes such as `missing_boundary`,
`source_unavailable`, `clock_unverified`, `uncertainty_exceeded`,
`coverage_unproven`, `no_evidence`, `unknown_version` and
`unsupported_version`. Reports carry only timing, correlation, outcome and
coverage metadata. Exclude prompts, model responses, tool inputs and results,
raw diagnostics and free-form provider errors.

Osmia should carry the same quality, source, bounds, coverage and opaque
invocation and call IDs through local runs, fleet responses and export.
Apiary should deduplicate repeated exports by invocation and call identity.
Count only established call intervals within the session when attributing
wall time. Assign each overlapping portion once downstream. An
unanchored duration has no position within the session and cannot be
added to the timeshare. Retain independent observations from failed and
interrupted runs. Show missing sessions and excluded observations in
coverage and sample counts. Complete model or tool coverage requires
proof of a lossless accounting of all calls and established intervals.
Measured zero also requires affirmative proof of an empty set. The
unattributed session time stays unknown when either call signal is
incomplete. Unassigned time in the uncertain edges of estimated sessions
stays unknown even with complete call coverage. Only covered residual time
can count as other activity.

A direct session report would use `quality: direct` with `observed`
provenance, `exec_event` and `process_exit_event` sources and
`session_coverage.level: complete`. The model and tool coverage fields
still reflect their own evidence.

The synthetic exchange below shows a 12,000 ms outer interval with at most
28 ms inflation and a minimum actual lifetime of 11,972 ms. It includes an
anchored model request, an unanchored MCP duration and a failed invocation
with no usable session interval. The example contributes 12,000 ms of
estimated session time, 1,500 ms of model time and 10,500 ms of unknown time.
Neither tool time nor other activity has a measurement in this example.

```json
[
  {
    "schema_version": 1,
    "id": "4db6268897d244f38d93dfaff8b44244",
    "backend": "codex",
    "placement": "sbx",
    "version": "0.162.1",
    "outcome": "succeeded",
    "session": {
      "started_at": "2026-01-01T00:00:00.000Z",
      "ended_at": "2026-01-01T00:00:12.000Z"
    },
    "session_evidence": {
      "quality": "bounded_estimate",
      "resolution_ms": 1,
      "start": {"source": "spawn_bracket", "provenance": "estimated", "max_early_ms": 12},
      "end": {"source": "child_exit_bracket", "provenance": "estimated", "max_late_ms": 16},
      "max_duration_inflation_ms": 28,
      "max_duration_omission_ms": 0
    },
    "session_coverage": {"level": "partial"},
    "model_coverage": {"level": "partial", "reasons": ["coverage_unproven"]},
    "tool_coverage": {"level": "partial", "reasons": ["coverage_unproven", "missing_boundary"]},
    "calls": [
      {
        "id": "5eb048ae8db24ffa8e31678b16c64c1d",
        "kind": "model_request",
        "interval": {
          "started_at": "2026-01-01T00:00:01.000Z",
          "ended_at": "2026-01-01T00:00:02.500Z"
        },
        "outcome": "succeeded"
      },
      {
        "id": "08017ffe76a54f28a571e82e1b53c827",
        "kind": "mcp_tool",
        "interval": {},
        "reported_duration_ms": 25,
        "outcome": "succeeded"
      }
    ]
  },
  {
    "schema_version": 1,
    "id": "17bc6b8dcceb41be85c29a392eca95e7",
    "backend": "codex",
    "placement": "sbx",
    "outcome": "failed",
    "session": {},
    "session_evidence": {"quality": "unknown"},
    "session_coverage": {"level": "unknown", "reasons": ["clock_unverified"]},
    "model_coverage": {"level": "unknown", "reasons": ["no_evidence"]},
    "tool_coverage": {"level": "unknown", "reasons": ["no_evidence"]}
  }
]
```

## Rollout verification

1. Confirm the service and every active fleet class in the deployment
   inventory. Record both consumers' acknowledgment of the same contract
   version and example. If a required path cannot provide trustworthy
   private timing with its existing confinement, identify a supported
   placement or raise the missing guarantee and its impact on the session
   denominator or call slices for an owner scope decision.
2. Verify the agentcore implementation on the confirmed paths with Dagger
   tests and applicable confinement checks. Record the passing full pushed
   Dagger gate for the exact delivery commit. The dependency order is
   agentcore, Osmia local and fleet transport and OTLP export, then Apiary
   ingestion and dashboards.
3. After integration, observe a real Codex run contributing to a merged
   unit through the confirmed service and each active fleet class. Follow
   its usable session, model request and execution-anchored tool timing
   from agentcore through Osmia export and ClickHouse to **Agent roles v2**
   and **Factory work v2**. Check the quality, coverage, estimate count and
   possible inflation shown in the aggregates. Record the observed build
   and placement, timing source and bounds, outcome, and sanitized evidence
   of the timing at each stage. Keep raw diagnostics, secrets and individual
   workstream, unit and worker identifiers out of the published evidence.

The example and Dagger fixtures are candidate evidence. The deployment and
Grafana demonstration are pending.

## Historical probe evidence

The sections below describe the earlier clock and Claude investigations.
The Codex deployment decision relies on the support matrix above. Required
tests and regressions run in Dagger.

## Execution clock by placement

| Placement | Evidence | What still needs verification |
| --- | --- | --- |
| Linux host | On Linux 7.0.14, an unprivileged process with `perf_event_paranoid=2` and no seccomp filter armed task events before exec. It read distinct exec, leader exit and final thread exit timestamps after the child had already exited. The same check passed in the Debian 6.12.122 VM at level 2. | Confirm the worker's policy, kernel and syscall access. The Debian VM default of 3 denied the syscall. A Dagger container at level 2 with a seccomp filter returned `EPERM`. That run establishes the denial without isolating its source. |
| Linux with Landlock | The same two kernels passed with a real Landlock domain that permits the fixture binary and denies an unrelated file read. The observer opened and mapped the events after applying the domain. The VM ran both probes as UID 65534 with zero effective capabilities. | Repeat with the worker's LSM and seccomp settings and its existing grants. The fixture uses a static binary and does not exercise the runner's actual launch path. |
| macOS host | XNU `xnu-11215.81.4` stores `ri_proc_exit_abstime` during process teardown before exposing the child as a zombie. `proc_pid_rusage` looks up the live process or zombie and applies a same-user security check. | Run the Darwin probe on a target Mac. Confirm access before reap and bound launch and UTC conversion uncertainty below 1 ms. |
| macOS with Seatbelt | XNU exposes the same candidate field. The runner applies a filesystem profile through `sandbox-exec`. Successful wrapper launch does not establish that the CLI launched. | Check the probe inside the real runner profile. Confirm that the direct CLI child is observable before reap and that process usage and calendar notifications work from inside the profile. The contributing guide's smoke runs are separate checks. |
| Linux sbx guest | The Dagger VM exercises the Linux clock source in a guest. In existing fake-sbx tests the runner excludes failed exec and delayed observers, uses the ordinary launch when the timing shell is unavailable, and retains confirmed launch evidence. | Run the probe inside the deployed sandbox as the agent user. Its kernel policy, seccomp, executable availability and guest clock still need evidence. The fake engine uses the test host's clock and has no guest security policy. |

### Linux source and checks

The probe stops its own child on a pipe before exec. It opens an unprivileged
task-scoped `PERF_COUNT_SW_DUMMY` event with `comm`, `comm_exec`, `task`,
`sample_id_all`, `PERF_SAMPLE_TIME` and `CLOCK_REALTIME`. Linux v6.12
selects `ktime_get_real_ns` for that clock. The software PMU supports the
clock. The COMM trailer and EXIT body both read the event clock, including
after inheritance. These timestamps use the same Unix time base as the
workload's wall-clock marker, Codex rollout `wall_time_unix_ms` and Claude
OTLP log and span timestamps. This checks the clock convention and the local
fixture. Cross-source alignment on a deployed agent remains unmeasured.
[Linux perf implementation](https://github.com/torvalds/linux/blob/v6.12/kernel/events/core.c) · [perf record layout](https://github.com/torvalds/linux/blob/v6.12/include/uapi/linux/perf_event.h) · [Codex 0.136.0 event clock](https://github.com/openai/codex/blob/rust-v0.136.0/codex-rs/rollout-trace/src/raw_event.rs#L37) · [Claude event timestamps](https://code.claude.com/docs/en/monitoring-usage#api-request-event)

Linux rejects mmap of an inherited per-task event. The probe maps a separate
non-inheriting ring for the same task and clock. It directs output there with
`PERF_EVENT_IOC_SET_OUTPUT`. Thread-only inheritance collects sibling records
without attaching to forked descendant processes. The probe waits for the
leader exit record before releasing the other thread. The second thread writes
a wall-clock marker and exits. The fixture checks the latter timestamp against
that marker and the independent `waitid(WNOWAIT)` upper bound, with a further
200 ms delay before reading the final record. Sampling at wait or read would
fail that check. The measured exit is the kernel's task-exit event during
teardown. A future reader must account for every thread and use the last such
event after group completion. A lone leader exit is insufficient. [Linux exit path](https://github.com/torvalds/linux/blob/v6.12/kernel/exit.c) · [Event ring](https://github.com/torvalds/linux/blob/v6.12/kernel/events/ring_buffer.c)

`COMM_EXEC` dates the image change. The failed-exec fixture also checks the
close-on-exec channel for an error, which excludes a missing or inaccessible
binary. Its successful fixture checks that application code ran. Linux can
emit `COMM_EXEC` before a fatal failure in the remainder of exec, so production
collection would need successful execution evidence and must reject ambiguous
image changes. `sched_process_exec` is later in the kernel path. This probe did
not verify access to that tracepoint. Keep any boundary unknown if the source
cannot identify the CLI, the thread set is incomplete, events are lost or the
clock is ambiguous. The probe leaves the ring tail in place and rejects a
nearly full ring, including when there is no room for a final loss record. An
absolute real-time timer with `TFD_TIMER_CANCEL_ON_SET` rejects observed
discontinuous clock changes. The VM checks this in a separate scenario
that changes only the disposable guest's wall clock. [Linux exec path](https://github.com/torvalds/linux/blob/v6.12/fs/exec.c) · [Linux timerfd implementation](https://github.com/torvalds/linux/blob/v6.12/fs/timerfd.c)

Run the Linux checks in a networkless test VM through Dagger. Its init
configures a second perf policy only for the disposable VM. The probe uses
a bounded ring, two perf descriptors and a timer per process. Production
volume, scheduling cost and lossy delivery under load remain unmeasured.

```sh
dagger core container from --address golang:1.26-trixie \
  with-directory --path /src --source . --exclude .git \
  with-exec --args=sh,/src/agent/testdata/execution-clock/linux-vm.sh \
  combined-output
```

In sbx a suitable helper would have to arm the guest source before exec and
keep its records scoped to the direct CLI and its threads. It could deliver
only validated timestamps and disposition over an invocation-scoped channel
before removal. A granted session directory is an option only if its owner
can keep evidence private and prevent other invocations or the CLI from
modifying it. Missing delivery, termination of the observer or an arbitrary
template without the helper leaves the corresponding boundaries unknown.
Host filesystem timestamps and the sbx client's dispatch and removal clock
provide no guest exit evidence.

### Darwin source and checks

The probe waits for the child with `WNOWAIT` and reads the stored Mach tick
value twice, once after a deliberate delay. Reaping the child would remove
the source and permit PID reuse. The fixture compares the stored timestamp
with a marker written after a thread finishes and with readiness observed
by the parent. It brackets a successful `posix_spawn` and tests launch
failure independently. For clock conversion it checks bracketing real-time,
Mach absolute and Mach continuous samples and registers a calendar-change
notification before launch. It rejects observed changes, synthetic clock
steps and sleep offsets in its conversion check, and a combined launch
and conversion uncertainty of 1 ms or more. The launch bracket is an
uncertainty bound. The process creation timestamp can predate the CLI exec.
A target Mac must establish notification delivery, conversion and syscall
access under the actual profile. [XNU exit accounting](https://github.com/apple-oss-distributions/xnu/blob/xnu-11215.81.4/bsd/kern/kern_exit.c#L2045-L2058) · [XNU process information permissions](https://github.com/apple-oss-distributions/xnu/blob/xnu-11215.81.4/bsd/kern/proc_info.c#L3763-L3789) · [XNU calendar notification](https://github.com/apple-oss-distributions/xnu/blob/xnu-11215.81.4/osfmk/kern/host_notify.c) · [Mach absolute time](https://developer.apple.com/documentation/kernel/1462446-mach_absolute_time)

On a Mac with Xcode command line tools, run the probe directly. To verify
the confined placement, run the compiled probe as the supervisor inside
the actual generated profile with existing grants. The fixture execs
itself as the stand-in CLI.

```sh
probe_dir=$(mktemp -d)
cc -std=c11 -O2 -Wall -Wextra -Werror \
  agent/testdata/execution-clock/darwin.c -o "$probe_dir/clock-probe"
"$probe_dir/clock-probe"
rm -rf "$probe_dir"
```

A successful run prints an exit timestamp and a launch window. Exit 77
means an evidence source is unavailable or the clock mapping is uncertain.
No Darwin probe was built or run on the Linux verification worker.

## Claude Code collection by placement

The upstream 2.1.349 changelog identifies the fix for missing per-try
`api_request` events. The fixture simulates 2.1.353, which includes the fix.
The 2.1.321 template floor does not establish stopped and retried attempt
coverage. `claude_code.llm_request` includes retries. The tool body is
`claude_code.tool.execution`, separate from permission wait. A completed
flush can still omit events because export is batched and bounded. Keep
verified observations partial, and keep absent signals unknown. [Pinned Claude Code changelog](https://github.com/anthropics/claude-code/blob/v2.1.353/CHANGELOG.md#21349) · [Claude telemetry signal documentation](https://code.claude.com/docs/en/monitoring-usage#traces-beta) · [Flush behavior](https://code.claude.com/docs/en/agent-sdk/observability#telemetry-batching-and-flush)

| Placement | Who can change effective settings through flush | Production evidence |
| --- | --- | --- |
| Host | The caller selects the invocation environment. User and administrator settings, cached policy, the policy service, gateway and Enterprise Admin Console can still apply. | No private routing or capture guarantee. A loopback listener alone cannot limit which exporters receive a copy or keep another process with access to credentials out. |
| Landlock | The worker controls inherited file access. Claude can still use eligible credentials and network services to obtain remote policy. The operator can change readable managed files. | No private guarantee. The Landlock domain is a filesystem restriction. |
| Seatbelt | The worker supplies the filesystem profile. macOS management and eligible network policy remain outside its authority. | No private guarantee. The runner's profile leaves Mach services and networking available. |
| sbx | Agentcore chooses forwarded variables and grants. The sandbox template, credential proxy, eligible CLI identity and policy services still govern the effective settings. | No private guarantee. A host port grant does not lock the route or content settings. A guest-local receiver could keep raw events inside the guest only after policy guarantees are established. |

A capable worker would need an existing approved provider mode and a
protected executable pinned to a reviewed build. Direct Bedrock is a
candidate because Anthropic documents that explicit provider selection can
skip claude.ai settings fetch. Gateway sign-in can supply its own remote
policy even with a third-party provider. Selection needs proof for the
actual invocation, not a startup snapshot. The worker would need authority
to protect the executable, provider identity and endpoint, config
directory, user and project inputs, and managed files and drop-ins for
the full run. It would need explicit control of cached and refreshed
policy, MDM, credential helpers, proxy configuration, and console
enrollment. Project-level exporter variables are ignored by documented
builds, with versioned rules for which other variables can be set there.
[Claude managed settings](https://code.claude.com/docs/en/managed-settings#how-claude-code-combines-managed-sources) · [Provider eligibility and policy delivery](https://code.claude.com/docs/en/server-managed-settings#platform-availability) · [Bedrock credential sources](https://code.claude.com/docs/en/amazon-bedrock#3-configure-aws-credentials) · [Enterprise console settings](https://claude.com/docs/third-party/claude-desktop/admin-console-claude-code)

The worker would also need to demonstrate control of generic and
per-signal destinations, protocols and headers, header helpers, proxy
routing, detailed beta tracing and alternate exporters including console.
It would need to keep prompt, response, tool input, tool output and raw
body capture disabled, including raw body file mode on builds that offer
it. Collection would need an authenticated receiver scoped to one
invocation on the execution machine and concurrency evidence that
another invocation cannot submit to it. The receiver would parse only
timing metadata and close at the end of the invocation, including
interruption. Export and parsing add batching time, local I/O and memory
costs that need observation on the supported worker. The offline
collector fixture checks authentication, extraction, redaction and
cleanup for a scripted exporter. The policy fixture checks that opting
in leaves caller settings in place when no private route is established.
Neither fixture verifies an installed Claude build or the worker's
authority through flush. [Claude exporter precedence and content settings](https://code.claude.com/docs/en/monitoring-usage#how-managed-settings-lock-the-otlp-destination)

```sh
dagger call test-runtime \
  with-directory --path /src --source . --exclude .git \
  with-workdir --path /src \
  with-exec --args=go,test,-count=1,-run,'^TestTiming(Claude|ExitWithDelayedObservation|DistinguishesWrapperFailure|SandboxRunsTheOrdinaryTask|SandboxClock)',-v,./agent \
  combined-output
```
