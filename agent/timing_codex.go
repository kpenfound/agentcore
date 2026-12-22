package agent

import (
	"bufio"
	"cmp"
	"encoding/json"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

func codexTimingVersion(version string) bool {
	return version == "0.136.0" || version == "0.162.1"
}

const (
	codexTraceLimit  = 32 << 20
	codexLineLimit   = 256 << 10
	codexRecordLimit = 16000
)

type codexScope struct{ thread, turn string }

type codexItemKey struct {
	codexScope
	id string
}

type codexItemTiming struct {
	kind     TimingKind
	duration *int64
	outcome  TimingOutcome
	refused  bool
}

type codexTiming struct {
	scope         codexScope
	history       map[string]bool
	announcedTurn string
	ambiguousTurn bool
	items         map[codexItemKey]codexItemTiming
	closed        bool
	incomplete    bool
	rollout       *codexRollout
}

func (t *codexTiming) recordHistory(result json.RawMessage) {
	var p struct {
		Thread struct {
			Turns []struct {
				ID string `json:"id"`
			} `json:"turns"`
		} `json:"thread"`
	}
	if json.Unmarshal(result, &p) == nil && len(p.Thread.Turns) != 0 {
		t.history = make(map[string]bool, len(p.Thread.Turns))
		for _, turn := range p.Thread.Turns {
			t.history[turn.ID] = true
		}
	}
}

func (t *codexTiming) resolveTurn(reply string) {
	if t == nil {
		return
	}
	if reply == "" {
		reply = t.announcedTurn
	}
	if !t.history[reply] {
		t.scope.turn = reply
	}
}

func (t *codexTiming) notification(l codexRPCLine, starting bool) {
	if t == nil || l.hasID() || t.scope.thread == "" {
		return
	}
	switch l.Method {
	case "item/started", "item/completed":
		var p struct {
			Thread string `json:"threadId"`
			Turn   string `json:"turnId"`
			Item   struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Status   string `json:"status"`
				Duration *int64 `json:"durationMs"`
			} `json:"item"`
		}
		if json.Unmarshal(l.Params, &p) != nil || p.Item.ID == "" || p.Thread == "" || p.Turn == "" {
			t.incomplete = true
			return
		}
		if p.Thread == t.scope.thread && t.history[p.Turn] {
			return
		}
		item := codexItemTiming{kind: TimingNativeTool, outcome: codexTimingOutcome(p.Item.Status), duration: durationMS(p.Item.Duration)}
		if l.Method == "item/started" {
			item.duration = nil
		}
		switch p.Item.Type {
		case "commandExecution":
		case "fileChange":
			item.duration = nil
		case "mcpToolCall":
			item.kind = TimingMCPTool
		default:
			return
		}
		item.refused = p.Item.Status == "declined"
		if t.items == nil {
			t.items = make(map[codexItemKey]codexItemTiming)
		}
		key := codexItemKey{codexScope{p.Thread, p.Turn}, p.Item.ID}
		previous, exists := t.items[key]
		if !exists && len(t.items) >= codexRecordLimit {
			t.incomplete = true
		} else if !exists || item.refused || !previous.refused && !previous.hasDuration() && l.Method == "item/completed" {
			t.items[key] = item
		}
	case "turn/started", "turn/completed":
		var p struct {
			Thread string `json:"threadId"`
			Turn   struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"turn"`
		}
		if json.Unmarshal(l.Params, &p) != nil || t.scope.thread != p.Thread || p.Turn.ID == "" || t.history[p.Turn.ID] {
			return
		}
		if l.Method == "turn/completed" && t.scope.turn == p.Turn.ID {
			t.closed = true
		}
		if l.Method == "turn/started" && starting && p.Turn.Status == "inProgress" && !t.ambiguousTurn {
			if t.announcedTurn != "" && t.announcedTurn != p.Turn.ID {
				t.ambiguousTurn = true
				t.announcedTurn = ""
			} else {
				t.announcedTurn = p.Turn.ID
			}
		}
	}
}

func codexTimingOutcome(status string) TimingOutcome {
	switch status {
	case "completed", "success":
		return TimingSucceeded
	case "failed":
		return TimingFailed
	case "cancelled", "canceled", "interrupted", "declined", "aborted":
		return TimingCancelled
	default:
		return ""
	}
}

type codexRawEvent struct {
	Schema   int    `json:"schema_version"`
	Seq      uint64 `json:"seq"`
	WallTime int64  `json:"wall_time_unix_ms"`
	Rollout  string `json:"rollout_id"`
	Thread   string `json:"thread_id"`
	Turn     string `json:"codex_turn_id"`
	runtime  codexRuntimeEvidence
	Payload  struct {
		Type       string `json:"type"`
		Root       string `json:"root_thread_id"`
		Thread     string `json:"thread_id"`
		Turn       string `json:"codex_turn_id"`
		Inference  string `json:"inference_call_id"`
		Compaction string `json:"compaction_request_id"`
		Tool       string `json:"tool_call_id"`
		ModelCall  string `json:"model_visible_call_id"`
		CodeTool   string `json:"code_mode_runtime_tool_id"`
		MCP        string `json:"mcp_call_id"`
		Kind       struct {
			Type string `json:"type"`
		} `json:"kind"`
		Status  string `json:"status"`
		Runtime struct {
			ID   string `json:"raw_payload_id"`
			Path string `json:"path"`
			Kind struct {
				Type string `json:"type"`
			} `json:"kind"`
		} `json:"runtime_payload"`
	} `json:"payload"`
}

func (e codexRawEvent) scope() codexScope {
	s := codexScope{e.Thread, e.Turn}
	if s.thread == "" {
		s.thread = e.Payload.Thread
	}
	if s.turn == "" {
		s.turn = e.Payload.Turn
	}
	return s
}

type codexRollout struct {
	root       string
	events     []codexRawEvent
	incomplete bool
}

func (t *codexTiming) readRollout(storage *timingStorage, version string) {
	if !codexTimingVersion(version) {
		return
	}
	names, err := storage.dir.Readdirnames(65)
	if err != nil && err != io.EOF || len(names) > 64 {
		t.incomplete = true
	}
	var budget int64 = codexTraceLimit
	for _, name := range names {
		if !strings.HasPrefix(name, "trace-") {
			continue
		}
		dir := openTimingFile(storage.dir, name, true)
		if dir == nil {
			t.incomplete = true
			continue
		}
		f := openTimingFile(dir, "trace.jsonl", false)
		if f == nil {
			_ = dir.Close()
			t.incomplete = true
			continue
		}
		input := &io.LimitedReader{R: f, N: budget}
		rollout := readCodexRollout(input)
		_ = f.Close()
		budget = input.N
		if rollout.root != "" && t.scope.thread == rollout.root {
			if t.rollout != nil {
				t.incomplete = true
			} else {
				payloads := openTimingFile(dir, "payloads", true)
				if payloads != nil {
					rollout.readToolRuntime(payloads, &budget, version)
					_ = payloads.Close()
				}
				t.rollout = &rollout
			}
		}
		_ = dir.Close()
		if budget == 0 {
			t.incomplete = true
			break
		}
	}
}

func readCodexRollout(input io.Reader) codexRollout {
	var rollout codexRollout
	var rolloutID string
	seen := make(map[uint64]bool)
	var next uint64 = 1
	r := bufio.NewReaderSize(input, codexLineLimit)
	for {
		line, err := r.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err == bufio.ErrBufferFull {
			rollout.incomplete = true
			for err == bufio.ErrBufferFull {
				_, err = r.ReadSlice('\n')
			}
			continue
		}
		if err != nil {
			rollout.incomplete = true
			if err != io.EOF {
				break
			}
		}
		var event codexRawEvent
		if json.Unmarshal(line, &event) != nil || event.Schema != 1 || event.Seq == 0 || event.Rollout == "" {
			rollout.incomplete = true
			continue
		}
		if rolloutID == "" {
			rolloutID = event.Rollout
		}
		if rolloutID != event.Rollout || len(seen) >= codexRecordLimit {
			rollout.incomplete = true
			continue
		}
		if seen[event.Seq] {
			continue
		}
		if event.Seq != next {
			rollout.incomplete = true
		}
		seen[event.Seq] = true
		next = event.Seq + 1
		if event.Payload.Type == "rollout_started" {
			rollout.root = event.Payload.Root
		}
		rollout.events = append(rollout.events, event)
	}
	if rollout.root == "" && rolloutID != "" {
		// The writer uses the root thread ID as rollout_id even when
		// the RolloutStarted append fails.
		rollout.root = rolloutID
		rollout.incomplete = true
	}
	if rollout.incomplete {
		slices.SortFunc(rollout.events, func(a, b codexRawEvent) int { return cmp.Compare(a.Seq, b.Seq) })
	}
	return rollout
}

type codexRuntimeEvidence struct {
	kind     TimingKind
	at       time.Time
	duration *int64
	outcome  TimingOutcome
	skipped  bool
}

func (r *codexRollout) readToolRuntime(payloads *os.File, budget *int64, version string) {
	for i := range r.events {
		event := &r.events[i]
		if event.Payload.Type != "tool_call_runtime_started" && event.Payload.Type != "tool_call_runtime_ended" {
			continue
		}
		event.runtime = event.readToolRuntime(payloads, budget, version)
	}
}

// The raw runtime label covers several legacy protocol events. The bundle's
// payload identifies the producer in both supported versions. Read the
// allowlisted metadata from that payload, within the same bundle budget.
func (e codexRawEvent) readToolRuntime(payloads *os.File, budget *int64, version string) codexRuntimeEvidence {
	var evidence codexRuntimeEvidence
	ref := e.Payload.Runtime
	ordinal, ok := strings.CutPrefix(ref.ID, "raw_payload:")
	n, err := strconv.ParseUint(ordinal, 10, 64)
	if !ok || err != nil || n == 0 || ref.Kind.Type != "tool_runtime_event" || *budget == 0 {
		return evidence
	}
	name := strconv.FormatUint(n, 10) + ".json"
	if ref.Path != "payloads/"+name {
		return evidence
	}
	f := openTimingFile(payloads, name, false)
	if f == nil {
		return evidence
	}
	defer f.Close()
	limit := min(*budget, codexLineLimit)
	raw, err := io.ReadAll(io.LimitReader(f, limit))
	*budget -= int64(len(raw))
	if err != nil || int64(len(raw)) == limit {
		return evidence
	}
	var p struct {
		Call         string    `json:"call_id"`
		Turn         string    `json:"turn_id"`
		Source       string    `json:"source"`
		Process      string    `json:"process_id"`
		Status       string    `json:"status"`
		Start        int64     `json:"started_at_ms"`
		End          int64     `json:"completed_at_ms"`
		Invocation   *struct{} `json:"invocation"`
		Sender       string    `json:"sender_thread_id"`
		AutoApproved *bool     `json:"auto_approved"`
		Success      *bool     `json:"success"`
		Duration     *struct {
			Seconds int64 `json:"secs"`
			Nanos   int64 `json:"nanos"`
		} `json:"duration"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Call == "" || p.Call != e.Payload.Tool ||
		p.Turn != "" && p.Turn != e.scope().turn {
		return evidence
	}
	start := e.Payload.Type == "tool_call_runtime_started"
	evidence.outcome = codexTimingOutcome(e.Payload.Status)
	var positive bool
	if d := p.Duration; d != nil && d.Seconds >= 0 && d.Seconds <= int64((1<<63-1)/time.Second) && d.Nanos >= 0 && d.Nanos < int64(time.Second) {
		ms := d.Seconds*1000 + d.Nanos/int64(time.Millisecond)
		evidence.duration = durationMS(&ms)
		positive = d.Seconds != 0 || d.Nanos != 0
	}
	switch {
	case p.Invocation != nil:
		// MCP compatibility begin precedes approval. The end is emitted
		// after completion handling, even for skipped approvals.
		evidence.kind = TimingMCPTool
		evidence.skipped = !start && !positive && evidence.outcome != TimingSucceeded
	case p.Source == "agent" || p.Source == "unified_exec_startup" || p.Source == "unified_exec_interaction":
		evidence.kind = TimingNativeTool
		evidence.skipped = p.Status == "declined" || !start && !positive && evidence.outcome != TimingSucceeded
		if !start && !evidence.skipped && version == "0.136.0" {
			// 0.136.0 emits ExecCommandEnd from the runtime. In 0.162.1
			// legacy_events.rs copies completed_at_ms from the item.
			evidence.at = milliseconds(p.End)
		} else if start && p.Process != "" && p.Source == "unified_exec_startup" {
			// process_manager.rs emits this marker after opening the
			// process and just before starting the runtime duration clock.
			evidence.at = milliseconds(p.Start)
		}
	case p.Sender != "":
		// The collab runtime events carry a sender and a call ID.
		evidence.kind = TimingNativeTool
		evidence.at = milliseconds(e.WallTime)
	case start && p.AutoApproved != nil:
		evidence.kind = TimingNativeTool
		if *p.AutoApproved {
			evidence.at = milliseconds(e.WallTime)
		}
	case !start && p.Success != nil:
		evidence.kind = TimingNativeTool
		evidence.skipped = p.Status == "declined"
		if !evidence.skipped {
			evidence.at = milliseconds(e.WallTime)
		}
	}
	return evidence
}

type codexRuntimeTool struct {
	aliases    []string
	mcp        bool
	dispatched bool
	runtime    []codexRawEvent
}

type codexModelKey struct {
	compaction bool
	id         string
}

func (t *codexTiming) collect(inv *invocationTiming) ([]TimingReason, []TimingReason) {
	if !codexTimingVersion(inv.report.Version) {
		return nil, nil
	}
	var model, tool []TimingReason
	allowed := make(map[codexScope]bool)
	if t.scope.thread != "" && t.scope.turn != "" {
		allowed[t.scope] = true
	}
	matched := make(map[codexItemKey]bool)
	if t.rollout == nil {
		model = append(model, TimingUnavailable)
		tool = append(tool, TimingUnavailable)
	} else {
		model, tool = t.rollout.collect(t, inv, allowed, matched)
	}
	for key, item := range t.items {
		if !allowed[key.codexScope] || matched[key] || !item.hasDuration() {
			continue
		}
		inv.addCall(CallTiming{Kind: item.kind, ReportedDurationMS: item.duration, Outcome: item.outcome}, false)
	}
	if t.incomplete || !t.closed || inv.report.Outcome != TimingSucceeded {
		model = append(model, TimingIncompleteSource)
		tool = append(tool, TimingIncompleteSource)
	}
	return model, tool
}

func (r *codexRollout) collect(t *codexTiming, inv *invocationTiming, allowed map[codexScope]bool, matched map[codexItemKey]bool) ([]TimingReason, []TimingReason) {
	root := codexScope{r.root, t.scope.turn}
	if root.turn == "" {
		for _, event := range r.events {
			s := event.scope()
			if event.Payload.Type != "codex_turn_started" || s.thread != root.thread || s.turn == "" || t.history[s.turn] {
				continue
			}
			if root.turn != "" && root.turn != s.turn {
				return []TimingReason{TimingIncompleteSource}, []TimingReason{TimingIncompleteSource}
			}
			root = s
		}
	}
	if root.turn == "" {
		return []TimingReason{TimingIncompleteSource}, []TimingReason{TimingIncompleteSource}
	}
	allowed[root] = true
	var firstRoot, nextRoot uint64
	for _, event := range r.events {
		s := event.scope()
		if s == root && s.turn != "" && firstRoot == 0 {
			firstRoot = event.Seq
		}
		if firstRoot != 0 && s.thread == root.thread && s.turn != "" && s.turn != root.turn {
			nextRoot = event.Seq
			break
		}
	}
	// Spawned children share the fresh bundle's writer. Only scopes within
	// the current root turn and before any subsequent root turn are eligible.
	prior := make(map[codexScope]bool)
	for _, event := range r.events {
		s := event.scope()
		if s.thread == "" || s.thread == root.thread || s.turn == "" || firstRoot == 0 {
			continue
		}
		if event.Seq < firstRoot {
			prior[s] = true
		} else if !prior[s] && (nextRoot == 0 || event.Seq < nextRoot) {
			allowed[s] = true
		}
	}

	tools := make(map[codexItemKey]*codexRuntimeTool)
	toolOrder := make([]codexItemKey, 0)
	models := make(map[codexModelKey]*CallTiming)
	modelOrder := make([]codexModelKey, 0)
	var model, tool []TimingReason
	correlations := make(map[string][]string)
	var closed bool
	for _, event := range r.events {
		p := event.Payload
		s := event.scope()
		if s.thread != root.thread && nextRoot != 0 && event.Seq >= nextRoot {
			continue
		}
		if p.Type == "mcp_tool_call_correlation_assigned" && p.Tool != "" && p.MCP != "" {
			// These records carry no thread/turn context in either schema.
			correlations[p.Tool] = append(correlations[p.Tool], p.MCP)
		}
		if !allowed[s] && (s != codexScope{} || p.Inference == "" && p.Compaction == "") {
			continue
		}
		at := milliseconds(event.WallTime)
		switch p.Type {
		case "codex_turn_ended":
			closed = closed || s == root
		case "inference_started", "inference_completed", "inference_failed", "inference_cancelled",
			"compaction_request_started", "compaction_request_completed", "compaction_request_failed":
			key := codexModelKey{id: p.Inference}
			if p.Compaction != "" {
				key = codexModelKey{compaction: true, id: p.Compaction}
			}
			if key.id == "" {
				continue
			}
			call := models[key]
			if call == nil {
				if !allowed[s] {
					// Terminal records without scope may close a known
					// call, but cannot identify their own turn.
					continue
				}
				call = &CallTiming{Kind: TimingModel}
				models[key] = call
				modelOrder = append(modelOrder, key)
			}
			switch p.Type {
			case "inference_started", "compaction_request_started":
				if call.Interval.StartedAt.IsZero() {
					call.Interval.StartedAt = at
				}
			default:
				if call.Interval.EndedAt.IsZero() {
					call.Interval.EndedAt = at
					switch p.Type {
					case "inference_completed", "compaction_request_completed":
						call.Outcome = TimingSucceeded
					case "inference_failed", "compaction_request_failed":
						call.Outcome = TimingFailed
					case "inference_cancelled":
						call.Outcome = TimingCancelled
					}
				}
			}
		case "tool_call_started", "tool_call_runtime_started", "tool_call_runtime_ended":
			if p.Tool == "" {
				continue
			}
			key := codexItemKey{s, p.Tool}
			call := tools[key]
			if call == nil {
				call = &codexRuntimeTool{}
				tools[key] = call
				toolOrder = append(toolOrder, key)
			}
			if p.Type == "tool_call_started" {
				call.dispatched = true
				call.aliases = []string{p.CodeTool, p.ModelCall}
				call.mcp = call.mcp || p.Kind.Type == "mcp"
			} else {
				call.runtime = append(call.runtime, event)
			}
		}
	}
	for _, key := range modelOrder {
		inv.addCall(*models[key], false)
	}
	aliases := make(map[codexItemKey]codexItemKey)
	for _, key := range toolOrder {
		call := tools[key]
		for _, id := range call.aliases {
			if id == "" || id == key.id {
				continue
			}
			alias := codexItemKey{key.codexScope, id}
			if distinct := tools[alias]; distinct != nil && distinct.dispatched {
				continue
			}
			if previous, ok := aliases[alias]; ok && previous != key {
				aliases[alias] = codexItemKey{}
			} else {
				aliases[alias] = key
			}
		}
	}
	for _, key := range toolOrder {
		call := tools[key]
		if canonical := aliases[key]; canonical.id != "" && !call.dispatched {
			tools[canonical].runtime = append(tools[canonical].runtime, call.runtime...)
			delete(tools, key)
		}
	}
	for _, key := range toolOrder {
		call := tools[key]
		if call != nil && !call.collect(t, key, aliases, correlations, inv, matched) {
			tool = append(tool, TimingIncompleteSource)
		}
	}
	if r.incomplete || !closed {
		model = append(model, TimingIncompleteSource)
		tool = append(tool, TimingIncompleteSource)
	}
	return model, tool
}

func (item codexItemTiming) hasDuration() bool {
	return !item.refused && item.duration != nil && (*item.duration > 0 || item.outcome == TimingSucceeded)
}

func (tool *codexRuntimeTool) collect(t *codexTiming, key codexItemKey, aliases map[codexItemKey]codexItemKey,
	correlations map[string][]string, inv *invocationTiming, matched map[codexItemKey]bool) bool {
	ids := []string{key.id}
	for _, id := range tool.aliases {
		if alias := aliases[codexItemKey{key.codexScope, id}]; alias == key && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if bridge := correlations[id]; len(bridge) != 0 {
			tool.mcp = true
			ids = append(ids, bridge...)
		}
	}
	var item codexItemTiming
	for _, id := range ids {
		itemKey := codexItemKey{key.codexScope, id}
		if found, ok := t.items[itemKey]; ok && !matched[itemKey] {
			matched[itemKey] = true
			tool.mcp = tool.mcp || found.kind == TimingMCPTool
			if item.kind == "" || found.refused || !item.refused && !item.hasDuration() && found.hasDuration() {
				item = found
			}
		}
	}
	if item.refused {
		return true
	}
	for _, event := range tool.runtime {
		tool.mcp = tool.mcp || event.runtime.kind == TimingMCPTool
	}
	slices.SortFunc(tool.runtime, func(a, b codexRawEvent) int { return cmp.Compare(a.Seq, b.Seq) })
	valid := true
	var pending CallTiming
	var mcp CallTiming
	var calls []CallTiming
	seen := make(map[string]bool)
	for _, event := range tool.runtime {
		e := event.runtime
		if id := event.Payload.Runtime.ID; id != "" {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		switch {
		case e.kind == "":
			valid = false
		case e.skipped:
			pending = CallTiming{}
		case tool.mcp && e.kind == TimingMCPTool && e.duration != nil:
			if mcp.ReportedDurationMS == nil {
				mcp = CallTiming{Kind: TimingMCPTool, ReportedDurationMS: e.duration, Outcome: e.outcome}
			}
		case !tool.mcp && e.kind == TimingNativeTool && event.Payload.Type == "tool_call_runtime_started":
			if !pending.Interval.StartedAt.IsZero() && !pending.Interval.StartedAt.Equal(e.at) {
				calls = append(calls, pending)
			}
			pending = CallTiming{Kind: TimingNativeTool, Interval: TimingInterval{StartedAt: e.at}}
		case !tool.mcp && e.kind == TimingNativeTool:
			if !e.at.IsZero() || e.duration != nil || !pending.Interval.StartedAt.IsZero() {
				pending.Kind = TimingNativeTool
				pending.Interval.EndedAt, pending.ReportedDurationMS, pending.Outcome = e.at, e.duration, e.outcome
				calls = append(calls, pending)
			}
			pending = CallTiming{}
		}
	}
	if !pending.Interval.StartedAt.IsZero() {
		calls = append(calls, pending)
	}
	if mcp.ReportedDurationMS != nil {
		calls = append(calls, mcp)
	}
	if len(calls) == 0 && item.hasDuration() {
		calls = append(calls, CallTiming{Kind: item.kind, ReportedDurationMS: item.duration, Outcome: item.outcome})
	}
	seenIntervals := make(map[TimingInterval]bool)
	for _, call := range calls {
		if len(calls) == 1 && item.hasDuration() {
			if call.ReportedDurationMS == nil {
				call.ReportedDurationMS = item.duration
			}
			if item.outcome != "" {
				call.Outcome = item.outcome
			}
		}
		if call.Kind == TimingNativeTool && call.ReportedDurationMS != nil {
			duration := time.Duration(*call.ReportedDurationMS) * time.Millisecond
			switch {
			case call.Interval.StartedAt.IsZero() && !call.Interval.EndedAt.IsZero():
				call.Interval.StartedAt = call.Interval.EndedAt.Add(-duration)
			case !call.Interval.StartedAt.IsZero() && call.Interval.EndedAt.IsZero():
				call.Interval.EndedAt = call.Interval.StartedAt.Add(duration)
			}
		}
		if call.Interval.established() {
			if seenIntervals[call.Interval] {
				continue
			}
			seenIntervals[call.Interval] = true
		}
		inv.addCall(call, false)
	}
	return valid
}
