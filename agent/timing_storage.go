package agent

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type timingStorage struct {
	path   string
	dir    *os.File
	parent *os.Root
}

func (s *timingStorage) close() error {
	_ = s.dir.Close()
	defer s.parent.Close()
	return s.parent.RemoveAll(filepath.Base(s.path))
}

func openTimingFile(dir *os.File, name string, directory bool) *os.File {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if directory {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Openat(int(dir.Fd()), name, flags, 0)
	if err != nil {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil ||
		(!directory && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1)) {
		_ = unix.Close(fd)
		return nil
	}
	return os.NewFile(uintptr(fd), name)
}

func (t *invocationTiming) startDirect(cmd *exec.Cmd) error {
	launch := time.Now().UTC()
	if err := cmd.Start(); err != nil {
		return err
	}
	t.observeDirect(cmd, launch)
	return nil
}

func (t *invocationTiming) observeDirect(cmd *exec.Cmd, launch time.Time) {
	t.report.Session.StartedAt = launch
	t.exit = observeProcessExit(cmd.Process.Pid)
}

func timingShellArgs(id, storage, bin string, args []string) []string {
	return append([]string{"-c", timingShell, "agentcore-timing", timingSupervisor, id, storage, bin}, args...)
}

// The optional supervisor runs on the agent's clock, inside any existing
// sandbox. Keep stdin, stdout, stderr and the process group attached to the CLI.
const timingShell = `
program=$1
clock=$2
rollout=$3
shift 3
if [ -n "$rollout" ] &&
   [ -z "${CODEX_ROLLOUT_TRACE_ROOT-}" ] &&
   IFS= read -r marker < "$rollout/marker" &&
   [ "$marker" = "$clock" ] &&
   [ -w "$rollout" ]; then
    export CODEX_ROLLOUT_TRACE_ROOT="$rollout"
fi
if /usr/bin/python3 -I -S -c 'import subprocess, time; time.time_ns()' >/dev/null 2>&1; then
    exec /usr/bin/python3 -I -S -c "$program" "$clock" "$@"
fi
exec "$@"
`

// The close-on-exec pipe distinguishes a failed exec from a CLI that exits
// without printing anything. The supervisor waits while the client drains
// output, so callbacks and descendant I/O do not determine the exit stamp.
const timingSupervisor = `
import errno
import os
import signal
import subprocess
import sys
import threading
import time

clock, cli = sys.argv[1], sys.argv[2:]

def stamp(kind, ms):
    try:
        os.write(2, f"\x1e{clock} {kind} {ms}\x1e".encode("ascii"))
    except OSError:
        pass

started = time.time_ns() // 1_000_000
try:
    child = subprocess.Popen(cli)
except OSError as error:
    if error.errno in (errno.EAGAIN, errno.EMFILE, errno.ENFILE, errno.ENOMEM):
        try:
            os.execvp(cli[0], cli)
        except OSError as direct_error:
            error = direct_error
    stamp("failed", 0)
    print(f"{cli[0]}: {error.strerror}", file=sys.stderr)
    sys.exit(127 if error.errno == errno.ENOENT else 126)

# Observe exit even if the sandbox client is slow to drain stderr.
writer = threading.Thread(target=stamp, args=("start", started))
try:
    writer.start()
except RuntimeError:
    writer = None
status = child.wait()
ended = time.time_ns() // 1_000_000
if writer is not None:
    writer.join()
stamp("end", ended)
if status < 0:
    sig = -status
    if sig not in (signal.SIGKILL, signal.SIGSTOP):
        signal.signal(sig, signal.SIG_DFL)
    os.kill(os.getpid(), sig)
    sys.exit(128 + sig)
sys.exit(status)
`

func (t *invocationTiming) readClock(stderr []byte) []byte {
	prefix := []byte("\x1e" + t.report.ID + " ")
	remaining := stderr[:0]
	for {
		start := bytes.Index(stderr, prefix)
		if start < 0 {
			return append(remaining, stderr...)
		}
		remaining = append(remaining, stderr[:start]...)
		record := stderr[start+len(prefix):]
		end := bytes.IndexByte(record, '\x1e')
		if end >= 0 && end <= 32 && t.observeMarker(string(record[:end])) {
			stderr = record[end+1:]
		} else {
			// The delimiter could be the start of the next valid marker.
			remaining = append(remaining, prefix...)
			stderr = record
		}
	}
}

func (t *invocationTiming) observeMarker(record string) bool {
	label, value, _ := strings.Cut(record, " ")
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return false
	}
	at := milliseconds(ms)
	switch {
	case label == "start" && !at.IsZero():
		t.report.Session.StartedAt = at
	case label == "end" && !at.IsZero():
		t.report.Session.EndedAt = at
	case label == "failed" && ms == 0:
		t.execFailed = true
	default:
		return false
	}
	return true
}
