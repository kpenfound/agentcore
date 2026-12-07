package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// claudeUsageStream is a claude turn whose result event reports a different
// count in every usage field, after an assistant event whose per-message
// usage is not the turn's.
const claudeUsageStream = `cat >/dev/null
echo '{"type":"system","subtype":"init","model":"claude-init","claude_code_version":"2.1.300"}'
echo '{"type":"assistant","message":{"id":"msg_1","model":"claude-answered","usage":{"input_tokens":3,"output_tokens":1,"cache_creation_input_tokens":5,"cache_read_input_tokens":7}}}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"the answer","session_id":"s1","num_turns":1,"total_cost_usd":0.0123,"usage":{"input_tokens":11,"output_tokens":22,"cache_creation_input_tokens":33,"cache_read_input_tokens":44},"modelUsage":{"claude-answered":{"inputTokens":11,"outputTokens":22,"cacheReadInputTokens":44,"cacheCreationInputTokens":33,"costUSD":0.0123}}}'
`

// claudeUsageWant is claudeUsageStream's result event usage as a
// TokenUsage: input_tokens, cache_read_input_tokens,
// cache_creation_input_tokens and output_tokens.
var claudeUsageWant = TokenUsage{Input: 11, CacheRead: 44, CacheWrite: 33, Output: 22}

// runClaude runs one session of a fake claude whose stream is body; edit,
// when not nil, changes the request first.
func runClaude(t *testing.T, body string, edit func(*Request)) *Result {
	t.Helper()
	r := newRunner(t, fakeClaude(t, body))
	req := Request{Name: "usage", Profile: Profile{Name: "builder", Model: "opus", MaxTurns: 10, Timeout: time.Minute}, Workspace: fakeWorkspace{dir: t.TempDir()}, Prompt: "TASK"}
	if edit != nil {
		edit(&req)
	}
	res, err := r.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// assertUsage checks a Result's usage and known flag.
func assertUsage(t *testing.T, res *Result, want TokenUsage, known bool) {
	t.Helper()
	if res.Usage != want || res.UsageKnown != known {
		t.Errorf("usage %+v known %v, want %+v known %v", res.Usage, res.UsageKnown, want, known)
	}
}

// readResultFile reads the result.json a session wrote, both as a Result
// and as its raw top-level fields.
func readResultFile(t *testing.T, dir string) (Result, map[string]json.RawMessage) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ResultFile))
	if err != nil {
		t.Fatal(err)
	}
	var res Result
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	return res, raw
}

func TestClaudeUsageIsTheResultEventsUsage(t *testing.T) {
	res := runClaude(t, claudeUsageStream, nil)
	assertUsage(t, res, claudeUsageWant, true)
	if got := res.Usage.Total(); got != 11+44+33+22 {
		t.Errorf("total %d, want the sum of the four counts", got)
	}
}

func TestResultFileCarriesTheUsage(t *testing.T) {
	res := runClaude(t, claudeUsageStream, nil)
	got, raw := readResultFile(t, res.SessionDir)
	if got.Usage != res.Usage || got.UsageKnown != res.UsageKnown || !got.UsageKnown {
		t.Errorf("result.json usage %+v known %v, the session returned %+v known %v", got.Usage, got.UsageKnown, res.Usage, res.UsageKnown)
	}
	var usage map[string]int64
	if err := json.Unmarshal(raw["usage"], &usage); err != nil {
		t.Fatalf("result.json usage %s: %v", raw["usage"], err)
	}
	want := map[string]int64{"input": 11, "cache_read": 44, "cache_write": 33, "output": 22}
	if len(usage) != len(want) {
		t.Errorf("result.json usage %v, want %v", usage, want)
	}
	for k, v := range want {
		if usage[k] != v {
			t.Errorf("result.json usage %v, want %v", usage, want)
			break
		}
	}
	if string(raw["usage_known"]) != "true" {
		t.Errorf("result.json usage_known %s", raw["usage_known"])
	}
	for _, name := range []string{"cost_usd", "cost_known", "num_turns", "claude_session_id"} {
		if _, ok := raw[name]; !ok {
			t.Errorf("result.json lost %q", name)
		}
	}
}

// A result.json written before the usage fields existed reads as unknown
// usage, beside the fields it does carry.
func TestOlderResultFileReadsAsUnknownUsage(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "result-ef147b7.json"))
	if err != nil {
		t.Fatal(err)
	}
	var res Result
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, &res, TokenUsage{}, false)
	if res.CostUSD != 0.8312 || !res.CostKnown || res.NumTurns != 14 || res.ClaudeID == "" || res.Outcome.Status != "done" {
		t.Errorf("older result.json read as %+v", res)
	}
}

// A claude turn that never emitted its result event reported no usage, and
// the assistant events' per-message counts are not summed in its place.
func TestClaudeUsageUnknownWithoutAResultEvent(t *testing.T) {
	const assistant = `echo '{"type":"assistant","message":{"id":"msg_1","usage":{"input_tokens":3,"output_tokens":1,"cache_creation_input_tokens":5,"cache_read_input_tokens":7}}}'
`
	tests := map[string]struct {
		body string
		edit func(*Request)
	}{
		"killed": {body: assistant + `kill -KILL $$`},
		"timed out": {body: assistant + `sleep 30`, edit: func(r *Request) {
			r.Profile.Timeout = 300 * time.Millisecond
		}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			res := runClaude(t, tc.body, tc.edit)
			if !res.IsError {
				t.Fatalf("result %+v, want a failed session", res)
			}
			assertUsage(t, res, TokenUsage{}, false)
			got, raw := readResultFile(t, res.SessionDir)
			assertUsage(t, &got, TokenUsage{}, false)
			if string(raw["usage_known"]) != "false" {
				t.Errorf("result.json usage_known %s", raw["usage_known"])
			}
		})
	}
}

