package llmgateway

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestCodexInvocation_Defaults(t *testing.T) {
	p := NewCodexProvider(CodexOptions{})
	if p.Name() != "codex" || p.SupportsSchema() {
		t.Fatalf("name=%q schema=%v", p.Name(), p.SupportsSchema())
	}
	inv, err := p.Invocation(SpawnRequest{Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if inv.Cmd != "codex" {
		t.Errorf("cmd=%q", inv.Cmd)
	}
	want := []string{"exec", "--skip-git-repo-check", "--ephemeral", "--color", "never",
		"--sandbox", "read-only", "--ignore-user-config", "-c", "web_search=disabled"}
	for _, kv := range codexNoTools {
		want = append(want, "-c", kv)
	}
	want = append(want, "-")
	if !slices.Equal(inv.Args, want) {
		t.Errorf("args=%v\nwant %v", inv.Args, want)
	}
	if inv.Stdin != "hi" {
		t.Errorf("stdin=%q", inv.Stdin)
	}
}

func TestCodexInvocation_ModelSystemAndOptions(t *testing.T) {
	p := NewCodexProvider(CodexOptions{Binary: "/opt/codex", Sandbox: "workspace-write", UseUserConfig: true})
	inv, err := p.Invocation(SpawnRequest{System: "be terse", Prompt: "hi", ModelName: "gpt-5"})
	if err != nil {
		t.Fatal(err)
	}
	if inv.Cmd != "/opt/codex" {
		t.Errorf("cmd=%q", inv.Cmd)
	}
	if slices.Contains(inv.Args, "--ignore-user-config") {
		t.Error("UseUserConfig should drop --ignore-user-config")
	}
	if i := slices.Index(inv.Args, "--sandbox"); i < 0 || inv.Args[i+1] != "workspace-write" {
		t.Errorf("sandbox not applied: %v", inv.Args)
	}
	if i := slices.Index(inv.Args, "--model"); i < 0 || inv.Args[i+1] != "gpt-5" {
		t.Errorf("model not applied: %v", inv.Args)
	}
	if inv.Args[len(inv.Args)-1] != "-" {
		t.Errorf("stdin marker must be last: %v", inv.Args)
	}
	if inv.Stdin != "be terse\n\n---\n\nhi" {
		t.Errorf("stdin=%q", inv.Stdin)
	}
}

func TestCodexInvocation_Tools(t *testing.T) {
	p := NewCodexProvider(CodexOptions{})
	// Anything beyond web search would need the shell: rejected.
	for _, tools := range []any{"Bash", []any{"WebSearch", "Bash"}, []string{"Write"}} {
		if _, err := p.Invocation(SpawnRequest{Prompt: "hi", Tools: tools}); err == nil {
			t.Errorf("tools %v: expected an error, Codex must never re-enable its shell", tools)
		}
	}
	// WebSearch/WebFetch map to Codex's live web search; shell etc. stay off.
	for _, tools := range []any{"WebSearch,WebFetch", "WebFetch", []any{"WebSearch"}} {
		inv, err := p.Invocation(SpawnRequest{Prompt: "hi", Tools: tools})
		if err != nil {
			t.Fatalf("tools %v: %v", tools, err)
		}
		if !slices.Contains(inv.Args, "web_search=live") || slices.Contains(inv.Args, "web_search=disabled") {
			t.Errorf("tools %v: web search not live: %v", tools, inv.Args)
		}
		if !slices.Contains(inv.Args, "features.shell_tool=false") {
			t.Errorf("tools %v: shell not disabled: %v", tools, inv.Args)
		}
	}
	// Empty values mean "no tools": web search off.
	for _, tools := range []any{nil, "", []any{}} {
		inv, err := p.Invocation(SpawnRequest{Prompt: "hi", Tools: tools})
		if err != nil || !slices.Contains(inv.Args, "web_search=disabled") {
			t.Errorf("tools %#v: err=%v args=%v", tools, err, inv.Args)
		}
	}
}

func TestCodexInvocation_IgnoresClaudeModelNames(t *testing.T) {
	p := NewCodexProvider(CodexOptions{})
	for _, m := range []string{"opus", "sonnet", "Haiku", "sonnet[1m]", "claude-sonnet-4-6", "claude-fixed"} {
		inv, _ := p.Invocation(SpawnRequest{Prompt: "hi", ModelName: m})
		if slices.Contains(inv.Args, "--model") {
			t.Errorf("%q: Claude model passed to codex: %v", m, inv.Args)
		}
	}
	inv, _ := p.Invocation(SpawnRequest{Prompt: "hi", ModelName: "gpt-5.5"})
	if i := slices.Index(inv.Args, "--model"); i < 0 || inv.Args[i+1] != "gpt-5.5" {
		t.Errorf("codex model dropped: %v", inv.Args)
	}
}

// stderrProvider fails like `codex exec`: the session transcript (with the
// prompt) and an ERROR line on stderr, nothing on stdout, exit 1.
type stderrProvider struct{ errLine string }

func (p stderrProvider) Name() string         { return "codexfake" }
func (p stderrProvider) SupportsSchema() bool { return false }
func (p stderrProvider) ExtractStructured(string) (any, string, bool, error) {
	return nil, "", false, nil
}
func (p stderrProvider) Invocation(r SpawnRequest) (Invocation, error) {
	script := "printf 'model: gpt-5\\n--------\\nuser\\n%s\\n\\n%s\\n%s\\n' " +
		shellQuote(r.Prompt) + " " + shellQuote(p.errLine) + " " + shellQuote(p.errLine) + " >&2; exit 1"
	return Invocation{Cmd: "sh", Args: []string{"-c", script}}, nil
}

func TestSpawn_CodexStyleFailure(t *testing.T) {
	const prompt = "Summarise our API quota policy and rate limit tiers."

	g := newGW(t, stderrProvider{errLine: "ERROR: model not supported"}, Config{})
	res := g.Run(context.Background(), Job{Model: "codexfake", Prompt: prompt})
	if res.OK || res.Status != 502 {
		t.Fatalf("unrelated failure must be a retryable 502, got %+v", res)
	}
	if strings.Contains(res.Error, "quota policy") {
		t.Errorf("prompt leaked into the error: %q", res.Error)
	}
	if strings.Count(res.Error, "ERROR: model not supported") != 1 {
		t.Errorf("error line missing or duplicated: %q", res.Error)
	}

	g = newGW(t, stderrProvider{errLine: "ERROR: You've hit your usage limit. Try again later."}, Config{})
	if res := g.Run(context.Background(), Job{Model: "codexfake", Prompt: prompt}); res.Status != 429 {
		t.Fatalf("usage limit must map to 429, got %+v", res)
	}
}

func TestDefaultProvidersIncludeCodex(t *testing.T) {
	names := map[string]bool{}
	for _, p := range DefaultProviders() {
		names[p.Name()] = true
	}
	for _, n := range []string{"claude", "gemini", "codex"} {
		if !names[n] {
			t.Errorf("DefaultProviders missing %q", n)
		}
	}
}

func TestErrorLines(t *testing.T) {
	// Shape of real `codex exec` stderr on failure: banner, echoed prompt, then
	// the error printed twice.
	codexStderr := "model: gpt-5\nsandbox: read-only\n--------\nuser\n" +
		"Summarise our API quota policy and rate limit tiers.\n\n" +
		"ERROR: The 'x' model is not supported when using Codex with a ChatGPT account.\n" +
		"ERROR: The 'x' model is not supported when using Codex with a ChatGPT account.\n"
	got := errorLines(codexStderr)
	want := "ERROR: The 'x' model is not supported when using Codex with a ChatGPT account."
	if got != want {
		t.Errorf("errorLines = %q, want %q", got, want)
	}
	if isUsageLimit(got) {
		t.Error("a prompt mentioning quota/rate limit must not turn an unrelated failure into a usage limit")
	}

	// A real limit error is kept and still detected.
	if got := errorLines("user\nhi\nERROR: You've hit your usage limit. Try again later.\n"); !isUsageLimit(got) {
		t.Errorf("usage limit lost: %q", got)
	}

	// Output without ERROR: lines (Claude, Gemini) passes through trimmed.
	if got := errorLines("  boom: something failed \n"); got != "boom: something failed" {
		t.Errorf("passthrough = %q", got)
	}
	if got := errorLines("   \n"); got != "" {
		t.Errorf("blank = %q", got)
	}
}

func TestIsUsageLimit_CodexMessage(t *testing.T) {
	if !isUsageLimit("ERROR: You've hit your usage limit. Upgrade to Pro or try again later.") {
		t.Error("codex usage-limit message not detected")
	}
}
