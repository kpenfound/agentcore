package agent

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestTimingSchemaOneQualification(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name               string
		total, early, late int64
		want               bool
	}{
		{"shared example", 12000, 12, 16, true},
		{"relative boundary", 1010, 4, 6, true},
		{"relative outside", 1009, 4, 6, false},
		{"absolute boundary", 10100, 50, 50, true},
		{"absolute outside", 60101, 50, 51, false},
		{"unordered brackets", 10, 4, 6, false},
		{"inward", 10000, -1, 2, false},
		{"coincident estimate", 0, 0, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inflation, omission := tc.early+tc.late, int64(0)
			r := InvocationTiming{
				SchemaVersion: TimingSchemaVersion, Backend: AgentCodex, ID: "example",
				Session:         TimingInterval{StartedAt: start, EndedAt: start.Add(time.Duration(tc.total) * time.Millisecond)},
				SessionCoverage: TimingCoverage{Level: TimingPartial},
				SessionEvidence: SessionTimingEvidence{
					Quality: TimingBounded, Clock: timingExecutionUTC, ResolutionMS: 1,
					Start:                  &TimingBoundaryEvidence{Source: timingSpawnBracket, Provenance: "estimated", MaxEarlyMS: &tc.early},
					End:                    &TimingBoundaryEvidence{Source: timingExitBracket, Provenance: "estimated", MaxLateMS: &tc.late},
					MaxDurationInflationMS: &inflation, MaxDurationOmissionMS: &omission,
				},
			}
			if r.ValidateSession() != tc.want {
				t.Fatalf("qualification = %t, want %t", r.ValidateSession(), tc.want)
			}
			for _, corrupt := range []func(*InvocationTiming){
				func(r *InvocationTiming) { r.SessionEvidence.MaxDurationInflationMS = nil },
				func(r *InvocationTiming) { r.SessionEvidence.Clock = "" },
				func(r *InvocationTiming) { r.SessionEvidence.MaxDurationOmissionMS = &inflation },
				func(r *InvocationTiming) { r.SessionEvidence.Start = &TimingBoundaryEvidence{Source: "unverified"} },
				func(r *InvocationTiming) { r.SchemaVersion = 0 },
			} {
				invalid := r
				corrupt(&invalid)
				if invalid.ValidateSession() {
					t.Errorf("incomplete evidence qualified: %+v", invalid)
				}
			}
		})
	}

	direct := InvocationTiming{
		SchemaVersion: TimingSchemaVersion, Backend: AgentCodex, ID: "example",
		Session:         TimingInterval{StartedAt: start, EndedAt: start},
		SessionCoverage: TimingCoverage{Level: TimingComplete},
		SessionEvidence: SessionTimingEvidence{
			Quality: TimingDirect, Clock: timingExecutionUTC, ResolutionNS: 1000,
			Start: &TimingBoundaryEvidence{Source: timingExecEvent, Provenance: "observed"},
			End:   &TimingBoundaryEvidence{Source: timingExitEvent, Provenance: "observed"},
		},
	}
	if !direct.ValidateSession() {
		t.Fatal("proven direct zero was rejected")
	}
}

func TestTimingMalformedCallsKeepValidSiblings(t *testing.T) {
	inv := &invocationTiming{report: InvocationTiming{SchemaVersion: TimingSchemaVersion, Version: "0.162.1", Backend: AgentCodex}}
	maxMillis := int64((1<<63 - 1) / time.Millisecond)
	timeMS := int64(1767225600000)
	strong := milliseconds(timeMS)
	duration := int64(1000)
	// A valid start near the transport limit cannot anchor an out-of-range
	// recovered end. An out-of-range raw start can still have a duration.
	for _, start := range []int64{maxMillis, 253402300799999} {
		tool := codexRuntimeTool{runtime: []codexRawEvent{
			runtimeTimingEvent("tool_call_runtime_started", milliseconds(start), nil),
			runtimeTimingEvent("tool_call_runtime_ended", time.Time{}, &duration),
		}}
		tool.collect(&codexTiming{}, codexItemKey{}, nil, nil, nil, inv, nil)
	}
	tool := codexRuntimeTool{runtime: []codexRawEvent{
		runtimeTimingEvent("tool_call_runtime_started", time.Time{}, nil),
		runtimeTimingEvent("tool_call_runtime_ended", milliseconds(100), &duration),
	}}
	tool.collect(&codexTiming{}, codexItemKey{}, nil, nil, nil, inv, nil)
	inv.addCall(CallTiming{Kind: TimingModel, Interval: TimingInterval{StartedAt: strong, EndedAt: strong.Add(-time.Millisecond)}})
	inv.addCall(CallTiming{Kind: TimingModel, Interval: TimingInterval{StartedAt: strong, EndedAt: strong.Add(time.Millisecond)}})
	data, err := json.Marshal(inv.report)
	var got InvocationTiming
	if err != nil || json.Unmarshal(data, &got) != nil || len(got.Calls) != 5 {
		t.Fatalf("mixed report is not serializable: %s, %v", data, err)
	}
	for _, call := range got.Calls[:3] {
		if call.Interval.Valid() || call.ReportedDurationMS == nil || *call.ReportedDurationMS != duration {
			t.Errorf("malformed native call lost valid execution duration: %+v", call)
		}
	}
	if got.Calls[0].Interval.StartedAt.IsZero() || got.Calls[2].Interval.EndedAt.IsZero() {
		t.Fatal("valid independent native execution edges were discarded")
	}
	if got.Calls[3].Interval.Valid() || got.Calls[3].Observed == nil || !got.Calls[4].Interval.Valid() {
		t.Fatalf("reversed call or valid sibling misclassified: %s", data)
	}
}