// A crashed Claude Code process ends with an error_during_execution result
// whose usage is zeroed, which is no usage at all. An error result that
// reports counts is what claude spent, cost-capped turns included, and a
// successful result's counts are what it reported whatever they are.
func TestClaudeErrorResultUsage(t *testing.T) {
	tests := map[string]struct {
		body  string
		cap   float64
		want  TokenUsage
		known bool
	}{
		"crashed": {body: `
echo '{"type":"assistant","message":{"id":"msg_1","usage":{"input_tokens":3,"output_tokens":1,"cache_creation_input_tokens":5,"cache_read_input_tokens":7}}}'
echo '{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"s1","num_turns":1,"total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0},"modelUsage":{}}'
exit 1
`},
		"over the budget": {body: `
echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"session_id":"s1","num_turns":3,"total_cost_usd":0.62,"usage":{"input_tokens":120,"output_tokens":80,"cache_creation_input_tokens":300,"cache_read_input_tokens":4000}}'
`, cap: 0.5, want: TokenUsage{Input: 120, CacheRead: 4000, CacheWrite: 300, Output: 80}, known: true},
		"success with no tokens": {body: `
echo '{"type":"result","subtype":"success","result":"done","session_id":"s1","num_turns":1,"total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}'
`, known: true},
		"no usage object": {body: `
echo '{"type":"result","subtype":"success","result":"done","session_id":"s1","num_turns":1,"total_cost_usd":0.01}'
`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			res := runClaude(t, tc.body, func(r *Request) { r.CostCapUSD = tc.cap })
			assertUsage(t, res, tc.want, tc.known)
		})
	}
}

// A resumed claude turn's result event carries the conversation's restored
// totals: total_cost_usd and modelUsage, and on the Claude Code versions
// that restore usage too, a usage object that is not this invocation's
// alone. Whatever version the init event names, the turn reports no usage
// rather than any of those figures.
func TestResumedClaudeTurnReportsNoUsage(t *testing.T) {
	for _, version := range []string{"2.1.270", "2.1.300"} {
		t.Run(version, func(t *testing.T) {
			body := `printf '%s\n' "$@" > "$TASK_SESSION_DIR/args.txt"
echo '{"type":"system","subtype":"init","session_id":"s0","model":"claude-init","claude_code_version":"` + version + `"}'
echo '{"type":"assistant","message":{"id":"msg_1","model":"claude-answered","usage":{"input_tokens":11,"output_tokens":1,"cache_creation_input_tokens":33,"cache_read_input_tokens":44}}}'
echo '{"type":"result","subtype":"success","result":"done","session_id":"s0","num_turns":1,"total_cost_usd":4.2,"usage":{"input_tokens":9011,"output_tokens":7022,"cache_creation_input_tokens":20033,"cache_read_input_tokens":800044},"modelUsage":{"claude-answered":{"inputTokens":9011,"outputTokens":7022,"cacheReadInputTokens":800044,"cacheCreationInputTokens":20033,"costUSD":4.2}}}'
`
			res := runClaude(t, body, func(r *Request) { r.ResumeID = "s0" })
			if args := readArgs(t, res.SessionDir); !slices.Contains(args, "--resume") {
				t.Fatalf("the turn was not resumed: %q", args)
			}
			if res.IsError || !res.CostKnown {
				t.Fatalf("result %+v, want a finished turn", res)
			}
			assertUsage(t, res, TokenUsage{}, false)
			got, _ := readResultFile(t, res.SessionDir)
			assertUsage(t, &got, TokenUsage{}, false)
		})
	}
}

// Complete's token fields are the usage Run reports for the same stream.
func TestCompleteAndRunReportTheSameUsage(t *testing.T) {
	f := newCompletionFixture(t, claudeUsageStream)
	c, err := f.r.Complete(context.Background(), completionRequest())
	if err != nil {
		t.Fatal(err)
	}
	completed := TokenUsage{Input: c.InputTokens, CacheRead: c.CacheReadTokens, CacheWrite: c.CacheCreationTokens, Output: c.OutputTokens}
	res := runClaude(t, claudeUsageStream, nil)
	if completed != res.Usage || completed != claudeUsageWant {
		t.Errorf("Complete reported %+v, Run %+v, want %+v", completed, res.Usage, claudeUsageWant)
	}
}

// RunRestricted and an Enforcer session's Run report the usage Run reports
// for the same stream.
func TestRestrictedAndEnforcedTurnsReportTheSameUsage(t *testing.T) {
	ran := runClaude(t, claudeUsageStream, nil)
	assertUsage(t, ran, claudeUsageWant, true)

	bin, _ := restrictedFake(t, "claude", claudeUsageStream)
	restricted, err := restrictedRunner(t, bin, "").RunRestricted(context.Background(), restrictedRequestFor(AgentClaude, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	assertUsage(t, restricted.Result, ran.Usage, ran.UsageKnown)

	l := newConfinedLayout(t)
	s, err := NewHostNone(Runner{ClaudeBin: fakeClaude(t, claudeUsageStream), Confiner: &fakeConfiner{}, SystemPaths: []Mount{}}).Prepare(context.Background(), l.grants())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Release(context.Background()) }()
	enforced, err := s.Run(context.Background(), l.turn())
	if err != nil {
		t.Fatal(err)
	}
	assertUsage(t, enforced, ran.Usage, ran.UsageKnown)
}
