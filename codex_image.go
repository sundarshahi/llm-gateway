package llmgateway

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // register decoders for image.DecodeConfig
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// maxImageBytes caps how much of a generated file is read into memory.
const maxImageBytes = 50 << 20

// threadIDRe guards the thread id read from CLI output before it becomes part
// of a filesystem path (no separators, no "..").
var threadIDRe = regexp.MustCompile(`^[0-9A-Za-z-]{8,64}$`)

// ImageInvocation runs "codex exec --json" with only the built-in image
// generation tool switched on. Shell, connectors, browser and web search stay
// off and the sandbox stays read-only, so the agent can do nothing but draw.
func (c *CodexProvider) ImageInvocation(s ImageSpec) (Invocation, error) {
	args := []string{
		"exec",
		"--skip-git-repo-check",
		"--ephemeral",
		"--color", "never",
		"--sandbox", c.opt.Sandbox,
		"--json", // JSONL events on stdout: we need the thread id to find the file
	}
	if !c.opt.UseUserConfig {
		args = append(args, "--ignore-user-config")
	}
	args = append(args, "-c", "web_search=disabled")
	for _, kv := range codexNoTools {
		if kv == "features.image_generation=false" {
			kv = "features.image_generation=true"
		}
		args = append(args, "-c", kv)
	}
	if s.Quality == qualityHigh {
		args = append(args, "-c", "model_reasoning_effort=high")
	}
	if s.ModelName != "" && !isClaudeModel(s.ModelName) {
		args = append(args, "--model", s.ModelName)
	}
	args = append(args, "-")

	inv := Invocation{Cmd: c.opt.Binary, Args: args, Stdin: codexImagePrompt(s)}
	if c.opt.Home != "" {
		inv.Env = []string{"CODEX_HOME=" + c.opt.Home}
	}
	return inv, nil
}

// codexImagePrompt wraps the caller's request in art-direction instructions:
// expand it into a structured spec (the format Codex's own imagegen skill
// uses), generate, critique, and regenerate once on a clear defect.
func codexImagePrompt(s ImageSpec) string {
	var b strings.Builder
	b.WriteString(`You are a senior art director and image-generation expert. Produce ONE final, production-quality image for the request below with your built-in image generation tool. Use no other tool except to look at the image you generated.

STEP 1 - Write the generation prompt as a structured spec, one labelled line each (omit lines that do not apply):
Use case / Asset type / Primary request / Subject / Scene & backdrop / Style & medium / Composition & framing / Lighting & mood / Color palette / Materials & textures / Text (verbatim) / Constraints / Avoid
Rules for the spec:
- Keep every specific detail the request gives (subjects, counts, colors, names, exact wording, style, mood). Never drop, change or contradict them.
- Add only tasteful detail that raises quality: one clear focal point, deliberate composition with breathing room, believable light and shadow, accurate anatomy, proportions and materials, crisp fine detail, cohesive color.
- Unless the request asks for them, add no text, letters, captions, logos, watermarks, signatures, frames or extra subjects. When text is requested, quote it verbatim and require exact spelling.
- Default to a polished, professional look (editorial photography or refined illustration, whichever suits the request) unless a style is specified.
- Always include in Avoid: blur, noise, compression artifacts, distorted or extra limbs and fingers, warped faces, garbled text, cut-off subjects.
`)
	if s.AspectRatio != "" {
		fmt.Fprintf(&b, "- Composition & framing must state: %s aspect ratio (%s), composed for that frame.\n", s.AspectRatio, orientation(s.AspectRatio))
	} else {
		b.WriteString("- Choose the aspect ratio that best suits the use case and state it in Composition & framing.\n")
	}
	if s.Transparent {
		b.WriteString("- The subject must be cleanly isolated on a fully transparent background: no backdrop, floor, or shadow plate, clean edges. Call the tool with transparent_background=true.\n")
	}
	b.WriteString("\nSTEP 2 - Call the image generation tool once with that spec as the prompt.\n\n")
	if s.Quality == qualityHigh {
		b.WriteString(`STEP 3 - Inspect the generated image critically against the request: correct subjects and counts, anatomy (faces, eyes, hands), exact spelling of any text, artifacts or distortions, composition and cropping, aspect ratio, overall polish. If there is a clear defect, regenerate ONCE with a targeted fix to the spec; that second image is the final one. If there is no clear defect, keep the first. Never generate more than two images.

`)
	} else {
		b.WriteString("STEP 3 - Do not regenerate; the first image is final.\n\n")
	}
	b.WriteString(`STEP 4 - Final reply: ONLY minified JSON, no prose, no code fences:
{"prompt":"<the spec used for the final image>","alt":"<one plain sentence describing the final image, for alt text>"}
`)
	if s.System != "" {
		b.WriteString("\nCaller context and instructions (apply them to the image):\n<<<\n")
		b.WriteString(s.System)
		b.WriteString("\n>>>\n")
	}
	b.WriteString("\nImage request:\n<<<\n")
	b.WriteString(s.Prompt)
	b.WriteString("\n>>>\n")
	return b.String()
}

