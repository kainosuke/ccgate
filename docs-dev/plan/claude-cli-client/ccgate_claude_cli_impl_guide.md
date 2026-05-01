# ccgate: `claude-cli` プロバイダ実装ガイド (for Sonnet)

`internal/llm/anthropic/`、`internal/llm/openai/`、`internal/llm/gemini/` と並ぶ
**4 つ目のプロバイダ `claude-cli`** を追加するための実装ガイドです。
このプロバイダは HTTP API を叩く代わりに `claude -p` サブプロセスを起動し、
Claude Code の subscription OAuth (Team プランなど) を流用して判定を行います。

背景・目的は `ccgate_team_plan_context.md` を参照してください。

---

## 0. 前提と設計判断のサマリ

調査の結果、以下を確定済み (Opus が user と合意した内容):

| 項目 | 決定 |
|---|---|
| プロバイダ名 | `claude-cli` |
| パッケージ配置 | `internal/llm/claudecli/` (`anthropic/openai/gemini` と並列) |
| デフォルトモデル | `claude-haiku-4-5` (既存と同じ) |
| Default timeout | claude-cli **のみ** 60s (`DefaultClaudeCLITimeoutMS = 60_000`)。他は据え置き 20s |
| 設定スキーマ | `ProviderConfig` に **`cli_path string`** を追加。`extra_args` 等は **追加しない** (将来の拡張に残す) |
| `claude` バイナリ未検出時 | 既存パスに乗せる: `Decide` がエラーを返し、runner は exit 1 (Claude Code 側プロンプトに落ちる)。**専用 `FallthroughKind*` は作らない** |
| Codex defaults | `internal/cmd/codex/defaults.jsonnet` のコメントにも `claude-cli` の選択肢を載せる (Claude defaults と同じ温度感) |
| `--bare` 利用 | **使わない**。`--bare` は OAuth/keychain を読まず `ANTHROPIC_API_KEY` 強制になり目的に反する |
| 再帰防止 | `--tools ""` で claude-cli 側にツール無しで呼ぶ + サブプロセス env に `CLAUDE_CODE_SKIP_HOOKS=1` を追加 + `ANTHROPIC_API_KEY` 系 env を除外 |
| 構造化出力 | `--output-format json --json-schema <llm.Output JSON Schema>` |

---

## 1. ファイル変更一覧 (チェックリスト)

### 新規作成

- [ ] `internal/llm/claudecli/client.go` ― 本体実装
- [ ] `internal/llm/claudecli/client_test.go` ― 単体テスト
- [ ] `examples/claude/team-plan-claude-cli.jsonnet` ― Team プラン向けセットアップ例 (任意だが README から参照)
- [ ] `docs/claude-cli-provider.md` ― Team プラン (subscription OAuth) でのセットアップガイド (任意。`docs/configuration.md` から相互参照)

### 編集

- [ ] `internal/config/config.go`
  - `ProviderConfig` に `CLIPath string` フィールドを追加
  - `DefaultClaudeCLITimeoutMS = 60_000` 定数を追加
  - `ProviderConfig.GetTimeoutMS()` をプロバイダ名考慮にする
- [ ] `internal/config/config_test.go` ― 新ケースを追加 (claude-cli の default timeout, cli_path の往復)
- [ ] `internal/runner/runner.go`
  - `decide()` 内の API キーチェック分岐を `claude-cli` 対応に
  - `newProviderClient()` に claude-cli の case を追加
  - `resolveAPIKey()` は **触らない** (claude-cli は API キー不要)
- [ ] `internal/cmd/claude/defaults.jsonnet` ― コメントブロックに `claude-cli` 選択肢を追記
- [ ] `internal/cmd/codex/defaults.jsonnet` ― 同上
- [ ] `schemas/claude.schema.json` / `schemas/codex.schema.json` ― **手で編集しない**。`mise run schema` で再生成
- [ ] `README.md` ― "API key" テーブルに claude-cli 行を追加 (key 不要を明示)、Team プラン向け一節を追加
- [ ] `docs/configuration.md` ― 既存の "provider.name is not one of anthropic / openai / gemini" 記述を `claude-cli` を含む形に更新
- [ ] `docs/ja/README.md` ― 英語側に揃える

