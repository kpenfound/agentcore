# Execution clock and Claude privacy evidence

The timing prerequisite remains open. The Linux probes show that perf can
date an exec and the exits of individual threads under specific kernel
policies. macOS and real sbx guests still need measurements. Agentcore leaves
the session exit unset on every placement. Production Claude call timing
also remains unknown on every placement.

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
