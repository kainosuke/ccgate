# ccgate を Team プランで動かすための改造 — 会話履歴

## 背景・目的

- リポジトリ: https://github.com/tak848/ccgate/
- ccgate は Claude Code の **PermissionRequest hook** として動作し、LLM（Claude Haiku）にツール実行の allow/deny を委ねる Go 製ツール
- **問題**: ccgate は `api.anthropic.com` を直接叩くため `ANTHROPIC_API_KEY`（従量課金）が必要
- **制約**: 企業の Team プランのみ使用可能。社内ルール上、API クレジット等の追加契約は不可
- **目標**: Team プランの OAuth 認証（`claude login` で設定済み）を流用して ccgate を動かす

---

## 現状の ccgate の動き

```
Claude Code (Team プラン OAuth)
  │
  ├── PermissionRequest hook 発火
  │     stdin: HookInput JSON
  ▼
ccgate
  ├── Load config (~/.claude/ccgate.jsonnet)
  ├── Build context (git repo, paths, recent transcript)
  ├── Call Claude Haiku API (api.anthropic.com) ← ここで API キーが必要
  └── stdout: allow / deny / fallthrough
```

---

## 採用する解決策：`claude -p` サブプロセス方式

### アーキテクチャ

```
Claude Code (Team プラン OAuth)
  │
  ├── PermissionRequest hook
  │
  ▼
ccgate (改造版)
  │
  ├── provider: "anthropic"  → api.anthropic.com (現行・API キー必要)
  └── provider: "claude-cli" → claude -p "..." (新規・OAuth を流用)
                                ↑
                                ANTHROPIC_API_KEY を env から除外
                                → Team プランのサブスクリプション認証が使われる
```

### 仕組み

- `ANTHROPIC_API_KEY` が未設定の場合、Claude Code は subscription の OAuth 認証を使う
- `claude -p "prompt" --output-format json` はテキスト生成のみ（ツール不使用）なので、PermissionRequest フックは **再帰的に発火しない**
- 念のため `CLAUDE_CODE_SKIP_HOOKS=1` を subprocess の環境変数に追加する

---

## 実装方針

### 1. 再帰問題の回避

```go
// subprocess 起動時に環境変数を調整
func filteredEnv() []string {
    env := os.Environ()
    filtered := []string{}
    for _, e := range env {
        if strings.HasPrefix(e, "ANTHROPIC_API_KEY=") ||
           strings.HasPrefix(e, "CCGATE_ANTHROPIC_API_KEY=") {
            continue // API キーを除外 → OAuth に fallback させる
        }
        filtered = append(filtered, e)
    }
    filtered = append(filtered, "CLAUDE_CODE_SKIP_HOOKS=1") // 念のためフック無効化
    return filtered
}
```

### 2. 新プロバイダーの実装イメージ（Go）

新規ファイル: `internal/provider/claudecli.go`

```go
func (p *claudeCLIProvider) Decide(ctx context.Context, prompt string) (*Decision, error) {
    args := []string{
        "-p", prompt,
        "--output-format", "json",
        "--dangerously-skip-permissions",
    }
    if p.model != "" {
        args = append(args, "--model", p.model)
    }

    cmd := exec.CommandContext(ctx, p.cliPath, args...)
    cmd.Env = filteredEnv()

    out, err := cmd.Output()
    if err != nil {
        return nil, err
    }

    // claude -p --output-format json の result フィールドを取り出す
    var resp struct {
        Result string `json:"result"`
    }
    if err := json.Unmarshal(out, &resp); err != nil {
        return nil, err
    }

    // プロンプトで JSON を返させて allow/deny をパース
    return parseDecision(resp.Result)
}
```

参考にするべき既存ファイル: `internal/provider/anthropic.go`

### 3. config フィールド追加

`ccgate.schema.json` および `internal/config/` に以下を追加:

| フィールド | 型 | デフォルト | 説明 |
|---|---|---|---|
| `provider.name` | string | `"anthropic"` | `"claude-cli"` を追加 |
| `provider.cli_path` | string | `"claude"` | `claude` バイナリのパス（PATH にない場合用） |
| `provider.timeout_ms` | int | `30000` | API より遅いので余裕を持たせる |

config.jsonnet での使用例:

```jsonnet
{
  provider: {
    name: "claude-cli",
    model: "claude-haiku-4-5",
    timeout_ms: 30000,
    // cli_path: "/usr/local/bin/claude",  // PATH にない場合はコメントを外す
  },
}
```

### 4. プロンプト設計の注意点

`claude -p` に渡すプロンプトには以下を含める:

- ツール使用を禁止する指示（`Do not use any tools. Respond only with JSON.`）
- 既存の `internal/provider/anthropic.go` で使っているシステムプロンプト・ユーザープロンプトをそのまま流用できるはず
- レスポンスは JSON で `{"decision": "allow"|"deny"|"fallthrough", "message": "..."}` 形式を要求する

---

## 注意点まとめ

| 懸念 | 対策 |
|---|---|
| **レイテンシ増加**（プロセス起動で +1〜2 秒） | `timeout_ms` を 30000 程度に上げる |
| `--dangerously-skip-permissions` の副作用 | プロンプトにツール使用禁止を明示 |
| Team プランのレート制限 | `fallthrough_strategy: "allow"` or `"deny"` で軽減（`ask` はブロッキングになる） |
| `claude` コマンドが PATH にない | config に `cli_path` フィールドを追加 |
| Team プランの利用規約 | 個人の業務利用の範囲内であれば問題なし（Team プランは named member 単位で許可） |

---

## 実装ステップ

1. `internal/provider/claudecli.go` を新規作成
2. `internal/provider/` の既存インターフェース（`anthropic.go` 参照）に合わせて実装
3. `internal/config/` でプロバイダー名 `"claude-cli"` のバリデーション追加
4. `ccgate.schema.json` に `cli_path` フィールド追加
5. `examples/` または `docs/` に Team プラン向けセットアップガイドを追加

---

## 参照リポジトリ

- ccgate 本体: https://github.com/tak848/ccgate/
- 特に読むべきファイル:
  - `internal/provider/anthropic.go` — 既存 API プロバイダーの実装
  - `internal/config/` — 設定ロード・バリデーション
  - `ccgate.schema.json` — JSON Schema（Jsonnet の補完用）
  - `main.go` — エントリーポイント
