package llmgateway

import (
	"errors"
	"fmt"
	"testing"
)

func TestIsUsageLimit(t *testing.T) {
	hits := []string{
		"You've hit your weekly limit · resets 11am (UTC)",
		// exact prod message 2026-07-09 — the old list missed it and burned 3 retries
		"You've hit your session limit · resets 6:10am (UTC)",
		"Usage limit reached",
		"429 Too Many Requests",
		"You have reached your quota for this period",
		"Rate limit exceeded",
	}
	for _, s := range hits {
		if !isUsageLimit(s) {
			t.Errorf("expected usage-limit match for %q", s)
		}
	}

	misses := []string{
		"claude exited 1: (no output)",
		"invalid JSON output",
		"context deadline exceeded",
		"",
	}
	for _, s := range misses {
		if isUsageLimit(s) {
			t.Errorf("did not expect usage-limit match for %q", s)
		}
	}
}

func TestUsageLimitErrorIsDetectable(t *testing.T) {
	wrapped := fmt.Errorf("claude exited 1: You've hit your weekly limit")
	err := fmt.Errorf("%w: %w", errCLIUsageLimit, wrapped)
	if !errors.Is(err, errCLIUsageLimit) {
		t.Fatal("errors.Is should detect errCLIUsageLimit through the wrap")
	}
	// Original detail must remain in the message so logs/n8n see the real cause.
	if got := err.Error(); !isUsageLimit(got) {
		t.Errorf("wrapped error lost the underlying detail: %q", got)
	}
}

func TestSalvageableEnvelope(t *testing.T) {
	cases := map[string]bool{
		// completed reply despite is_error (limit tripped AFTER the model finished)
		`{"type":"result","is_error":true,"result":"You've hit your session limit","structured_output":{"pass":true}}`: true,
		`{"is_error":true,"result":"You've hit your session limit"}`:                                                   false, // no payload
		`{"is_error":true,"structured_output":null}`:                                                                   false, // null payload
		`You've hit your session limit · resets 6:10am (UTC)`:                                                          false, // plain text
		``:             false,
		`not json {`:   false,
		`{"broken": }`: false,
	}
	for in, want := range cases {
		if got := salvageableEnvelope(in); got != want {
			t.Errorf("salvageableEnvelope(%.40q) = %v, want %v", in, got, want)
		}
	}
}

// A salvaged envelope must pass ExtractStructured even with is_error set, as
// long as structured_output is valid and non-null; is_error with no payload
// still fails.
func TestExtractStructured_SalvagesIsErrorWithOutput(t *testing.T) {
	p := NewClaudeProvider(ClaudeOptions{})
	data, raw, _, err := p.ExtractStructured(
		`{"is_error":true,"result":"You've hit your session limit","structured_output":{"pass":false,"critical_fail":["factual_verification_ok"]}}`)
	if err != nil {
		t.Fatalf("expected salvage, got error: %v", err)
	}
	if raw == "" || data == nil {
		t.Fatalf("expected payload, got data=%v raw=%q", data, raw)
	}
	if _, _, _, err := p.ExtractStructured(`{"is_error":true,"result":"boom"}`); err == nil {
		t.Fatal("expected error for is_error without structured_output")
	}
}
