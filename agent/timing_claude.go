package agent

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	claudeBatchLimit  = 2 << 20
	claudeIntakeLimit = 32 << 20
	claudeRecordLimit = 16000
)

var errTimingLimit = errors.New("timing intake limit")

type claudeTiming struct {
	server     *http.Server
	listener   net.Listener
	mu         sync.Mutex
	active     sync.WaitGroup
	closed     bool
	intake     int
	incomplete bool
	spans      map[claudeSpanKey]claudeSpan
	attempts   []claudeAttempt
	sequence   map[string]map[int64]bool
}

func claudeTimingConflict(env []string, sbx *sandbox, ctx context.Context) bool {
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if value != "" && (strings.HasPrefix(name, "OTEL_") ||
			strings.HasPrefix(name, "CLAUDE_CODE_OTEL_") ||
			slices.Contains([]string{"BETA_TRACING_ENDPOINT", "ENABLE_BETA_TRACING_DETAILED",
				"CLAUDE_CODE_ENABLE_TELEMETRY", "CLAUDE_CODE_ENHANCED_TELEMETRY_BETA",
				"DISABLE_TELEMETRY", "DO_NOT_TRACK", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"}, name)) {
			return true
		}
	}
	if sbx != nil {
		out, err := sbx.runProbe(ctx, "/bin/sh", []string{"-c", `
for p in /etc/claude-code/managed-settings.json /etc/claude-code/managed-settings.d; do
    if [ -e "$p" ] || [ -L "$p" ]; then exit 0; fi
done
if ! env | grep -qE '^(OTEL_|CLAUDE_CODE_OTEL_|BETA_TRACING_ENDPOINT=|ENABLE_BETA_TRACING_DETAILED=|CLAUDE_CODE_ENABLE_TELEMETRY=|CLAUDE_CODE_ENHANCED_TELEMETRY_BETA=|DISABLE_TELEMETRY=|DO_NOT_TRACK=|CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=)'; then
    printf 'unmanaged\n'
fi
`}, nil, nil)
		return err != nil || strings.TrimSpace(string(out)) != "unmanaged"
	}
	base := "/etc/claude-code"
	var policy []string
	if runtime.GOOS == "darwin" {
		base = "/Library/Application Support/ClaudeCode"
		policy = append(policy, "/Library/Managed Preferences/com.anthropic.claudecode.plist")
		if home, err := os.UserHomeDir(); err == nil {
			policy = append(policy, filepath.Join("/Library/Managed Preferences", filepath.Base(home), "com.anthropic.claudecode.plist"))
		}
	}
	policy = append(policy, filepath.Join(base, "managed-settings.json"), filepath.Join(base, "managed-settings.d"))
	for _, candidate := range policy {
		if _, err := os.Lstat(candidate); !os.IsNotExist(err) {
			return true
		}
	}
	// HTTP OTLP on the host must reach loopback without a proxy. Do not
	// change the agent's proxy settings for the sake of timing.
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if envValue(env, name) != "" && !slices.Contains(strings.Split(envValue(env, "NO_PROXY"), ","), "127.0.0.1") &&
			!slices.Contains(strings.Split(envValue(env, "no_proxy"), ","), "127.0.0.1") {
			return true
		}
	}
	return false
}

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

func (t *claudeTiming) noteLoss() {
	t.mu.Lock()
	t.incomplete = true
	t.mu.Unlock()
}

func (t *claudeTiming) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if t.server.Shutdown(ctx) != nil {
		_ = t.server.Close()
		t.noteLoss()
	}
	_ = t.listener.Close()
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.active.Wait()
}

type otlpAttr struct {
	Key   string `json:"key"`
	Value struct {
		String string          `json:"stringValue"`
		Int    json.RawMessage `json:"intValue"`
		Double *float64        `json:"doubleValue"`
		Bool   *bool           `json:"boolValue"`
	} `json:"value"`
}

type otlpAttrs []otlpAttr

func (a otlpAttrs) attr(key string) otlpAttr {
	for _, attr := range a {
		if attr.Key == key {
			return attr
		}
	}
	return otlpAttr{}
}

func (a otlpAttrs) text(key string) string { return a.attr(key).Value.String }

