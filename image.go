package llmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ImageRequest turns a Job into an image-generation job. It decodes from either
// an object or a bare boolean: "image": true uses every default, "image": false
// (or null / absent) leaves the job a normal text job.
type ImageRequest struct {
	// AspectRatio is "W:H" (e.g. "16:9", "1:1", "2:3") or one of the aliases
	// square (1:1), landscape (3:2), portrait (2:3), wide (16:9), tall (9:16).
	// The long side may be at most 3x the short side. Empty lets the model pick
	// the ratio that suits the request.
	AspectRatio string `json:"aspect_ratio"`
	// Transparent asks for an isolated subject on a transparent background.
	Transparent bool `json:"transparent"`
	// Quality is "high" (default) or "standard". High runs the model at high
	// reasoning effort, has it review the image against the request and
	// regenerate once when it finds a clear defect. Standard generates once.
	Quality string `json:"quality"`

	off bool // decoded from "image": false
}

// UnmarshalJSON accepts true/false as well as the object form.
func (r *ImageRequest) UnmarshalJSON(b []byte) error {
	switch strings.TrimSpace(string(b)) {
	case "true":
		*r = ImageRequest{}
		return nil
	case "false":
		*r = ImageRequest{off: true}
		return nil
	}
	type plain ImageRequest
	var p plain
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // catch typos such as "aspect" for "aspect_ratio"
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("image: %w", err)
	}
	*r = ImageRequest(p)
	return nil
}

func (j Job) wantsImage() bool { return j.Image != nil && !j.Image.off }

