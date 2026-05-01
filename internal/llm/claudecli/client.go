// Package claudecli implements llm.Provider by spawning the `claude -p`
// subprocess and reusing the user's Claude Code subscription OAuth.
// Designed for environments where API-key access is not available
// (e.g. enterprise Team plans without API credit budget).
//
// Auth contract: this client deliberately strips ANTHROPIC_API_KEY /
// ANTHROPIC_AUTH_TOKEN from the subprocess env so the bundled `claude`
// binary falls back to the OAuth credentials it already has on disk
// (~/.claude/.credentials.json or platform keychain). DO NOT use the
// `--bare` flag; --bare hard-codes ANTHROPIC_API_KEY auth and would
// defeat the purpose of this provider.
//
// Recursion safety: the subprocess runs with --tools "" so no tool
// invocations can fire (no PermissionRequest hook will recurse into
// ccgate). As defense-in-depth we also export CLAUDE_CODE_SKIP_HOOKS=1
// to suppress every other hook event (UserPromptSubmit, SessionStart, ...).
package claudecli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/invopop/jsonschema"

	"github.com/tak848/ccgate/internal/llm"
)

// DefaultCLIPath is the binary name looked up on $PATH when
// provider.cli_path is empty. Absolute paths are also supported.
const DefaultCLIPath = "claude"

// Env vars stripped from the subprocess environment so `claude -p`
// falls back to its OAuth credentials. CCGATE_ANTHROPIC_API_KEY is
// ccgate's own override; we strip it too so a user who set it for the
// anthropic provider doesn't accidentally leak it into the subprocess.
var strippedEnvKeys = []string{
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_AUTH_TOKEN",
	"CCGATE_ANTHROPIC_API_KEY",
}

// Client is the llm.Provider implementation for the `claude -p` CLI.
// CLIPath defaults to "claude" (looked up on $PATH); set to an
// absolute path when claude is installed somewhere unusual.
//
// runCmd is exported only as a test seam; production code should
// leave it nil and Decide will use the default exec implementation.
type Client struct {
	CLIPath string

	// Test seam. When non-nil, used in place of the default
	// exec.CommandContext call. Receives the resolved binary path,
	// argv (without binary name), the prepared subprocess env, the
	// stdin payload, and the parent ctx. Must return stdout (the
	// JSON envelope) on success.
	runCmd func(ctx context.Context, name string, args []string, env []string, stdin io.Reader) ([]byte, error)
}

// resultEnvelope is the shape `claude -p --output-format json` emits
// on stdout. Only fields we care about are listed; unknown fields are
// silently ignored by encoding/json.
//
// The IsError / Subtype fields let us recognise upstream-detected
// failures (rate-limit, login-required, refusal, ...) and surface
// them as Unusable rather than parse-failing on the result string.
type resultEnvelope struct {
	Type       string `json:"type"`
	Subtype    string `json:"subtype"`
	IsError    bool   `json:"is_error"`
	Result     string `json:"result"`
	DurationMS int64  `json:"duration_ms"`
	NumTurns   int    `json:"num_turns"`
	Usage      struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
}

// Decide spawns `claude -p` and parses its structured response into llm.Result.
func (c *Client) Decide(ctx context.Context, p llm.Prompt) (llm.Result, error) {
	if p.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.TimeoutMS)*time.Millisecond)
		defer cancel()
	}

	bin := c.CLIPath
	if bin == "" {
		bin = DefaultCLIPath
	}

	schema, err := outputSchema()
	if err != nil {
		return llm.Result{}, fmt.Errorf("generate output schema: %w", err)
	}
	schemaJSON, err := json.Marshal(schema)
	if err != nil {
		return llm.Result{}, fmt.Errorf("marshal output schema: %w", err)
	}

	args := []string{
		"-p",
		"--output-format", "json",
		"--input-format", "text",
		"--system-prompt", p.System,
		"--json-schema", string(schemaJSON),
		"--tools", "",
		"--no-session-persistence",
		"--strict-mcp-config",
		"--mcp-config", `{"mcpServers":{}}`,
		"--disable-slash-commands",
	}
	if p.Model != "" {
		args = append(args, "--model", p.Model)
	}

	env := buildSubprocessEnv(os.Environ())

	runner := c.runCmd
	if runner == nil {
		runner = defaultRunCmd
	}
	stdout, err := runner(ctx, bin, args, env, strings.NewReader(p.User))
	if err != nil {
		return llm.Result{}, fmt.Errorf("claude -p: %w", err)
	}

	return parseResponse(stdout)
}

