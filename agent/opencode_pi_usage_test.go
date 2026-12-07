package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// stepUsage is a fake stream of a backend that reports tokens per finished
// step (opencode) or per assistant response (pi), in that backend's own
// event format.
type stepUsage struct {
	agent string
	// header is the stream's opening lines, before any step.
	header string
	// steps is two finished steps that go on to call tools, each costing
	// 0.5, and stepsWant their counts summed under the backend's mapping.
	steps     string
	stepsWant TokenUsage
	// last is the step that ends the run well, and allWant the counts of
	// every step summed.
	last    string
	allWant TokenUsage
	// noStep is streams in which no step finished.
	noStep map[string]string
	// resumeFlag is how the backend is told the session to resume.
	resumeFlag string
}

// opencodeSteps reports reasoning apart from output, and input without the
// cached tokens, as opencode does: output is output + reasoning.
var opencodeSteps = stepUsage{
	agent: AgentOpenCode,
	header: `echo '{"type":"step_start","timestamp":1,"sessionID":"ses_u","part":{"id":"prt_0","sessionID":"ses_u","messageID":"msg_1","type":"step-start","snapshot":"a1"}}'
`,
	steps: `echo '{"type":"step_finish","timestamp":2,"sessionID":"ses_u","part":{"id":"prt_1","sessionID":"ses_u","messageID":"msg_1","type":"step-finish","reason":"tool-calls","snapshot":"a2","cost":0.5,"tokens":{"total":1475,"input":120,"output":40,"reasoning":15,"cache":{"read":1000,"write":300}}}}'
echo '{"type":"tool_use","timestamp":3,"sessionID":"ses_u","part":{"type":"tool","tool":"bash","state":{"status":"completed"}}}'
echo '{"type":"step_finish","timestamp":4,"sessionID":"ses_u","part":{"id":"prt_2","sessionID":"ses_u","messageID":"msg_2","type":"step-finish","reason":"tool-calls","snapshot":"a3","cost":0.5,"tokens":{"total":1515,"input":30,"output":60,"reasoning":25,"cache":{"read":1400,"write":0}}}}'
`,
	stepsWant: TokenUsage{Input: 120 + 30, CacheRead: 1000 + 1400, CacheWrite: 300, Output: 40 + 15 + 60 + 25},
	last: `echo '{"type":"text","timestamp":5,"sessionID":"ses_u","part":{"type":"text","text":"all done"}}'
echo '{"type":"step_finish","timestamp":6,"sessionID":"ses_u","part":{"id":"prt_3","sessionID":"ses_u","messageID":"msg_3","type":"step-finish","reason":"stop","snapshot":"a4","cost":0.05,"tokens":{"total":1565,"input":5,"output":20,"reasoning":0,"cache":{"read":1500,"write":40}}}}'
`,
	allWant: TokenUsage{Input: 155, CacheRead: 3900, CacheWrite: 340, Output: 160},
	noStep: map[string]string{
		"text only": `echo '{"type":"text","sessionID":"ses_u","part":{"type":"text","text":"half way"}}'
`,
		"error before a step finished": `echo '{"type":"error","sessionID":"ses_u","error":{"name":"APIError","data":{"message":"provider refused"}}}'
`,
		"killed before a step finished": `kill -KILL $$
`,
	},
	resumeFlag: "--session",
}