---

## 2. `internal/llm/claudecli/client.go` 実装スケルトン

`internal/llm/anthropic/client.go` を参考にしつつ、HTTP の代わりに
`exec.CommandContext` を使う。テスト容易性のため、コマンド実行部分を
**関数フィールドで差し替え可能**にする。

```go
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
```

### 実装上の注意

- `--system-prompt` には system prompt 全文を渡す。実測で 3〜5KB 程度なので
  Linux の `ARG_MAX` (≧ 128KB) には収まる。心配なら `--system-prompt-file`
  (claude の help 出力中の `--bare` 説明にある syntax 参照) に切り替え可能。
- user prompt は **stdin** 経由で渡す (`--input-format text` がデフォルトだが
  明示的に指定)。tool_input + recent_transcript で 50KB 級になるため。
- `cmd.Dir` は **設定しない** (親プロセスの cwd を継承)。`--strict-mcp-config`
  と `--disable-slash-commands` でユーザーの custom skills や MCP サーバーが
  読み込まれるのを防ぐ。CLAUDE.md auto-discovery は走るが副作用がない (読み込み
  だけ)。気になるなら `cmd.Dir = os.TempDir()` を追加してもよい。
- 例外: `cmd.Output()` が `*exec.ExitError` を返したとき、stderr を一部含めた
  エラーで包む。これでユーザーが `~/.local/state/ccgate/claude/ccgate.log` から
  `claude not logged in` のような原因を辿れる。

---

## 3. `internal/llm/claudecli/client_test.go` テスト方針

純粋関数 + 注入可能 runCmd の二段構え。

