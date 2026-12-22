package agent

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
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
	ambiguous  bool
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
	span.ambiguous = s.Dropped > 0
	tries := make(map[string]bool)
	for _, event := range s.Events {
		if event.Name != "gen_ai.request.attempt" {
			continue
		}
		id := event.Attrs.text("client_request_id")
		if id != "" {
			span.requestIDs = append(span.requestIDs, id)
			tries[id] = true
		}
		if n := event.Attrs.number("attempt"); n == nil || *n != 1 {
			span.ambiguous = true
		}
	}
	span.ambiguous = span.ambiguous || len(tries) > 1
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
	if attempt.apiRequest && attempt.duration != nil && !attempt.interval.EndedAt.IsZero() {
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
	end := a.interval.EndedAt.Format(time.RFC3339Nano)
	if a.sequence != "" {
		return "sequence:" + a.span.trace + ":" + a.sequence + ":" + end
	}
	if a.span.span != "" && !a.interval.EndedAt.IsZero() {
		return "span:" + a.span.trace + ":" + a.span.span + ":" + end
	}
	return ""
}

func dedupeClaudeAttempts(events []claudeAttempt) []claudeAttempt {
	clients := make(map[string]string)
	for _, a := range events {
		if a.clientID != "" && a.requestID != "" {
			if previous, ok := clients[a.requestID]; !ok || previous == a.clientID {
				clients[a.requestID] = a.clientID
			} else {
				clients[a.requestID] = ""
			}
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
		} else if a.interval.established() && !attempts[index].interval.established() {
			attempts[index] = a
		} else if attempts[index].duration == nil && a.duration != nil {
			attempts[index] = a
		}
	}
	return attempts
}

func (a claudeAttempt) matches(key claudeSpanKey, span claudeSpan) bool {
	return a.span == key || a.clientID != "" && slices.Contains(span.requestIDs, a.clientID) ||
		a.requestID != "" && slices.Contains(span.requestIDs, a.requestID)
}

func (a claudeAttempt) mayOverlap(key claudeSpanKey, span claudeSpan) bool {
	if a.span.trace != "" && a.span.trace != key.trace {
		return false
	}
	if a.interval.EndedAt.IsZero() || !span.interval.established() {
		return true
	}
	if a.interval.EndedAt.Before(span.interval.StartedAt) {
		return false
	}
	return a.interval.StartedAt.IsZero() || !a.interval.StartedAt.After(span.interval.EndedAt)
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
	var attempts, logical []claudeAttempt
	for _, a := range t.attempts {
		// api_error is emitted after retry exhaustion. The retry count can
		// reset after a stream failure, so even attempt=1 is not a per-try log.
		if perAttempt && a.apiRequest {
			attempts = append(attempts, a)
		} else {
			logical = append(logical, a)
		}
	}
	attempts = dedupeClaudeAttempts(attempts)
	logical = dedupeClaudeAttempts(logical)
	for _, key := range keys {
		span := t.spans[key]
		switch span.name {
		case "claude_code.llm_request":
			a, matches := -1, 0
			ambiguous := span.ambiguous || span.attempts != 1 || !perAttempt
			for i, attempt := range attempts {
				if attempt.matches(key, span) {
					a, matches = i, matches+1
				} else if attempt.mayOverlap(key, span) {
					ambiguous = true
				}
			}
			exhausted := slices.ContainsFunc(logical, func(event claudeAttempt) bool {
				return event.matches(key, span) || event.mayOverlap(key, span)
			})
			if !ambiguous && !exhausted && matches == 1 {
				if !attempts[a].interval.established() {
					attempts[a].interval = span.interval
				}
				continue
			}
			inv.addCall(CallTiming{Kind: TimingModel, Interval: span.interval, Outcome: span.outcome},
				ambiguous || exhausted || matches > 1)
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
	for _, a := range attempts {
		inv.addCall(CallTiming{Kind: TimingModel, Interval: a.interval, ReportedDurationMS: a.duration, Outcome: a.outcome}, false)
	}
	for _, a := range logical {
		if slices.ContainsFunc(keys, func(key claudeSpanKey) bool {
			span := t.spans[key]
			return span.name == "claude_code.llm_request" && a.matches(key, span)
		}) {
			continue
		}
		inv.addCall(CallTiming{Kind: TimingModel, ReportedDurationMS: a.duration, Outcome: a.outcome}, true)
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
