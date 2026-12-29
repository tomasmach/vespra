package tools

import (
	"bytes"
	"cmp"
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
	ImagesPending   *atomic.Int32   // images of the channel being made or waiting
	LastImageDone   *chan struct{}  // closed when the channel's last requested image is finished; only for the goroutine that runs the turns
	Stopping        <-chan struct{} // once closed, waiting images are not made
	Ctx             context.Context
	APIKey          string
	Model           string
	EditModel       string
	SourceImageURLs []string
	RecentImages    map[int]string // data URLs of the recent channel images by the number in their label
	SafetyChecker   bool
	TimeoutSeconds  int
	Resolution      string
	BaseURL         string // for testing; overrides https://fal.run
	VisualStore     *memory.Store
	ServerID        string
	SourceChannelID string
	SourceMessageID string
}

// imageGenTool generates the images of one turn after those the channel already waits for.
type imageGenTool struct {
	deps        *ImageGenDeps
	imageCalled *bool // set when an image starts at once, not when it has to wait

	requested int
}

const (
	maxImagesPerTurn       = 3
	maxWaitingImages       = 5 // per channel, besides the one being made
	maxImageEditSourceURLs = 14
	maxGeneratedImageBytes = 20 << 20
)

func (t *imageGenTool) Name() string { return ToolNameImageGen }
func (t *imageGenTool) Description() string {
	return "Generate an image from a text prompt, or edit source images: attached to the message you answer or to the one it replies to, or recent ones by number. " +
		"Call it whenever someone asks you to draw, create, generate, visualize, show, edit, restyle, or change an image, and only then. " +
		"Never describe the generation in text instead of calling this. The image is posted by itself when done. " +
		"Send a short status message as inline text alongside the call, not via the reply tool. At most 3 images per turn, one call each."
}

func (t *imageGenTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"prompt": {"type": "string", "description": "In English: subject, scene, style, composition, light, mood."},
			"mode": {"type": "string", "enum": ["generate", "edit"], "description": "Default generate."},
			"aspect_ratio": {"type": "string", "enum": ["auto", "21:9", "16:9", "3:2", "4:3", "5:4", "1:1", "4:5", "3:4", "2:3", "9:16"], "description": "Default auto."},
			"image_numbers": {"type": "array", "items": {"type": "integer"}, "description": "Recent images to edit: 7 for (image 7)."},
			"reference_image_ids": {"type": "array", "items": {"type": "string"}, "description": "IDs from visual_memory_recall."}
		},
		"required": ["prompt"]
	}`)
}

func (t *imageGenTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Prompt       string   `json:"prompt"`
		Mode         string   `json:"mode"`
		AspectRatio  string   `json:"aspect_ratio"`
		ImageNumbers []int    `json:"image_numbers"`
		ReferenceIDs []string `json:"reference_image_ids"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if p.Prompt == "" {
		return "Error: prompt is required", nil
	}
	aspectRatio := cmp.Or(p.AspectRatio, "auto")
	mode := cmp.Or(p.Mode, "generate")
	if mode != "generate" && mode != "edit" {
		return "Error: mode must be either generate or edit", nil
	}
	sourceImageURLs := t.deps.SourceImageURLs
	if len(p.ImageNumbers) > 0 {
		recentURLs, err := numberedImages(t.deps.RecentImages, p.ImageNumbers)
		if err != nil {
			return "", err
		}
		sourceImageURLs = append(recentURLs, sourceImageURLs...)
		mode = "edit"
	}
	if len(p.ReferenceIDs) > 0 {
		referenceURLs, err := t.referenceImageDataURLs(ctx, p.ReferenceIDs)
		if err != nil {
			return fmt.Sprintf("Failed to load remembered image reference: %s", err), nil
		}
		sourceImageURLs = append(referenceURLs, sourceImageURLs...)
		mode = "edit"
	}
	if len(sourceImageURLs) > maxImageEditSourceURLs {
		sourceImageURLs = sourceImageURLs[:maxImageEditSourceURLs]
	}
	if mode == "edit" && len(sourceImageURLs) == 0 {
		return "Image editing requires an attached or replied-to image, or image_numbers.", nil
	}

	if t.requested == maxImagesPerTurn {
		return fmt.Sprintf("Not started: at most %d images per turn.", maxImagesPerTurn), nil
	}
	pending := t.deps.ImagesPending.Load()
	if pending > maxWaitingImages {
		return fmt.Sprintf("Not started: %d images are already waiting in this channel, the most allowed. It has to be asked for again later.", maxWaitingImages), nil
	}
	mustWait := pending > 0
	t.start(mustWait, func() { t.runGenerate(p.Prompt, aspectRatio, mode, sourceImageURLs) })
	if mustWait {
		// imageCalled stays as it is: it ends the turn, and the model has to say that the image waits.
		return "Queued, not started yet: other images of this channel are made first. This one, or an error message, then appears in the channel by itself. Say that it waits its turn, and do not call this again for it.", nil
	}
	*t.imageCalled = true
	return "Started. The image, or an error message, appears in the channel later.", nil
}

