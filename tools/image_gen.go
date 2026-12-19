package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tomasmach/vespra/memory"
)

// SendImageFunc sends an image file attachment to the Discord channel.
type SendImageFunc func(filename string, data io.Reader, caption string) error

// ImageGenDeps groups dependencies for the async image generation tool.
// Pass nil to NewDefaultRegistry to omit image generation from the registry.
type ImageGenDeps struct {
	SendImage       SendImageFunc
	SendText        SendFunc
	ImageWg         *sync.WaitGroup
	ImageRunning    *atomic.Bool
	Ctx             context.Context
	APIKey          string
	Model           string
	EditModel       string
	SourceImageURLs []string
	SafetyChecker   bool
	TimeoutSeconds  int
	Resolution      string
	BaseURL         string // for testing; overrides https://fal.run
	VisualStore     *memory.Store
	ServerID        string
	SourceChannelID string
	SourceMessageID string
}

type imageGenTool struct {
	deps        *ImageGenDeps
	imageCalled *bool
}

const maxImageEditSourceURLs = 14

func (t *imageGenTool) Name() string { return ToolNameImageGen }
func (t *imageGenTool) Description() string {
	return "Generate an image from a text prompt, or edit attached/replied-to source images. " +
		"Call it whenever the user asks you to draw, create, generate, visualize, show, edit, restyle, or change an image. " +
		"Never describe the generation in text instead of calling this. " +
		"Send a short status message as inline text alongside the call, not via the reply tool."
}

// Parameters intentionally omits the deprecated image_size field: Call still
// accepts it for backwards compatibility, but advertising it to the model only
// costs prompt tokens.
func (t *imageGenTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"prompt": {"type": "string", "description": "A detailed English prompt describing the image."},
			"mode": {"type": "string", "description": "generate, or edit when modifying attached/replied-to source images."},
			"aspect_ratio": {"type": "string", "description": "One of: auto, 21:9, 16:9, 3:2, 4:3, 5:4, 1:1, 4:5, 3:4, 2:3, 9:16. Default auto."},
			"reference_image_ids": {"type": "array", "items": {"type": "string"}, "description": "IDs from visual_memory_recall to use as source images."}
		},
		"required": ["prompt"]
	}`)
}

func (t *imageGenTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Prompt       string   `json:"prompt"`
		Mode         string   `json:"mode"`
		AspectRatio  string   `json:"aspect_ratio"`
		ImageSize    string   `json:"image_size"`
		ReferenceIDs []string `json:"reference_image_ids"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if p.Prompt == "" {
		return "Error: prompt is required", nil
	}
	aspectRatio := p.AspectRatio
	if aspectRatio == "" {
		aspectRatio = legacyImageSizeToAspectRatio(p.ImageSize)
	}
	if aspectRatio == "" {
		aspectRatio = "auto"
	}
	mode := p.Mode
	if mode == "" {
		mode = "generate"
	}
	if mode != "generate" && mode != "edit" {
		return "Error: mode must be either generate or edit", nil
	}
	sourceImageURLs := t.deps.SourceImageURLs
	if len(p.ReferenceIDs) > 0 {
		if t.deps.VisualStore == nil || t.deps.ServerID == "" {
			return "Remembered image references are not available.", nil
		}
		referenceURLs, err := t.referenceImageDataURLs(ctx, p.ReferenceIDs)
		if err != nil {
			return fmt.Sprintf("Failed to load remembered image reference: %s", err), nil
		}
		sourceImageURLs = append(referenceURLs, sourceImageURLs...)
		if mode == "generate" {
			mode = "edit"
		}
	}
	if len(sourceImageURLs) > maxImageEditSourceURLs {
		sourceImageURLs = sourceImageURLs[:maxImageEditSourceURLs]
	}
	if mode == "edit" && len(sourceImageURLs) == 0 {
		return "Image editing requires an attached or replied-to image.", nil
	}

	if !t.deps.ImageRunning.CompareAndSwap(false, true) {
		return "An image generation is already running, please wait.", nil
	}
	*t.imageCalled = true

	t.deps.ImageWg.Add(1)
	go t.runGenerate(p.Prompt, aspectRatio, mode, sourceImageURLs)
	return fmt.Sprintf("Image generation started for prompt: %q — the image will be sent shortly.", p.Prompt), nil
}

func (t *imageGenTool) referenceImageDataURLs(ctx context.Context, ids []string) ([]string, error) {
	urls := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		row, err := t.deps.VisualStore.GetVisual(ctx, t.deps.ServerID, id)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(row.FilePath)
		if err != nil {
			return nil, fmt.Errorf("read visual memory %s: %w", id, err)
		}
		urls = append(urls, dataURL(row.ContentType, data))
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("no reference IDs provided")
	}
	return urls, nil
}

func dataURL(contentType string, data []byte) string {
	if contentType == "" {
		contentType = "image/jpeg"
	}
	return fmt.Sprintf("data:%s;base64,%s", contentType, base64.StdEncoding.EncodeToString(data))
}