func (a otlpAttrs) number(key string) *int64 {
	v := a.attr(key).Value
	if len(v.Int) != 0 {
		if n, err := strconv.ParseInt(strings.Trim(string(v.Int), `"`), 10, 64); err == nil {
			return &n
		}
	}
	if v.Double != nil && *v.Double >= 0 && *v.Double <= float64((1<<63-1)/time.Millisecond) {
		n := int64(*v.Double)
		return &n
	}
	return nil
}

type otlpSpan struct {
	Trace  string          `json:"traceId"`
	ID     string          `json:"spanId"`
	Parent string          `json:"parentSpanId"`
	Name   string          `json:"name"`
	Start  json.RawMessage `json:"startTimeUnixNano"`
	End    json.RawMessage `json:"endTimeUnixNano"`
	Attrs  otlpAttrs       `json:"attributes"`
	Events []struct {
		Name  string    `json:"name"`
		Attrs otlpAttrs `json:"attributes"`
	} `json:"events"`
	Status struct {
		Code json.RawMessage `json:"code"`
	} `json:"status"`
	Dropped int `json:"droppedEventsCount"`
}

type otlpLog struct {
	Trace string          `json:"traceId"`
	Span  string          `json:"spanId"`
	Event string          `json:"eventName"`
	Time  json.RawMessage `json:"timeUnixNano"`
	Attrs otlpAttrs       `json:"attributes"`
}

