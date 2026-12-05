package agent

import (
	"context"
	_ "embed"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml"
)

//go:embed dagger_mcp_bridge.py
var daggerMCPBridge string

const daggerMCPImage = "docker.io/library/python@sha256:9ef1a599f863231c3d91e941389bfdc4a2d6070557243d54df1a4e57015b960e"

func validateDaggerMCP(p Profile) error {
	if len(p.MCP) != 1 || p.DaggerRole != nil {
		return fmt.Errorf("%w: a brokered Dagger agent takes one MCP server and no expertise", ErrUnsupported)
	}
	for name, entry := range p.MCP {
		u, err := url.Parse(entry.URL)
		if !callerMCPNamePattern.MatchString(name) || err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") || entry.Type != "http" || entry.BearerTokenEnv == "" || strings.Contains(entry.BearerTokenEnv, "*") || checkEnvPattern(entry.BearerTokenEnv) != nil || entry.Command != "" || len(entry.Args)+len(entry.Env)+len(entry.EnvVars)+len(entry.Headers) != 0 {
			return fmt.Errorf("%w: Dagger MCP requires a named HTTP endpoint and a bearer token environment variable", ErrUnsupported)
		}
	}
	return nil
}

func verifyDaggerMCP(req Request, turn *Turn) error {
	if turn.Mounts[0].Access != ReadOnly || req.ValidOutcomes != nil {
		return fmt.Errorf("%w: brokered Dagger turns require an empty read-only workspace and report outcomes through MCP", ErrUnsupported)
	}
	entries, err := os.ReadDir(turn.Mounts[0].Path)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("%w: brokered Dagger workspaces must be empty", ErrUnsupported)
	}
	if err := checkDaggerBrokerHostPolicy(turn.Env, turn.Mounts[0].Path); err != nil {
		return err
	}
	for _, entry := range req.Profile.MCP {
		token := req.Env[entry.BearerTokenEnv]
		if token == "" || strings.ContainsAny(token, "\r\n") {
			return fmt.Errorf("%w: Dagger MCP requires a per-turn bearer token", ErrNotGranted)
		}
	}
	return nil
}

func checkDaggerBrokerHostPolicy(env []string, workspace string) error {
	var configPath, engine string
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		switch name {
		case "DAGGER_CONFIG":
			configPath = value
		case EnvDaggerRunnerHost:
			engine = value
		case "DAGGER_SESSION_PORT", "DAGGER_SESSION_TOKEN":
			return fmt.Errorf("%w: brokered Dagger turns cannot inherit a Dagger session", ErrUnsupported)
		}
	}
	if !filepath.IsAbs(configPath) || engine == "" {
		return fmt.Errorf("%w: brokered Dagger turns require an absolute DAGGER_CONFIG and an explicit engine", ErrUnsupported)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read Dagger config: %w", err)
	}
	var config struct {
		HostPolicy struct {
			Version      int
			RegistryAuth bool `toml:"registry_auth"`
			Files        struct{ Read []string }
			Secrets      struct{ Providers []string }
			Git          struct{ Credentials bool }
		} `toml:"host_policy"`
	}
	if err := toml.Unmarshal(raw, &config); err != nil {
		return fmt.Errorf("%w: invalid Dagger config", ErrUnsupported)
	}
	p := config.HostPolicy
	if p.Version != 1 || p.RegistryAuth || p.Git.Credentials || !slices.Equal(p.Files.Read, []string{workspace}) ||
		(len(p.Secrets.Providers) != 0 && !slices.Equal(p.Secrets.Providers, []string{"llmconfig"})) {
		return fmt.Errorf("%w: brokered Dagger host policy may read only the empty workspace and may allow only llmconfig secrets", ErrUnsupported)
	}
	return nil
}

func (s daggerSession) mcpService(ctx context.Context, entry MCPEntry, token string) (string, error) {
	var secret struct{ SetSecret struct{ ID string } }
	if err := s.query(ctx, `query($token:String!){setSecret(name:"agentcore-mcp",plaintext:$token){id}}`, map[string]any{"token": token}, &secret); err != nil {
		return "", fmt.Errorf("set Dagger MCP credential: %w", err)
	}
	if secret.SetSecret.ID == "" {
		return "", fmt.Errorf("Dagger did not return an MCP credential ID")
	}
	type chain struct {
		Next *chain
		ID   string
	}
	var data chain
	const query = `query($image:String!,$bridge:String!,$endpoint:String!,$credential:ID!){next:container{next:from(address:$image){next:withNewFile(path:"/bridge.py",contents:$bridge){next:withEnvVariable(name:"TURN_ENDPOINT",value:$endpoint){next:withSecretVariable(name:"TURN_TOKEN",secret:$credential){next:withDefaultArgs(args:["python","-I","/bridge.py"]){next:asService{id}}}}}}}}`
	if err := s.query(ctx, query, map[string]any{"image": daggerMCPImage, "bridge": daggerMCPBridge, "endpoint": entry.URL, "credential": secret.SetSecret.ID}, &data); err != nil {
		return "", fmt.Errorf("create Dagger MCP service: %w", err)
	}
	for node := &data; node != nil; node = node.Next {
		if node.ID != "" {
			return node.ID, nil
		}
	}
	return "", fmt.Errorf("Dagger did not return an MCP service ID")
}
