package llmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// errCLITimeout marks a deadline-exceeded spawn so the retry loop skips retrying
// it (re-running a timeout just burns another full Timeout).
var errCLITimeout = errors.New("cli timeout")

// errCLIUsageLimit marks a spawn that failed because the provider account hit a
// usage/rate limit. Retrying can't succeed until the limit resets, so the retry
// loop returns immediately with a 429 instead of burning attempts on a 502.
var errCLIUsageLimit = errors.New("cli usage limit")

// usageLimitMarkers are substrings the CLIs print (to stdout) when an account is
// out of quota. Matched case-insensitively against combined CLI output.
var usageLimitMarkers = []string{
	"weekly limit",
	"usage limit",
	"rate limit",
	"hit your limit",
	"session limit", // "You've hit your session limit · resets 6:10am (UTC)" — 5h-window cap
	"reached your",
	"quota",
	"too many requests",
}

func isUsageLimit(s string) bool {
	l := strings.ToLower(s)
	for _, m := range usageLimitMarkers {
		if strings.Contains(l, m) {
			return true
		}
	}
	return false
}

// salvageableEnvelope reports whether a failed CLI's stdout is a completed
// structured-output envelope worth keeping: a JSON object whose
// "structured_output" is a non-null value. Plain-text output (Gemini, text
// mode) and error envelopes without output never match.
func salvageableEnvelope(stdout string) bool {
	if len(stdout) == 0 || stdout[0] != '{' {
		return false
	}
	var env struct {
		StructuredOutput json.RawMessage `json:"structured_output"`
	}
	if json.Unmarshal([]byte(stdout), &env) != nil {
		return false
	}
	return len(env.StructuredOutput) > 0 && string(env.StructuredOutput) != "null"
}

// runCLI acquires a concurrency slot, then spawns the provider's command. The
// parent ctx is honored: if the caller (e.g. a disconnected HTTP client) cancels
// it, the spawn is killed and the slot freed. A per-spawn timeout is layered on
// top of the parent deadline.
func (g *Gateway) runCLI(ctx context.Context, p Provider, r SpawnRequest) (string, error) {
	select {
	case g.sem <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-g.sem }()
	return g.spawn(ctx, p, r)
}

func (g *Gateway) spawn(ctx context.Context, p Provider, r SpawnRequest) (string, error) {
	inv, err := p.Invocation(r)
	if err != nil {
		return "", err
	}
	out, errb, err := g.execInvocation(ctx, inv)
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			// SALVAGE: a usage limit can trip at the very END of a call — the model
			// finished and the envelope carries a complete structured_output, but the
			// CLI still exits non-zero with is_error. Discarding that output wastes
			// the whole (expensive, completed) call and the retries that follow are
			// guaranteed 429s. If stdout holds a completed structured envelope,
			// return it as success; ExtractStructured validates it like any reply.
			if o := strings.TrimSpace(out.String()); salvageableEnvelope(o) {
				return o, nil
			}
			// The Claude/Gemini CLIs print fatal messages (e.g. "You've hit your
			// weekly limit") to stdout, not stderr. Fall back to stdout so the real
			// cause surfaces in logs and the HTTP error instead of "(no stderr)".
			detail := errorLines(errb.String())
			if detail == "" {
				detail = strings.TrimSpace(out.String())
			}
			if detail == "" {
				detail = "(no output)"
			}
			wrapped := fmt.Errorf("%s exited %d: %s", inv.Cmd, ee.ExitCode(), detail)
			if isUsageLimit(detail) {
				return "", fmt.Errorf("%w: %w", errCLIUsageLimit, wrapped)
			}
			return "", wrapped
		}
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// execInvocation runs one subprocess under the per-spawn timeout and returns its
// stdout and stderr. The error is an *exec.ExitError for a non-zero exit (output
// is still returned), errCLITimeout for our own deadline, the parent context's
// error when the caller went away, or a spawn failure.
func (g *Gateway) execInvocation(ctx context.Context, inv Invocation) (stdout, stderr *bytes.Buffer, err error) {
	cctx, cancel := context.WithTimeout(ctx, g.cfg.Timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, inv.Cmd, inv.Args...)
	if len(inv.Env) > 0 {
		cmd.Env = append(os.Environ(), inv.Env...)
	}
	cmd.Stdin = strings.NewReader(inv.Stdin)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb

	err = cmd.Run()
	// Distinguish our per-spawn timeout from a parent cancellation (client gone).
	if cctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return &out, &errb, fmt.Errorf("%s timed out after %v: %w", inv.Cmd, g.cfg.Timeout, errCLITimeout)
	}
	if ctx.Err() != nil {
		return &out, &errb, ctx.Err()
	}
	if err != nil {
		if _, ok := err.(*exec.ExitError); ok {
			return &out, &errb, err
		}
		return &out, &errb, fmt.Errorf("failed to spawn %s: %s (installed + on PATH + authenticated?)", inv.Cmd, err.Error())
	}
	return &out, &errb, nil
}

// errorLines reduces a failed CLI's stderr to its "ERROR:" lines when it has
// any. The Codex CLI writes its whole session transcript to stderr, including
// the prompt, so using stderr as-is would copy the prompt into logs and the HTTP
// error, and a prompt that merely mentions "quota" would be misread as a usage
// limit. Repeated lines are dropped (Codex prints some errors twice). Output
// without "ERROR:" lines is returned trimmed but otherwise unchanged.
func errorLines(stderr string) string {
	var keep []string
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "ERROR:") && !slices.Contains(keep, line) {
			keep = append(keep, line)
		}
	}
	if len(keep) == 0 {
		return strings.TrimSpace(stderr)
	}
	return strings.Join(keep, "\n")
}

func head(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func nowMS(t time.Time) int64 { return time.Since(t).Milliseconds() }
