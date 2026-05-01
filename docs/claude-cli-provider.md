# `claude-cli` provider — Team / Enterprise plan (no API key)

## 1. Why this provider exists

Anthropic's API access (pay-per-token) and Claude's subscription plans (Team / Enterprise) are **separate billing surfaces**. Organizations that purchase a Team or Enterprise subscription get Claude Code for their developers, but have no guaranteed API credit budget. The `claude-cli` provider lets ccgate reuse the subscription OAuth that `claude login` already stored on disk, so employees on Team plans can run ccgate without needing a separate `ANTHROPIC_API_KEY`.

## 2. Prerequisites

1. `claude` CLI installed and on `$PATH` (or specify `cli_path` in config).
2. Logged in: `claude login` — authentication stored in `~/.claude/.credentials.json` (or the platform keychain).
3. ccgate registered as a PermissionRequest hook (see main [README](../README.md)).

## 3. Minimal configuration

```jsonnet
// ~/.claude/ccgate.jsonnet
{
  provider: {
    name: 'claude-cli',
    model: 'claude-haiku-4-5',
    // cli_path: '/path/to/claude',  // optional, defaults to 'claude' on $PATH
    // timeout_ms: 90000,            // optional, default 60000
  },
}
```

No environment variables required. ccgate strips `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` from the subprocess environment so the bundled `claude` binary falls back to its stored OAuth credentials.

## 4. Verification

```bash
# Build ccgate locally
go build -o bin/ccgate .

# Emit a test hook payload
echo '{"session_id":"test","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls"}}' \
  | bin/ccgate claude

# Check the log for 'claude-cli response'
tail -20 ~/.local/state/ccgate/claude/ccgate.log
```

A successful run logs a line like:

```
level=INFO msg="claude-cli response" raw="{\"behavior\":\"allow\",...}" duration_ms=1423 num_turns=1
```

## 5. Latency and usage limits

- **~1s extra latency** per decision: `claude` subprocess startup + non-streaming inference. Haiku-class models are fast enough that the 60s default timeout is conservative.
- **Subscription usage limits apply**: every ccgate call consumes from the same per-day quota as your normal Claude Code usage. At typical hook rates (a few dozen decisions per session) this is unlikely to cause issues, but very long autonomous runs may approach limits.
- `total_cost_usd` in ccgate metrics will always be `0` for this provider (no API-billing path).

## 6. Known caveats

- **`ANTHROPIC_API_KEY` in parent env**: ccgate deliberately strips it from the subprocess. The parent process env is unchanged, so other tools in the same shell session are unaffected.
- **`--json-schema` output shape**: ccgate assumes the `result` field of the claude output envelope contains a JSON-encoded string. If a future `claude` version changes this shape, `parseResponse` maps the failure to `Unusable=true` (= fallthrough), so the hook degrades gracefully back to Claude Code's built-in prompt rather than exiting 1.
- **stdin prompt size**: ccgate passes the user prompt via stdin (`--input-format text`). Payloads up to ~50KB are typical; if a future hook payload exceeds that, consider filing an issue.
- **`CLAUDE_CODE_SKIP_HOOKS=1`**: added to the subprocess env to prevent any user-installed hook (including ccgate itself) from firing recursively. This env var is not officially documented by Anthropic and may change; however, the `--tools ""` flag already prevents PermissionRequest hooks from firing, so the only risk from `SKIP_HOOKS` losing effect is SessionStart / UserPromptSubmit hooks running spuriously — no security boundary.

## 7. Reading metrics

The `model` column in `ccgate claude metrics` will show the configured model name (e.g. `claude-haiku-4-5`). The `cost_usd` column will be `0.00` because no API billing occurs. All other columns (decision, reason, elapsed_ms, token counts) are populated normally.

## 8. `claude` command invocation spec

This section documents the exact subprocess call ccgate makes. Intended as a reference for contributors and for Claude Code when editing the `claudecli` package.

### 8.1 Command line

```
claude -p \
  --output-format json \
  --input-format text \
  --system-prompt "<system_prompt><json_suffix>" \
  --json-schema <JSON schema of llm.Output> \
  --no-session-persistence \
  --strict-mcp-config \
  --mcp-config '{"mcpServers":{}}' \
  --disable-slash-commands \
  [--model <model>]
```