func legacyImageSizeToAspectRatio(imageSize string) string {
	switch imageSize {
	case "square_hd", "square":
		return "1:1"
	case "portrait_4_3":
		return "3:4"
	case "portrait_16_9":
		return "9:16"
	case "landscape_4_3":
		return "4:3"
	case "landscape_16_9":
		return "16:9"
	default:
		return imageSize
	}
}

type falRequest struct {
	Prompt             string   `json:"prompt"`
	NumImages          int      `json:"num_images"`
	AspectRatio        string   `json:"aspect_ratio"`
	OutputFormat       string   `json:"output_format"`
	SafetyTolerance    string   `json:"safety_tolerance,omitempty"`
	ImageURLs          []string `json:"image_urls,omitempty"`
	Resolution         string   `json:"resolution"`
	LimitGenerations   bool     `json:"limit_generations"`
	EnableWebSearch    bool     `json:"enable_web_search,omitempty"`
	EnableGoogleSearch bool     `json:"enable_google_search,omitempty"`
}

type falResponse struct {
	Images []struct {
		URL         string `json:"url"`
		ContentType string `json:"content_type"`
	} `json:"images"`
	HasNSFWConcepts []bool `json:"has_nsfw_concepts"`
}

// Google's Nano Banana models refuse prompts about copyrighted franchises
// such as Star Wars, even at the lowest safety tolerance; Seedream draws them.
const (
	contentPolicyFallbackModel     = "fal-ai/bytedance/seedream/v4.5/text-to-image"
	contentPolicyFallbackEditModel = "fal-ai/bytedance/seedream/v4.5/edit"
)

type seedreamRequest struct {
	Prompt              string   `json:"prompt"`
	NumImages           int      `json:"num_images"`
	ImageSize           any      `json:"image_size"`
	ImageURLs           []string `json:"image_urls,omitempty"`
	EnableSafetyChecker bool     `json:"enable_safety_checker"`
}

type falHTTPError struct {
	status int
	body   string
}

func (e *falHTTPError) Error() string {
	return fmt.Sprintf("fal API returned HTTP %d: %s", e.status, e.body)
}

// Nano Banana reports a prompt it will not draw either as content_policy_violation
// or as no_media_generated.
func (e *falHTTPError) promptRefused() bool {
	return e.status == http.StatusUnprocessableEntity &&
		(strings.Contains(e.body, "content_policy_violation") || strings.Contains(e.body, "no_media_generated"))
}

var errFalResponseDecode = errors.New("could not parse response")

