package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kpenfound/agentcore/agent/agenttest"
)

func TestTimingClaudeReceivesPrivateAttemptsAndExecutionSpans(t *testing.T) {
	for _, placement := range []TimingPlacement{TimingHost, TimingSbx} {
		t.Run(string(placement), func(t *testing.T) {
			report, result := runClaudeTimingFixture(t, placement, "attempts")
			assertTimingSession(t, report, AgentClaude, placement, "2.1.353", TimingSucceeded)
			var durations []string
			ids := make(map[string]bool)
			for _, call := range report.Calls {
				if call.ID == "" || ids[call.ID] || !call.Interval.established() {
					t.Errorf("invalid observed call: %+v", call)
				}
				ids[call.ID] = true
				durations = append(durations, string(call.Kind)+":"+string(call.Outcome)+":"+call.Interval.EndedAt.Sub(call.Interval.StartedAt).String())
			}
			slices.Sort(durations)
			if want := []string{"mcp_tool:succeeded:7ms", "model_request:cancelled:4ms", "model_request:failed:2ms", "model_request:succeeded:5ms", "model_request:succeeded:6ms", "native_tool:succeeded:17ms", "unclassified_tool::3ms"}; !slices.Equal(durations, want) {
				t.Errorf("observed durations = %v, want %v", durations, want)
			}
			if len(report.LogicalRequests) != 1 || report.LogicalRequests[0].Interval.EndedAt.Sub(report.LogicalRequests[0].Interval.StartedAt) != 15*time.Millisecond ||
				report.ModelCoverage.Level != TimingPartial || report.ToolCoverage.Level != TimingPartial ||
				!slices.Contains(report.ModelCoverage.Reasons, TimingRetryInclusive) ||
				!slices.Contains(report.ModelCoverage.Reasons, TimingIncompleteSource) {
				t.Errorf("Claude observations: %+v", report)
			}
			data, err := json.Marshal(report)
			transcript, readErr := os.ReadFile(result.Transcript)
			if err != nil || readErr != nil || strings.Contains(string(data), "PRIVATE") || strings.Contains(string(transcript), "PRIVATE") {
				t.Errorf("raw telemetry leaked into report or transcript: %v, %v", err, readErr)
			}
		})
	}
}

func TestTimingClaudeCleanInteractionWithoutCallsRemainsUnknown(t *testing.T) {
	report, _ := runClaudeTimingFixture(t, TimingHost, "silent")
	assertTimingSession(t, report, AgentClaude, TimingHost, "2.1.353", TimingSucceeded)
	if len(report.Calls) != 0 || report.ModelCoverage.Level != TimingUnknown || report.ToolCoverage.Level != TimingUnknown {
		t.Fatalf("empty batch treated as proven zero: %+v", report)
	}
}