// piSteps reports input without the cached tokens and output with the
// reasoning in it, as pi-ai does: the four fields map as they are, and
// reasoning is not added again.
var piSteps = stepUsage{
	agent: AgentPi,
	header: `echo '{"type":"session","version":3,"id":"pi-u","timestamp":"2026-12-07T10:00:00.000Z","cwd":"/work"}'
echo '{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":"TASK"}]}}'
`,
	steps: `echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"bash"}],"stopReason":"toolUse","usage":{"input":200,"output":50,"cacheRead":0,"cacheWrite":1800,"reasoning":20,"totalTokens":2050,"cost":{"input":0.1,"output":0.1,"cacheRead":0,"cacheWrite":0.3,"total":0.5}}}}'
echo '{"type":"message_end","message":{"role":"toolResult","toolCallId":"c1","content":[{"type":"text","text":"ok"}]}}'
echo '{"type":"turn_end"}'
echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"c2","name":"read"}],"stopReason":"toolUse","usage":{"input":40,"output":90,"cacheRead":1800,"cacheWrite":120,"reasoning":30,"totalTokens":2050,"cost":{"input":0.1,"output":0.2,"cacheRead":0.1,"cacheWrite":0.1,"total":0.5}}}}'
echo '{"type":"message_end","message":{"role":"toolResult","toolCallId":"c2","content":[{"type":"text","text":"ok"}]}}'
echo '{"type":"turn_end"}'
`,
	stepsWant: TokenUsage{Input: 200 + 40, CacheRead: 1800, CacheWrite: 1800 + 120, Output: 50 + 90},
	last: `echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"all done"}],"stopReason":"stop","usage":{"input":10,"output":25,"cacheRead":1920,"cacheWrite":0,"reasoning":0,"totalTokens":1955,"cost":{"input":0.01,"output":0.02,"cacheRead":0.02,"cacheWrite":0,"total":0.05}}}}'
echo '{"type":"turn_end"}'
`,
	allWant: TokenUsage{Input: 250, CacheRead: 3720, CacheWrite: 1920, Output: 165},
	noStep: map[string]string{
		"no assistant response": ``,
		"error the provider never answered": `echo '{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"429 rate limited","usage":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"totalTokens":0,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}}}}'
echo '{"type":"turn_end"}'
`,
		"killed before a response ended": `kill -KILL $$
`,
	},
	resumeFlag: "--session-id",
}

var stepUsageBackends = []stepUsage{opencodeSteps, piSteps}