func otlpTime(raw json.RawMessage) time.Time {
	n, _ := strconv.ParseInt(strings.Trim(string(raw), `"`), 10, 64)
	if n <= 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

type claudeSpanKey struct{ trace, span string }

type claudeSpan struct {
	name       string
	parent     claudeSpanKey
	interval   TimingInterval
	attempts   int64
	requestIDs []string
	toolID     string
	toolKind   TimingKind
	outcome    TimingOutcome
}

type claudeAttempt struct {
	span       claudeSpanKey
	sequence   string
	clientID   string
	requestID  string
	interval   TimingInterval
	duration   *int64
	outcome    TimingOutcome
	apiRequest bool
}

func (t *claudeTiming) receive(r *http.Request) error {
	var reader io.Reader = io.LimitReader(r.Body, claudeBatchLimit+1)
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(reader)
		if err != nil {
			return err
		}
		defer z.Close()
		reader = z
	}
	body, err := io.ReadAll(io.LimitReader(reader, claudeBatchLimit+1))
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.intake += len(body)
	if len(body) > claudeBatchLimit || t.intake > claudeIntakeLimit {
		return errTimingLimit
	}
	if r.URL.Path == "/v1/traces" {
		var data struct {
			Resources []struct {
				Scopes []struct {
					Spans []otlpSpan `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		if err := json.Unmarshal(body, &data); err != nil {
			return err
		}
		for _, resource := range data.Resources {
			for _, scope := range resource.Scopes {
				for _, span := range scope.Spans {
					t.span(span)
				}
			}
		}
	} else {
		var data struct {
			Resources []struct {
				Resource struct {
					Attrs otlpAttrs `json:"attributes"`
				} `json:"resource"`
				Scopes []struct {
					Logs []otlpLog `json:"logRecords"`
				} `json:"scopeLogs"`
			} `json:"resourceLogs"`
		}
		if err := json.Unmarshal(body, &data); err != nil {
			return err
		}
		for _, resource := range data.Resources {
			process := resource.Resource.Attrs.text("service.instance.id")
			for _, scope := range resource.Scopes {
				for _, log := range scope.Logs {
					t.log(process, log)
				}
			}
		}
	}
	return nil
}

func (t *claudeTiming) span(s otlpSpan) {
	switch s.Name {
	case "claude_code.interaction", "claude_code.llm_request", "claude_code.tool", "claude_code.tool.execution":
	default:
		return
	}
	if s.ID == "" || s.Trace == "" || len(t.spans) >= claudeRecordLimit {
		t.incomplete = true
		return
	}
	key := claudeSpanKey{s.Trace, s.ID}
	if _, seen := t.spans[key]; seen {
		return
	}
	span := claudeSpan{
		name: s.Name, parent: claudeSpanKey{s.Trace, s.Parent},
		interval: TimingInterval{otlpTime(s.Start), otlpTime(s.End)},
		toolID:   s.Attrs.text("tool_use_id"),
	}
	if name := s.Attrs.text("tool_name"); name != "" {
		span.toolKind = TimingNativeTool
		if strings.HasPrefix(name, "mcp__") || name == "mcp" || name == "mcp_tool" || name == "mcp_other" {
			span.toolKind = TimingMCPTool
		}
	}
	if n := s.Attrs.number("attempt"); n != nil {
		span.attempts = *n
	}
	for _, name := range []string{"request_id", "client_request_id"} {
		if id := s.Attrs.text(name); id != "" {
			span.requestIDs = append(span.requestIDs, id)
		}
	}
	for _, event := range s.Events {
		if event.Name == "gen_ai.request.attempt" {
			if id := event.Attrs.text("client_request_id"); id != "" {
				span.requestIDs = append(span.requestIDs, id)
			}
		}
	}
	if success := s.Attrs.attr("success").Value.Bool; success != nil {
		span.outcome = TimingFailed
		if *success {
			span.outcome = TimingSucceeded
		}
	}
	switch string(s.Status.Code) {
	case "2", `"STATUS_CODE_ERROR"`:
		span.outcome = TimingFailed
	case "1", `"STATUS_CODE_OK"`:
		span.outcome = TimingSucceeded
	}
	t.spans[key] = span
	t.incomplete = t.incomplete || s.Dropped > 0
}

func (t *claudeTiming) log(process string, log otlpLog) {
	var sequence string
	if n := log.Attrs.number("event.sequence"); n != nil && *n >= 0 {
		seen := t.sequence[process]
		if seen == nil {
			seen = make(map[int64]bool)
			t.sequence[process] = seen
		}
		if len(seen) < claudeRecordLimit {
			seen[*n] = true
		} else {
			t.incomplete = true
		}
		sequence = process + ":" + strconv.FormatInt(*n, 10)
	}
	name := strings.TrimPrefix(log.Event, "claude_code.")
	if name == "" {
		name = strings.TrimPrefix(log.Attrs.text("event.name"), "claude_code.")
	}
	if name != "api_request" && name != "api_error" {
		return
	}
	if len(t.attempts) >= claudeRecordLimit {
		t.incomplete = true
		return
	}
	attempt := claudeAttempt{
		span:     claudeSpanKey{log.Trace, log.Span},
		sequence: sequence,
		clientID: log.Attrs.text("client_request_id"), requestID: log.Attrs.text("request_id"),
		duration: durationMS(log.Attrs.number("duration_ms")), apiRequest: name == "api_request",
		outcome: TimingSucceeded,
	}
	attempt.interval.EndedAt, _ = time.Parse(time.RFC3339Nano, log.Attrs.text("event.timestamp"))
	if attempt.interval.EndedAt.IsZero() {
		attempt.interval.EndedAt = otlpTime(log.Time)
	}
	attempt.interval.EndedAt = attempt.interval.EndedAt.UTC()
	if attempt.duration != nil && !attempt.interval.EndedAt.IsZero() {
		attempt.interval.StartedAt = attempt.interval.EndedAt.Add(-time.Duration(*attempt.duration) * time.Millisecond)
	}
	switch {
	case log.Attrs.text("request_status") == "cancelled":
		attempt.outcome = TimingCancelled
	case log.Attrs.text("request_status") == "failed" || name == "api_error":
		attempt.outcome = TimingFailed
	}
	t.attempts = append(t.attempts, attempt)
}

func (t *invocationTiming) claudeInit(line []byte) {
	var event struct {
		Subtype string `json:"subtype"`
		Version string `json:"claude_code_version"`
	}
	if json.Unmarshal(line, &event) == nil && event.Subtype == "init" {
		t.started = true
		if version := timingVersion(claudeVersion, event.Version); version != "" {
			t.report.Version = version
		}
	}
}

func (a claudeAttempt) key(clients map[string]string) string {
	if a.clientID != "" {
		return "client:" + a.clientID
	}
	if a.requestID != "" {
		if client := clients[a.requestID]; client != "" {
			return "client:" + client
		}
		return "request:" + a.requestID
	}
	if a.sequence != "" {
		return "sequence:" + a.sequence + ":" + a.interval.EndedAt.Format(time.RFC3339Nano)
	}
	if !a.interval.EndedAt.IsZero() {
		return "time:" + a.span.trace + ":" + a.span.span + ":" + a.interval.EndedAt.Format(time.RFC3339Nano)
	}
	return ""
}

func dedupeClaudeAttempts(events []claudeAttempt) []claudeAttempt {
	clients := make(map[string]string)
	for _, a := range events {
		if a.clientID != "" && a.requestID != "" {
			clients[a.requestID] = a.clientID
		}
	}
	seen := make(map[string]int)
	attempts := make([]claudeAttempt, 0, len(events))
	for _, a := range events {
		key := a.key(clients)
		index, ok := seen[key]
		if !ok || key == "" {
			seen[key] = len(attempts)
			attempts = append(attempts, a)
		} else if a.interval.established() && (!attempts[index].interval.established() || a.apiRequest && !attempts[index].apiRequest) {
			attempts[index] = a
		}
	}
	return attempts
}

func (t *claudeTiming) collect(inv *invocationTiming) ([]TimingReason, []TimingReason) {
	var model, tool []TimingReason
	hasInteraction := false
	toolKinds := make(map[string]TimingKind)
	keys := claudeSpanKeys(t.spans)
	for _, key := range keys {
		span := t.spans[key]
		switch span.name {
		case "claude_code.interaction":
			hasInteraction = hasInteraction || span.interval.established()
		case "claude_code.tool":
			if span.toolID != "" {
				toolKinds[span.toolID] = span.toolKind
			}
		}
	}
	perAttempt := timingVersionAtLeast(inv.report.Version, 2, 1, 353)
	if !perAttempt {
		model = append(model, TimingUnsupportedVersion)
	}
	covered := make(map[claudeSpanKey]bool)
	coveredIDs := make(map[string]bool)
	var uncorrelated []claudeAttempt
	for _, a := range dedupeClaudeAttempts(t.attempts) {
		if !perAttempt && a.apiRequest {
			continue
		}
		inv.addCall(CallTiming{Kind: TimingModel, Interval: a.interval, ReportedDurationMS: a.duration, Outcome: a.outcome}, false)
		if a.interval.established() {
			covered[a.span] = true
			coveredIDs[a.clientID], coveredIDs[a.requestID] = a.clientID != "", a.requestID != ""
			uncorrelated = append(uncorrelated, a)
		}
	}
	for _, key := range keys {
		span := t.spans[key]
		switch span.name {
		case "claude_code.llm_request":
			matched := covered[key] || slices.ContainsFunc(span.requestIDs, func(id string) bool { return coveredIDs[id] })
			if span.attempts == 1 && matched {
				continue
			}
			ambiguous := slices.ContainsFunc(uncorrelated, func(a claudeAttempt) bool {
				if a.span.trace != "" && a.span.trace != key.trace {
					return false
				}
				return a.interval.StartedAt.Before(span.interval.EndedAt) && a.interval.EndedAt.After(span.interval.StartedAt)
			})
			inv.addCall(CallTiming{Kind: TimingModel, Interval: span.interval, Outcome: span.outcome}, span.attempts != 1 || ambiguous)
		case "claude_code.tool.execution":
			kind := span.toolKind
			if parent := t.spans[span.parent]; parent.name == "claude_code.tool" && kind == "" {
				kind = parent.toolKind
			}
			if kind == "" {
				kind = toolKinds[span.toolID]
			}
			if kind == "" {
				tool = append(tool, TimingIncompleteSource)
				kind = TimingUnclassifiedTool
			}
			inv.addCall(CallTiming{Kind: kind, Interval: span.interval, Outcome: span.outcome}, false)
		}
	}
	for _, seen := range t.sequence {
		for n := range seen {
			if n > 0 && !seen[n-1] {
				t.incomplete = true
				break
			}
		}
	}
	if t.incomplete || !hasInteraction || inv.report.Outcome != TimingSucceeded {
		model = append(model, TimingIncompleteSource)
		tool = append(tool, TimingIncompleteSource)
	}
	return model, tool
}

func claudeSpanKeys(spans map[claudeSpanKey]claudeSpan) []claudeSpanKey {
	keys := make([]claudeSpanKey, 0, len(spans))
	for key := range spans {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b claudeSpanKey) int {
		if a.trace == b.trace {
			return strings.Compare(a.span, b.span)
		}
		return strings.Compare(a.trace, b.trace)
	})
	return keys
}
