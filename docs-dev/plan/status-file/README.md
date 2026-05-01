# ccgate ステータスファイル仕様 — IDE 拡張開発者向け

ccgate は LLM 判定中に「いま何のツールを判定しているか」を IDE 等の外部ウォッチャーに伝えるため、**インボケーション 1 回につき JSON ファイルを 1 つ** 書きます。VSCode 拡張等は、このディレクトリを watch することでステータスバー表示等を実装できます。

このドキュメントは ccgate v0.7+ 時点の **on-disk contract** を規定し、互換性のある拡張を別リポジトリで開発するために必要な情報をまとめます。

> 補足: なぜ stdin/stdout/stderr ではなくファイル？ → Claude Code / Codex CLI のフックプロトコルではフックの stdout/stderr は **プロセス終了時にしか親へ届かない** 設計のため、判定中の状態を伝える手段が他にありません ([Hooks Reference](https://code.claude.com/docs/en/hooks.md))。ファイルシステムを介した片方向シグナルが現状の最小公倍数です。

---

## 1. 監視対象ディレクトリ

```
$XDG_STATE_HOME/ccgate/status/
```

`$XDG_STATE_HOME` が未設定の場合は `~/.local/state/ccgate/status/`。

ccgate 側でも同等の解決を行います（`internal/config.StatusDir()`）。拡張側は **同じ XDG ルール** で解決してください。Windows サポート時はここの解釈を見直す予定（ccgate 自体が現状 macOS/Linux 中心）。

ディレクトリは ccgate が必要に応じて `0o755` で `MkdirAll` します。拡張側で先に作る必要はありません。存在しない場合は `judging` 中のインボケーションが 0 件として扱ってください。

## 2. ファイル名

```
<target>-<session_id>-<pid>.json
```

- `target`: `claude` または `codex`（v0.7 時点の対応 target）。今後 target が増えれば拡張する
- `session_id`: ホストツールが渡す session ID。ファイルシステム不安全文字（`/`, `\`, `..`, 空白）は `_` に置換、80 文字で truncate される
- `pid`: ccgate プロセスの PID（10 進）

並列ツール実行（Claude Code が同セッション内で複数ツールを並列フックすることがある）にも対応できるよう、**ファイル数 = 同時に判定中のインボケーション数** になります。

### ファイル名から得られる情報

ファイル名のみで「target」「session」「pid」が分かるため、簡単な UI（例: 件数だけステータスバーに出す）であれば JSON を読まずとも実装可能。

## 3. JSON スキーマ (`schema_version: 1`)

```json
{
  "schema_version": 1,
  "target": "claude",
  "session_id": "abc-123-def",
  "pid": 12345,
  "tool_name": "Bash",
  "cwd": "/home/user/work/myrepo",
  "provider": "anthropic",
  "model": "claude-haiku-4-5",
  "started_at": "2026-05-01T03:21:45.123Z",
  "state": "judging"
}
```

| フィールド | 型 | 説明 |
|---|---|---|
| `schema_version` | int | 現在 `1`。**拡張側は知らないバージョンのファイルを無視すべき**（前方互換のため、ccgate は将来の追加フィールドを後方互換に保つ） |
| `target` | string | `claude` / `codex` |
| `session_id` | string | ホストが渡す原文 session ID（**サニタイズ前**。ファイル名側はサニタイズされる） |
| `pid` | int | ccgate プロセスの PID |
| `tool_name` | string | 判定対象のツール名（`Bash`, `Edit`, `WebFetch`, ...） |
| `cwd` | string | フックインプットの `cwd`。ワークスペースの絞り込み（後述）に使う |
| `provider` | string | `anthropic` / `openai` / `gemini` / `claude-cli` |
| `model` | string | プロバイダ依存のモデル名 |
| `started_at` | string (RFC3339, UTC) | ステータスファイル作成時刻。経過時間表示や stale 検出に使う |
| `state` | string | 現在は `judging` のみ。将来 `post_processing` 等が追加される可能性あり |

### スキーマ進化ポリシー

- `schema_version` が **同じ間** はフィールドの追加のみ。既存フィールドの型・意味変更は行わない
- 互換性のない変更は `schema_version` 値を増やす
- 拡張側は `schema_version > 1` を見たら**警告ログを出して該当ファイルを無視**するのを推奨
- 知らないフィールドは無視すれば良い

## 4. ライフサイクル

ccgate 側 (`internal/runner/runner.go`):

```go
statusPath := writeStatusFile(...)   // Run() 開始直後、ロガー初期化後すぐ
defer removeStatusFile(statusPath)   // Run() 終了時（成功・失敗・panic いずれでも）
```

つまり:

1. **作成**: 設定読み込み完了直後（LLM 呼び出し前の前処理よりも前）
2. **削除**: `Run()` から戻るとき（`defer`）

ファイルが存在する間は **ccgate が生きている** ことを意味します。LLM 呼び出しの前段（git context 構築・プロンプトビルド等）も含むため、**必ずしも「LLM を待っている」とは限りません**。実用上、前段は数 ms オーダーなので無視できますが、フリッカー回避のため拡張側では以下のいずれかを推奨:

- **デバウンス表示**: ファイルが 200ms 以上存続したら UI 表示。短命なら無視
- 直接表示でも良いが、瞬間表示が気になる場合は上記を導入

### crash / kill された場合の stale ファイル

`defer` は SIGKILL や OOM では実行されません。ccgate が異常終了するとファイルが残ります。拡張側で以下のクリーンアップを推奨:

1. ファイルの `pid` が **生存している** か確認（`/proc/<pid>` が存在する、`kill -0 <pid>` が成功する等）
2. もしくは `started_at` が一定時間（推奨 5 分）以上前のファイルは stale とみなして無視
3. 拡張は読み取り専用とし、stale ファイルの削除は ccgate 自身に任せる方針が安全

将来的に ccgate 起動時に `StatusDir()` を sweep して死んだ PID のファイルを掃除する処理を追加する可能性あり（検討中）。

## 5. 監視戦略（拡張側の実装ガイド）

### Node.js / VSCode の場合

```ts
import * as chokidar from 'chokidar';
import * as path from 'path';
import * as os from 'os';
import * as fs from 'fs/promises';

function statusDir(): string {
  const xdg = process.env.XDG_STATE_HOME;
  const base = xdg && path.isAbsolute(xdg)
    ? xdg
    : path.join(os.homedir(), '.local', 'state');
  return path.join(base, 'ccgate', 'status');
}

const watcher = chokidar.watch(statusDir(), {
  ignoreInitial: false,
  persistent: true,
  depth: 0,
});

watcher.on('add',    (p) => onStatusAppear(p));
watcher.on('change', (p) => onStatusUpdate(p));   // 通常起きないが将来の拡張に備え
watcher.on('unlink', (p) => onStatusDisappear(p));
```

`vscode.workspace.createFileSystemWatcher` でも実装可能ですが、ワークスペース外のディレクトリを watch する用途なら `chokidar` 等の方が素直です。

### 推奨 UI

| 状況 | UI 案 |
|---|---|
| ファイル 0 件 | 何も表示しない（または小さなアイドルアイコン） |
| ファイル 1 件 | `🤔 ccgate: judging Bash` （アイコン + tool_name） |
| ファイル 2+ 件 | `🤔 ccgate: judging Bash +2` |
| 経過時間が長い (>10s) | 経過秒数を併記 `🤔 ccgate: judging Bash (12s)` |
| stale 検出 | 表示しない（拡張内部でログだけ） |

### ワークスペース絞り込み

`cwd` フィールドを使い、現在の VSCode ワークスペースに該当するインボケーションだけ表示するのを推奨（複数 VSCode ウィンドウ間での誤表示を避ける）。具体的には `cwd` が `vscode.workspace.workspaceFolders[*].uri.fsPath` のいずれかと一致するか、またはその配下にあるかをチェック。

## 6. 動作確認方法

ccgate 単体での動作確認:

```bash
# ステータスディレクトリを開いた状態で別端末から:
mkdir -p ~/.local/state/ccgate/status

# watch:
watch -n 0.1 'ls ~/.local/state/ccgate/status/ && echo "--" && cat ~/.local/state/ccgate/status/*.json 2>/dev/null'

# 別端末でフックを叩く:
echo '{"session_id":"test-123","tool_name":"Bash","tool_input":{"command":"ls"},"cwd":"'$PWD'","hook_event_name":"PreToolUse","permission_mode":"default","transcript_path":""}' \
  | ccgate
```

判定中（数百 ms ～ 数秒）にファイルが現れ、終了で消えることが確認できます。

## 7. 互換性とバージョニング

- **ccgate 側のバージョン**: この機能は v0.7 で追加（予定）
- **拡張側の依存最小バージョン**: ccgate v0.7 以降。拡張は ccgate のバージョンを直接知る手段は持たないので、`StatusDir` が空 = ccgate がまだ古いか動いていない、として扱う
- **schema_version 上の前方互換**:
  - 拡張は知らないフィールドを無視すること
  - 拡張は `schema_version > 自分の知っている最大値` のファイルを無視すること
- **ファイル名規約**は schema_version に依存しません。ファイル名フォーマットを変える場合は別途仕様変更を予告し、移行期間を設けます

## 8. セキュリティ・プライバシー考慮

- ステータスファイルは **モード 0644**（同ユーザー他プロセスからは読める）。マルチユーザー環境では `XDG_STATE_HOME` の所有・モードに依存して保護される
- `tool_name`, `cwd`, `model` のみを書き、**プロンプト本文・ツール引数・ファイル内容は書かない**（既存の `metrics`/`log` のリダクション方針と同じ）
- session_id はそのまま記録される。VCS にコミットされるべきでない場所で運用すること（`$XDG_STATE_HOME` のデフォルトは ~/.local/state でユーザー専用）

## 9. ccgate 側の関連実装

- `internal/config/config.go`: `StatusDir()` の定義
- `internal/runner/status.go`: 書き込み・削除実装
- `internal/runner/runner.go`: `Run()` でのライフサイクル組み込み（`WithTargetSlug` 経由でオプトイン）
- `internal/cmd/claude/claude.go`, `internal/cmd/codex/codex.go`: target slug の指定

## 10. 将来の拡張候補（未実装）

- **複数 state**: `judging` 以外（`post_processing`, `awaiting_user`）の追加
- **進捗フィールド**: LLM のストリーミング途中経過
- **判定結果の遺残**: 判定終了直後の結果（allow/deny/fallthrough）を一定時間残して通知用途に使う（現状は即削除）
- **stale クリーンアップ**: ccgate 起動時に死んだ PID のファイルを掃除
- **無効化フラグ**: `status_disabled` をコンフィグに追加

これらは需要が見えてから対応します。フィードバックは GitHub Issue へ。
