package agent

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/kpenfound/agentcore/agent/agenttest"
)

// Two model requests of one codex turn, in codex's own figures:
// inputTokens counts cachedInputTokens, and outputTokens counts
// reasoningOutputTokens.
var (
	codexRequest1 = agenttest.CodexTokenBreakdown{TotalTokens: 1650, InputTokens: 1000, CachedInputTokens: 600, OutputTokens: 650, ReasoningOutputTokens: 250}
	codexRequest2 = agenttest.CodexTokenBreakdown{TotalTokens: 1500, InputTokens: 1200, CachedInputTokens: 1000, OutputTokens: 300, ReasoningOutputTokens: 100}
	// codexEarlier is the thread's total before this turn: the earlier
	// turns' requests, which a resumed turn must not report.
	codexEarlier = agenttest.CodexTokenBreakdown{TotalTokens: 52000, InputTokens: 50000, CachedInputTokens: 30000, OutputTokens: 2000, ReasoningOutputTokens: 800}
	// codexEarlierLast is the last request of the turn before this one,
	// part of codexEarlier.
	codexEarlierLast = agenttest.CodexTokenBreakdown{TotalTokens: 9000, InputTokens: 8500, CachedInputTokens: 8000, OutputTokens: 500, ReasoningOutputTokens: 200}
)

// codexRequestsWant is codexRequest1 and codexRequest2 as a TokenUsage:
// input minus cached input, cached input, no cache write, and output with
// its reasoning counted once.
var codexRequestsWant = TokenUsage{Input: 400 + 200, CacheRead: 600 + 1000, CacheWrite: 0, Output: 650 + 300}

// codexSum adds breakdowns field by field, the way codex builds a total.
func codexSum(bs ...agenttest.CodexTokenBreakdown) agenttest.CodexTokenBreakdown {
	var s agenttest.CodexTokenBreakdown
	for _, b := range bs {
		s.TotalTokens += b.TotalTokens
		s.InputTokens += b.InputTokens
		s.CachedInputTokens += b.CachedInputTokens
		s.OutputTokens += b.OutputTokens
		s.ReasoningOutputTokens += b.ReasoningOutputTokens
	}
	return s
}

// codexNotify is a scripted notification step.
func codexNotify(m agenttest.CodexAppServerMessage) agenttest.CodexAppServerAction {
	return agenttest.CodexAppServerAction{Notify: &m}
}

// codexTokens is the update codex sends after a request of turnID whose
// usage is last, on a thread whose total is then total.
func codexTokens(turnID string, total, last agenttest.CodexTokenBreakdown) agenttest.CodexAppServerAction {
	return codexNotify(agenttest.CodexTokenUsageUpdated("thread-u", turnID, total, last))
}

var (
	codexAnswer        = codexNotify(agenttest.CodexAppServerMessage{Method: "item/completed", Params: map[string]any{"item": map[string]any{"type": "agentMessage", "text": "done"}}})
	codexTurnCompleted = codexTurnEnded("completed")
)

// codexTurnEnded is turn/completed carrying status.
func codexTurnEnded(status string) agenttest.CodexAppServerAction {
	return codexNotify(agenttest.CodexAppServerMessage{Method: "turn/completed", Params: map[string]any{"turn": map[string]any{"status": status}}})
}

var codexTestPrices = map[string]TokenPrice{
	"gpt-5":  {Input: 100, CachedInput: 25, Output: 400},
	"actual": {Input: 1000, CachedInput: 100, Output: 2000},
}

func assertDerivedCost(t *testing.T, res *Result, model string, usd float64) {
	t.Helper()
	if res.Model != model || !res.CostKnown || !res.CostDerived || res.CostUSD != usd {
		t.Errorf("want derived cost $%v for %q, got %+v", usd, model, res)
	}
}

func codexUsageSession(t *testing.T, script agenttest.CodexAppServerScript) (*Runner, Request, string) {
	t.Helper()
	bin, record := agenttest.CodexAppServer(t, script)
	runner := &Runner{CodexBin: bin, SessionsDir: t.TempDir(), TokenPrices: codexTestPrices}
	req := grantAll(Request{Name: "usage", Profile: codexRole("gpt-5"), Workspace: fakeWorkspace{dir: realTempDir(t)}, Prompt: "TASK"}, "FAKE_CODEX_APP_SERVER*")
	return runner, req, record
}