func runtimeTimingEvent(kind string, at time.Time, duration *int64) codexRawEvent {
	event := codexRawEvent{runtime: codexRuntimeEvidence{kind: TimingNativeTool, at: at, duration: duration}}
	event.Payload.Type = kind
	return event
}

func TestTimingSbxFramesAuthenticateAndKeepIndependentEvidence(t *testing.T) {
	var stderr bytes.Buffer
	g := sbxTiming{stderr: &stderr, key: [32]byte{3, 1, 4, 1, 5}}
	frame := func(key []byte, f sbxTimingFrame) string {
		p, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		encoded := base64.RawURLEncoding.EncodeToString(p)
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte(encoded))
		return timingFramePrefix + hex.EncodeToString(mac.Sum(nil)) + "." + encoded + "\n"
	}
	at := int64(1767225600000)
	start := frame(g.key[:], sbxTimingFrame{Seq: 1, Kind: "start", Bounds: [2]int64{at, at + 4}})
	fake := frame([]byte("untrusted"), sbxTimingFrame{Seq: 2, Kind: "exit", Bounds: [2]int64{at + 9994, at + 10000}})
	realExit := frame(g.key[:], sbxTimingFrame{Seq: 3, Kind: "exit", Bounds: [2]int64{at + 9994, at + 10000}})
	clock := frame(g.key[:], sbxTimingFrame{Seq: 4, Kind: "clock"})
	truncated := timingFramePrefix + "truncated"
	for _, chunk := range []string{"warning", start[:5], start[5:], start, fake, truncated, realExit, clock, "tail"} {
		_, _ = g.Write([]byte(chunk))
	}
	g.flush()
	if stderr.String() != "warning"+fake+truncated+"tail" {
		t.Errorf("stderr changed: %q", stderr.String())
	}
	inv := &invocationTiming{guest: &g, codex: &codexTiming{}, report: InvocationTiming{
		ID: "example", SchemaVersion: TimingSchemaVersion, Backend: AgentCodex,
	}}
	g.collect(inv)
	if inv.report.ValidateSession() || inv.report.SessionCoverage.Level != TimingUnknown ||
		!g.start.Valid() || !g.exit.Valid() || inv.report.SessionEvidence.Observed == nil {
		t.Fatalf("a frame gap qualified the session or destroyed independent readings: %+v", inv.report)
	}
}

func TestTimingSbxClockDetectsDiscontinuity(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the observer runs in a Linux guest")
	}
	code := `
observer = {"__name__": "timing_observer"}
with open("timing_sbx.py", "rb") as script:
    exec(compile(script.read(), "timing_sbx.py", "exec"), observer)
time, sys = observer["time"], observer["sys"]
NS = observer["NS"]
clock = observer["ExecutionClock"]()
try:
    clock.sample()
    if not clock.verified():
        sys.exit("Dagger clock lacks the observer capability")
    real_time = time.time_ns
    time.time_ns = lambda: real_time() + 2 * NS
    clock.sample()
    if clock.verified():
        sys.exit("observed clock discontinuity was accepted")
finally:
    clock.close()
`
	cmd := exec.CommandContext(t.Context(), sbxPython, "-I", "-c", code)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clock observer: %v, %s", err, output)
	}
}

func TestTimingPublishedExchange(t *testing.T) {
	data, err := os.ReadFile("testdata/execution-clock/README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, ok := bytes.Cut(data, []byte("```json\n"))
	fixture, _, closed := bytes.Cut(block, []byte("\n```"))
	var reports []InvocationTiming
	if !ok || !closed || json.Unmarshal(fixture, &reports) != nil || len(reports) != 2 {
		t.Fatal("the published example does not decode as schema 1 reports")
	}
	measured, unknown := reports[0], reports[1]
	if !measured.ValidateSession() || unknown.ValidateSession() ||
		measured.Session.EndedAt.Sub(measured.Session.StartedAt) != 12*time.Second ||
		*measured.SessionEvidence.MaxDurationInflationMS != 28 || len(measured.Calls) != 2 ||
		!measured.Calls[0].Interval.Valid() || measured.Calls[1].Interval.Valid() {
		t.Fatalf("published example differs from the shared session rule: %+v", reports)
	}
	start, end := measured.Session.StartedAt, measured.Session.EndedAt
	anchor := CallTiming{ID: "call", Kind: TimingModel, Source: timingInference}
	anchor.Interval = TimingInterval{StartedAt: start.Add(time.Second), EndedAt: end}
	beyond := anchor
	beyond.Interval.EndedAt = end.Add(time.Millisecond)
	reversed := beyond
	reversed.Interval.StartedAt = beyond.Interval.EndedAt.Add(time.Millisecond)
	unverified := beyond
	unverified.Source = "app_server_duration"
	observed := beyond
	observed.Observed = &observed.Interval
	for _, tc := range []struct {
		name string
		call CallTiming
		want bool
	}{
		{"call ending at outer edge", anchor, true},
		{"execution beyond outer edge", beyond, false},
		{"reversed pair", reversed, true},
		{"unverified source", unverified, true},
		{"discarded observations", observed, true},
		{"unanchored duration", measured.Calls[1], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := measured
			report.Calls = []CallTiming{tc.call}
			if got := report.ValidateSession(); got != tc.want {
				t.Errorf("qualification = %t, want %t, call %+v", got, tc.want, tc.call)
			}
		})
	}
}
