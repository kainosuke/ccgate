// Status file lifecycle for in-flight hook invocations.
//
// While a ccgate process is blocked on the LLM, external watchers
// (notably an IDE extension that wants to show "judging" feedback in
// the status bar) need a way to discover that ccgate is alive and
// what it is currently judging. The Claude Code / Codex hook
// protocols themselves give no such signal -- stdout / stderr are
// only delivered to the host tool when the hook process exits.
//
// To bridge that gap, ccgate writes one JSON file per invocation
// under $XDG_STATE_HOME/ccgate/status/ at the start of Run and
// removes it via defer when Run returns. A watcher counts files (=
// concurrent in-flight judgments) and reads each file's contents to
// render which tool is being judged on which working directory.
//
// Failure mode: status writing must never break the hook. Any
// filesystem error is logged at warn level and Run continues; the
// hook's correctness is independent of the status channel.
package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tak848/ccgate/internal/config"
)

// StatusSchemaVersion is bumped when the on-disk status JSON shape
// changes in a way an external watcher needs to handle. Watchers
// should ignore files whose schema_version they do not recognize.
const StatusSchemaVersion = 1

// statusState is the lifecycle state encoded in the status file.
// Only one state exists today (the file's mere presence means
// "judging"); the field is reserved so future states (e.g.
// "post_processing") can be added without bumping schema_version.
const statusStateJudging = "judging"

// statusEntry is the JSON payload written to each status file. The
// shape is part of ccgate's public contract with status watchers --
// see docs-dev/plan/status-file/README.md.
type statusEntry struct {
	SchemaVersion int       `json:"schema_version"`
	Target        string    `json:"target"`
	SessionID     string    `json:"session_id"`
	PID           int       `json:"pid"`
	ToolName      string    `json:"tool_name"`
	Cwd           string    `json:"cwd"`
	Provider      string    `json:"provider"`
	Model         string    `json:"model"`
	StartedAt     time.Time `json:"started_at"`
	State         string    `json:"state"`
}

// writeStatusFile creates the per-invocation status file under
// config.StatusDir() and returns its path. Returns "" (and logs)
// when the target slug is empty or filesystem operations fail; the
// caller treats "" as "no file to clean up" so removeStatusFile
// stays a no-op in that case.
func writeStatusFile(targetSlug string, in HookInput, cfg config.Config) string {
	if targetSlug == "" {
		// Targets that do not opt in (no WithTargetSlug option) get no
		// status file. Keeps the feature opt-in at the cmd/<target>/
		// layer rather than on by default everywhere.
		return ""
	}
	dir := config.StatusDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.Warn("failed to create status dir", "dir", dir, "error", err)
		return ""
	}
	pid := os.Getpid()
	name := fmt.Sprintf("%s-%s-%d.json", targetSlug, sanitizeForFilename(in.SessionID), pid)
	path := filepath.Join(dir, name)
	entry := statusEntry{
		SchemaVersion: StatusSchemaVersion,
		Target:        targetSlug,
		SessionID:     in.SessionID,
		PID:           pid,
		ToolName:      in.ToolName,
		Cwd:           in.Cwd,
		Provider:      cfg.Provider.Name,
		Model:         cfg.Provider.Model,
		StartedAt:     time.Now().UTC(),
		State:         statusStateJudging,
	}
	data, err := json.Marshal(entry)
	if err != nil {
		slog.Warn("failed to marshal status entry", "error", err)
		return ""
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		slog.Warn("failed to write status file", "path", path, "error", err)
		return ""
	}
	return path
}

// removeStatusFile deletes the status file written by
// writeStatusFile. Safe to call with "" (no-op) so callers can
// always defer it without checking the write outcome.
func removeStatusFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("failed to remove status file", "path", path, "error", err)
	}
}

// sanitizeForFilename replaces filesystem-unsafe characters in the
// session ID before it is embedded in a status filename. Session
// IDs from Claude Code / Codex are typically UUID-shaped and need
// no rewriting, but defending against path-traversal-shaped values
// keeps the worst case bounded to "ugly filename" instead of
// "writes outside StatusDir".
func sanitizeForFilename(s string) string {
	if s == "" {
		return "unknown"
	}
	replacer := strings.NewReplacer(
		"/", "_",
		"\\", "_",
		"..", "_",
		" ", "_",
	)
	out := replacer.Replace(s)
	const maxLen = 80
	if len(out) > maxLen {
		out = out[:maxLen]
	}
	return out
}
