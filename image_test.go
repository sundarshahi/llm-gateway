package llmgateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	m.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, m); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const testThread = "01a2305e-c2fb-7561-8848-724fd0c99405"

func codexEvents(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

func writeGenerated(t *testing.T, home, name string, data []byte) string {
	t.Helper()
	dir := filepath.Join(home, "generated_images", testThread)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestJobImageDecoding(t *testing.T) {
	cases := map[string]bool{
		`{"model":"codex","prompt":"x"}`:                                 false,
		`{"model":"codex","prompt":"x","image":null}`:                    false,
		`{"model":"codex","prompt":"x","image":false}`:                   false,
		`{"model":"codex","prompt":"x","image":true}`:                    true,
		`{"model":"codex","prompt":"x","image":{"aspect_ratio":"16:9"}}`: true,
	}
	for in, want := range cases {
		var j Job
		if err := json.Unmarshal([]byte(in), &j); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if j.wantsImage() != want {
			t.Errorf("%s: wantsImage=%v, want %v", in, j.wantsImage(), want)
		}
	}
	var j Job
	if err := json.Unmarshal([]byte(`{"image":{"aspect":"16:9"}}`), &j); err == nil {
		t.Error("unknown image field should be rejected")
	}
}

func TestNormalizeAspect(t *testing.T) {
	ok := map[string]string{
		"": "", "16:9": "16:9", "1920x1080": "16:9", "2:2": "1:1", "Square": "1:1",
		"portrait": "2:3", "wide": "16:9", "tall": "9:16", " 3 : 1 ": "3:1",
	}
	for in, want := range ok {
		got, err := normalizeAspect(in)
		if err != nil || got != want {
			t.Errorf("normalizeAspect(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"16", "a:b", "0:1", "4:1", "1:5", "-1:2", "huge"} {
		if _, err := normalizeAspect(in); err == nil {
			t.Errorf("normalizeAspect(%q) should fail", in)
		}
	}
}

func TestCodexImageInvocation(t *testing.T) {
	p := NewCodexProvider(CodexOptions{Home: "/srv/codex"})
	inv, err := p.ImageInvocation(ImageSpec{Prompt: "a red fox", System: "brand: calm", ModelName: "sonnet",
		AspectRatio: "16:9", Transparent: true, Quality: qualityHigh})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(inv.Args, " ")
	for _, want := range []string{"--json", "--sandbox read-only", "--ignore-user-config", "--ephemeral",
		"web_search=disabled", "features.image_generation=true", "features.shell_tool=false",
		"model_reasoning_effort=high"} {
		if !strings.Contains(args, want) {
			t.Errorf("args missing %q: %s", want, args)
		}
	}
	for _, bad := range []string{"image_generation=false", "--model", "web_search=live"} {
		if strings.Contains(args, bad) {
			t.Errorf("args must not contain %q: %s", bad, args)
		}
	}
	if inv.Args[len(inv.Args)-1] != "-" {
		t.Errorf("prompt must come from stdin: %v", inv.Args)
	}
	if !slices.Contains(inv.Env, "CODEX_HOME=/srv/codex") {
		t.Errorf("env = %v", inv.Env)
	}
	for _, want := range []string{"a red fox", "brand: calm", "16:9 aspect ratio (landscape)",
		"transparent_background=true", "regenerate ONCE", `{"prompt":`} {
		if !strings.Contains(inv.Stdin, want) {
			t.Errorf("stdin missing %q", want)
		}
	}

	std, _ := NewCodexProvider(CodexOptions{}).ImageInvocation(ImageSpec{Prompt: "x", Quality: qualityStandard, ModelName: "gpt-5.5"})
	sargs := strings.Join(std.Args, " ")
	if strings.Contains(sargs, "model_reasoning_effort") || !strings.Contains(sargs, "--model gpt-5.5") || len(std.Env) != 0 {
		t.Errorf("standard args/env wrong: %s %v", sargs, std.Env)
	}
	if strings.Contains(std.Stdin, "regenerate ONCE") || strings.Contains(std.Stdin, "transparent_background") {
		t.Error("standard quality must not ask for review or transparency")
	}
}

func TestCodexCollectImage(t *testing.T) {
	home := t.TempDir()
	p := NewCodexProvider(CodexOptions{Home: home})
	first := pngBytes(t, 30, 20)
	final := pngBytes(t, 32, 18)
	dir := writeGenerated(t, home, "exec-a.png", first)
	old := filepath.Join(dir, "exec-a.png")
	if err := os.Chtimes(old, timeAgo(), timeAgo()); err != nil {
		t.Fatal(err)
	}
	writeGenerated(t, home, "exec-b.png", final)
	writeGenerated(t, home, "notes.txt", []byte("not an image"))

	out := codexEvents(
		`{"type":"thread.started","thread_id":"`+testThread+`"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"/etc/passwd"}}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"{\"prompt\":\"Use case: header\",\"alt\":\"A fox at dawn.\"}"}}`,
		`{"type":"turn.completed","usage":{}}`,
	)
	img, err := p.CollectImage(out)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(img.Base64)
	if !bytes.Equal(raw, final) || img.MIME != "image/png" || img.Width != 32 || img.Height != 18 || img.Bytes != len(final) {
		t.Errorf("got %s %dx%d %d bytes, want newest png 32x18", img.MIME, img.Width, img.Height, img.Bytes)
	}
	if img.Alt != "A fox at dawn." || img.RevisedPrompt != "Use case: header" {
		t.Errorf("alt/prompt = %q / %q", img.Alt, img.RevisedPrompt)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("thread folder should be removed, stat err = %v", err)
	}
}

func TestCodexCollectImage_Failures(t *testing.T) {
	home := t.TempDir()
	p := NewCodexProvider(CodexOptions{Home: home})
	started := `{"type":"thread.started","thread_id":"` + testThread + `"}`

	_, err := p.CollectImage(codexEvents(started,
		`{"type":"item.completed","item":{"type":"agent_message","text":"I can't make that."}}`,
		`{"type":"turn.completed"}`))
	if !errors.Is(err, errNoImage) || !strings.Contains(err.Error(), "I can't make that.") {
		t.Errorf("no image: %v", err)
	}

	_, err = p.CollectImage(codexEvents(started,
		`{"type":"error","message":"You've hit your usage limit."}`,
		`{"type":"turn.failed","error":{"message":"You've hit your usage limit."}}`))
	if !errors.Is(err, errCLIUsageLimit) || strings.Count(err.Error(), "hit your usage limit") != 1 {
		t.Errorf("usage limit: %v", err)
	}

	_, err = p.CollectImage(codexEvents(started,
		`{"type":"error","message":"The 'bad' model is not supported."}`,
		`{"type":"turn.failed","error":{"message":"The 'bad' model is not supported."}}`))
	if err == nil || errors.Is(err, errNoImage) || errors.Is(err, errCLIUsageLimit) || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("model error: %v", err)
	}

	// A prompt that mentions quota must not be mistaken for a usage limit.
	_, err = p.CollectImage(codexEvents(started,
		`{"type":"item.completed","item":{"type":"agent_message","text":"a chart about quota"}}`,
		`{"type":"turn.completed"}`))
	if errors.Is(err, errCLIUsageLimit) {
		t.Error("agent text must not be checked for usage limits")
	}

	// Path traversal in the thread id is refused and nothing is touched.
	outside := filepath.Join(home, "keep")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = p.CollectImage(codexEvents(`{"type":"thread.started","thread_id":"../keep"}`))
	if err == nil || !strings.Contains(err.Error(), "invalid thread id") {
		t.Errorf("traversal: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error("folder outside generated_images was removed")
	}

	// A non-image file with an image extension is rejected.
	writeGenerated(t, home, "exec-x.png", []byte("<html>not a png</html>"))
	if _, err = p.CollectImage(codexEvents(started, `{"type":"turn.completed"}`)); err == nil || !strings.Contains(err.Error(), "not a supported image") {
		t.Errorf("fake png: %v", err)
	}

	if _, err = p.CollectImage(""); !errors.Is(err, errNoImage) {
		t.Errorf("empty output: %v", err)
	}
}

// fakeImageProvider prints canned stdout through a real subprocess and returns
// a canned collect result, counting calls.
type fakeImageProvider struct {
	*fakeProvider
	collect func(stdout string) (Image, error)
	spec    atomic.Pointer[ImageSpec]
	runs    atomic.Int32
}

func (f *fakeImageProvider) ImageInvocation(s ImageSpec) (Invocation, error) {
	f.spec.Store(&s)
	f.runs.Add(1)
	return f.fakeProvider.Invocation(SpawnRequest{})
}

func (f *fakeImageProvider) CollectImage(stdout string) (Image, error) { return f.collect(stdout) }

func TestRun_Image(t *testing.T) {
	fp := &fakeImageProvider{fakeProvider: newFake("codex", false, "events"),
		collect: func(stdout string) (Image, error) {
			if stdout != "events" {
				return Image{}, errors.New("stdout not passed through: " + stdout)
			}
			return Image{MIME: "image/png", Bytes: 3, Base64: "AAA=", Alt: "alt text"}, nil
		}}
	g := newGW(t, fp, Config{Cache: NewMemoryCache()})
	j := Job{Model: "codex", Prompt: "fox", Image: &ImageRequest{AspectRatio: "1920x1080"}}
	res := g.Run(context.Background(), j)
	if !res.OK || len(res.Images) != 1 || res.Text != "alt text" {
		t.Fatalf("got %+v", res)
	}
	if s := fp.spec.Load(); s.AspectRatio != "16:9" || s.Quality != qualityHigh || s.Prompt != "fox" {
		t.Errorf("spec = %+v", *s)
	}
	if body := res.body(); body["images"] == nil {
		t.Error("body must include images")
	}
	// Never cached: a second call runs again.
	g.Run(context.Background(), j)
	if fp.runs.Load() != 2 {
		t.Errorf("runs = %d, want 2 (image jobs are not cached)", fp.runs.Load())
	}
}

func TestRun_ImageErrors(t *testing.T) {
	newImg := func(err error) *fakeImageProvider {
		return &fakeImageProvider{fakeProvider: newFake("codex", false, "x"),
			collect: func(string) (Image, error) { return Image{}, err }}
	}
	ctx := context.Background()

	g := newGW(t, newImg(nil), Config{})
	for name, j := range map[string]Job{
		"aspect":  {Model: "codex", Prompt: "x", Image: &ImageRequest{AspectRatio: "5:1"}},
		"quality": {Model: "codex", Prompt: "x", Image: &ImageRequest{Quality: "ultra"}},
		"json":    {Model: "codex", Prompt: "x", JSON: true, Image: &ImageRequest{}},
		"tools":   {Model: "codex", Prompt: "x", Tools: "WebSearch", Image: &ImageRequest{}},
		"prompt":  {Model: "codex", Image: &ImageRequest{}},
	} {
		if res := g.Run(ctx, j); res.OK || res.Status != 400 {
			t.Errorf("%s: got %+v, want 400", name, res)
		}
	}

	txt := newGW(t, newFake("claude", false, "x"), Config{})
	if res := txt.Run(ctx, Job{Model: "claude", Prompt: "x", Image: &ImageRequest{}}); res.Status != 400 ||
		!strings.Contains(res.Error, "does not support image") {
		t.Errorf("non-image provider: %+v", res)
	}

	lim := newImg(errors.Join(errCLIUsageLimit, errors.New("limit")))
	if res := newGW(t, lim, Config{Retries: 2}).Run(ctx, Job{Model: "codex", Prompt: "x", Image: &ImageRequest{}}); res.Status != 429 || lim.runs.Load() != 1 {
		t.Errorf("usage limit: status %d runs %d", res.Status, lim.runs.Load())
	}

	none := newImg(errNoImage)
	if res := newGW(t, none, Config{Retries: 2}).Run(ctx, Job{Model: "codex", Prompt: "x", Image: &ImageRequest{}}); res.Status != 502 || none.runs.Load() != 1 {
		t.Errorf("no image: status %d runs %d (must not retry)", res.Status, none.runs.Load())
	}

	flaky := newImg(errors.New("codex: stream disconnected"))
	if res := newGW(t, flaky, Config{Retries: 2}).Run(ctx, Job{Model: "codex", Prompt: "x", Image: &ImageRequest{}}); res.Status != 502 || flaky.runs.Load() != 3 {
		t.Errorf("transient: status %d runs %d (want 3 attempts)", res.Status, flaky.runs.Load())
	}
}

func TestRun_ImageCLIExitWithoutReason(t *testing.T) {
	fp := &fakeImageProvider{fakeProvider: newFake("codex", false, "x"),
		collect: func(string) (Image, error) { return Image{}, errNoImage }}
	// Exit non-zero with nothing useful on stdout: retried as a CLI failure.
	fp.fakeProvider.out.Store(ptr("x"))
	g := newGW(t, &exitingImageProvider{fp}, Config{Retries: 1})
	res := g.Run(context.Background(), Job{Model: "codex", Prompt: "x", Image: &ImageRequest{}})
	if res.Status != 502 || fp.runs.Load() != 2 || !strings.Contains(res.Error, "exited 3") {
		t.Errorf("got %+v runs %d", res, fp.runs.Load())
	}
}

type exitingImageProvider struct{ *fakeImageProvider }

func (e *exitingImageProvider) ImageInvocation(s ImageSpec) (Invocation, error) {
	e.spec.Store(&s)
	e.runs.Add(1)
	return Invocation{Cmd: "sh", Args: []string{"-c", "exit 3"}}, nil
}

func timeAgo() time.Time { return time.Now().Add(-time.Minute) }

func ptr[T any](v T) *T { return &v }