// start runs generate in the background, with mustWait once the image requested before it is finished.
func (t *imageGenTool) start(mustWait bool, generate func()) {
	previous, done := *t.deps.LastImageDone, make(chan struct{})
	*t.deps.LastImageDone = done
	t.requested++
	t.deps.ImagesPending.Add(1)
	t.deps.ImageWg.Add(1)
	go func() {
		defer t.deps.ImageWg.Done()
		defer t.deps.ImagesPending.Add(-1)
		defer close(done)
		if mustWait {
			select {
			case <-previous:
			case <-t.deps.Stopping: // the bot may exit before the image being made is finished
			}
			select {
			case <-t.deps.Stopping:
				t.notify("Failed to generate image: the bot is restarting.")
				return
			default:
			}
		}
		generate()
	}()
}

// numberedImages returns the images whose labels have the given numbers.
func numberedImages(images map[int]string, numbers []int) ([]string, error) {
	urls := make([]string, 0, len(numbers))
	for _, number := range numbers {
		url, ok := images[number]
		if !ok {
			return nil, fmt.Errorf("no recent image has number %d now; use a number from the image labels, or none for an attached or replied-to image", number)
		}
		urls = append(urls, url)
	}
	return urls, nil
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
		urls = append(urls, fmt.Sprintf("data:%s;base64,%s", row.ContentType, base64.StdEncoding.EncodeToString(data)))
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("no reference IDs provided")
	}
	return urls, nil
}

type falRequest struct {
	Prompt           string   `json:"prompt"`
	NumImages        int      `json:"num_images"`
	AspectRatio      string   `json:"aspect_ratio"`
	OutputFormat     string   `json:"output_format"`
	SafetyTolerance  string   `json:"safety_tolerance,omitempty"`
	ImageURLs        []string `json:"image_urls,omitempty"`
	Resolution       string   `json:"resolution"`
	LimitGenerations bool     `json:"limit_generations"`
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

var (
	errFalResponseDecode = errors.New("could not parse response")
	errImageRead         = errors.New("could not read image")
	errImageTooLarge     = errors.New("image is too large")
)

func (t *imageGenTool) runGenerate(prompt, aspectRatio, mode string, sourceImageURLs []string) {
	model := t.deps.Model
	if mode == "edit" {
		model = t.deps.EditModel
	}
	slog.Debug("image gen goroutine started", "prompt", prompt, "model", model, "mode", mode, "timeout", t.deps.TimeoutSeconds)

	ctx, cancel := context.WithTimeout(t.deps.Ctx, time.Duration(t.deps.TimeoutSeconds)*time.Second)
	defer cancel()

	reqBody := falRequest{
		Prompt:           prompt,
		NumImages:        1,
		AspectRatio:      aspectRatio,
		OutputFormat:     "png",
		Resolution:       t.deps.Resolution,
		LimitGenerations: true,
	}
	if mode == "edit" {
		reqBody.ImageURLs = sourceImageURLs
	}
	reqBody.SafetyTolerance = "6" // the loosest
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
		message := "Failed to generate image: the request to the image generator failed."
		if errors.Is(err, context.DeadlineExceeded) {
			message = "Failed to generate image: the image generator took too long."
		}
		if errors.As(err, &httpErr) {
			message = fmt.Sprintf("Failed to generate image (HTTP %d).", httpErr.status)
			if httpErr.promptRefused() {
				message = "Failed to generate image: the image generator refused this prompt."
			}
		}
		if errors.Is(err, errFalResponseDecode) {
			message = "Failed to generate image: could not parse response."
		}
		t.notify(message)
		return
	}

	slog.Debug("image gen fal response", "images", len(falResp.Images), "nsfw", falResp.HasNSFWConcepts, "safety_checker", t.deps.SafetyChecker)

	// Nano Banana does not report has_nsfw_concepts; it filters by safety_tolerance itself.
	if t.deps.SafetyChecker && len(falResp.HasNSFWConcepts) > 0 && falResp.HasNSFWConcepts[0] {
		slog.Warn("image gen NSFW content blocked", "prompt", prompt)
		t.notify("The generated image was flagged as inappropriate and was not sent.")
		return
	}

	if len(falResp.Images) == 0 || falResp.Images[0].URL == "" {
		slog.Error("image gen returned no images", "prompt", prompt)
		t.notify("Failed to generate image: no image was returned.")
		return
	}

	// Download the image immediately (fal.ai URLs expire).
	imgData, err := downloadImage(ctx, falResp.Images[0].URL)
	if err != nil {
		slog.Error("image download failed", "error", err)
		message := "Failed to download generated image."
		if errors.Is(err, errImageRead) {
			message = "Failed to read generated image."
		}
		if errors.Is(err, errImageTooLarge) {
			message = "The generated image is larger than 20 MB and was not sent."
		}
		t.notify(message)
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
		t.notify("Failed to send the generated image.")
	} else {
		slog.Info("image gen completed successfully", "prompt", prompt, "size", len(imgData))
	}
}

func (t *imageGenTool) notify(message string) {
	if err := t.deps.SendText(message); err != nil {
		slog.Warn("image gen notify failed", "error", err)
	}
}

func downloadImage(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxGeneratedImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errImageRead, err)
	}
	if len(data) > maxGeneratedImageBytes {
		return nil, errImageTooLarge
	}
	return data, nil
}

func (t *imageGenTool) requestImage(ctx context.Context, model string, body any) (falResponse, error) {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return falResponse{}, err
	}
	url := fmt.Sprintf("%s/%s", cmp.Or(t.deps.BaseURL, "https://fal.run"), model)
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