```go
package claudecli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/tak848/ccgate/internal/llm"
)

func TestParseResponseHappyPath(t *testing.T) {
	t.Parallel()
	envelope := buildEnvelope(t, false, "", llm.Output{
		Behavior:    llm.BehaviorAllow,
		Reason:      "read-only",
		DenyMessage: "",
	})
	res, err := parseResponse(envelope)
	if err != nil {
		t.Fatalf("parseResponse: %v", err)
	}
	if res.Unusable {
		t.Fatal("expected usable result")
	}
	if res.Output.Behavior != llm.BehaviorAllow {
		t.Errorf("behavior = %q", res.Output.Behavior)
	}
	if res.Output.Reason != "read-only" {
		t.Errorf("reason = %q", res.Output.Reason)
	}
}

func TestParseResponseDenyFillsMessage(t *testing.T) {
	t.Parallel()
	envelope := buildEnvelope(t, false, "", llm.Output{
		Behavior: llm.BehaviorDeny,
		Reason:   "rm -rf",
		// DenyMessage intentionally empty so the default fills in.
	})
	res, err := parseResponse(envelope)
	if err != nil {
		t.Fatalf("parseResponse: %v", err)
	}
	if res.Output.DenyMessage != llm.DefaultDenyMessage {
		t.Errorf("DenyMessage = %q, want default", res.Output.DenyMessage)
	}
}

func TestParseResponseUnusableCases(t *testing.T) {
	t.Parallel()
	cases := map[string][]byte{
		"is_error true":      buildEnvelopeRaw(t, `{"type":"result","is_error":true,"result":""}`),
		"empty result":       buildEnvelopeRaw(t, `{"type":"result","is_error":false,"result":""}`),
		"invalid inner json": buildEnvelopeRaw(t, `{"type":"result","is_error":false,"result":"not json"}`),
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res, err := parseResponse(env)
			if err != nil {
				t.Fatalf("parseResponse returned hard error: %v", err)
			}
			if !res.Unusable {
				t.Fatal("expected Unusable=true")
			}
		})
	}
}

func TestBuildSubprocessEnvStripsAuthAndAddsSkipHooks(t *testing.T) {
	t.Parallel()
	in := []string{
		"PATH=/usr/bin",
		"ANTHROPIC_API_KEY=secret",
		"CCGATE_ANTHROPIC_API_KEY=other",
		"ANTHROPIC_AUTH_TOKEN=token",
		"HOME=/home/x",
	}
	got := buildSubprocessEnv(in)
	for _, e := range got {
		for _, banned := range []string{"ANTHROPIC_API_KEY=", "ANTHROPIC_AUTH_TOKEN=", "CCGATE_ANTHROPIC_API_KEY="} {
			if strings.HasPrefix(e, banned) {
				t.Errorf("auth env leaked into subprocess: %s", e)
			}
		}
	}
	wantSkip := "CLAUDE_CODE_SKIP_HOOKS=1"
	found := false
	for _, e := range got {
		if e == wantSkip {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("missing %q in subprocess env: %v", wantSkip, got)
	}
}

func TestDecideFakeRunCmdHappyPath(t *testing.T) {
	t.Parallel()
	envelope := buildEnvelope(t, false, "", llm.Output{
		Behavior: llm.BehaviorAllow,
		Reason:   "ok",
	})

	c := &Client{
		runCmd: func(ctx context.Context, name string, args []string, env []string, stdin io.Reader) ([]byte, error) {
			// Sanity: required args are present.
			must := []string{"-p", "--output-format", "json", "--system-prompt", "--tools"}
			for _, m := range must {
				if !contains(args, m) {
					t.Errorf("argv missing %q: %v", m, args)
				}
			}
			// Sanity: stdin carries the user prompt.
			b, _ := io.ReadAll(stdin)
			if string(b) != "USER PROMPT" {
				t.Errorf("stdin = %q", string(b))
			}
			return envelope, nil
		},
	}
	res, err := c.Decide(context.Background(), llm.Prompt{
		System: "SYS", User: "USER PROMPT", Model: "claude-haiku-4-5", TimeoutMS: 0,
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if res.Output.Behavior != llm.BehaviorAllow {
		t.Errorf("behavior = %q", res.Output.Behavior)
	}
}

func TestDecideRunCmdError(t *testing.T) {
	t.Parallel()
	want := errors.New("binary not found")
	c := &Client{
		runCmd: func(ctx context.Context, name string, args []string, env []string, stdin io.Reader) ([]byte, error) {
			return nil, want
		},
	}
	_, err := c.Decide(context.Background(), llm.Prompt{Model: "haiku"})
	if err == nil || !strings.Contains(err.Error(), "binary not found") {
		t.Fatalf("expected wrapped error, got %v", err)
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func buildEnvelope(t *testing.T, isErr bool, subtype string, body llm.Output) []byte {
	t.Helper()
	inner, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	envelope := struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype,omitempty"`
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
	}{
		Type:    "result",
		Subtype: subtype,
		IsError: isErr,
		Result:  string(inner),
	}
	out, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func buildEnvelopeRaw(t *testing.T, raw string) []byte {
	t.Helper()
	// Sanity-check the literal is valid JSON.
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("invalid raw envelope: %v", err)
	}
	_ = reflect.ValueOf // silence unused import if reflect isn't needed
	return []byte(raw)
}
```

---

## 4. `internal/config/config.go` への変更

### 追加する定数とフィールド

```go
// 既存
const (
	DefaultTimeoutMS      = 20_000
	// ... 既存 ...
)

// 追加
const (
	// claude-cli is meaningfully slower than direct API calls (process
	// startup ~1s + non-streaming inference). 60s is a conservative
	// default that keeps Haiku-class decisions safely under the limit
	// even on cold starts.
	DefaultClaudeCLITimeoutMS = 60_000

	ProviderClaudeCLI = "claude-cli"
)
```

### `ProviderConfig` の拡張

```go
type ProviderConfig struct {
	Name    string `json:"name"`
	Model   string `json:"model"`
	BaseURL string `json:"base_url,omitempty"`
	// CLIPath is meaningful only for the claude-cli provider. When
	// empty, claudecli looks up "claude" on $PATH. Other providers
	// ignore this field.
	CLIPath   string `json:"cli_path,omitempty"`
	TimeoutMS *int   `json:"timeout_ms,omitempty"`
}

