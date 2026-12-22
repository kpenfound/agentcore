package agent

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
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
			assertTimingSession(t, report, AgentClaude, placement, "2.1.353", TimingSucceeded, true, false)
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
	assertTimingSession(t, report, AgentClaude, TimingHost, "2.1.353", TimingSucceeded, true, false)
	if len(report.Calls) != 0 || report.ModelCoverage.Level != TimingUnknown || report.ToolCoverage.Level != TimingUnknown {
		t.Fatalf("empty batch treated as proven zero: %+v", report)
	}
}

func TestTimingClaudeExhaustionStaysOutsideIndividualAttempts(t *testing.T) {
	report, _ := runClaudeTimingFixture(t, TimingHost, "exhaustion")
	var measured []time.Duration
	for _, call := range report.Calls {
		if call.Kind != TimingModel || !call.Interval.established() {
			t.Fatalf("unexpected call: %+v", call)
		}
		measured = append(measured, call.Interval.EndedAt.Sub(call.Interval.StartedAt))
	}
	slices.Sort(measured)
	if want := []time.Duration{2 * time.Millisecond, 3 * time.Millisecond}; !slices.Equal(measured, want) {
		t.Errorf("observed tries = %v, want %v", measured, want)
	}
	var intervals []time.Duration
	var durations []int64
	for _, call := range report.LogicalRequests {
		if call.Interval.established() {
			intervals = append(intervals, call.Interval.EndedAt.Sub(call.Interval.StartedAt))
		} else if call.ReportedDurationMS != nil {
			durations = append(durations, *call.ReportedDurationMS)
		}
	}
	slices.Sort(intervals)
	if want := []time.Duration{12 * time.Millisecond, 15 * time.Millisecond}; !slices.Equal(intervals, want) ||
		!slices.Equal(durations, []int64{4, 5}) || report.ModelCoverage.Level != TimingPartial || report.ToolCoverage.Level != TimingUnknown {
		t.Errorf("logical timing = %+v, want span intervals %v and two terminal durations", report, want)
	}
}

