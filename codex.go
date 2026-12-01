package llmgateway

import (
	"fmt"
	"strings"
)

// CodexOptions configures the OpenAI Codex CLI provider.
type CodexOptions struct {
	// Binary is the CLI name/path. Default "codex".
	Binary string
	// Sandbox is the policy for any shell command the agent decides to run.
	// Default "read-only": a gateway call should never modify the host.
	Sandbox string
	// UseUserConfig loads $CODEX_HOME/config.toml (MCP servers, profiles, hooks;
	// CODEX_HOME defaults to ~/.codex).
	// Off by default so every call is a pure, reproducible LLM call; auth is read
	// from CODEX_HOME either way.
	UseUserConfig bool
	// Home overrides CODEX_HOME for the CLI (auth, and where generated images
	// are saved). Empty uses the CODEX_HOME environment variable, else ~/.codex.
	Home string
}

// CodexProvider drives the OpenAI Codex CLI headless ("codex exec"). It
// authenticates with whatever the CLI is logged in with — a ChatGPT
// subscription ("codex login" → Sign in with ChatGPT) or an OpenAI API key — so
// a subscription-backed host needs no API key.
//
// The prompt is delivered on stdin ("-"). Codex has no system-prompt flag, so the
// system prompt is folded into the stdin payload. "codex exec" prints only the
// final agent message to stdout (progress goes to stderr), so the reply is read
// from stdout as plain text and JSON, when requested, is extracted from it.
//
// Native structured output ("--output-schema") takes a file path, which the
// subprocess model here does not carry, so SupportsSchema is false.
type CodexProvider struct{ opt CodexOptions }

// codexNoTools are config overrides that switch off Codex's built-in tools
// (connectors, shell, browser, image generation). Image jobs turn image
// generation back on; see ImageInvocation. They are passed with
// "-c" rather than "--disable" because "-c" ignores feature names an older or
// newer CLI does not know, while "--disable" fails the whole call. Values are
// unquoted on purpose: "codex exec --help" documents that a value which is not
// valid TOML is used as a literal string, which avoids quoting through the
// Windows npm shim. Verified against codex-cli 0.172.0: with these overrides the
// agent reports no web access and no shell tool.
var codexNoTools = []string{
	"features.apps=false",
	"features.shell_tool=false",
	"features.unified_exec=false",
	"features.browser_use=false",
	"features.in_app_browser=false",
	"features.computer_use=false",
	"features.image_generation=false",
}

// NewCodexProvider builds a Codex provider. The zero CodexOptions is the
// recommended configuration.
func NewCodexProvider(o CodexOptions) *CodexProvider {
	if o.Binary == "" {
		o.Binary = "codex"
	}
	if o.Sandbox == "" {
		o.Sandbox = "read-only"
	}
	return &CodexProvider{opt: o}
}

func (c *CodexProvider) Name() string         { return "codex" }
func (c *CodexProvider) SupportsSchema() bool { return false }

func (c *CodexProvider) Invocation(r SpawnRequest) (Invocation, error) {
	args := []string{
		"exec",
		"--skip-git-repo-check", // the gateway's cwd is not a project
		"--ephemeral",           // don't persist a session file per call
		"--color", "never",
		"--sandbox", c.opt.Sandbox,
	}
	if !c.opt.UseUserConfig {
		args = append(args, "--ignore-user-config")
	}
	// Every call runs with Codex's built-in tools switched off. The one exception
	// is web search, which covers a job's WebSearch/WebFetch, so the same job runs
	// on Claude or Codex unchanged. Any other tool would need the shell, which the
	// read-only sandbox still lets read files such as $CODEX_HOME/auth.json, so
	// such a job is rejected instead of silently widening access.
	web := "disabled"
	if ts := toolsStr(r.Tools); ts != "" {
		for _, t := range strings.Split(ts, ",") {
			if t = strings.TrimSpace(t); t != "WebSearch" && t != "WebFetch" {
				return Invocation{}, fmt.Errorf("codex provider supports only WebSearch/WebFetch tools (got %q)", ts)
			}
		}
		web = "live"
	}
	args = append(args, "-c", "web_search="+web)
	for _, kv := range codexNoTools {
		args = append(args, "-c", kv)
	}
	// A Claude model name (from a job written for Claude, or LLM_MODEL_<STAGE> /
	// LLM_DEFAULT_MODEL) means nothing to Codex: use the CLI's default instead.
	if r.ModelName != "" && !isClaudeModel(r.ModelName) {
		args = append(args, "--model", r.ModelName)
	}
	args = append(args, "-") // read the prompt from stdin

	payload := r.Prompt
	if r.System != "" {
		payload = r.System + "\n\n---\n\n" + r.Prompt
	}
	return Invocation{Cmd: c.opt.Binary, Args: args, Stdin: payload}, nil
}

// isClaudeModel reports a Claude CLI alias (opus, sonnet, haiku, opusplan,
// sonnet[1m]) or a claude-* id.
func isClaudeModel(m string) bool {
	m = strings.ToLower(m)
	for _, p := range []string{"claude", "opus", "sonnet", "haiku"} {
		if strings.HasPrefix(m, p) {
			return true
		}
	}
	return false
}

// ExtractStructured is never reached (SupportsSchema is false) but satisfies the
// interface; it always defers to generic JSON extraction.
func (c *CodexProvider) ExtractStructured(string) (any, string, bool, error) {
	return nil, "", false, nil
}