// Image is one generated image, returned inline as base64.
type Image struct {
	MIME   string `json:"mime"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Bytes  int    `json:"bytes"`
	Base64 string `json:"base64"`
	// Alt is a one-sentence description of the image, usable as HTML alt text.
	Alt string `json:"alt,omitempty"`
	// RevisedPrompt is the detailed prompt the model actually generated from.
	RevisedPrompt string `json:"revised_prompt,omitempty"`
}

// ImageSpec is the resolved, provider-agnostic description of one image job.
type ImageSpec struct {
	System      string
	Prompt      string
	ModelName   string // "" means the provider/CLI default
	AspectRatio string // normalized "W:H", or "" for model's choice
	Transparent bool
	Quality     string // "high" or "standard"
}

// ImageProvider is implemented by providers that can generate images. A
// provider without it rejects image jobs with a 400.
//
// Implementations must be safe for concurrent use.
type ImageProvider interface {
	// ImageInvocation builds the command for an image job.
	ImageInvocation(ImageSpec) (Invocation, error)
	// CollectImage reads the finished run's stdout, loads the image it produced
	// and releases any files the run left behind. It is called after every run
	// that produced output, including failed ones, so it can clean up; the
	// error then explains the failure.
	CollectImage(stdout string) (Image, error)
}

// errNoImage marks a run that finished without producing an image (e.g. the
// model declined). Retrying the same prompt is unlikely to help, so it is not
// retried.
var errNoImage = errors.New("no image produced")

const (
	qualityHigh     = "high"
	qualityStandard = "standard"
)

var aspectAliases = map[string]string{
	"square":    "1:1",
	"landscape": "3:2",
	"portrait":  "2:3",
	"wide":      "16:9",
	"tall":      "9:16",
}

// normalizeAspect validates an aspect ratio and reduces it to lowest terms
// ("1920x1080" and "16:9" both give "16:9").
func normalizeAspect(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "", nil
	}
	if a, ok := aspectAliases[s]; ok {
		return a, nil
	}
	sep := strings.IndexAny(s, ":x/")
	if sep < 0 {
		return "", fmt.Errorf("invalid aspect_ratio %q: use W:H such as 16:9, or square/landscape/portrait/wide/tall", s)
	}
	w, errW := strconv.Atoi(strings.TrimSpace(s[:sep]))
	h, errH := strconv.Atoi(strings.TrimSpace(s[sep+1:]))
	if errW != nil || errH != nil || w < 1 || h < 1 || w > 10000 || h > 10000 {
		return "", fmt.Errorf("invalid aspect_ratio %q: use W:H such as 16:9, or square/landscape/portrait/wide/tall", s)
	}
	if max(w, h) > 3*min(w, h) {
		return "", fmt.Errorf("invalid aspect_ratio %q: the long side may be at most 3x the short side", s)
	}
	d := gcd(w, h)
	return fmt.Sprintf("%d:%d", w/d, h/d), nil
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func normalizeQuality(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", qualityHigh, "best", "hd":
		return qualityHigh, nil
	case qualityStandard, "fast", "draft":
		return qualityStandard, nil
	}
	return "", fmt.Errorf("invalid image quality %q: use high or standard", s)
}

// runImage executes an image job. Image jobs are never cached or voted: every
// call is meant to produce a fresh image.
func (g *Gateway) runImage(ctx context.Context, j Job) Result {
	system, prompt, res, ok := g.resolvePrompt(j)
	if !ok {
		return res
	}
	if j.JSON || len(j.JSONSchema) > 0 {
		return errResult(400, j.Model, "json / json_schema cannot be combined with image")
	}
	if toolsStr(j.Tools) != "" {
		return errResult(400, j.Model, "tools cannot be combined with image")
	}
	provider, err := g.providers.get(j.Model)
	if err != nil {
		return errResult(400, j.Model, err.Error())
	}
	ip, ok := provider.(ImageProvider)
	if !ok {
		return errResult(400, j.Model, fmt.Sprintf("provider %q does not support image generation (use model \"codex\")", j.Model))
	}
	aspect, err := normalizeAspect(j.Image.AspectRatio)
	if err != nil {
		return errResult(400, j.Model, err.Error())
	}
	quality, err := normalizeQuality(j.Image.Quality)
	if err != nil {
		return errResult(400, j.Model, err.Error())
	}
	modelName := j.ModelName
	if modelName == "" {
		modelName = g.cfg.Tuner.ModelName(j.PromptName)
	}
	spec := ImageSpec{
		System:      system,
		Prompt:      prompt,
		ModelName:   modelName,
		AspectRatio: aspect,
		Transparent: j.Image.Transparent,
		Quality:     quality,
	}
	r := resolved{modelName: modelName}

	t0 := time.Now()
	maxAttempts := 1 + g.cfg.Retries
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		ta := time.Now()
		img, err := g.runImageCLI(ctx, ip, spec)
		if err == nil {
			g.log.Info("image ok", "stage", labelOf(j), "model", orDefault(modelName), "ms", nowMS(ta),
				"attempt", attempt, "of", maxAttempts, "bytes", img.Bytes, "w", img.Width, "h", img.Height)
			g.observe(j, r, nowMS(t0), Event{Attempts: attempt, OK: true})
			return Result{OK: true, Status: 200, Model: j.Model, Text: img.Alt, Images: []Image{img}}
		}
		g.log.Error("image failed", "stage", labelOf(j), "model", orDefault(modelName),
			"ms", nowMS(ta), "attempt", attempt, "of", maxAttempts, "err", err.Error())
		if errors.Is(err, errCLIUsageLimit) {
			g.observe(j, r, nowMS(t0), Event{Attempts: attempt, OK: false})
			return errResult(429, j.Model, err.Error())
		}
		if errors.Is(err, errNoImage) || errors.Is(err, errCLITimeout) || ctx.Err() != nil || attempt == maxAttempts {
			g.observe(j, r, nowMS(t0), Event{Attempts: attempt, OK: false})
			return errResult(502, j.Model, err.Error())
		}
	}
	return errResult(502, j.Model, "no attempts") // unreachable: maxAttempts >= 1
}

// runImageCLI runs one image generation under the concurrency gate.
func (g *Gateway) runImageCLI(ctx context.Context, ip ImageProvider, spec ImageSpec) (Image, error) {
	inv, err := ip.ImageInvocation(spec)
	if err != nil {
		return Image{}, err
	}
	select {
	case g.sem <- struct{}{}:
	case <-ctx.Done():
		return Image{}, ctx.Err()
	}
	out, errb, runErr := g.execInvocation(ctx, inv)
	<-g.sem

	// Always collect: it also removes the files a failed or killed run left.
	img, collectErr := ip.CollectImage(out.String())
	var ee *exec.ExitError
	switch {
	case runErr != nil && !errors.As(runErr, &ee):
		return Image{}, runErr // timeout, cancellation, or spawn failure
	case collectErr == nil:
		return img, nil // an image exists even if the CLI exited non-zero
	case ee == nil:
		return Image{}, collectErr
	case errors.Is(collectErr, errNoImage):
		// The run failed without reporting why on stdout; stderr may say.
		if detail := errorLines(errb.String()); detail != "" {
			wrapped := fmt.Errorf("%s exited %d: %s", inv.Cmd, ee.ExitCode(), detail)
			if isUsageLimit(detail) {
				return Image{}, fmt.Errorf("%w: %w", errCLIUsageLimit, wrapped)
			}
			return Image{}, wrapped
		}
		// Not errNoImage-wrapped: a crashed CLI is worth a retry.
		return Image{}, fmt.Errorf("%s exited %d: %s", inv.Cmd, ee.ExitCode(), collectErr.Error())
	default:
		return Image{}, fmt.Errorf("%s exited %d: %w", inv.Cmd, ee.ExitCode(), collectErr)
	}
}
