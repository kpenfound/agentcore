# Codex execution timing

## Placement and signals

Osmia and Apiary use the schema 1 contract below. The service runs Codex
in sbx on Ilus. The owner and connected-worker inventory identify the
local Linux worker and Mac.belt as sbx placements. The observer runs in
the guest in both cases. Worker names and operating systems do not
establish the guest image, CLI build or coverage.

| Placement | Session evidence | Call evidence |
| --- | --- | --- |
| Disposable Linux sbx guest | Launch and exit brackets for a verified native ELF CLI through `/usr/bin/python3` 3.9 or newer, procfs and an execution clock checked with Linux timerfd. A symlink to the verified native executable is supported. A script or delegating launcher whose CLI identity is unverified leaves the session unknown. | Private guest rollout extraction for 0.136.0 and 0.162.1 when capture is available. Supported app-server durations can survive missing rollout. |
| Host or confined host | Session coverage unknown. The ordinary host, Landlock and Seatbelt launches apply. | Supported rollout versions require a writable session grant and access under the active profile. App-server durations can survive missing rollout. |
| Claude Code | Timing deferred. | Ordinary caller exporter and telemetry settings apply. |

The template readiness floor is 0.136.0. The installed build and signal
coverage must be observed on each deployment. The version probe and
app-server identity supply version evidence. The rollout reducer supports
these signals.

| Signal | Evidence | Coverage limit |
| --- | --- | --- |
| Model requests | Match rollout inference starts with completions, failures or cancellations by scope and inference call ID. Codex records Unix milliseconds on its execution clock. | Missing or conflicting edges cannot establish a pair. Token, message and first-token timings supply no request boundary. |
| Native execution | Prefer paired runtime boundaries. The 0.136.0 execution completion can anchor a supported duration. In 0.162.1 the legacy completion can carry the item timestamp. A matching unified-exec startup marker can anchor an execution duration. | Item lifetime, dispatch, approval and refusal supply no execution boundary. A duration without an anchor stays unpositioned. |
| MCP execution | Approved execution can supply a duration. A uniquely matched rollout correlation carries an invocation-local alias for `codex_bridge_mcp_call_id`. | The compatibility events bracket item lifetime. The caller can match and time a managed handler body after verifying clock alignment. The alias alone supplies neither an interval nor clock alignment. |

