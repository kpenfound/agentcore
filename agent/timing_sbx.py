import base64
import ctypes
import errno
import hashlib
import hmac
import itertools
import json
import os
import queue
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import threading
import time

MS = 1_000_000
NS = 1_000_000_000
LINE_LIMIT = 256 << 10
BYTE_LIMIT = 32 << 20
RECORD_LIMIT = 16000
OPEN_FLAGS = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC
EVENT_TYPES = {
    "rollout_started", "codex_turn_started", "codex_turn_ended",
    "inference_started", "inference_completed", "inference_failed", "inference_cancelled",
    "compaction_request_started", "compaction_request_completed", "compaction_request_failed",
    "tool_call_started", "tool_call_runtime_started", "tool_call_runtime_ended",
    "mcp_tool_call_correlation_assigned",
}
STATUSES = {"completed", "success", "failed", "cancelled", "canceled", "interrupted", "declined", "aborted"}


def private_process():
    # Linux PR_SET_DUMPABLE. Keep the frame key out of the child environment,
    # argv, core dumps and the supervisor's same-uid procfs interfaces.
    return sys.platform == "linux" and ctypes.CDLL(None).prctl(4, 0, 0, 0, 0) == 0


class Timespec(ctypes.Structure):
    _fields_ = [("seconds", ctypes.c_long), ("nanoseconds", ctypes.c_long)]


class TimerSpec(ctypes.Structure):
    _fields_ = [("interval", Timespec), ("value", Timespec)]