func (t *imageGenTool) runGenerate(prompt, aspectRatio, mode string, sourceImageURLs []string) {
	defer t.deps.ImageWg.Done()
	defer t.deps.ImageRunning.Store(false)

	model := t.deps.Model
	if mode == "edit" && t.deps.EditModel != "" {
		model = t.deps.EditModel
	}
	slog.Debug("image gen goroutine started", "prompt", prompt, "model", model, "mode", mode, "timeout", t.deps.TimeoutSeconds)

	ctx, cancel := context.WithTimeout(t.deps.Ctx, time.Duration(t.deps.TimeoutSeconds)*time.Second)
	defer cancel()

	resolution := t.deps.Resolution
	if resolution == "" {
		resolution = "1K"
	}
	reqBody := falRequest{
		Prompt:           prompt,
		NumImages:        1,
		AspectRatio:      aspectRatio,
		OutputFormat:     "png",
		Resolution:       resolution,
		LimitGenerations: true,
	}
	if mode == "edit" {
		reqBody.ImageURLs = sourceImageURLs
	}
	if t.deps.SafetyChecker {
		reqBody.SafetyTolerance = "4"
	}

	falResp, err := t.requestImage(ctx, model, reqBody)
	var httpErr *falHTTPError
	if errors.As(err, &httpErr) && httpErr.promptRefused() && !t.deps.SafetyChecker {
		fallback := seedreamRequest{
			Prompt:    prompt,
			NumImages: 1,
			ImageSize: seedreamImageSize(aspectRatio),
		}
		fallbackModel := contentPolicyFallbackModel
		if mode == "edit" {
			fallbackModel = contentPolicyFallbackEditModel
			fallback.ImageURLs = sourceImageURLs
		}
		slog.Info("image gen prompt refused, retrying with fallback model", "model", model, "fallback_model", fallbackModel, "prompt", prompt)
		falResp, err = t.requestImage(ctx, fallbackModel, fallback)
	}
	if err != nil {
		slog.Error("image gen failed", "error", err, "prompt", prompt)
		message := fmt.Sprintf("Failed to generate image: %s", err)
		if errors.As(err, &httpErr) {
			message = fmt.Sprintf("Failed to generate image (HTTP %d).", httpErr.status)
			if httpErr.promptRefused() {
				message = "Failed to generate image: the image generator refused this prompt."
			}
		}
		if errors.Is(err, errFalResponseDecode) {
			message = "Failed to generate image: could not parse response."
		}
		if err := t.deps.SendText(message); err != nil {
			slog.Warn("image gen notify failed", "error", err)
		}
		return
	}

	slog.Debug("image gen fal response", "images", len(falResp.Images), "nsfw", falResp.HasNSFWConcepts, "safety_checker", t.deps.SafetyChecker)

	if t.deps.SafetyChecker && (mode != "edit" || len(falResp.HasNSFWConcepts) > 0) {
		if len(falResp.HasNSFWConcepts) == 0 {
			slog.Warn("image gen safety check: has_nsfw_concepts absent, blocking image", "prompt", prompt)
			if err := t.deps.SendText("The generated image could not be safety-checked and was not sent."); err != nil {
				slog.Warn("image gen notify failed", "error", err)
			}
			return
		}
		if falResp.HasNSFWConcepts[0] {
			slog.Warn("image gen NSFW content blocked", "prompt", prompt)
			if err := t.deps.SendText("The generated image was flagged as inappropriate and was not sent."); err != nil {
				slog.Warn("image gen notify failed", "error", err)
			}
			return
		}
	}

	if len(falResp.Images) == 0 || falResp.Images[0].URL == "" {
		slog.Error("image gen returned no images", "prompt", prompt)
		if err := t.deps.SendText("Failed to generate image: no image was returned."); err != nil {
			slog.Warn("image gen notify failed", "error", err)
		}
		return
	}

	// Download the image immediately (fal.ai URLs expire).
	imgReq, err := http.NewRequestWithContext(ctx, http.MethodGet, falResp.Images[0].URL, nil)
	if err != nil {
		slog.Error("image download request error", "error", err)
		if err := t.deps.SendText("Failed to download generated image."); err != nil {
			slog.Warn("image gen notify failed", "error", err)
		}
		return
	}
	imgResp, err := http.DefaultClient.Do(imgReq)
	if err != nil {
		slog.Error("image download failed", "error", err)
		if err := t.deps.SendText("Failed to download generated image."); err != nil {
			slog.Warn("image gen notify failed", "error", err)
		}
		return
	}
	defer imgResp.Body.Close()

	if imgResp.StatusCode != http.StatusOK {
		slog.Error("image download HTTP error", "status", imgResp.StatusCode)
		if err := t.deps.SendText("Failed to download generated image."); err != nil {
			slog.Warn("image gen notify failed", "error", err)
		}
		return
	}

	imgData, err := io.ReadAll(io.LimitReader(imgResp.Body, 20*1024*1024)) // 20 MB max
	if err != nil {
		slog.Error("image read error", "error", err)
		if err := t.deps.SendText("Failed to read generated image."); err != nil {
			slog.Warn("image gen notify failed", "error", err)
		}
		return
	}

	filename := "generated.png"
	if falResp.Images[0].ContentType == "image/jpeg" {
		filename = "generated.jpg"
	}
	if !t.deps.SafetyChecker && len(falResp.HasNSFWConcepts) > 0 && falResp.HasNSFWConcepts[0] {
		filename = "SPOILER_" + filename
	}
	slog.Debug("image gen sending to Discord", "filename", filename, "size", len(imgData))
	if err := t.deps.SendImage(filename, bytes.NewReader(imgData), ""); err != nil {
		slog.Error("image send to Discord failed", "error", err)
		if err := t.deps.SendText("Failed to send the generated image."); err != nil {
			slog.Warn("image gen notify failed", "error", err)
		}
	} else {
		slog.Info("image gen completed successfully", "prompt", prompt, "size", len(imgData))
	}
}

func (t *imageGenTool) requestImage(ctx context.Context, model string, body any) (falResponse, error) {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return falResponse{}, err
	}
	baseURL := t.deps.BaseURL
	if baseURL == "" {
		baseURL = "https://fal.run"
	}
	url := fmt.Sprintf("%s/%s", baseURL, model)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return falResponse{}, err
	}
	req.Header.Set("Authorization", "Key "+t.deps.APIKey)
	req.Header.Set("Content-Type", "application/json")

	slog.Debug("image gen calling fal API", "url", url)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return falResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return falResponse{}, &falHTTPError{status: resp.StatusCode, body: string(respBody)}
	}
	var falResp falResponse
	if err := json.NewDecoder(resp.Body).Decode(&falResp); err != nil {
		return falResponse{}, fmt.Errorf("%w: %w", errFalResponseDecode, err)
	}
	return falResp, nil
}

func seedreamImageSize(aspectRatio string) any {
	var w, h float64
	if _, err := fmt.Sscanf(aspectRatio, "%g:%g", &w, &h); err != nil || w <= 0 || h <= 0 {
		return "auto_2K"
	}
	const pixels = 2048 * 2048
	width := math.Sqrt(pixels * w / h)
	return map[string]int{"width": int(width), "height": int(pixels / width)}
}