Use `agent.MCPBridgeCorrelation(invocationID, bridgeID)` to match the
report alias. Derive the alias from the actual MCP request's metadata.
On fleet runs time managed tool execution at the service handler
and exclude forwarding. A missing or ambiguous match leaves the provider
observation partial. Verify a clock mapping before using any separate
handler clock, including across guest and host. The session clock
metadata describes the execution clock only.
[0.136.0 rollout source](https://github.com/openai/codex/tree/rust-v0.136.0/codex-rs/rollout-trace) · [0.162.1 rollout source](https://github.com/openai/codex/tree/rust-v0.162.1/codex-rs/rollout-trace) · [Codex MCP bridge metadata](https://github.com/openai/codex/blob/rust-v0.136.0/codex-rs/rollout-trace/src/mcp.rs)

## Linux guest observation

The observer is optional and runs after the existing sbx preparation.
It samples before launch and after Python's child exec-error channel
and a procfs executable check confirm the direct CLI. It identifies the
selected ELF by device and inode. An exec failure supplies no session.
If launch is ambiguous the runner can report unknown coverage, and it
never relaunches that invocation. Ordinary command admission, mounts,
granted services and cancellation apply.

The sole waiter samples before a `waitid` check and advances the lower
exit bound only when the child has no terminal status and procfs still
shows the same execution. It samples the upper bound when termination
becomes waitable, before reaping. A stopped, traced or changed executable
cannot qualify on that liveness estimate. A wait receipt can preserve an
upper bound without supplying a lower bound. Polling targets 1 ms and the
observed bracket includes delay from scheduling and status visibility.
The clock includes time while the CLI and output handling run
concurrently. The observer collects terminal evidence independently of
stdout and stderr draining.

The observer sends authenticated child wait status before final extraction
and deletion. The runner uses host receipt before cancellation or the
deadline to establish that the CLI already exited. This decision is
independent of clock qualification. The deadline and cancellation
apply when that ordering is unproven. An app-server completion identifies
the end of a conversation.

The brackets use `CLOCK_REALTIME`, the same guest Unix clock used by
rollout wall timestamps. The observer checks real-time readings against
bracketed `CLOCK_MONOTONIC` progress and uses an absolute real-time
timerfd armed with `TFD_TIMER_CANCEL_ON_SET` to reject discontinuities.
Linux real-time and monotonic clocks share the system clock's frequency
adjustment. No host clock translation enters an edge. Missing clock
checks, contradictory observations or a lost boundary prevent
qualification. UTC rounding widens each edge to milliseconds after
accounting for the measured clock resolution.

## Schema 1 session rule

Use `InvocationTiming.ValidateSession()` on received reports. Ordered
timestamps without qualifying evidence carry no denominator. A
`bounded_estimate` uses `execution_utc`, millisecond resolution,
`spawn_bracket` and `child_exit_bracket` sources, estimated provenance,
and partial session coverage. It measures the half-open outer interval
`[s0,e1)` for independently established brackets `[s0,s1]` and
`[e0,e1]`.

- Require `s0 <= s1 < e0 <= e1`. Launch excess is `A = s1 - s0`.
  Exit excess is `B = e1 - e0`. The maximum duration inflation is
  `U = A + B`. The minimum lifetime is `L = e0 - s1`.
- Accept only when `U <= 100 ms` and `100 * U <= L`. Possible inflation
  is zero through `U` and maximum omission is zero. The outer interval
  can include time before exec and after termination became observable.
  It excludes queue, provisioning, view preparation, dispatch,
  teardown, gaps and post-exit collection or draining.
- Reject an estimate with an established execution edge from the same
  invocation outside the original enclosure. An edge can establish a
  conflict on its own. An edge equal to either outer bound passes this
  check. Duration-only evidence and malformed pairs cannot establish a
  conflict. Report unknown session coverage with `call_outside_session`
  and keep the observed brackets and calls. Exclude the invocation's
  session and calls from the unit time breakdown.
- A verified `direct` pair uses observed `exec_event` and
  `process_exit_event` sources and complete session coverage. Equal
  direct boundaries can represent a proven zero. The sbx implementation
  supplies bracketed evidence.
- Unknown sessions stay outside the denominator. Independently observed
  brackets remain in `session_evidence.observed` when available.
  Calls retain available boundaries and verified durations. Reversed
  readings appear in a call's `observed` metadata with no valid interval.
  Out-of-range timestamps and invalid derived edges cannot invalidate
  the rest of the report. Timestamps must fit UTC RFC3339 and signed Unix
  nanoseconds.

For `[0,10000)` with `A=4` and `B=6`, the estimate qualifies. With a
merge at 9000, model `[1000,4000)` and native `[3000,9500)`, model-first
attribution gives 3000 ms model, 5000 ms tool and 1000 ms unknown.
Merge clipping removes 1000 ms of session and 500 ms of tool evidence.
The same widths qualify at 1010 ms and fail at 1009 ms. An inflation
bound of 100 ms qualifies at a minimum lifetime of 10000 ms. A bound
of 101 ms fails even at a minimum lifetime of 60000 ms. Missing excess
or clock proof fails qualification on a clean exit.

Call coverage is partial when evidence exists and the full set is
unproven. Best-effort rollout and app-server events cannot establish
complete sets or measured zero. Aggregate sessions and calls by their
opaque identities, clipping established calls to the qualified session
and merge boundary. Keep residual time unknown when call coverage is
incomplete. Report estimate counts and possible excess with the shares.
Each enclosure can increase the denominator and lower displayed call
shares. For an aggregate use the sum of contributing inflation bounds
capped at the counted union as an excess ceiling. Clipping and overlap
can change the relative effect.

## Capture and privacy

Raw rollout recording is enabled only for supported versions, with no
existing rollout variable, and with a private 0700 guest directory
outside session, view, scratch, repository and returned mounts. The
guest reader opens regular files without following symlinks and rejects
multiply linked files. It reads incrementally with limits of 32 MiB,
256 KiB per record, 64 bundles and 16,000 records. Limits apply to
extraction. The CLI controls how much raw data it writes inside the
guest. Diagnostic I/O and the observer's polling and parsing add cost.

An invocation key travels on the existing interactive stdin before
the first RPC. Linux protects the observer's process memory and the key
stays out of the CLI environment. The observer authenticates bounded,
sequenced metadata frames on the existing stderr channel. The runner
removes authenticated frames from ordinary stderr and keeps the
app-server transcript. Frame authentication protects the timing channel
from ordinary CLI stderr and replay. Provider observations remain
best-effort measurements from the sandbox and CLI. Only allowlisted
timestamps, durations, status and opaque correlation aliases leave
the guest. The observer gives the final scan 250 ms and frame delivery
one second. Unfinished delivery or extraction marks call coverage
incomplete. The observer deletes its private directory before returning,
and hard sandbox removal discards it. Incremental timing already received
survives interruption.

## Shared exchange

This synthetic 12,000 ms enclosure has `A=12`, `B=16`, `U=28` and
`L=11972`. It contributes one measured unit and one estimate.
The model gets 1500 ms (12.5%) and unknown gets 10500 ms (87.5%).
The unanchored 25 ms MCP duration supplies partial execution evidence.
The failed sibling adds coverage only. Tool and other slices have
no measurement in this example.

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
      "clock": "execution_utc",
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

1. Run the agentcore gate locally in Dagger and record the full pushed
   Dagger gate on the exact delivery commit. The focused timing fixtures
   run inside the same test runtime.

   ```sh
   dagger api call test-runtime \
     with-directory --path /src --source . --exclude .git \
     with-workdir --path /src \
     with-exec --args=go,test,-count=1,-run,'^TestTiming',-v,./agent \
     combined-output
   ```

2. Release agentcore, pin it in Osmia, verify local export and mixed-version
   fleet transport, then verify Apiary ingestion and the panel queries.
   The shared exchange and fixtures establish the schema and source
   behavior with scripted data.
3. On Ilus local and Mac.belt sbx, record the guest and template identity,
   installed Codex version and resolved executable, observer and private
   storage availability, MCP route, clock, measured uncertainty and losses.
   Check any newly active placement the same way.
4. Follow a real merged Codex unit for each path through the callback,
   accepted fleet result where applicable, OTLP, ClickHouse and
   **Agent roles v2** and **Factory work v2**. Show usable session,
   model and tool time, coverage, estimate counts and excess limits, and
   shares and means. Check interruption, short-run rejection, grants and
   cleanup. Record only sanitized observations and aggregates.

The deployment and Grafana observations require the integrated release.

## Historical clock research

The probes at revision `19d5b0c` examined more direct process sources.
Linux task perf events distinguished exec, leader exit and final thread
exit on a guest kernel with suitable permissions. Default policies in
the VM and Dagger denied access in some configurations. The shipping
sbx observer uses ordinary child status. [Linux wait path](https://github.com/torvalds/linux/blob/v6.12/kernel/exit.c) · [Linux timerfd](https://github.com/torvalds/linux/blob/v6.12/fs/timerfd.c)

### Darwin clock research

The probe at historical revision `19d5b0c` evaluated the stored Mach exit
timestamp before reap, a launch bracket around successful `posix_spawn`,
and a UTC conversion using bracketed clock samples and calendar-change
notifications. A process creation timestamp can predate CLI exec. Pre-reap
access, UTC conversion and use under Seatbelt remain unverified. Dagger
can verify profile generation and launch wiring. It cannot exercise
macOS kernel enforcement. [XNU exit accounting](https://github.com/apple-oss-distributions/xnu/blob/xnu-11215.81.4/bsd/kern/kern_exit.c#L2045-L2058) · [XNU process information permissions](https://github.com/apple-oss-distributions/xnu/blob/xnu-11215.81.4/bsd/kern/proc_info.c#L3763-L3789) · [XNU calendar notification](https://github.com/apple-oss-distributions/xnu/blob/xnu-11215.81.4/osfmk/kern/host_notify.c) · [Mach absolute time](https://developer.apple.com/documentation/kernel/1462446-mach_absolute_time)