func (p ProviderConfig) GetTimeoutMS() int {
	if p.TimeoutMS != nil {
		return *p.TimeoutMS
	}
	if strings.EqualFold(p.Name, ProviderClaudeCLI) {
		return DefaultClaudeCLITimeoutMS
	}
	return DefaultTimeoutMS
}
```

> `GetTimeoutMS()` がプロバイダ依存になるので `strings` import が必要。
> 既存 `Default()` は `TimeoutMS: intPtr(DefaultTimeoutMS)` を seed するが、
> `Load()` が embedded defaults の `provider:` ブロックを atomic 置換するので
> 実運用上の最終値は `nil` になり、上の switch がきく。
> (`config_test.go::TestDefaultConfig` は `Default()` 段階での値しか見ないので
> 既存どおり通る。)

### `Validate()` への追加

`provider.name` を **enum 検証する必要はない** (現状も無く、`unknown_provider`
fallthrough が runtime で吸収する)。`cli_path` の追加検証も不要 (空 OK,
任意文字列)。

## 5. `internal/runner/runner.go` への変更

### 5.1. `decide()` 内の API キー分岐

現行 (L283〜L294):

```go
providerName := strings.ToLower(cfg.Provider.Name)
apiKey, ok := resolveAPIKey(providerName)
if !ok {
	switch providerName {
	case "anthropic", "openai", "gemini":
		slog.Warn("no API key found", "provider", cfg.Provider.Name)
		return llm.Decision{}, false, llm.FallthroughKindNoAPIKey, "", nil, nil
	default:
		slog.Info("unknown provider, falling through", "provider", cfg.Provider.Name)
		return llm.Decision{}, false, llm.FallthroughKindUnknownProvider, "", nil, nil
	}
}
```

変更後:

```go
providerName := strings.ToLower(cfg.Provider.Name)
var apiKey string
switch providerName {
case "anthropic", "openai", "gemini":
	key, ok := resolveAPIKey(providerName)
	if !ok {
		slog.Warn("no API key found", "provider", cfg.Provider.Name)
		return llm.Decision{}, false, llm.FallthroughKindNoAPIKey, "", nil, nil
	}
	apiKey = key
case "claude-cli":
	// claude-cli reuses the user's Claude Code subscription OAuth
	// stored on disk; no API key is required.
	apiKey = ""
default:
	slog.Info("unknown provider, falling through", "provider", cfg.Provider.Name)
	return llm.Decision{}, false, llm.FallthroughKindUnknownProvider, "", nil, nil
}
```

### 5.2. `newProviderClient()` 拡張

現行 (L454〜L463):

```go
func newProviderClient(providerName, apiKey, baseURL string) llm.Provider {
	switch providerName {
	case "openai":
		return &openai.Client{APIKey: apiKey, BaseURL: baseURL}
	case "gemini":
		return &gemini.Client{APIKey: apiKey, BaseURL: baseURL}
	default: // anthropic
		return &anthropic.Client{APIKey: apiKey, BaseURL: baseURL}
	}
}
```

変更後: シグネチャに `cliPath string` を追加し、claude-cli の case を増やす。

```go
import (
	// ... 既存 ...
	"github.com/tak848/ccgate/internal/llm/claudecli"
)