// runSteps runs one session of the named backend's fake, whose stream is
// body; edit, when not nil, changes the request first.
func runSteps(t *testing.T, agentName, body string, edit func(*Request)) *Result {
	t.Helper()
	r, req := stepsRequest(t, agentName, body)
	if edit != nil {
		edit(&req)
	}
	res, err := r.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// stepsRequest is a runner whose opencode or pi is a fake with body as its
// stream, and a request for a session of it.
func stepsRequest(t *testing.T, agentName, body string) (*testRunner, Request) {
	t.Helper()
	r := newRunner(t, "")
	var role Profile
	switch agentName {
	case AgentOpenCode:
		r.OpenCodeBin = fakeOpenCode(t, `printf '%s\n' "$@" > "$TASK_SESSION_DIR/args.txt"
`+body)
		role = opencodeRole("")
	case AgentPi:
		r.PiBin = fakePi(t, `printf '%s\n' "$@" > "$TASK_SESSION_DIR/args.txt"
`+body)
		role = piRole("")
	default:
		t.Fatalf("no step stream for %q", agentName)
	}
	return r, Request{Name: "usage", Profile: role, Workspace: fakeWorkspace{dir: t.TempDir()}, Prompt: "TASK"}
}

// assertUsageWritten checks the result.json a session wrote holds the
// usage it returned.
func assertUsageWritten(t *testing.T, res *Result) {
	t.Helper()
	got, _ := readResultFile(t, res.SessionDir)
	if got.Usage != res.Usage || got.UsageKnown != res.UsageKnown {
		t.Errorf("result.json usage %+v known %v, the session returned %+v known %v", got.Usage, got.UsageKnown, res.Usage, res.UsageKnown)
	}
}

// A session's usage is its finished steps' counts summed under the
// backend's mapping: reasoning once in output, only uncached input in
// input.
func TestStepUsageIsTheStepsSummed(t *testing.T) {
	for _, b := range stepUsageBackends {
		t.Run(b.agent, func(t *testing.T) {
			res := runSteps(t, b.agent, b.header+b.steps+b.last, nil)
			if res.IsError || res.ErrorSubtype != "" || res.ResultText != "all done" {
				t.Fatalf("result %+v, want a finished turn", res)
			}
			assertUsage(t, res, b.allWant, true)
			assertUsageWritten(t, res)
		})
	}
}

// A resumed session's stream holds only this invocation's steps, and its
// usage is their sum: what a fresh session of the same steps reports.
func TestResumedStepUsageIsThisInvocations(t *testing.T) {
	for _, b := range stepUsageBackends {
		t.Run(b.agent, func(t *testing.T) {
			res := runSteps(t, b.agent, b.header+b.steps+b.last, func(r *Request) { r.ResumeID = "earlier" })
			args := lines(t, filepath.Join(res.SessionDir, "args.txt"))
			if i := slices.Index(args, b.resumeFlag); i < 0 || i+1 >= len(args) || args[i+1] != "earlier" {
				t.Fatalf("the session was not resumed: %q", args)
			}
			assertUsage(t, res, b.allWant, true)
		})
	}
}

// A session that ends before its last step keeps the counts of the steps
// it finished, however it ended: the runner's timeout, the cost cap, or
// the agent exiting or being killed on its own.
func TestStepUsageSurvivesAnEarlyEnd(t *testing.T) {
	for _, b := range stepUsageBackends {
		t.Run(b.agent, func(t *testing.T) {
			t.Run("timeout", func(t *testing.T) {
				res := runSteps(t, b.agent, b.header+b.steps+"sleep 30\n"+b.last, func(r *Request) {
					r.Profile.Timeout = time.Second
				})
				if !res.TimedOut || res.ErrorSubtype != "timeout" {
					t.Fatalf("result %+v, want a timed-out session", res)
				}
				assertUsage(t, res, b.stepsWant, true)
				assertUsageWritten(t, res)
			})
			t.Run("cost cap", func(t *testing.T) {
				res := runSteps(t, b.agent, b.header+b.steps+afterTheCap+"\n"+b.last, func(r *Request) {
					r.CostCapUSD = 1
				})
				assertCapped(t, res, 1)
				assertStoppedInFlight(t, res)
				assertUsage(t, res, b.stepsWant, true)
				assertUsageWritten(t, res)
			})
			for name, end := range map[string]string{"exited": "exit 3\n", "killed": "kill -KILL $$\n"} {
				t.Run(name, func(t *testing.T) {
					res := runSteps(t, b.agent, b.header+b.steps+end+b.last, nil)
					if !res.IsError {
						t.Fatalf("result %+v, want a failed session", res)
					}
					assertUsage(t, res, b.stepsWant, true)
					assertUsageWritten(t, res)
				})
			}
		})
	}
}

// The caller's cancellation still returns no Result and leaves no result
// file, whatever the steps finished before it reported.
func TestStepUsageCallerCancellationLeavesNoResult(t *testing.T) {
	for _, b := range stepUsageBackends {
		t.Run(b.agent, func(t *testing.T) {
			r, req := stepsRequest(t, b.agent, b.header+b.steps+"exec sleep 60\n")
			req.SessionDir = t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type ended struct {
				res *Result
				err error
			}
			done := make(chan ended, 1)
			go func() {
				res, err := r.Run(ctx, req)
				done <- ended{res, err}
			}()
			deadline := time.Now().Add(10 * time.Second)
			for CountTurns(filepath.Join(req.SessionDir, TranscriptFile)) < 2 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			got := <-done
			if !errors.Is(got.err, context.Canceled) || got.res != nil {
				t.Fatalf("cancellation returned %+v, %v", got.res, got.err)
			}
			if _, err := os.Stat(filepath.Join(req.SessionDir, ResultFile)); !os.IsNotExist(err) {
				t.Fatalf("result persisted after cancellation: %v", err)
			}
		})
	}
}

// A stream in which no step finished reported no usage: unknown, not zero.
func TestStepUsageUnknownWithoutAFinishedStep(t *testing.T) {
	for _, b := range stepUsageBackends {
		for name, body := range b.noStep {
			t.Run(b.agent+"/"+name, func(t *testing.T) {
				res := runSteps(t, b.agent, b.header+body, nil)
				assertUsage(t, res, TokenUsage{}, false)
				assertUsageWritten(t, res)
			})
		}
	}
}

// RunRestricted reports the usage Run reports for the same stream.
func TestRestrictedStepUsageIsRunsUsage(t *testing.T) {
	for _, b := range stepUsageBackends {
		t.Run(b.agent, func(t *testing.T) {
			stream := b.header + b.steps + b.last
			ran := runSteps(t, b.agent, stream, nil)
			assertUsage(t, ran, b.allWant, true)

			r := restrictedRunner(t, "", "")
			switch b.agent {
			case AgentOpenCode:
				r.OpenCodeBin, _ = restrictedOpenCodeFake(t, "", stream)
			case AgentPi:
				r.PiBin, _ = restrictedPiFake(t, stream)
			}
			restricted, err := r.RunRestricted(context.Background(), restrictedRequestFor(b.agent, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			assertUsage(t, restricted.Result, ran.Usage, ran.UsageKnown)
		})
	}
}
