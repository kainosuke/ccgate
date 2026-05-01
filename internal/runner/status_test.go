package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tak848/ccgate/internal/config"
)

func TestWriteAndRemoveStatusFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	in := HookInput{
		SessionID: "abc-123",
		ToolName:  "Bash",
		Cwd:       "/work/repo",
	}
	cfg := config.Default()
	cfg.Provider.Name = "anthropic"
	cfg.Provider.Model = "claude-haiku-4-5"

	path := writeStatusFile("claude", in, cfg)
	if path == "" {
		t.Fatal("writeStatusFile returned empty path")
	}
	if dir := filepath.Dir(path); dir != config.StatusDir() {
		t.Errorf("status file written to %q, want under %q", dir, config.StatusDir())
	}
	if base := filepath.Base(path); !strings.HasPrefix(base, "claude-abc-123-") || !strings.HasSuffix(base, ".json") {
		t.Errorf("status filename %q does not match <target>-<session>-<pid>.json", base)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read status file: %v", err)
	}
	var got statusEntry
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal status entry: %v", err)
	}
	if got.SchemaVersion != StatusSchemaVersion {
		t.Errorf("schema_version = %d, want %d", got.SchemaVersion, StatusSchemaVersion)
	}
	if got.Target != "claude" || got.SessionID != "abc-123" || got.ToolName != "Bash" {
		t.Errorf("entry mismatch: %+v", got)
	}
	if got.Provider != "anthropic" || got.Model != "claude-haiku-4-5" {
		t.Errorf("provider/model mismatch: %+v", got)
	}
	if got.State != statusStateJudging {
		t.Errorf("state = %q, want %q", got.State, statusStateJudging)
	}
	if got.PID != os.Getpid() {
		t.Errorf("pid = %d, want %d", got.PID, os.Getpid())
	}
	if got.StartedAt.IsZero() {
		t.Error("started_at is zero")
	}

	removeStatusFile(path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("status file still exists after removeStatusFile: err=%v", err)
	}
}

func TestWriteStatusFileNoOpWhenSlugEmpty(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	if got := writeStatusFile("", HookInput{SessionID: "x"}, config.Default()); got != "" {
		t.Errorf("writeStatusFile(\"\") = %q, want \"\"", got)
	}
	// And the directory must not be created as a side effect.
	if _, err := os.Stat(config.StatusDir()); !os.IsNotExist(err) {
		t.Errorf("status dir created despite empty slug: err=%v", err)
	}
}

func TestRemoveStatusFileTolerantOfMissing(t *testing.T) {
	// Empty path: no-op, no error.
	removeStatusFile("")

	// Already-gone path: no-op (just logs at warn level if anything
	// goes wrong; here we assert the call does not panic).
	removeStatusFile(filepath.Join(t.TempDir(), "does-not-exist.json"))
}

func TestSanitizeForFilename(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "uuid passes through", in: "abc-123-def", want: "abc-123-def"},
		{name: "empty becomes unknown", in: "", want: "unknown"},
		{name: "slash replaced", in: "a/b", want: "a_b"},
		{name: "backslash replaced", in: `a\b`, want: "a_b"},
		{name: "dotdot replaced", in: "..", want: "_"},
		{name: "space replaced", in: "a b", want: "a_b"},
		{
			name: "long input truncated",
			in:   strings.Repeat("x", 200),
			want: strings.Repeat("x", 80),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := sanitizeForFilename(tc.in); got != tc.want {
				t.Errorf("sanitizeForFilename(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