func defaultRunCmd(ctx context.Context, name string, args []string, env []string, stdin io.Reader) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Stdin = stdin
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		// Surface a portion of stderr in the error so log inspection
		// shows what claude actually complained about. Cap the size so
		// a misbehaving claude (e.g. printing a large stack trace)
		// can't blow up the log line.
		const maxStderr = 1024
		s := stderr.String()
		if len(s) > maxStderr {
			s = s[:maxStderr] + "...(truncated)"
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, err
		}
		return nil, fmt.Errorf("%w: stderr=%s", err, s)
	}
	return out, nil
}

// buildSubprocessEnv returns parent's env minus auth-related Anthropic
// keys plus CLAUDE_CODE_SKIP_HOOKS=1. Stripping the API keys forces
// the bundled `claude` binary to fall back to the OAuth credentials it
// stored at login. Adding SKIP_HOOKS prevents any user-installed hook
// (PermissionRequest, UserPromptSubmit, ...) from firing during our
// classification call.
func buildSubprocessEnv(parent []string) []string {
	out := make([]string, 0, len(parent)+1)
	for _, e := range parent {
		strip := false
		for _, key := range strippedEnvKeys {
			if strings.HasPrefix(e, key+"=") {
				strip = true
				break
			}
		}
		if !strip {
			out = append(out, e)
		}
	}
	out = append(out, "CLAUDE_CODE_SKIP_HOOKS=1")
	return out
}

// parseResponse decodes the `claude -p --output-format json` envelope
// and the inner schema-constrained body into llm.Result.
//
// Failure modes mapped to Unusable=true (NOT a hard error):
//   - is_error=true on the envelope
//   - subtype indicates an upstream-detected failure
//   - result string is empty
//   - inner JSON does not decode against llm.Output
//
// We treat parse failures as Unusable so the runner can fall through
// to the upstream tool's prompt rather than bubbling exit 1 -- mirrors
// the anthropic / openai clients' truncation handling.
func parseResponse(stdout []byte) (llm.Result, error) {
	var env resultEnvelope
	if err := json.Unmarshal(stdout, &env); err != nil {
		return llm.Result{}, fmt.Errorf("parse claude envelope: %w", err)
	}

	usage := &llm.Usage{
		InputTokens:  env.Usage.InputTokens,
		OutputTokens: env.Usage.OutputTokens,
	}

	if env.IsError || strings.EqualFold(env.Type, "error") {
		slog.Warn("claude -p reported error", "type", env.Type, "subtype", env.Subtype)
		return llm.Result{Usage: usage, Unusable: true}, nil
	}

	text := strings.TrimSpace(env.Result)
	slog.Info("claude-cli response", "raw", text, "duration_ms", env.DurationMS, "num_turns", env.NumTurns)
	if text == "" {
		slog.Warn("claude -p returned empty result")
		return llm.Result{Usage: usage, Unusable: true}, nil
	}

	var output llm.Output
	if err := json.Unmarshal([]byte(text), &output); err != nil {
		slog.Warn("claude -p result is not valid JSON for llm.Output", "error", err)
		return llm.Result{Usage: usage, Unusable: true}, nil
	}
	if output.Behavior == llm.BehaviorDeny && strings.TrimSpace(output.DenyMessage) == "" {
		output.DenyMessage = llm.DefaultDenyMessage
	}
	return llm.Result{Output: output, Usage: usage}, nil
}

// outputSchema is the JSON Schema for llm.Output, identical in
// shape to what internal/llm/anthropic/client.go and
// internal/llm/openai/client.go derive from the same struct. Kept
// per-package for now to avoid coupling the providers to a shared
// helper -- if a third provider needs it, lift to internal/llm/.
func outputSchema() (map[string]any, error) {
	reflector := jsonschema.Reflector{
		AllowAdditionalProperties: false,
		DoNotReference:            true,
	}
	schema := reflector.Reflect(llm.Output{})
	data, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("marshal schema: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("unmarshal schema: %w", err)
	}
	return out, nil
}

// errEmptyOutput is returned when claude exits 0 but emits nothing on stdout.
var errEmptyOutput = errors.New("claude -p emitted empty stdout")