func orientation(aspect string) string {
	var w, h int
	fmt.Sscanf(aspect, "%d:%d", &w, &h)
	switch {
	case w > h:
		return "landscape"
	case h > w:
		return "portrait"
	}
	return "square"
}

// codexEvent is the subset of "codex exec --json" events we read.
type codexEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Item     struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// CollectImage finds the image Codex saved for this run under
// $CODEX_HOME/generated_images/<thread id>/, loads it, then deletes that
// folder. The file is located from the thread id only; a path the model
// mentions in its reply is never trusted.
func (c *CodexProvider) CollectImage(stdout string) (Image, error) {
	var threadID, lastMsg string
	var failures []string
	completed := false
	sc := bufio.NewScanner(strings.NewReader(stdout))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev codexEvent
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "thread.started":
			threadID = ev.ThreadID
		case "item.completed":
			if ev.Item.Type == "agent_message" && strings.TrimSpace(ev.Item.Text) != "" {
				lastMsg = ev.Item.Text
			}
		case "error":
			if m := strings.TrimSpace(ev.Message); m != "" && !slices.Contains(failures, m) {
				failures = append(failures, m)
			}
		case "turn.failed":
			if m := strings.TrimSpace(ev.Error.Message); m != "" && !slices.Contains(failures, m) {
				failures = append(failures, m)
			}
		case "turn.completed":
			completed = true
		}
	}

	var img Image
	var imgErr error
	if threadID == "" {
		imgErr = fmt.Errorf("%w: codex reported no thread id", errNoImage)
	} else if !threadIDRe.MatchString(threadID) {
		imgErr = fmt.Errorf("codex reported an invalid thread id %q", head(threadID, 80))
	} else {
		dir := filepath.Join(c.codexHome(), "generated_images", threadID)
		img, imgErr = loadNewestImage(dir)
		_ = os.RemoveAll(dir)
	}

	if imgErr != nil {
		if len(failures) > 0 && !completed {
			msg := strings.Join(failures, "; ")
			if isUsageLimit(msg) {
				return Image{}, fmt.Errorf("%w: codex: %s", errCLIUsageLimit, msg)
			}
			return Image{}, errors.New("codex: " + msg)
		}
		if errors.Is(imgErr, errNoImage) && lastMsg != "" {
			return Image{}, fmt.Errorf("%w; model said: %s", imgErr, head(strings.TrimSpace(lastMsg), 300))
		}
		return Image{}, imgErr
	}

	if data, err := extractJSON(lastMsg); err == nil {
		if m, ok := data.(map[string]any); ok {
			img.Alt, _ = m["alt"].(string)
			img.RevisedPrompt, _ = m["prompt"].(string)
		}
	}
	return img, nil
}

// codexHome is where the CLI keeps auth and generated images, resolved the
// same way the CLI does.
func (c *CodexProvider) codexHome() string {
	if c.opt.Home != "" {
		return c.opt.Home
	}
	if h := os.Getenv("CODEX_HOME"); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil {
		return filepath.Join(h, ".codex")
	}
	return ".codex"
}

// loadNewestImage reads the most recently written image file in dir. Symlinks
// and non-image files are ignored.
func loadNewestImage(dir string) (Image, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Image{}, fmt.Errorf("%w: codex finished without generating an image", errNoImage)
		}
		return Image{}, fmt.Errorf("read generated images: %w", err)
	}
	var best os.FileInfo
	for _, e := range entries {
		switch strings.ToLower(filepath.Ext(e.Name())) {
		case ".png", ".jpg", ".jpeg", ".webp":
		default:
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, e.Name()))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if best == nil || fi.ModTime().After(best.ModTime()) ||
			(fi.ModTime().Equal(best.ModTime()) && fi.Name() > best.Name()) {
			best = fi
		}
	}
	if best == nil {
		return Image{}, fmt.Errorf("%w: codex finished without generating an image", errNoImage)
	}
	if best.Size() > maxImageBytes {
		return Image{}, fmt.Errorf("generated image is %d bytes, over the %d byte limit", best.Size(), maxImageBytes)
	}
	f, err := os.Open(filepath.Join(dir, best.Name()))
	if err != nil {
		return Image{}, fmt.Errorf("open generated image: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxImageBytes+1))
	if err != nil {
		return Image{}, fmt.Errorf("read generated image: %w", err)
	}
	if len(raw) > maxImageBytes {
		return Image{}, fmt.Errorf("generated image is over the %d byte limit", maxImageBytes)
	}
	mime := http.DetectContentType(raw)
	switch mime {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return Image{}, fmt.Errorf("generated file is not a supported image (detected %s)", mime)
	}
	img := Image{MIME: mime, Bytes: len(raw), Base64: base64.StdEncoding.EncodeToString(raw)}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(raw)); err == nil {
		img.Width, img.Height = cfg.Width, cfg.Height
	}
	return img, nil
}
