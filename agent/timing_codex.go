package agent

import (
	"bufio"
	"cmp"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"time"
)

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
	command  bool
}

type codexTiming struct {
	scope      codexScope
	items      map[codexItemKey]codexItemTiming
	closed     bool
	incomplete bool
	rollout    *codexRollout
}

func (t *codexTiming) notification(l codexRPCLine) {
	if t == nil || l.hasID() {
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
				Success  *bool  `json:"success"`
				Error    *struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"item"`
		}
		if json.Unmarshal(l.Params, &p) != nil || p.Item.ID == "" || p.Thread == "" || p.Turn == "" {
			t.incomplete = true
			return
		}
		item := codexItemTiming{kind: TimingNativeTool, outcome: codexTimingOutcome(p.Item.Status), duration: durationMS(p.Item.Duration)}
		if l.Method == "item/started" {
			item.duration = nil
		}
		switch p.Item.Type {
		case "commandExecution":
			item.command = true
		case "dynamicToolCall", "fileChange":
		case "mcpToolCall":
			item.kind = TimingMCPTool
		default:
			return
		}
		item.refused = p.Item.Status == "declined"
		if p.Item.Error != nil {
			switch p.Item.Error.Message {
			case "MCP tool call requires approval, but approval policy is never", "MCP tool call was rejected", "rejected by user":
				item.refused = true
			}
		}
		if p.Item.Success != nil {
			item.outcome = TimingFailed
			if *p.Item.Success {
				item.outcome = TimingSucceeded
			}
		}
		if t.items == nil {
			t.items = make(map[codexItemKey]codexItemTiming)
		}
		key := codexItemKey{codexScope{p.Thread, p.Turn}, p.Item.ID}
		if len(t.items) >= codexRecordLimit {
			t.incomplete = true
		} else if previous, ok := t.items[key]; !ok || item.refused || previous.duration == nil && !previous.refused {
			t.items[key] = item
		}
	case "turn/completed":
		var p struct {
			Thread string `json:"threadId"`
			Turn   struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if json.Unmarshal(l.Params, &p) == nil && t.scope.thread == p.Thread && t.scope.turn == p.Turn.ID && p.Turn.ID != "" {
			t.closed = true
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
		Status string `json:"status"`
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

func (t *codexTiming) readRollout(storage *timingStorage) {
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
		_ = dir.Close()
		if f == nil {
			t.incomplete = true
			continue
		}
		input := &io.LimitedReader{R: f, N: budget}
		rollout := readCodexRollout(input)
		_ = f.Close()
		budget = input.N
		if rollout.root != "" && (t.scope.thread == "" || t.scope.thread == rollout.root) {
			if t.rollout != nil {
				t.incomplete = true
			} else {
				t.rollout = &rollout
			}
		}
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

type codexRuntimeTool struct {
	scope   codexScope
	id      string
	aliases []string
	kind    TimingKind
	outcome TimingOutcome
	calls   []CallTiming
}

func (tool *codexRuntimeTool) record(at time.Time, start bool, outcome TimingOutcome) {
	for _, call := range tool.calls {
		if start && !at.IsZero() && call.Interval.StartedAt.Equal(at) ||
			!start && !at.IsZero() && call.Interval.EndedAt.Equal(at) {
			return
		}
	}
	if start || len(tool.calls) == 0 || !tool.calls[len(tool.calls)-1].Interval.EndedAt.IsZero() {
		tool.calls = append(tool.calls, CallTiming{})
	}
	call := &tool.calls[len(tool.calls)-1]
	if start {
		call.Interval.StartedAt = at
	} else {
		call.Interval.EndedAt = at
		call.Outcome = outcome
	}
}

type codexModelKey struct {
	compaction bool
	id         string
}

func (t *codexTiming) collect(inv *invocationTiming) ([]TimingReason, []TimingReason) {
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
		if !allowed[key.codexScope] || matched[key] || item.refused || item.duration == nil ||
			(*item.duration == 0 && item.outcome != TimingSucceeded) {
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
			if s := event.scope(); s.thread == root.thread && s.turn != "" {
				root = s
				break
			}
		}
	}
	if root.turn != "" {
		allowed[root] = true
	}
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
	for _, event := range r.events {
		s := event.scope()
		if s.thread != "" && s.thread != r.root && s.turn != "" && firstRoot != 0 && event.Seq >= firstRoot &&
			(nextRoot == 0 || event.Seq < nextRoot) {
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
			case "inference_completed", "compaction_request_completed":
				call.Interval.EndedAt, call.Outcome = at, TimingSucceeded
			case "inference_failed", "compaction_request_failed":
				call.Interval.EndedAt, call.Outcome = at, TimingFailed
			case "inference_cancelled":
				call.Interval.EndedAt, call.Outcome = at, TimingCancelled
			}
		case "tool_call_started", "tool_call_ended", "tool_call_runtime_started", "tool_call_runtime_ended":
			if p.Tool == "" {
				continue
			}
			key := codexItemKey{s, p.Tool}
			call := tools[key]
			if call == nil {
				call = &codexRuntimeTool{scope: s, id: p.Tool, kind: TimingUnclassifiedTool}
				tools[key] = call
				toolOrder = append(toolOrder, key)
			}
			switch p.Type {
			case "tool_call_started":
				call.aliases = []string{p.ModelCall, p.CodeTool}
				switch p.Kind.Type {
				case "mcp":
					call.kind = TimingMCPTool
				case "exec_command", "write_stdin", "apply_patch", "web", "image_generation",
					"spawn_agent", "assign_agent_task", "send_message", "wait_agent", "close_agent":
					call.kind = TimingNativeTool
				}
			case "tool_call_ended":
				call.outcome = codexTimingOutcome(p.Status)
			default:
				call.record(at, p.Type == "tool_call_runtime_started", codexTimingOutcome(p.Status))
			}
		}
	}
	for _, key := range modelOrder {
		inv.addCall(*models[key], false)
	}
	for _, key := range toolOrder {
		call := tools[key]
		ids := append([]string{call.id}, call.aliases...)
		for _, id := range ids {
			if aliases := correlations[id]; len(aliases) != 0 {
				call.kind = TimingMCPTool
				call.aliases = append(call.aliases, aliases...)
				if len(call.calls) == 0 {
					// The bridge ID is assigned at the backend, after
					// approval. It proves a call reached the backend,
					// while supplying neither execution boundary.
					call.calls = append(call.calls, CallTiming{})
				}
			}
		}
		call.collect(t, inv, matched)
	}
	if r.incomplete || !closed {
		model = append(model, TimingIncompleteSource)
		tool = append(tool, TimingIncompleteSource)
	}
	return model, tool
}

func (tool *codexRuntimeTool) collect(t *codexTiming, inv *invocationTiming, matched map[codexItemKey]bool) {
	if len(tool.calls) == 0 {
		return
	}
	var evidence codexItemTiming
	for _, id := range append([]string{tool.id}, tool.aliases...) {
		key := codexItemKey{tool.scope, id}
		if item, ok := t.items[key]; ok {
			matched[key] = true
			if evidence.kind == "" || item.refused || evidence.duration == nil && !evidence.refused {
				evidence = item
			}
		}
	}
	if evidence.refused {
		return
	}
	if evidence.kind != "" {
		tool.kind = evidence.kind
	}
	for _, call := range tool.calls {
		if call.Outcome == TimingCancelled && call.Interval.StartedAt.IsZero() {
			// A declined execution can generate a terminal event without
			// ever reaching the runtime start boundary.
			continue
		}
		call.Kind = tool.kind
		if len(tool.calls) == 1 {
			call.ReportedDurationMS = evidence.duration
			if call.Outcome == "" {
				call.Outcome = evidence.outcome
				if call.Outcome == "" {
					call.Outcome = tool.outcome
				}
			}
			// ExecCommandEnd supplies wall_time for the same execution
			// represented by commandExecution.durationMs. Item timestamps
			// are lifecycle observations and cannot anchor execution.
			if call.Interval.StartedAt.IsZero() && !call.Interval.EndedAt.IsZero() && evidence.command && evidence.duration != nil {
				call.Interval.StartedAt = call.Interval.EndedAt.Add(-time.Duration(*evidence.duration) * time.Millisecond)
			}
		}
		inv.addCall(call, false)
	}
}
