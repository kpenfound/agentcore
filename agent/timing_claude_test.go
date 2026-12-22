package agent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kpenfound/agentcore/agent/agenttest"
)

func TestTimingClaudeLeavesExportPolicyToTheInvocation(t *testing.T) {
	for _, place := range []TimingPlacement{TimingHost, TimingConfinedHost, TimingSbx} {
		t.Run(string(place), func(t *testing.T) {
			// Simulate a remotely managed policy that only becomes effective
			// during the turn. The collector would hear nothing if Claude
			// routed the newly enabled export as instructed by that policy.
			bin := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then
    touch "$TASK_SESSION_DIR/unexpected-version-probe"
    exit 1
fi
if [ -n "${OTEL_EXPORTER_OTLP_LOGS_ENDPOINT-}${OTEL_EXPORTER_OTLP_HEADERS-}" ]; then exit 9; fi
if [ -n "${CLAUDE_CODE_ENHANCED_TELEMETRY_BETA-}" ] || [ "${CLAUDE_CODE_ENABLE_TELEMETRY-}" = 1 ]; then
    printf '%s\n' 'remote route with prompt capture' > "$TASK_SESSION_DIR/unexpected-export"
fi
[ "${OTEL_EXPORTER_OTLP_ENDPOINT-}" = "$EXPECTED_ROUTE" ] || exit 10
[ "${OTEL_LOG_USER_PROMPTS-}" = "$EXPECTED_CAPTURE" ] || exit 11
echo '{"type":"result","subtype":"success"}'
`)
			l := newConfinedLayout(t)
			req := l.turn()
			req.Env["TASK_SESSION_DIR"] = l.session
			req.Env["EXPECTED_ROUTE"], req.Env["EXPECTED_CAPTURE"] = "", ""
			r := Runner{ClaudeBin: bin, EnvironmentPrefix: "OTEL_"}
			switch place {
			case TimingConfinedHost:
				req.Profile.Confine = true
				r.Confiner = &fakeConfiner{}
			case TimingSbx:
				req.Profile.Sandbox = SandboxSbx
				r.SbxBin = fakeSbx(t)
			}
			req.OnTiming = func(report InvocationTiming) { t.Errorf("Claude produced a timing report: %+v", report) }
			for _, configured := range []bool{false, true} {
				if configured {
					req.Env["EXPECTED_ROUTE"] = "http://caller-configured.invalid"
					req.Env["EXPECTED_CAPTURE"] = "1"
					req.Env["OTEL_EXPORTER_OTLP_ENDPOINT"] = req.Env["EXPECTED_ROUTE"]
					req.Env["OTEL_LOG_USER_PROMPTS"] = req.Env["EXPECTED_CAPTURE"]
				}
				res, err := r.Run(t.Context(), grantAll(req))
				if err != nil || res == nil || res.IsError {
					t.Fatalf("Claude run = %+v, %v", res, err)
				}
			}
			for _, name := range []string{"unexpected-export", "unexpected-version-probe"} {
				if _, err := os.Stat(filepath.Join(l.session, name)); !os.IsNotExist(err) {
					t.Errorf("opt-in altered Claude execution (%s): %v", name, err)
				}
			}
			assertTimingStorageRemoved(t, l.session)
			if place == TimingSbx && slices.Contains(lines(t, filepath.Join(filepath.Dir(r.SbxBin), "sbx-calls.txt")), "policy allow") {
				t.Error("timing opened a sandbox port without a private export route")
			}
		})
	}
}