func newProviderClient(providerName, apiKey, baseURL, cliPath string) llm.Provider {
	switch providerName {
	case "openai":
		return &openai.Client{APIKey: apiKey, BaseURL: baseURL}
	case "gemini":
		return &gemini.Client{APIKey: apiKey, BaseURL: baseURL}
	case "claude-cli":
		return &claudecli.Client{CLIPath: cliPath}
	default: // anthropic
		return &anthropic.Client{APIKey: apiKey, BaseURL: baseURL}
	}
}
```

呼び出し側 (L314 付近) は:

```go
client := newProviderClient(providerName, apiKey, baseURL, cfg.Provider.CLIPath)
```

### 5.3. `resolveAPIKey()` には触らない

claude-cli は API キー不要なので、5.1 の switch で分岐済み。
`resolveAPIKey()` のシグネチャは変更しない (引数 = 既存 3 プロバイダのみ想定)。

---

## 6. defaults.jsonnet コメント追記

### `internal/cmd/claude/defaults.jsonnet`

既存 (L8〜L22) の provider コメントブロックの末尾に追加:

```jsonnet
provider: {
	name: 'anthropic',
	model: 'claude-haiku-4-5',
	// Alternatives:
	//   name: 'openai',  model: 'gpt-4o-mini',        (env: OPENAI_API_KEY)
	//   name: 'gemini',  model: 'gemini-2.0-flash',    (env: GEMINI_API_KEY)
	//   name: 'claude-cli', model: 'claude-haiku-4-5'
	//                                  (no API key needed; reuses the Claude Code subscription
	//                                   OAuth stored by `claude login`. Intended for Team / Enterprise
	//                                   plan users who do not have a separate API-credit budget.
	//                                   Adds ~1s of process-startup overhead per request, so the
	//                                   default timeout for this provider is 60s.
	//                                   Optional: cli_path: '/path/to/claude' if the binary is
	//                                   not on $PATH. See docs/claude-cli-provider.md.)
	// base_url: '...' overrides the provider's API endpoint. ...
	// (existing text continues)
},
```

### `internal/cmd/codex/defaults.jsonnet`

同様の文言を、Codex 側のコメントにも追記する。

---

## 7. README / docs 更新

### `README.md`

#### "API key" テーブルに行を追加

```md
| `provider.name` | Preferred                  | Fallback             | Get API key |
|-----------------|----------------------------|----------------------|-------------|
| `anthropic`     | `CCGATE_ANTHROPIC_API_KEY` | `ANTHROPIC_API_KEY`  | <https://platform.claude.com/settings/keys> |
| `openai`        | `CCGATE_OPENAI_API_KEY`    | `OPENAI_API_KEY`     | <https://platform.openai.com/api-keys>      |
| `gemini`        | `CCGATE_GEMINI_API_KEY`    | `GEMINI_API_KEY`     | <https://aistudio.google.com/app/api-keys>  |
| `claude-cli`    | _none_ (uses subscription OAuth) | _none_         | Run `claude login` once with your Team / Enterprise plan account. See [docs/claude-cli-provider.md](docs/claude-cli-provider.md). |
```

#### Setup の章に短いブロックを追加 (Codex 版テーブルの直前あたり)

```md
### Using the `claude-cli` provider (Team / Enterprise plan, no API key)

If your organization gives you a Claude **subscription** but not API credits,
configure ccgate to delegate decisions to the bundled `claude` binary
instead of `api.anthropic.com`. ccgate spawns `claude -p` with `--tools ""`
so no recursive PermissionRequest can fire, and strips `ANTHROPIC_API_KEY`
from the subprocess env so the call goes through your subscription OAuth.

```jsonnet
{
	provider: {
		name: 'claude-cli',
		model: 'claude-haiku-4-5',
		// Optional: cli_path: '/path/to/claude' if not on $PATH
		// Optional: timeout_ms: 90000 if you use a slower model
	},
}
```