class ExecutionClock:
    def __init__(self):
        self.fd = -1
        self.offset = None
        self.valid = False
        self.resolution = MS
        if ctypes.sizeof(ctypes.c_long) != 8:
            return
        try:
            realtime = time.clock_getres(time.CLOCK_REALTIME)
            monotonic = time.clock_getres(time.CLOCK_MONOTONIC)
            self.resolution = max(1, int(max(realtime, monotonic) * NS + 1))
            libc = ctypes.CDLL(None)
            self.fd = libc.timerfd_create(time.CLOCK_REALTIME, os.O_NONBLOCK | os.O_CLOEXEC)
            # TFD_TIMER_ABSTIME | TFD_TIMER_CANCEL_ON_SET.
            timer = TimerSpec(Timespec(0, 0), Timespec(time.time_ns() // NS + 86400, 0))
            self.valid = self.resolution <= MS and libc.timerfd_settime(self.fd, 3, ctypes.byref(timer), None) == 0
        except (AttributeError, OSError):
            pass

    def sample(self):
        before = time.monotonic_ns()
        wall = time.time_ns()
        after = time.monotonic_ns()
        low = wall - after - 2 * self.resolution
        high = wall - before + 2 * self.resolution
        if self.offset is not None:
            low = max(low, self.offset[0])
            high = min(high, self.offset[1])
        self.offset = low, high
        if low > high:
            self.valid = False
        return wall

    def bracket(self, lower, upper):
        # No translation from monotonic to Unix time is used for the edges.
        # Widen the realtime readings for clock resolution before rounding.
        return [
            (lower - self.resolution) // MS if lower else 0,
            (upper + self.resolution + MS - 1) // MS if upper else 0,
        ]

    def verified(self):
        if not self.valid:
            return False
        try:
            os.read(self.fd, 8)
        except BlockingIOError:
            return True
        except OSError:
            pass
        return False

    def close(self):
        if self.fd >= 0:
            os.close(self.fd)


class Frames:
    def __init__(self, key, invocation):
        self.key = key
        self.invocation = invocation
        self.queue = queue.Queue(maxsize=RECORD_LIMIT + 8)
        self.sender = threading.Thread(target=self.write, daemon=True)
        self.sender.start()

    def send(self, kind, **fields):
        self.queue.put_nowait(dict(kind=kind, **fields))

    def alias(self, value):
        if not isinstance(value, str) or not value or len(value) > 256:
            return ""
        return hmac.digest(self.key, b"alias\0" + value.encode("utf-8", "surrogatepass"), "sha256")[:16].hex()

    def write(self):
        session_seq = rollout_seq = 0
        while True:
            message = self.queue.get()
            if message is None:
                return
            if message["kind"] in ("event", "loss", "done"):
                rollout_seq += 1
                message["seq"] = rollout_seq
            else:
                session_seq += 1
                message["seq"] = session_seq
            if not self.write_frame(message):
                return

    def write_frame(self, message):
        raw = json.dumps(message, separators=(",", ":")).encode()
        encoded = base64.urlsafe_b64encode(raw).rstrip(b"=")
        signature = hmac.digest(self.key, encoded, "sha256").hex().encode()
        frame = b"\x1eagentcore-timing:" + signature + b"." + encoded + b"\n"
        try:
            return len(frame) <= 4096 and os.write(2, frame) == len(frame)
        except OSError:
            return False

    def close(self):
        self.queue.put_nowait(None)
        self.sender.join(timeout=1)


def timing_dir(mounts):
    parent = "/tmp"
    if os.path.realpath(parent) != parent:
        return None
    mode = os.stat(parent).st_mode
    if mode & 0o022 and not mode & stat.S_ISVTX:
        return None
    mounts = [os.path.realpath(mount) for mount in mounts]
    if any(os.path.commonpath((parent, mount)) == mount for mount in mounts):
        return None
    root = tempfile.mkdtemp(prefix=".agentcore-codex-", dir=parent)
    if any(os.path.commonpath((root, mount)) in (root, mount) for mount in mounts):
        shutil.rmtree(root)
        return None
    info = os.stat(root, follow_symlinks=False)
    if not stat.S_ISDIR(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o700 or info.st_uid != os.geteuid():
        shutil.rmtree(root)
        return None
    return root


def signed_int(value):
    return value if type(value) is int and -(1 << 63) <= value < (1 << 63) else 0


def enum(value, allowed):
    return value if isinstance(value, str) and value in allowed else ""


def object_at(obj, key):
    value = obj.get(key)
    return value if isinstance(value, dict) else {}


class Rollout:
    def __init__(self, root, frames):
        self.frames = frames
        self.root = os.open(root, OPEN_FLAGS | os.O_DIRECTORY)
        self.offsets = {}
        self.budget = BYTE_LIMIT
        self.records = 0
        self.loss = False
        self.stop = threading.Event()
        self.abandon = threading.Event()

    def watch(self):
        try:
            while True:
                final = self.stop.is_set()
                self.scan(final)
                if final or self.budget <= 0 or self.records >= RECORD_LIMIT:
                    break
                self.stop.wait(0.025)
        except (OSError, ValueError, RecursionError):
            self.loss = True
        finally:
            os.close(self.root)
        if self.loss or self.budget <= 0 or self.records >= RECORD_LIMIT:
            self.frames.send("loss")

    def scan(self, final):
        with os.scandir(self.root) as entries:
            for i, entry in enumerate(itertools.islice(entries, 65)):
                if self.abandon.is_set():
                    break
                if i == 64:
                    self.loss = True
                    break
                if not entry.name.startswith("trace-"):
                    continue
                try:
                    bundle = os.open(entry.name, OPEN_FLAGS | os.O_DIRECTORY, dir_fd=self.root)
                except OSError:
                    self.loss = True
                    continue
                try:
                    self.read_trace(bundle, entry.name, final)
                finally:
                    os.close(bundle)
                if self.budget <= 0 or self.records >= RECORD_LIMIT:
                    break

    def open_file(self, base, name):
        fd = os.open(name, OPEN_FLAGS, dir_fd=base)
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.geteuid():
            os.close(fd)
            raise ValueError("unsafe trace file")
        return os.fdopen(fd, "rb"), (info.st_dev, info.st_ino)

    def read_trace(self, bundle, name, final):
        try:
            log, identity = self.open_file(bundle, "trace.jsonl")
        except FileNotFoundError:
            self.loss |= final
            return
        except (OSError, ValueError):
            self.loss = True
            return
        with log:
            prior, offset, discard = self.offsets.get(name, (identity, 0, False))
            if prior != identity or offset > os.fstat(log.fileno()).st_size:
                self.loss = True
                return
            log.seek(offset)
            while self.budget and self.records < RECORD_LIMIT and not self.abandon.is_set():
                limit = min(LINE_LIMIT, self.budget)
                line = log.readline(limit)
                if not line:
                    break
                self.budget -= len(line)
                if not line.endswith(b"\n") and len(line) < limit and not final:
                    break
                offset += len(line)
                if discard or not line.endswith(b"\n"):
                    discard = not line.endswith(b"\n")
                    self.loss = True
                    continue
                self.records += 1
                try:
                    self.event(bundle, name, json.loads(line))
                except (ValueError, TypeError, AttributeError, RecursionError):
                    self.loss = True
            self.offsets[name] = identity, offset, discard

    def event(self, bundle, name, event):
        payload = object_at(event, "payload")
        kind = enum(payload.get("type"), EVENT_TYPES)
        clean = {
            "schema_version": signed_int(event.get("schema_version")),
            "seq": signed_int(event.get("seq")),
            "wall_time_unix_ms": signed_int(event.get("wall_time_unix_ms")),
            "rollout_id": self.frames.alias(event.get("rollout_id")),
        }
        # Keep sequence-only events so that filtering payloads cannot mask gaps.
        out = {"type": kind}
        if kind:
            for field in ("thread_id", "codex_turn_id"):
                clean[field] = self.frames.alias(event.get(field))
            for field in ("root_thread_id", "thread_id", "codex_turn_id", "inference_call_id",
                          "compaction_request_id", "tool_call_id", "model_visible_call_id",
                          "code_mode_runtime_tool_id", "mcp_call_id"):
                out[field] = self.frames.alias(payload.get(field))
            out["status"] = enum(payload.get("status"), STATUSES)
            out["kind"] = {"type": enum(object_at(payload, "kind").get("type"), {"mcp"})}
            if kind == "mcp_tool_call_correlation_assigned":
                out["bridge"] = bridge_alias(self.frames.invocation, payload.get("mcp_call_id"))
        clean["payload"] = out
        frame = {"event": clean, "bundle": self.frames.alias(name)}
        if kind in ("tool_call_runtime_started", "tool_call_runtime_ended"):
            runtime = self.runtime(bundle, payload)
            if runtime is not None:
                out["runtime_payload"] = {"raw_payload_id": self.frames.alias(object_at(payload, "runtime_payload").get("raw_payload_id"))}
                frame["runtime"] = runtime
        self.frames.send("event", **frame)

    def runtime(self, bundle, event):
        ref = object_at(event, "runtime_payload")
        refid = ref.get("raw_payload_id")
        if not isinstance(refid, str) or not refid.startswith("raw_payload:") or len(refid) > 32:
            return None
        number = refid.removeprefix("raw_payload:")
        if not number.isascii() or not number.isdecimal() or number.startswith("0"):
            return None
        name = number + ".json"
        if ref.get("path") != "payloads/" + name or object_at(ref, "kind").get("type") != "tool_runtime_event":
            return None
        try:
            payloads = os.open("payloads", OPEN_FLAGS | os.O_DIRECTORY, dir_fd=bundle)
            try:
                raw, _ = self.open_file(payloads, name)
                with raw:
                    limit = min(self.budget, LINE_LIMIT)
                    data = raw.read(limit)
                    self.budget -= len(data)
                    if len(data) == limit:
                        return None
                    p = json.loads(data)
            finally:
                os.close(payloads)
        except (OSError, ValueError, RecursionError):
            return None
        if not isinstance(p, dict) or not p.get("call_id") or p.get("call_id") != event.get("tool_call_id"):
            return None
        d = p.get("duration")
        return {
            "call_id": self.frames.alias(p.get("call_id")),
            "turn_id": self.frames.alias(p.get("turn_id")),
            "source": enum(p.get("source"), {"agent", "unified_exec_startup", "unified_exec_interaction"}),
            "process_id": "present" if p.get("process_id") else "",
            "status": enum(p.get("status"), STATUSES),
            "started_at_ms": signed_int(p.get("started_at_ms")),
            "completed_at_ms": signed_int(p.get("completed_at_ms")),
            "invocation": {} if isinstance(p.get("invocation"), dict) else None,
            "sender_thread_id": "present" if p.get("sender_thread_id") else "",
            "auto_approved": p.get("auto_approved") if type(p.get("auto_approved")) is bool else None,
            "success": p.get("success") if type(p.get("success")) is bool else None,
            "duration": {"secs": d["secs"], "nanos": d["nanos"]} if valid_duration(d) else None,
        }


def valid_duration(d):
    return isinstance(d, dict) and type(d.get("secs")) is int and type(d.get("nanos")) is int and \
        0 <= d["secs"] <= (1 << 63) // NS and 0 <= d["nanos"] < NS


def bridge_alias(invocation, value):
    # Codex uses opaque IDs. Bound and hash the matching value on both sides.
    if not isinstance(value, str) or not value or len(value) > 256 or any(not 0x20 <= ord(c) <= 0x7e for c in value):
        return ""
    return hashlib.sha256(b"codex-mcp\0" + invocation.encode() + b"\0" + value.encode()).hexdigest()[:32]


def executable_identity(command):
    path = shutil.which(command)
    if path is None:
        return None
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NONBLOCK | os.O_CLOEXEC)
        with os.fdopen(fd, "rb") as executable:
            info = os.fstat(fd)
            if stat.S_ISREG(info.st_mode) and executable.read(4) == b"\x7fELF":
                return info.st_dev, info.st_ino
    except OSError:
        pass
    return None


def running_cli(pid, expected):
    try:
        with open("/proc/%d/status" % pid, "rb") as status:
            fields = dict(line.rstrip().split(b":", 1) for line in status if b":" in line)
        if fields[b"TracerPid"].strip() != b"0" or fields[b"State"].strip()[:1] in (b"T", b"t"):
            return False, True
        info = os.stat("/proc/%d/exe" % pid)
        matches = (info.st_dev, info.st_ino) == expected
        return matches, not matches
    except (OSError, KeyError):
        return False, False


def supervise(argv, env, frames, clock):
    expected = executable_identity(argv[0])
    before = clock.sample()
    try:
        child = subprocess.Popen(argv, env=env)
    except OSError as err:
        frames.send("not_run")
        return 127 if err.errno == errno.ENOENT else 126

    confirmed, ambiguous = running_cli(child.pid, expected) if expected else (False, False)
    if confirmed:
        frames.send("start", bounds=clock.bracket(before, clock.sample()))
    else:
        frames.send("session_unknown", reason="source_unavailable")
    last_running = 0
    while True:
        before_wait = clock.sample()
        # This is the only waiter. WEXITED reports a waitable terminal state
        # of the direct child, including Linux's multithreaded exit semantics.
        try:
            status = os.waitid(os.P_PID, child.pid, os.WEXITED | os.WSTOPPED | os.WCONTINUED | os.WNOHANG | os.WNOWAIT)
        except OSError:
            frames.send("session_unknown", reason="source_unavailable")
            return child.wait()
        if status is not None:
            if status.si_code in (os.CLD_EXITED, os.CLD_KILLED, os.CLD_DUMPED):
                break
            ambiguous = True
        elif confirmed and not ambiguous:
            alive, uncertain = running_cli(child.pid, expected)
            ambiguous |= uncertain
            if alive:
                last_running = before_wait
        time.sleep(0.001)
    after_wait = clock.sample()
    if confirmed:
        frames.send("exit", bounds=clock.bracket(last_running if not ambiguous else 0, after_wait))
    if clock.verified():
        frames.send("clock")
    else:
        frames.send("session_unknown", reason="clock_unverified")
    return child.wait()


def run():
    invocation, version, mount_arg, *argv = sys.argv[2:]
    # Read exactly the preamble so the child inherits untouched RPC stdin.
    preamble = bytearray()
    while len(preamble) < 65:
        data = os.read(0, 65 - len(preamble))
        if not data:
            return 126
        preamble.extend(data)
    try:
        key = bytes.fromhex(preamble.decode().strip())
    except ValueError:
        return 126
    if len(key) != 32:
        return 126
    # Python can coerce LC_CTYPE during startup. Preserve the actual exec
    # environment inherited from sbx, including the caller's locale.
    try:
        with open("/proc/self/environ", "rb") as inherited:
            env = dict(part.split(b"=", 1) for part in inherited.read().split(b"\0") if b"=" in part)
    except OSError:
        os.execvpe(argv[0], argv, os.environb)
    if not private_process():
        os.execvpe(argv[0], argv, env)
    try:
        frames = Frames(key, invocation)
        clock = ExecutionClock()
    except (OSError, RuntimeError):
        os.execvpe(argv[0], argv, env)
    root = None
    recorder = worker = None
    if version and b"CODEX_ROLLOUT_TRACE_ROOT" not in env:
        try:
            root = timing_dir(json.loads(mount_arg))
        except (OSError, ValueError):
            pass
        if root is not None:
            try:
                recorder = Rollout(root, frames)
                watcher = threading.Thread(target=recorder.watch, daemon=True)
                watcher.start()
                worker = watcher
                env[b"CODEX_ROLLOUT_TRACE_ROOT"] = os.fsencode(root)
            except (OSError, RuntimeError):
                if recorder is not None:
                    os.close(recorder.root)
                frames.send("loss")
    try:
        code = supervise(argv, env, frames, clock)
        # Send the actual wait status before optional finalization, without
        # queuing behind rollout frames. Each frame is a single pipe write.
        frames.write_frame(dict(kind="terminal", seq=1, status=code))
    finally:
        clock.close()
        complete = True
        if worker is not None:
            recorder.stop.set()
            worker.join(timeout=0.25)
            if worker.is_alive():
                complete = False
                recorder.abandon.set()
        if root is not None:
            try:
                shutil.rmtree(root)
            except (OSError, RecursionError):
                frames.send("loss")
        frames.send("done" if complete else "loss")
        frames.close()
    if code < 0:
        sig = -code
        if sig != signal.SIGKILL and sig != signal.SIGSTOP:
            signal.signal(sig, signal.SIG_DFL)
        os.kill(os.getpid(), sig)
        return 128 + sig
    return code


if __name__ == "__main__":
    if sys.argv[1] == "probe":
        if private_process() and os.access("/proc/self/environ", os.R_OK) and \
                hasattr(os, "waitid") and sys.version_info >= (3, 9):
            print(sys.argv[2])
    else:
        sys.exit(run())
