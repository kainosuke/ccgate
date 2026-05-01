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
			must := []string{"-p", "--output-format", "json", "--system-prompt", "--json-schema"}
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

func TestStripCodeFences(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{`{"a":1}`, `{"a":1}`},
		{"```json\n{\"a\":1}\n```", `{"a":1}`},
		{"```\n{\"a\":1}\n```", `{"a":1}`},
		{"```json\n{\"a\":1}", `{"a":1}`},
	}
	for _, c := range cases {
		got := stripCodeFences(c.in)
		if got != c.want {
			t.Errorf("stripCodeFences(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseResponseCodeFencedJSON(t *testing.T) {
	t.Parallel()
	inner, _ := json.Marshal(llm.Output{Behavior: llm.BehaviorAllow, Reason: "ok", DenyMessage: ""})
	envelope := struct {
		Type    string `json:"type"`
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
	}{Type: "result", IsError: false, Result: "```json\n" + string(inner) + "\n```"}
	raw, _ := json.Marshal(envelope)
	res, err := parseResponse(raw)
	if err != nil {
		t.Fatalf("parseResponse: %v", err)
	}
	if res.Unusable {
		t.Fatal("expected usable result")
	}
	if res.Output.Behavior != llm.BehaviorAllow {
		t.Errorf("behavior = %q", res.Output.Behavior)
	}
}