Trade-offs: ~1s extra latency per decision (process startup); the
Claude Code subscription's per-day usage limit applies. See
[docs/claude-cli-provider.md](docs/claude-cli-provider.md) for the full
caveat list.
```

### `docs/configuration.md`

L61 の "provider.name is not one of anthropic / openai / gemini (`unknown_provider`)" を
`anthropic / openai / gemini / claude-cli` に更新。

### `docs/claude-cli-provider.md` (新規・任意)

このドキュメントは Team プランでの動かし方をまとめ、以下の項目を含める:

1. なぜこのプロバイダがあるのか (Team プラン制約)
2. 前提: `claude login` 済み + ccgate の hook 登録済み
3. 最小設定例 (上の README ブロックの拡張)
4. 動作確認手順
5. レイテンシ・サブスクリプション利用枠への影響
6. 既知の落とし穴
   - `ANTHROPIC_API_KEY` がシェルで設定されていても **サブプロセスでは除去** されることに依存している。
     親プロセスの env はそのままなので、他のツールへの影響はゼロ。
   - `claude` がアップデートで `--json-schema` の挙動を変えると壊れる可能性。
     `parseResponse` は構造的失敗を `Unusable=true` (= fallthrough) にマップしてあるので、
     最悪ケースでも Claude Code 側のプロンプトに落ちるだけで安全。
7. メトリクスでの見方 (`Model` フィールドに claude-haiku-4-5 と出るが、
   `total_cost_usd` は API パスではないので 0 のまま、など)

---

## 8. スキーマ再生成

`ProviderConfig` を変更したら必ず:

```bash
mise run schema
```

を実行して `schemas/claude.schema.json` と `schemas/codex.schema.json` を
再生成する。手で編集しないこと。

---

## 9. テスト・検証手順

```bash
mise run vet
mise run test
mise run schema    # diff があれば commit
```

`mise run test` で確認すべき新規テスト:

- `internal/llm/claudecli/client_test.go` の全ケース pass
- `internal/config/config_test.go`:
  - `claude-cli` の default timeout が 60s になる
  - `cli_path` が JSON 往復で保持される
- `internal/runner/runner_test.go` (もし end-to-end の test が無ければ任意):
  - `provider.name = 'claude-cli'` のとき API キー env が無くても
    `FallthroughKindNoAPIKey` を返さないこと

実機での動作確認 (PR 提出者の環境で):

1. `claude login` で Team プランにログイン済みであること
2. ローカルで `mise run build && bin/ccgate claude init > /tmp/cfg.jsonnet`
3. `/tmp/cfg.jsonnet` の `provider.name` を `claude-cli` に
4. `unset ANTHROPIC_API_KEY` (シェルでセットしていれば)
5. ダミーの hook input (既存の `internal/runner/runner_test.go` 等の例を参照) を
   `bin/ccgate claude` に流し込み、stdout に正しい JSON が出ること
6. `~/.local/state/ccgate/claude/ccgate.log` に
   `claude-cli response raw=...` が記録されること

---

## 10. 既存テスト・コードへの想定影響

| ファイル | 影響 |
|---|---|
| `internal/config/config_test.go::TestDefaultConfig` | 既存どおり pass。`Default()` が seed する `TimeoutMS=20000` の挙動は不変 |
| `internal/config/config_test.go::TestMergeConfigFileReplacesProviderBlock` | `cli_path` フィールドが増えるが、JSON 不指定なら zero value → 影響なし |
| `internal/runner/buildprompt_test.go` | 影響なし (provider 解決前のフェーズ) |
| `internal/cmd/claude/defaults_test.go` | コメント追加のみ、構造には影響なし |
| 既存 `anthropic/openai/gemini` クライアント | 触らない |

---

## 11. 仕様確定が要る・実装中に検証すべき点

実装に着手したら以下を実機で確認する。Sonnet 自身では確認できないので、
**user に動作確認を依頼するか、PR description に検証ログを貼ってもらう**:

1. **`claude -p --output-format json --json-schema <schema>` の正確な出力 shape**:
   このガイドでは `result` フィールドが「JSON 化された文字列」前提 (= 二段
   unmarshal) で書いている。もし `claude` が直接 JSON オブジェクトとして
   `result` を返す版になっていたら、`resultEnvelope.Result` を `string` から
   `json.RawMessage` に変えて `parseResponse` を 1 段目で済ませる。
2. **stdin で user prompt を渡す挙動**: `--input-format text` を明示しつつ
   stdin に流す方式は claude のバージョンによって対応状況が違う可能性。
   非対応なら user prompt も `--append-system-prompt` か positional 引数に倒す。
3. **CLAUDE_CODE_SKIP_HOOKS=1 の有効性**: ドキュメント化はされていない env
   かもしれない。万一無効でも `--tools ""` で PermissionRequest 経路は塞がっており
   実害は無いが、SessionStart 等は走る可能性。気になるなら `--strict-mcp-config`
   と組み合わせて隔離度を上げる。

---

## 12. 未スコープ (このタスクでは実装しない)

- `provider.extra_args` (将来必要になったら別 PR)
- `claude` バイナリ未検出時の専用 fallthrough kind
- claude-cli 経由のコスト計測 (`total_cost_usd` のメトリクス取り込み)
- Bedrock / Vertex AI 経由の Claude (`CLAUDE_CODE_USE_BEDROCK` 等の対応)
- 並列実行時のレートリミット制御 (現状 ccgate は 1 hook 1 プロセスなので問題ない)

以上。
