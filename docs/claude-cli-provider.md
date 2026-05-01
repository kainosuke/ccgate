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