| Flag | Value | Reason |
|---|---|---|
| `-p` | — | Non-interactive ("print") mode; exits after one response. |
| `--output-format json` | `json` | Emits a structured JSON envelope (see §8.3) instead of rendered text. |
| `--input-format text` | `text` | User prompt is read from stdin as plain text. |
| `--system-prompt` | `<system> + jsonOutputSuffix` | Passes the caller's system prompt verbatim with an appended instruction to emit raw JSON only (see §8.2). |
| `--json-schema` | JSON-encoded `llm.Output` schema | Signals the expected output shape to the model. |
| `--no-session-persistence` | — | Prevents session history from being written to disk. |
| `--strict-mcp-config` | — | Disallows implicit MCP server discovery; only servers in `--mcp-config` are used. |
| `--mcp-config` | `{"mcpServers":{}}` | Explicitly registers zero MCP servers so no external tools are available. |
| `--disable-slash-commands` | — | Prevents slash-command expansion in the prompt. |
| `--model` | configured model string | Optional. Omitted when `provider.model` is empty, letting `claude` use its own default. |

**Note:** `--bare` is intentionally NOT used. `--bare` forces API-key auth and defeats the OAuth reuse that is the entire purpose of this provider.

**Note:** `--tools ""` was considered for recursion prevention but was found incompatible with `--json-schema` (structured output requires tool support). Recursion is prevented via environment variables instead (see §8.4).

### 8.2 stdin

The user prompt string is written to the subprocess stdin as UTF-8 text. The prompt is the serialized PermissionRequest hook payload that ccgate received from Claude Code.

### 8.3 System prompt suffix (`jsonOutputSuffix`)

The following string is appended to the caller-provided system prompt to override the model's default Markdown output behaviour:

```
\n\nOUTPUT FORMAT: Respond ONLY with a valid JSON object matching the provided schema. No markdown, no code fences. Raw JSON only. Example: {"behavior":"allow","reason":"brief reason","deny_message":""}
```

Without this suffix, `claude -p` returns Markdown prose even when `--json-schema` is provided.

### 8.4 Environment variables

**Stripped from the subprocess environment:**

| Variable | Why stripped |
|---|---|
| `ANTHROPIC_API_KEY` | Forces fallback to OAuth credentials (`~/.claude/.credentials.json`). |
| `ANTHROPIC_AUTH_TOKEN` | Same reason. |
| `CCGATE_ANTHROPIC_API_KEY` | ccgate's own override key; stripped to prevent accidental leakage. |

**Added to the subprocess environment:**

| Variable | Value | Why added |
|---|---|---|
| `CLAUDE_CODE_SKIP_HOOKS=1` | `1` | Suppresses all hook events (PermissionRequest, UserPromptSubmit, SessionStart, …) in the subprocess so ccgate does not recurse into itself. This is defense-in-depth; the zero-MCP-server config already prevents PermissionRequest hooks from firing. |

All other environment variables from the parent process are inherited unchanged.

### 8.5 Output envelope (`--output-format json`)

`claude -p --output-format json` emits a single JSON object on stdout. ccgate uses these fields:

```jsonc
{
  "type":             "result",   // "error" on upstream failure
  "subtype":          "",         // set by claude on certain failures
  "is_error":         false,      // true when claude detected an error
  "result":           "...",      // model response as a string (may contain JSON or Markdown-fenced JSON)
  "structured_output": null,      // populated only when --tools is NOT disabled; absent/null here
  "duration_ms":      1423,       // wall-clock time of the call (logged)
  "num_turns":        1,          // number of conversation turns (logged)
  "usage": {
    "input_tokens":   512,
    "output_tokens":  64
  }
}
```

**Parsing priority:**
1. If `structured_output` is present and non-null → unmarshal directly as `llm.Output`.
2. Otherwise → parse `result` string, stripping Markdown code fences (` ```json ... ``` `) if present, then unmarshal as `llm.Output`.

**Unusable conditions** (fallthrough to Claude Code's built-in prompt, no hard error):
- `is_error: true`
- `type: "error"`
- `result` is empty and `structured_output` is absent/null
- Inner JSON does not decode as `llm.Output`

### 8.6 `llm.Output` schema

The JSON object that ccgate expects inside `result` (or `structured_output`):

```jsonc
{
  "behavior":     "allow" | "deny" | "fallthrough",
  "reason":       "<brief human-readable reason>",
  "deny_message": "<shown to user when behavior=deny; must not be empty for deny>"
}
```

If `behavior` is `"deny"` and `deny_message` is empty, ccgate substitutes the default: `"Automatically denied as potentially dangerous."`