// runCodexUsage runs one codex session against the shared fake scripted
// by script; edit, when not nil, changes the request first.
func runCodexUsage(t *testing.T, script agenttest.CodexAppServerScript, edit func(*Request)) *Result {
	t.Helper()
	runner, req, _ := codexUsageSession(t, script)
	if edit != nil {
		edit(&req)
	}
	res, err := runner.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func resumed(req *Request) { req.ResumeID = "thread-u" }

func TestCodexUnpricedUsage(t *testing.T) {
	for _, test := range []struct {
		name, profile, answer string
		prices                map[string]TokenPrice
		wantModel             string
	}{
		{"nil table", "gpt-5", "actual", nil, ""},
		{"empty table", "gpt-5", "actual", map[string]TokenPrice{}, ""},
		{"unpriced answer", "gpt-5", "Actual", codexTestPrices, "Actual"},
		{"unpriced profile", "other", "", codexTestPrices, "other"},
		{"unnamed", "", "", map[string]TokenPrice{"": {Input: 100}}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner, req, _ := codexUsageSession(t, agenttest.CodexAppServerScript{
				ThreadID: "thread-u", TurnID: "turn-1", Model: test.answer,
				Actions: []agenttest.CodexAppServerAction{
					codexTokens("turn-1", codexRequest1, codexRequest1), codexAnswer, codexTurnCompleted,
				},
			})
			runner.TokenPrices = test.prices
			req.Profile.Model = test.profile
			req.CostCapUSD = 0.01
			res, err := runner.Run(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if !res.UsageKnown || res.Model != test.wantModel || res.CostKnown || res.CostDerived || res.CostUSD != 0 || res.CostCapped || res.IsError {
				t.Fatalf("unpriced usage, want model %q: %+v", test.wantModel, res)
			}
		})
	}
}

func TestCodexCostCap(t *testing.T) {
	for _, ending := range []string{"wait for interrupt", "complete"} {
		t.Run(ending, func(t *testing.T) {
			script := agenttest.CodexAppServerScript{
				ThreadID: "thread-u", TurnID: "turn-1",
				Actions: []agenttest.CodexAppServerAction{
					codexTokens("turn-1", codexRequest1, codexRequest1),
					codexTokens("turn-1", codexSum(codexRequest1, codexRequest2), codexRequest2),
				},
			}
			if ending == "complete" {
				script.Actions = append(script.Actions, codexTurnCompleted)
			} else {
				script.Interrupt = &agenttest.CodexAppServerInterrupt{Status: "interrupted"}
			}
			runner, req, record := codexUsageSession(t, script)
			req.CostCapUSD = 0.48
			var timing InvocationTiming
			req.OnTiming = func(report InvocationTiming) { timing = report }
			req.Profile.Timeout = 10 * time.Second
			res, err := runner.Run(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			assertCapped(t, res, 0.48)
			assertUnknownTimingSession(t, timing, TimingHost, "", TimingCostCapped)
			assertDerivedCost(t, res, "gpt-5", 0.48)
			if ending == "wait for interrupt" && !linesContain(agenttest.ReadCodexAppServerRecord(t, record).Lines, `"method":"turn/interrupt"`) {
				t.Error("the app server never received turn/interrupt")
			}
		})
	}
}

func TestCodexUsageMapsEachRequest(t *testing.T) {
	res := runCodexUsage(t, agenttest.CodexAppServerScript{
		ThreadID: "thread-u",
		TurnID:   "turn-1",
		Actions: []agenttest.CodexAppServerAction{
			codexTokens("turn-1", codexRequest1, codexRequest1),
			codexTokens("turn-1", codexSum(codexRequest1, codexRequest2), codexRequest2),
			codexAnswer,
			codexTurnCompleted,
		},
	}, nil)
	if res.IsError {
		t.Fatalf("result = %+v", res)
	}
	assertUsage(t, res, codexRequestsWant, true)
	assertDerivedCost(t, res, "gpt-5", 0.48)
	if got := res.Usage.Total(); got != 600+1600+950 {
		t.Errorf("total %d, want the sum of the four counts", got)
	}
	got, raw := readResultFile(t, res.SessionDir)
	assertUsage(t, &got, codexRequestsWant, true)
	assertDerivedCost(t, &got, "gpt-5", 0.48)
	if string(raw["cost_derived"]) != "true" {
		t.Errorf("result.json cost_derived = %s", raw["cost_derived"])
	}
}

// A resumed thread's total already holds the earlier turns' tokens when
// the turn starts; the turn reports its own requests alone.
func TestCodexUsageResumedThreadReportsThisTurnOnly(t *testing.T) {
	res := runCodexUsage(t, agenttest.CodexAppServerScript{
		ResumeID: "thread-u",
		Model:    "actual",
		TurnID:   "turn-2",
		Actions: []agenttest.CodexAppServerAction{
			codexTokens("turn-2", codexSum(codexEarlier, codexRequest1), codexRequest1),
			codexTokens("turn-2", codexSum(codexEarlier, codexRequest1, codexRequest2), codexRequest2),
			codexAnswer,
			codexTurnCompleted,
		},
	}, resumed)
	assertUsage(t, res, codexRequestsWant, true)
	assertDerivedCost(t, res, "actual", 2.66)
}

// On thread/resume codex replays the thread's stored usage under the turn
// that recorded it, and it repeats an update unchanged beside a rate-limit
// update: each request is counted once.
func TestCodexUsageCountsRepeatedAndReplayedUpdatesOnce(t *testing.T) {
	replay := agenttest.CodexTokenUsageUpdated("thread-u", "turn-1", codexEarlier, codexEarlierLast)
	first := codexTokens("turn-2", codexSum(codexEarlier, codexRequest1), codexRequest1)
	second := codexTokens("turn-2", codexSum(codexEarlier, codexRequest1, codexRequest2), codexRequest2)
	res := runCodexUsage(t, agenttest.CodexAppServerScript{
		ResumeID:     "thread-u",
		TurnID:       "turn-2",
		ThreadNotify: []agenttest.CodexAppServerMessage{replay, replay},
		Actions: []agenttest.CodexAppServerAction{
			first,
			first,
			codexNotify(replay),
			second,
			second,
			first,
			codexAnswer,
			codexTurnCompleted,
		},
	}, resumed)
	assertUsage(t, res, codexRequestsWant, true)
	assertDerivedCost(t, res, "gpt-5", 0.48)
}

// A resumed turn that ends before any request of its own completes
// reports no usage, whatever the replayed update carried.
func TestCodexUsageReplayAloneIsUnknown(t *testing.T) {
	replay := agenttest.CodexTokenUsageUpdated("thread-u", "turn-1", codexEarlier, codexEarlierLast)
	res := runCodexUsage(t, agenttest.CodexAppServerScript{
		ResumeID:     "thread-u",
		TurnID:       "turn-2",
		ThreadNotify: []agenttest.CodexAppServerMessage{replay},
		Actions:      []agenttest.CodexAppServerAction{codexNotify(replay), codexAnswer, codexTurnCompleted},
	}, resumed)
	assertUsage(t, res, TokenUsage{}, false)
	if res.CostKnown || res.CostDerived || res.CostUSD != 0 || res.Model != "gpt-5" {
		t.Errorf("replay without a new request: %+v", res)
	}
}

func TestCodexUsageWithoutAnUpdateIsUnknown(t *testing.T) {
	res := runCodexUsage(t, agenttest.CodexAppServerScript{
		ThreadID: "thread-u",
		TurnID:   "turn-1",
		Actions:  []agenttest.CodexAppServerAction{codexAnswer, codexTurnCompleted},
	}, nil)
	if res.IsError || res.CostKnown || res.CostDerived || res.CostUSD != 0 {
		t.Fatalf("result = %+v", res)
	}
	assertUsage(t, res, TokenUsage{}, false)
}

// A turn that ends failed or with an error notification keeps the counts
// its updates carried.
func TestCodexUsageSurvivesAFailedTurn(t *testing.T) {
	for name, end := range map[string]agenttest.CodexAppServerAction{
		"failed": codexTurnEnded("failed"),
		"error":  codexNotify(agenttest.CodexAppServerMessage{Method: "error", Params: map[string]any{"message": "stream disconnected"}}),
	} {
		t.Run(name, func(t *testing.T) {
			res := runCodexUsage(t, agenttest.CodexAppServerScript{
				ThreadID: "thread-u",
				Model:    "actual",
				TurnID:   "turn-1",
				Actions: []agenttest.CodexAppServerAction{
					codexTokens("turn-1", codexRequest1, codexRequest1),
					codexTokens("turn-1", codexSum(codexRequest1, codexRequest2), codexRequest2),
					end,
				},
			}, nil)
			if !res.IsError {
				t.Errorf("result = %+v, want an error", res)
			}
			assertUsage(t, res, codexRequestsWant, true)
			assertDerivedCost(t, res, "actual", 2.66)
		})
	}
}

func TestCodexCostBeforeServerExit(t *testing.T) {
	res := runCodexUsage(t, agenttest.CodexAppServerScript{
		ThreadID: "thread-u", TurnID: "turn-1", ExitBefore: "turn/completed",
		Actions: []agenttest.CodexAppServerAction{codexTokens("turn-1", codexRequest1, codexRequest1)},
	}, nil)
	if !res.IsError {
		t.Fatalf("want an error for the incomplete turn: %+v", res)
	}
	assertDerivedCost(t, res, "gpt-5", 0.315)
}

func TestCodexUsageSurvivesATimedOutTurn(t *testing.T) {
	script := agenttest.CodexAppServerScript{
		ThreadID:  "thread-u",
		TurnID:    "turn-1",
		Interrupt: &agenttest.CodexAppServerInterrupt{Status: "interrupted"},
		Actions: []agenttest.CodexAppServerAction{
			codexTokens("turn-1", codexRequest1, codexRequest1),
			codexTokens("turn-1", codexSum(codexRequest1, codexRequest2), codexRequest2),
		},
	}
	for _, limit := range []string{"profile timeout", "context deadline"} {
		t.Run(limit, func(t *testing.T) {
			runner, req, _ := codexUsageSession(t, script)
			ctx := context.Background()
			if limit == "context deadline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			} else {
				req.Profile.Timeout = time.Second
			}
			res, err := runner.Run(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if !res.TimedOut {
				t.Errorf("result = %+v, want a timed-out turn", res)
			}
			assertUsage(t, res, codexRequestsWant, true)
			assertDerivedCost(t, res, "gpt-5", 0.48)
		})
	}
}

func TestCodexUsageAndCostAcrossRunners(t *testing.T) {
	bin, _ := agenttest.CodexAppServer(t, restrictedCodexScript(agenttest.CodexAppServerScript{
		TurnID: "turn-1",
		Model:  "actual",
		Actions: []agenttest.CodexAppServerAction{
			codexTokens("turn-1", codexRequest1, codexRequest1),
			codexTokens("turn-1", codexSum(codexRequest1, codexRequest2), codexRequest2),
			codexAnswer,
			codexTurnCompleted,
		},
	}))
	runner := restrictedRunner(t, "", bin)
	runner.TokenPrices = codexTestPrices
	restricted, err := runner.RunRestricted(context.Background(), restrictedRequestFor(AgentCodex, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	run, err := runner.Run(context.Background(), grantAll(Request{Name: "usage", Profile: codexRole("gpt-5"), Workspace: fakeWorkspace{dir: realTempDir(t)}, Prompt: "TASK"}, "FAKE_CODEX_APP_SERVER*"))
	if err != nil {
		t.Fatal(err)
	}
	layout := newConfinedLayout(t)
	grants := layout.grants()
	grants.Tools = []string{ToolsAll}
	grants.Env = append(grants.Env, "FAKE_CODEX_APP_SERVER*")
	runner.Confiner = &fakeConfiner{}
	runner.SystemPaths = []Mount{}
	session, err := NewHostNone(*runner).Prepare(context.Background(), grants)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Release(context.Background()) }()
	req := layout.turn()
	req.Profile = codexRole("")
	enforced, err := session.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, res := range []*Result{run, restricted.Result, enforced} {
		assertUsage(t, res, codexRequestsWant, true)
		assertDerivedCost(t, res, "actual", 2.66)
	}
}

// runCodexFakeUsage drives a plain turn through codexRPCRun against the
// in-process fake playing script, and returns the usage it reported.
func runCodexFakeUsage(t *testing.T, script func(f *codexFakeRPC)) *usageMeter {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		script(newCodexFakeRPC(t, stdinR, stdoutW))
		_ = stdoutW.Close()
		_ = stdinR.Close()
	}()
	usage := &usageMeter{}
	var transcript bytes.Buffer
	_, _ = codexRPCRun(stdinW, stdoutR, &transcript, codexRPCTurn{Cwd: "/w", Prompt: "p"}, nil, usage)
	<-done
	return usage
}

// An update read before turn/start's answer names its turn counts only
// when that turn is the one turn/start started, and a turn's update after
// that answer naming another turn does not count. The lines are what
// codex app-server writes, cacheWriteInputTokens and modelContextWindow
// included.
func TestCodexUsageBeforeTurnStartIsAttributedByTurnID(t *testing.T) {
	const (
		replayed = `{"jsonrpc":"2.0","method":"thread/tokenUsage/updated","params":{"threadId":"thread-abc","turnId":"turn-0","tokenUsage":{"total":{"totalTokens":9000,"inputTokens":8500,"cachedInputTokens":8000,"cacheWriteInputTokens":0,"outputTokens":500,"reasoningOutputTokens":200},"last":{"totalTokens":9000,"inputTokens":8500,"cachedInputTokens":8000,"cacheWriteInputTokens":0,"outputTokens":500,"reasoningOutputTokens":200},"modelContextWindow":272000}}}`
		early    = `{"jsonrpc":"2.0","method":"thread/tokenUsage/updated","params":{"threadId":"thread-abc","turnId":"turn-1","tokenUsage":{"total":{"totalTokens":10650,"inputTokens":9500,"cachedInputTokens":8600,"cacheWriteInputTokens":0,"outputTokens":1150,"reasoningOutputTokens":450},"last":{"totalTokens":1650,"inputTokens":1000,"cachedInputTokens":600,"cacheWriteInputTokens":0,"outputTokens":650,"reasoningOutputTokens":250},"modelContextWindow":272000}}}`
		late     = `{"jsonrpc":"2.0","method":"thread/tokenUsage/updated","params":{"threadId":"thread-abc","turnId":"turn-1","tokenUsage":{"total":{"totalTokens":12150,"inputTokens":10700,"cachedInputTokens":9600,"cacheWriteInputTokens":0,"outputTokens":1450,"reasoningOutputTokens":550},"last":{"totalTokens":1500,"inputTokens":1200,"cachedInputTokens":1000,"cacheWriteInputTokens":0,"outputTokens":300,"reasoningOutputTokens":100},"modelContextWindow":272000}}}`
	)
	usage := runCodexFakeUsage(t, func(f *codexFakeRPC) {
		codexHandshake(f, replayed, early)
		f.raw(replayed)
		f.raw(late)
		f.raw(early)
		f.notify("turn/completed", map[string]any{"turn": map[string]any{"status": "completed"}})
		f.recv()
	})
	if usage.usage != codexRequestsWant || !usage.known {
		t.Errorf("usage %+v known %v, want %+v known true", usage.usage, usage.known, codexRequestsWant)
	}
}

// A request that overflows the context window makes codex reset the
// thread's total to the window's size with every other field zero; the
// requests before and after it are still counted once each.
func TestCodexUsageSurvivesATotalReset(t *testing.T) {
	reset := agenttest.CodexTokenBreakdown{TotalTokens: 272000}
	res := runCodexUsage(t, agenttest.CodexAppServerScript{
		ThreadID: "thread-u",
		TurnID:   "turn-1",
		Actions: []agenttest.CodexAppServerAction{
			codexTokens("turn-1", codexRequest1, codexRequest1),
			codexTokens("turn-1", reset, agenttest.CodexTokenBreakdown{TotalTokens: 272000 - codexRequest1.TotalTokens}),
			codexTokens("turn-1", codexSum(reset, codexRequest2), codexRequest2),
			codexAnswer,
			codexTurnCompleted,
		},
	}, nil)
	assertUsage(t, res, codexRequestsWant, true)
}