func runClaudeTimingFixture(t *testing.T, place TimingPlacement, mode string) (InvocationTiming, *Result) {
	t.Helper()
	dir := realTempDir(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then echo '2.1.353 (Claude Code)'; exit; fi
cat >/dev/null
if ! output=$(`+strconv.Quote(self)+` -test.run '^TestTimingClaudeExporterFixture$' 2>&1); then
    printf '%s\n' "$output" >&2
    exit 1
fi
echo '{"type":"result","subtype":"success","session_id":"same"}'
`)
	req := Request{
		Name: "claude-timing", Workspace: fakeWorkspace{dir: realTempDir(t)}, SessionDir: dir, Profile: Profile{Name: "builder"},
		Env: map[string]string{"TASK_SESSION_DIR": dir, "TIMING_CLAUDE_FIXTURE": mode},
	}
	// The fake sbx exec inherits the client's environment. Keep Dagger's
	// own OpenTelemetry settings on the test runner side of this boundary.
	r := Runner{ClaudeBin: bin, EnvironmentPrefix: "OTEL_"}
	if place == TimingSbx {
		req.Profile.Sandbox = SandboxSbx
		r.SbxBin = fakeSbx(t)
	}
	var report InvocationTiming
	req.OnTiming = func(v InvocationTiming) {
		report = v
		assertTimingStorageRemoved(t, dir)
	}
	result, err := r.Run(t.Context(), grantAll(req))
	if err != nil || result == nil || result.IsError {
		var stderr []byte
		if result != nil {
			stderr, _ = os.ReadFile(filepath.Join(dir, "stderr.log"))
		}
		t.Fatalf("Claude run = %+v, %v; stderr %s", result, err, stderr)
	}
	if place == TimingSbx {
		got := lines(t, filepath.Join(filepath.Dir(r.SbxBin), "sbx-calls.txt"))
		if want := []string{"create --no-progress", "policy allow", "policy rm", "rm --force"}; !slices.Equal(got, want) {
			t.Errorf("sandbox receiver access lifecycle = %v, want %v", got, want)
		}
	}
	port := strings.TrimSpace(strings.Join(lines(t, filepath.Join(dir, "receiver.txt")), ""))
	conn, err := net.DialTimeout("tcp4", port, time.Second)
	if err == nil {
		conn.Close()
		t.Error("Claude timing receiver is still listening after Run")
	}
	return report, result
}

// Run as the fake Claude CLI's OTLP exporter. The fixture uses the same
// per-signal endpoint and header variables as the documented exporter.
func TestTimingClaudeExporterFixture(t *testing.T) {
	mode := os.Getenv("TIMING_CLAUDE_FIXTURE")
	if mode == "" {
		return
	}
	for _, name := range []string{"OTEL_LOG_USER_PROMPTS", "OTEL_LOG_ASSISTANT_RESPONSES", "OTEL_LOG_TOOL_CONTENT", "OTEL_LOG_TOOL_DETAILS", "OTEL_LOG_RAW_API_BODIES"} {
		if os.Getenv(name) != "0" {
			t.Fatalf("%s content gate is enabled", name)
		}
	}
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" || os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL") != "http/json" {
		t.Fatal("missing private OTLP/HTTP endpoint")
	}
	// The sbx fake executes on this machine. Real sbx uses its proxy to
	// resolve the sandbox-only alias to the same loopback listener.
	endpoint = strings.Replace(endpoint, "host.docker.internal", "127.0.0.1", 1)
	address := strings.TrimPrefix(endpoint, "http://")
	if err := os.WriteFile(filepath.Join(os.Getenv("TASK_SESSION_DIR"), "receiver.txt"), []byte(address+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	header, token, _ := strings.Cut(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), "=")
	post := func(path, body, credential string, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+path, bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(header, credential)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("POST %s status = %d, want %d", path, resp.StatusCode, want)
		}
	}

	base := time.Now().Truncate(time.Millisecond)
	nano := func(ms int) int64 { return base.Add(time.Duration(ms) * time.Millisecond).UnixNano() }
	span := func(id, parent, kind string, start, end int, attrs string) string {
		return fmt.Sprintf(`{"traceId":"trace","spanId":%q,"parentSpanId":%q,"name":"claude_code.%s","startTimeUnixNano":"%d","endTimeUnixNano":"%d","attributes":[%s]}`,
			id, parent, kind, nano(start), nano(end), attrs)
	}
	attr := func(key, value string) string {
		return fmt.Sprintf(`{"key":%q,"value":{%s}}`, key, value)
	}
	attrString := func(key, value string) string {
		return attr(key, fmt.Sprintf(`"stringValue":%q`, value))
	}
	attrInt := func(key string, n int) string {
		return attr(key, fmt.Sprintf(`"intValue":"%d"`, n))
	}
	log := func(id, span, status string, sequence, end, duration int) string {
		attrs := []string{attrString("event.name", "api_request"), attrString("request_id", id), attrString("request_status", status),
			attrInt("event.sequence", sequence), attrInt("duration_ms", duration), attrString("error", "PRIVATE-ERROR")}
		return fmt.Sprintf(`{"traceId":"trace","spanId":%q,"timeUnixNano":"%d","body":{"stringValue":"PRIVATE-RESPONSE"},"attributes":[%s]}`,
			span, nano(end), strings.Join(attrs, ","))
	}
	spans := []string{span("interaction", "", "interaction", 0, 25, "")}
	if mode == "attempts" {
		spans = append(spans,
			span("main", "interaction", "llm_request", 1, 16, attrInt("attempt", 3)+","+attrString("request_id", "retry")),
			span("native", "interaction", "tool", 3, 24, attrString("tool_name", "Agent")),
			span("native-body", "native", "tool.execution", 7, 24, attr("success", `"boolValue":true`)),
			span("subagent", "native-body", "llm_request", 17, 23, attrInt("attempt", 1)+","+attr("success", `"boolValue":true`)),
			span("mcp", "native-body", "tool", 13, 24, attrString("tool_name", "mcp__PRIVATE__SERVER")),
			span("mcp-body", "mcp", "tool.execution", 16, 23, attr("success", `"boolValue":true`)),
			span("orphan-body", "missing-parent", "tool.execution", 14, 17, ""),
			span("refused", "interaction", "tool", 1, 12, attrString("tool_name", "Bash")),
			span("permission", "refused", "tool.blocked_on_user", 1, 12, attrString("decision", "reject")),
		)
		attempts := []string{
			log("failed", "main", "failed", 0, 5, 2),
			log("stopped", "main", "cancelled", 2, 10, 4),
			log("retry", "main", "", 3, 16, 5),
			strings.Replace(log("failed", "main", "failed", 4, 5, 3), "api_request", "api_error", 1),
		}
		body := `{"resourceLogs":[{"scopeLogs":[{"logRecords":[` + strings.Join(attempts, ",") + `]}]}]}`
		post("/v1/logs", body, "wrong", http.StatusNotFound)
		post("/v1/logs", body, token, http.StatusOK)
		post("/v1/logs", body, token, http.StatusOK)
		post("/v1/logs", `{"malformed"`, token, http.StatusBadRequest)
	}
	body := `{"resourceSpans":[{"scopeSpans":[{"spans":[` + strings.Join(spans, ",") + `]}]}]}`
	// The fabricated events have a 25 ms execution window inside the
	// launched fake's lifetime, including on a quiet machine.
	if left := time.Until(base.Add(25 * time.Millisecond)); left > 0 {
		time.Sleep(left)
	}
	post("/v1/traces", body, token, http.StatusOK)
	post("/v1/traces", body, token, http.StatusOK)
}
