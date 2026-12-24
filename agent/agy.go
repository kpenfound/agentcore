package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type agyBackend struct{}

func verifyAgyRequest(req Request) error {
	p := req.Profile
	switch {
	case p.Sandbox != SandboxSbx:
		return fmt.Errorf("%w: agent %q requires sandbox %q", ErrUnsupported, AgentAgy, SandboxSbx)
	case len(p.AllowedTools) > 0 || len(p.DisallowedTools) > 0:
		return fmt.Errorf("%w: agent %q cannot enforce profile tool restrictions", ErrUnsupported, AgentAgy)
	case len(p.MCP) > 0 || req.HostMCP != nil || len(req.Grants.HostServers) > 0:
		return fmt.Errorf("%w: agent %q does not support caller-supplied MCP", ErrUnsupported, AgentAgy)
	case len(p.Skills) > 0:
		return fmt.Errorf("%w: agent %q does not support caller-supplied skills", ErrUnsupported, AgentAgy)
	case req.ResumeID != "":
		return fmt.Errorf("%w: agent %q requires a fresh conversation", ErrUnsupported, AgentAgy)
	}
	return nil
}

func (agyBackend) command(_ context.Context, r *Runner, b Backend, req Request, _ sessionPaths) (string, []string, string, []envVar, error) {
	prompt := req.Prompt
	if req.SystemPrompt != "" {
		prompt = req.SystemPrompt + "\n\n" + prompt
	}
	args := []string{"-p", prompt, "--output-format", "stream-json", "--disable-slash-commands"}
	if req.Profile.Model != "" {
		args = append(args, "--model", req.Profile.Model)
	}
	if req.Profile.Effort != "" {
		args = append(args, "--effort", req.Profile.Effort)
	}
	return b.executable(r), args, "", nil, nil
}

type agyUsage struct {
	Input     int64 `json:"input_tokens"`
	Output    int64 `json:"output_tokens"`
	CacheRead int64 `json:"cache_read_tokens"`
}

func (u agyUsage) tokens() TokenUsage {
	// agy's input includes cache reads and its output includes thinking.
	return TokenUsage{Input: u.Input - u.CacheRead, CacheRead: u.CacheRead, Output: u.Output}
}

type agyStepUpdate struct {
	State string    `json:"state"`
	Type  string    `json:"step_type"`
	Usage *agyUsage `json:"usage"`
}

type agyEvent struct {
	Event          string         `json:"event"`
	ConversationID string         `json:"conversation_id"`
	Step           *agyStepUpdate `json:"step_update"`
	Result         *struct {
		ConversationID string    `json:"conversation_id"`
		Status         string    `json:"status"`
		Response       string    `json:"response"`
		Error          string    `json:"error"`
		NumTurns       int       `json:"num_turns"`
		Usage          *agyUsage `json:"usage"`
	} `json:"result"`
}

func (agyBackend) consume(r *Runner, stdout io.Reader, transcript io.Writer, _ *costMeter, usage *usageMeter) (*streamEnd, *RateLimit, error) {
	var end *streamEnd
	var conversationID string
	err := r.tee(stdout, transcript, func(line []byte, _ string) {
		var ev agyEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return
		}
		switch ev.Event {
		case "init":
			conversationID = ev.ConversationID
		case "step_update":
			if ev.Step != nil && ev.Step.State == "DONE" && ev.Step.Usage != nil {
				usage.add(ev.Step.Usage.tokens())
			}
		case "result":
			result := ev.Result
			if result == nil || result.Status == "" {
				return
			}
			if result.Usage != nil {
				usage.set(result.Usage.tokens())
			}
			subtype := strings.ToLower(result.Status)
			response := result.Response
			if subtype != "success" && result.Error != "" {
				response = result.Error
			}
			end = &streamEnd{
				SessionID: result.ConversationID,
				Result:    response,
				Subtype:   subtype,
				NumTurns:  result.NumTurns,
			}
			if end.SessionID == "" {
				end.SessionID = conversationID
			}
		}
	})
	return end, nil, err
}