func TestTimingClaudeLeavesExportPolicyToTheInvocation(t *testing.T) {
	for _, place := range []TimingPlacement{TimingHost, TimingConfinedHost, TimingSbx} {
		t.Run(string(place), func(t *testing.T) {
			// Simulate a remotely managed policy that only becomes effective
			// during the turn. The collector would hear nothing if Claude
			// routed the newly enabled export as instructed by that policy.
			bin := agenttest.Script(t, "claude", `
if [ "$1" = --version ]; then echo '2.1.353 (Claude Code)'; exit; fi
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
			var report InvocationTiming
			req.OnTiming = func(value InvocationTiming) { report = value }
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
				assertTimingSession(t, report, AgentClaude, place, "2.1.353", TimingSucceeded, true, false)
				if report.ModelCoverage.Level != TimingUnknown || report.ToolCoverage.Level != TimingUnknown ||
					len(report.Calls)+len(report.LogicalRequests) != 0 {
					t.Errorf("unverified exporter contributed timing: %+v", report)
				}
			}
			if _, err := os.Stat(filepath.Join(l.session, "unexpected-export")); !os.IsNotExist(err) {
				t.Errorf("timing enabled an exporter controlled by remote policy: %v", err)
			}
			if place == TimingSbx && slices.Contains(lines(t, filepath.Join(filepath.Dir(r.SbxBin), "sbx-calls.txt")), "policy allow") {
				t.Error("timing opened a sandbox port without a private export route")
			}
		})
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
	r := Runner{ClaudeBin: bin, EnvironmentPrefix: "OTEL_", privateClaudeTiming: startClaudeTiming}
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
	log := func(event, id, span, status string, sequence, end, duration int, extra ...string) string {
		attrs := []string{attrString("event.name", event), attrString("request_id", id), attrString("request_status", status),
			attrInt("event.sequence", sequence), attrInt("duration_ms", duration), attrString("error", "PRIVATE-ERROR")}
		attrs = append(attrs, extra...)
		return fmt.Sprintf(`{"traceId":"trace","spanId":%q,"timeUnixNano":"%d","body":{"stringValue":"PRIVATE-RESPONSE"},"attributes":[%s]}`,
			span, nano(end), strings.Join(attrs, ","))
	}
	spans := []string{span("interaction", "", "interaction", 0, 25, "")}
	var attempts []string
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
		attempts = []string{
			log("api_request", "failed", "main", "failed", 0, 5, 2),
			log("api_request", "stopped", "main", "cancelled", 2, 10, 4),
			log("api_request", "retry", "main", "", 3, 16, 5),
			log("api_error", "failed", "main", "failed", 4, 5, 3),
		}
	}
	if mode == "exhaustion" {
		// One span has no usable attempt count. The other's span event
		// contradicts the summary count after a streaming retry reset.
		retry := span("reset", "interaction", "llm_request", 10, 25, attrInt("attempt", 1))
		retry = strings.TrimSuffix(retry, "}") + `,"events":[{"name":"gen_ai.request.attempt","attributes":[` +
			attrInt("attempt", 2) + "," + attrString("client_request_id", "first-client") + `]}]}`
		spans = append(spans, span("unproven", "interaction", "llm_request", 0, 12, ""), retry)
		attempts = []string{
			log("api_error", "unmatched", "", "", 1, 5, 4, attrInt("attempt", 4)),
			log("api_error", "same-id", "", "", 2, 7, 5, attrInt("attempt", 2)),
			log("api_request", "same-id", "", "failed", 3, 6, 2),
			log("api_error", "different-id", "reset", "", 4, 25, 15, attrInt("attempt", 1)),
			log("api_request", "first-id", "", "cancelled", 5, 15, 3, attrString("client_request_id", "first-client")),
		}
	}
	if len(attempts) > 0 {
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

// This collector is used only with the fixture CLI, which has no policy sources.
func startClaudeTiming(ctx context.Context, sbx *sandbox) (*claudeTiming, []envVar) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	host := "127.0.0.1"
	if sbx != nil {
		if err := sbx.allowHost(ctx, port); err != nil {
			_ = listener.Close()
			return nil, nil
		}
		host = "host.docker.internal"
	}
	token := randomHex(24)
	t := &claudeTiming{listener: listener, spans: make(map[claudeSpanKey]claudeSpan), sequence: make(map[string]map[int64]bool)}
	slots := make(chan struct{}, 4)
	t.server = &http.Server{
		ReadTimeout: time.Second, WriteTimeout: time.Second, MaxHeaderBytes: 8192,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || (r.URL.Path != "/v1/traces" && r.URL.Path != "/v1/logs") ||
				subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Agentcore-Timing")), []byte(token)) != 1 {
				http.NotFound(w, r)
				return
			}
			t.mu.Lock()
			if t.closed || t.intake >= claudeIntakeLimit {
				t.incomplete = true
				t.mu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			t.active.Add(1)
			t.mu.Unlock()
			defer t.active.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			default:
				t.noteLoss()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if err := t.receive(r); err != nil {
				t.noteLoss()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
		}),
	}
	go func() { _ = t.server.Serve(listener) }()
	endpoint := "http://" + host + ":" + port
	return t, []envVar{
		{"CLAUDE_CODE_ENABLE_TELEMETRY", "1"},
		{"CLAUDE_CODE_ENHANCED_TELEMETRY_BETA", "1"},
		{"OTEL_METRICS_EXPORTER", "none"},
		{"OTEL_LOGS_EXPORTER", "otlp"},
		{"OTEL_TRACES_EXPORTER", "otlp"},
		{"OTEL_EXPORTER_OTLP_PROTOCOL", "http/json"},
		{"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "http/json"},
		{"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/json"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT", endpoint},
		{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", endpoint + "/v1/logs"},
		{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint + "/v1/traces"},
		{"OTEL_EXPORTER_OTLP_HEADERS", "x-agentcore-timing=" + token},
		{"ENABLE_BETA_TRACING_DETAILED", "0"},
		{"OTEL_LOG_USER_PROMPTS", "0"},
		{"OTEL_LOG_ASSISTANT_RESPONSES", "0"},
		{"OTEL_LOG_TOOL_DETAILS", "0"},
		{"OTEL_LOG_TOOL_CONTENT", "0"},
		{"OTEL_LOG_RAW_API_BODIES", "0"},
		{"OTEL_LOG_MANAGED_SETTINGS", "0"},
		{"OTEL_LOGS_EXPORT_INTERVAL", "1000"},
		{"OTEL_TRACES_EXPORT_INTERVAL", "1000"},
		{"OTEL_EXPORTER_OTLP_TIMEOUT", "1000"},
		{"CLAUDE_CODE_OTEL_FLUSH_TIMEOUT_MS", "1000"},
	}
}
