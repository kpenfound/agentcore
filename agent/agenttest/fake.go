// Package agenttest supplies offline executables for runner and caller
// contract tests: agents, the container engine, the Docker Sandboxes CLI and
// a host MCP server.
package agenttest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Docker writes a fake container engine. It answers `network`, `rm`, `image`
// and `build`, and runs what `run` is given on this machine, recording its
// arguments and environment in the directory sessionVariable names. A `run`
// with --entrypoint is the look an agent.NewContainer session takes into its
// image before any turn: its arguments are recorded in docker-probe.txt
// beside the script, and it prints image-vcs.txt from there, the VCS
// executables the image is to have ("f <path>" or "d <path>" a line; none
// without the file), or fails when a file named fail-probe is there.
//
// Every subcommand but `run` and the probe is answered without consulting a
// real Docker: `network` always reports the one fixed gateway address, and
// `rm` always succeeds, whatever arguments they were given. A test that
// needs those to fail, or that needs the gateway address to vary, must use
// its own script instead. `run` itself is the one call this fake does not
// fake: it execs the command the caller gave it for real, after recording
// the arguments and environment it was started with.
func Docker(t *testing.T, image, sessionVariable string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
set -e
here="$(dirname "$0")"
for arg in "$@"; do
  if [ "$arg" = --entrypoint ]; then
    printf '%s\n' "$@" > "$here/docker-probe.txt"
    if [ -f "$here/fail-probe" ]; then
      echo "Unable to find image locally" >&2
      exit 125
    fi
    [ ! -f "$here/image-vcs.txt" ] || cat "$here/image-vcs.txt"
    exit 0
  fi
done
case "$1" in
network)
  echo 172.17.0.1
  exit 0
  ;;
rm)
  echo "$@" >> "$here/docker-rm.txt"
  exit 0
  ;;
image)
  tag="$5"
  echo "$tag" >> "$here/docker-inspect.txt"
  [ -f "$here/images.txt" ] && grep -qx "$tag" "$here/images.txt"
  exit $?
  ;;
build)
  printf '%s\n' "$@" > "$here/docker-build.txt"
  tag=""
  while [ $# -gt 0 ]; do
    case "$1" in
    --tag) tag="$2"; shift 2 ;;
    --file) cp "$2" "$here/Dockerfile.built"; shift 2 ;;
    *) shift ;;
    esac
  done
  echo "#1 [internal] load build definition"
  if [ -f "$here/fail-build" ]; then
    echo "ERROR: process \"/bin/sh -c false\" did not complete successfully: exit code: 1" >&2
    exit 1
  fi
  echo "$tag" >> "$here/images.txt"
  exit 0
  ;;
esac
printf '%s\n' "$@" > "$SESSION_DIRECTORY/docker-args.txt"
env > "$SESSION_DIRECTORY/docker-env.txt"
while [ $# -gt 0 ]; do
  case "$1" in
  --cidfile) echo "abc123" > "$2"; shift 2 ;;
  ` + image + `) shift; break ;;
  *) shift ;;
  esac
done
exec "$@"
`
	if err := os.WriteFile(p, []byte(strings.ReplaceAll(script, "SESSION_DIRECTORY", sessionVariable)), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// MCPServer writes a fake host MCP server: it records its environment, PID
// and arguments beside sessionVariable names, prints one fixed listening
// address and then idles. It always starts and never reports a port already
// in use or any other startup failure; a test of that behaviour must use a
// script of its own.
func MCPServer(t *testing.T, sessionVariable string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mcp-server")
	script := `#!/bin/sh
