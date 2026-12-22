package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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

// The wrapper keeps stdin attached to the foreground command. A forced
// sandbox removal can leave only the launch marker. The client clock cannot
// fill in the exit boundary in that case.
const sandboxTimingScript = `
clock=$AGENTCORE_TIMING_CLOCK
if [ -n "${AGENTCORE_TIMING_ROLLOUT-}" ] &&
   [ -z "${CODEX_ROLLOUT_TRACE_ROOT-}" ] &&
   IFS= read -r marker < "$AGENTCORE_TIMING_ROLLOUT/marker" &&
   [ "$marker" = "$AGENTCORE_TIMING_MARKER" ] &&
   [ -w "$AGENTCORE_TIMING_ROLLOUT" ]; then
    export CODEX_ROLLOUT_TRACE_ROOT="$AGENTCORE_TIMING_ROLLOUT"
fi
unset AGENTCORE_TIMING_ROLLOUT AGENTCORE_TIMING_MARKER AGENTCORE_TIMING_CLOCK
if ! command -v "$1" >/dev/null 2>&1; then
    exec "$@"
fi
stamp() {
    now=$(date +%s%3N 2>/dev/null)
    printf '\036%s %s %s\036' "$clock" "$1" "$now" >&2
}
stamp start
"$@"
status=$?
stamp end
exit "$status"
`

func sandboxInterval(stderr []byte, id string) (bool, TimingInterval, []byte) {
	var i TimingInterval
	var launched bool
	prefix := []byte("\x1e" + id + " ")
	for {
		start := bytes.Index(stderr, prefix)
		if start < 0 {
			break
		}
		begin := start + len(prefix)
		size := bytes.IndexByte(stderr[begin:], '\x1e')
		if size < 0 || size > 32 {
			break
		}
		end := begin + size
		label, value, _ := strings.Cut(string(stderr[begin:end]), " ")
		ms, _ := strconv.ParseInt(value, 10, 64)
		switch label {
		case "start":
			launched = true
			i.StartedAt = milliseconds(ms)
		case "end":
			i.EndedAt = milliseconds(ms)
		}
		stderr = append(stderr[:start], stderr[end+1:]...)
	}
	return launched, i, stderr
}
