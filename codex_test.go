package llmgateway

import (
	"slices"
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
		"--sandbox", "read-only", "--ignore-user-config"}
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

func TestCodexInvocation_ToolsKeepBuiltins(t *testing.T) {
	p := NewCodexProvider(CodexOptions{})
	inv, err := p.Invocation(SpawnRequest{Prompt: "hi", Tools: []any{"web_search"}})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(inv.Args, "web_search=disabled") || slices.Contains(inv.Args, "features.shell_tool=false") {
		t.Errorf("tools requested but still disabled: %v", inv.Args)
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

func TestIsUsageLimit_CodexMessage(t *testing.T) {
	if !isUsageLimit("ERROR: You've hit your usage limit. Upgrade to Pro or try again later.") {
		t.Error("codex usage-limit message not detected")
	}
}