env > "$SESSION_DIRECTORY/server-env.txt"
echo $$ > "$SESSION_DIRECTORY/server-pid.txt"
printf '%s\n' "$@" > "$SESSION_DIRECTORY/server-args.txt"
echo "listening on 127.0.0.1:45678"
exec sleep 60
`
	if err := os.WriteFile(p, []byte(strings.ReplaceAll(script, "SESSION_DIRECTORY", sessionVariable)), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Sbx writes a fake Docker Sandboxes CLI. `create` records its arguments in
// sbx-create.txt beside the script and fails when a file named fail-create
// is there, fails as sbx's start does after it has made the sandbox (a bare
// HTTP 500) when one named fail-start is, refuses a flag other than
// --no-progress, --name, --skills, --template, --cpus and --memory the way sbx refuses an
// unknown one, and fails the way sbx does when its primary workspace, the
// first one, is read-only, is not a directory, or has a parent at or inside
// a read-only workspace, where sbx's start writes the agent's instructions; `exec --interactive`, the session's command, records its
// arguments and the client's environment in the directory sessionVariable
// names (sbx-exec-args.txt, sbx-exec-env.txt) and runs the command after the
// sandbox name on this machine; `exec --workdir`, a probe the runner runs
// before the session's command, appends its arguments to sbx-probe.txt
// beside the script and runs its command the same way; `exec <name> dagger
// version` appends its arguments to sbx-dagger-probe.txt beside the script,
// one call per line, and prints dagger-version-output as-is if present, or
// formats the release in dagger-version. It fails as a missing CLI when
// neither file exists; any other `exec`, a
// setup command, is appended to sbx-setup.txt beside the script, one
// argument per line, runs nothing and fails when a file named fail-setup
// is there; `policy` appends its arguments to sbx-policy.txt beside the
// script, one call per line, and fails when a file named fail-policy is
// there, `policy rm` also when one named fail-policy-rm is; `rm` records
// its arguments in sbx-rm.txt beside the script; `version` prints one, and
// fails when a file named fail-version is there; `ls`, which needs the
// daemon to answer, appends its arguments to sbx-ls.txt beside the script
// (never to sbx-calls.txt), lists no sandboxes, fails the way a stopped
// daemon does when a file named fail-ls is there and never answers when one
// named hang-ls is. A file named hang-create makes `create` record its
// arguments and then wait until it is killed, the way a create that never
// finishes does, and one named rate-limit-create makes it fail the way sbx
// does when the registry refuses its kit for the pull rate limit (HTTP 429,
// toomanyrequests). `exec --interactive` also appends its arguments to
// sbx-exec.txt beside the script, one call per line, and a file named
// fail-exec there makes the next one fail the way sbx does for a sandbox it
// no longer has, without running the command, and is then removed. Every
// call but `exec`, `version` and `ls` also appends
// its first two arguments to sbx-calls.txt beside the script, in the order
// they ran.
// reject-exec-shell and reject-exec-python simulate missing guest executables.
//
// `rm` and `policy` beside `policy rm` always succeed unless their marker
// file is there: the fake does not check that a name passed to `rm` or a
// rule passed to `policy` matches a sandbox or rule that actually exists.
// A test of that check must read the recorded arguments itself.
func Sbx(t *testing.T, sessionVariable string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sbx")
	script := `#!/bin/sh
set -e
here="$(dirname "$0")"
guest_exec() {
  if [ "$1" = /usr/bin/python3 ] && [ -f "$here/reject-exec-python" ]; then
    echo "guest cannot execute /usr/bin/python3" >&2
    exit 127
  fi
  if [ "$1" = /bin/sh ] && [ -f "$here/reject-exec-shell" ]; then
    echo "guest cannot execute /bin/sh" >&2
    exit 127
  fi
  exec "$@"
}
case "$1" in
create|policy|rm) echo "$1 $2" >> "$here/sbx-calls.txt" ;;
esac
case "$1" in
version)
  if [ -f "$here/fail-version" ]; then
    echo "Cannot connect to the sandbox daemon. Is it running?" >&2
    exit 1
  fi
  echo "sbx version 0.42.0"
  exit 0
  ;;
ls)
  echo "$*" >> "$here/sbx-ls.txt"
  if [ -f "$here/hang-ls" ]; then
    exec sleep 600
  fi
  if [ -f "$here/fail-ls" ]; then
    echo "Cannot connect to the sandbox daemon. Is it running?" >&2
    exit 1
  fi
  echo "No sandboxes found"
  exit 0
  ;;
create)
  printf '%s\n' "$@" > "$here/sbx-create.txt"
  if [ -f "$here/hang-create" ]; then
    exec sleep 600
  fi
  if [ -f "$here/fail-create" ]; then
    echo "Error: sandbox name must not contain underscores" >&2
    exit 1
  fi
  if [ -f "$here/rate-limit-create" ]; then
    echo "error: resolve kits: kit \"docker.io/sbx/claude:latest\": fetch manifest: response status code 429: toomanyrequests: You have reached your pull rate limit" >&2
    exit 1
  fi
  if [ -f "$here/fail-start" ]; then
    echo "error: request failed: 500 Internal Server Error: failed to run sandbox container" >&2
    exit 1
  fi
  shift
  while [ $# -gt 0 ]; do
    case "$1" in
    --no-progress) shift ;;
    --name|--skills|--template|--cpus|--memory) shift 2 ;;
    -*)
      echo "Error: unknown flag: $1" >&2
      exit 1
      ;;
    *) shift; break ;;
    esac
  done
  [ $# -gt 0 ] || exit 0
  case "$1" in
  *:ro)
    echo "error: primary workspace must be read/write (remove ':ro' or ':readonly')" >&2
    exit 1
    ;;
  esac
  if [ ! -d "$1" ]; then
    echo "error: workspace $1 is not a directory" >&2
    exit 1
  fi
  parent="$(dirname "$1")"
  for w in "$@"; do
    case "$w" in
    *:ro)
      case "$parent/" in
      "${w%:ro}"/*)
        echo "error: request failed: 500 Internal Server Error: failed to run sandbox container" >&2
        exit 1
        ;;
      esac
      ;;
    esac
  done
  exit 0
  ;;
policy)
  echo "$*" >> "$here/sbx-policy.txt"
  if [ -f "$here/fail-policy" ]; then
    echo "error: allow network rule: sandbox not found" >&2
    exit 1
  fi
  if [ "$2" = rm ] && [ -f "$here/fail-policy-rm" ]; then
    echo "error: remove network rule: policy store is locked" >&2
    exit 1
  fi
  exit 0
  ;;
rm)
  printf '%s\n' "$@" >> "$here/sbx-rm.txt"
  exit 0
  ;;
exec)
  if [ "$2" = "--workdir" ]; then
    printf '%s\n' "$@" >> "$here/sbx-probe.txt"
    shift
    while [ $# -gt 0 ]; do
      case "$1" in
      --env|--workdir) shift 2 ;;
      --interactive) shift ;;
      *) shift; break ;;
      esac
    done
    guest_exec "$@"
  fi
  if [ "$3" = dagger ] && [ "$4" = version ]; then
    echo "$*" >> "$here/sbx-dagger-probe.txt"
    if [ -f "$here/dagger-version-output" ]; then
      cat "$here/dagger-version-output"
      exit 0
    fi
    if [ ! -f "$here/dagger-version" ]; then
      echo "sh: 1: dagger: not found" >&2
      exit 127
    fi
    echo "dagger $(cat "$here/dagger-version") (registry.dagger.io/engine) linux/amd64"
    exit 0
  fi
  if [ "$2" != "--interactive" ]; then
    printf '%s\n' "$@" >> "$here/sbx-setup.txt"
    if [ -f "$here/fail-setup" ]; then
      echo "curl: (6) Could not resolve host: dl.dagger.io" >&2
      exit 1
    fi
    exit 0
  fi
  echo "$*" >> "$here/sbx-exec.txt"
  if [ -f "$here/fail-exec" ]; then
    rm -f "$here/fail-exec"
    echo "error: sandbox not found" >&2
    exit 1
  fi
  printf '%s\n' "$@" > "$SESSION_DIRECTORY/sbx-exec-args.txt"
  env > "$SESSION_DIRECTORY/sbx-exec-env.txt"
  shift
  while [ $# -gt 0 ]; do
    case "$1" in
    --interactive) shift ;;
    --env|--workdir) shift 2 ;;
    *) shift; break ;;
    esac
  done
  guest_exec "$@"
  ;;
esac
echo "sbx: unknown command $1" >&2
exit 1
`
	if err := os.WriteFile(p, []byte(strings.ReplaceAll(script, "SESSION_DIRECTORY", sessionVariable)), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Script writes a fake executable under the test's temporary directory.
func Script(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -e\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// OpenCodeNoCustomTools is what a fake opencode prints for the search for
// custom tools a held opencode turn runs first, the command it is started
// with BUN_BE_BUN=1 for: the search ran and found nothing to load.
const OpenCodeNoCustomTools = `{"probe":"agentcore-opencode-custom-tools/1","roots":["/.opencode"],"tools":[],"errors":[]}`
