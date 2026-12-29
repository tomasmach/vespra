package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/tools"
)

func newToolTestStore(t *testing.T) *memory.Store {
	t.Helper()
	embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"embedding":[0.1,0.2,0.3,0.4]}]}`)
	}))
	t.Cleanup(embSrv.Close)

	cfg := &config.Config{
		LLM: config.LLMConfig{
			ExplabsKey:            "test",
			EmbeddingModel:        "test-embed",
			RequestTimeoutSeconds: 5,
			BaseURL:               embSrv.URL,
		},
		Memory: config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")},
	}
	store, err := memory.New(&cfg.Memory, llm.New(config.NewStoreFromConfig(cfg)))
	if err != nil {
		t.Fatalf("memory.New() error: %v", err)
	}
	return store
}

type sentToDiscord struct {
	filename string
	image    string
	texts    []string
}

// newImageGenDeps returns deps whose fal API is handled by fal, and what the tool sent.
func newImageGenDeps(t *testing.T, fal http.HandlerFunc) (*tools.ImageGenDeps, *sentToDiscord) {
	t.Helper()
	falServer := httptest.NewServer(fal)
	t.Cleanup(falServer.Close)
	sent := &sentToDiscord{}
	return &tools.ImageGenDeps{
		SendImage: func(filename string, data io.Reader, caption string) error {
			sent.filename = filename
			image, err := io.ReadAll(data)
			sent.image = string(image)
			return err
		},
		SendText: func(content string) error {
			sent.texts = append(sent.texts, content)
			return nil
		},
		ImageWg:        &sync.WaitGroup{},
		ImagesPending:  &atomic.Int32{},
		LastImageDone:  new(chan struct{}),
		Ctx:            context.Background(),
		APIKey:         "test-key",
		Model:          "text-model",
		EditModel:      "fal-ai/nano-banana-2/edit",
		SafetyChecker:  true,
		TimeoutSeconds: 5,
		Resolution:     "2K",
		BaseURL:        falServer.URL,
	}, sent
}

// dispatchImageTool calls the named tool and waits for a generation it started.
func dispatchImageTool(t *testing.T, deps *tools.ImageGenDeps, name, args string) (string, *tools.Registry) {
	t.Helper()
	noop := func(string) error { return nil }
	r := tools.NewDefaultRegistry(deps.VisualStore, deps.ServerID, 0, 0, noop, noop, nil, deps, 2)
	if r.ImageGenCalled {
		t.Fatal("ImageGenCalled should be false before any tool call")
	}
	result, err := r.Dispatch(context.Background(), name, json.RawMessage(args))
	if err != nil {
		t.Fatalf("Dispatch() error: %v", err)
	}
	deps.ImageWg.Wait()
	return result, r
}

type falCall struct {
	path string
	body map[string]any
}

// falAnswering records the request in call and answers with response, where
// IMAGE_URL stands for the address of a JPEG holding image.
func falAnswering(t *testing.T, call *falCall, image, response string) http.HandlerFunc {
	t.Helper()
	imgServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		fmt.Fprint(w, image)
	}))
	t.Cleanup(imgServer.Close)
	return func(w http.ResponseWriter, r *http.Request) {
		call.path = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&call.body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, strings.ReplaceAll(response, "IMAGE_URL", imgServer.URL+"/image.jpg"))
	}
}

func TestImageGenCalledFlagSetOnSuccessfulCAS(t *testing.T) {
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deps, _ := newImageGenDeps(t, http.NotFound)
	deps.Ctx = cancelledCtx
	result, r := dispatchImageTool(t, deps, "generate_image", `{"prompt":"test prompt"}`)

	if !strings.HasPrefix(result, "Started") {
		t.Errorf("unexpected result: %q", result)
	}
	if !r.ImageGenCalled {
		t.Error("ImageGenCalled should be true after successful call")
	}
}

func TestImageGenDefinitionAdvertisesReferenceImageIDs(t *testing.T) {
	deps, _ := newImageGenDeps(t, http.NotFound)
	noop := func(string) error { return nil }
	var schema struct {
		Properties map[string]struct {
			Type  string
			Items struct{ Type string }
		}
	}
	for _, def := range tools.NewDefaultRegistry(nil, "", 0, 0, noop, noop, nil, deps, 2).Definitions() {
		if def.Function.Name == "generate_image" {
			if err := json.Unmarshal(def.Function.Parameters, &schema); err != nil {
				t.Fatalf("unmarshal generate_image parameters: %v", err)
			}
		}
	}
	if got := schema.Properties["reference_image_ids"]; got.Type != "array" || got.Items.Type != "string" {
		t.Errorf("reference_image_ids = %+v, want an array of strings", got)
	}
}

func TestImageGenRejectedCallStartsNothing(t *testing.T) {
	for name, tt := range map[string]struct {
		pending int32
		args    string
		want    string
	}{
		"five images wait":          {6, `{"prompt":"test"}`, "5 images are already waiting"},
		"empty prompt":              {0, `{"prompt":""}`, "prompt is required"},
		"edit without source image": {0, `{"prompt":"make it cinematic","mode":"edit"}`, "requires an attached or replied-to image"},
	} {
		t.Run(name, func(t *testing.T) {
			deps, _ := newImageGenDeps(t, http.NotFound)
			deps.ImagesPending.Store(tt.pending)
			result, r := dispatchImageTool(t, deps, "generate_image", tt.args)

			if !strings.Contains(result, tt.want) {
				t.Errorf("result = %q, want it to contain %q", result, tt.want)
			}
			if r.ImageGenCalled {
				t.Error("ImageGenCalled should be false when no generation starts")
			}
			if got := deps.ImagesPending.Load(); got != tt.pending {
				t.Errorf("ImagesPending = %d, want %d as before", got, tt.pending)
			}
		})
	}
}

func TestImageGenNSFWBlocked(t *testing.T) {
	deps, sent := newImageGenDeps(t, falAnswering(t, &falCall{}, "jpeg", `{"images":[{"url":"IMAGE_URL"}],"has_nsfw_concepts":[true]}`))
	dispatchImageTool(t, deps, "generate_image", `{"prompt":"test"}`)

	if len(sent.texts) != 1 || !strings.Contains(sent.texts[0], "inappropriate") {
		t.Errorf("expected NSFW block message, got %q", sent.texts)
	}
	if sent.filename != "" {
		t.Error("SendImage should NOT be called when NSFW is flagged")
	}
}

// Nano Banana sends no has_nsfw_concepts, so a missing one must not cost the image.
func TestImageGenSendsImageFalDoesNotFlag(t *testing.T) {
	for _, tt := range []struct {
		safetyChecker bool
		wantTolerance string
	}{{true, "4"}, {false, "6"}} {
		var call falCall
		deps, sent := newImageGenDeps(t, falAnswering(t, &call, "jpeg", `{"images":[{"url":"IMAGE_URL"}]}`))
		deps.SafetyChecker = tt.safetyChecker
		dispatchImageTool(t, deps, "generate_image", `{"prompt":"test"}`)

		if sent.filename != "generated.png" || len(sent.texts) != 0 {
			t.Errorf("safety checker %v: sent file %q and texts %q, want the image only", tt.safetyChecker, sent.filename, sent.texts)
		}
		if got := call.body["safety_tolerance"]; got != tt.wantTolerance {
			t.Errorf("safety checker %v: safety_tolerance = %v, want %s", tt.safetyChecker, got, tt.wantTolerance)
		}
	}
}

func TestImageGenMakesThreeImagesOfOneTurnInOrder(t *testing.T) {
	var running, overlaps atomic.Int32
	var prompts []string
	deps, _ := newImageGenDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if running.Add(1) > 1 {
			overlaps.Add(1)
		}
		defer running.Add(-1)
		var body struct{ Prompt string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		prompts = append(prompts, body.Prompt)
		time.Sleep(20 * time.Millisecond)
		http.Error(w, "{}", http.StatusInternalServerError)
	})
	noop := func(string) error { return nil }
	r := tools.NewDefaultRegistry(nil, "", 0, 0, noop, noop, nil, deps, 2)
	var results []string
	for i := range 4 {
		result, err := r.Dispatch(context.Background(), "generate_image", json.RawMessage(fmt.Sprintf(`{"prompt":"image %d"}`, i+1)))
		if err != nil {
			t.Fatal(err)
		}
		results = append(results, result)
	}
	if deps.ImagesPending.Load() == 0 {
		t.Error("ImagesPending = 0 while images are waiting")
	}
	deps.ImageWg.Wait()

	if want := []string{"image 1", "image 2", "image 3"}; !slices.Equal(prompts, want) || overlaps.Load() != 0 {
		t.Errorf("fal got %q with %d overlaps, want %q one after another", prompts, overlaps.Load(), want)
	}
	if !strings.Contains(results[3], "at most 3 images") {
		t.Errorf("fourth call returned %q, want a refusal", results[3])
	}
	if got := deps.ImagesPending.Load(); got != 0 {
		t.Errorf("ImagesPending = %d after the last image, want 0", got)
	}
}

func TestImageGenMakesNoWaitingImageOnceTheAgentStops(t *testing.T) {
	stopping, told := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	deps, sent := newImageGenDeps(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		<-told // the image being made outlasts the stop
		http.Error(w, "{}", http.StatusInternalServerError)
	})
	deps.Stopping = stopping
	sendText := deps.SendText
	deps.SendText = func(text string) error {
		defer func() {
			if strings.Contains(text, "restarting") {
				close(told)
			}
		}()
		return sendText(text)
	}
	noop := func(string) error { return nil }
	for range 2 {
		turn := tools.NewDefaultRegistry(nil, "", 0, 0, noop, noop, nil, deps, 2)
		if _, err := turn.Dispatch(context.Background(), "generate_image", json.RawMessage(`{"prompt":"test"}`)); err != nil {
			t.Fatal(err)
		}
	}
	close(stopping)
	deps.ImageWg.Wait()

	if want := []string{"Failed to generate image: the bot is restarting.", "Failed to generate image (HTTP 500)."}; requests.Load() != 1 || !slices.Equal(sent.texts, want) {
		t.Errorf("%d images requested and texts %q, want 1 and %q", requests.Load(), sent.texts, want)
	}
}

func TestImageGenEditsNumberedImageWithTheAttachedOne(t *testing.T) {
	var call falCall
	deps, _ := newImageGenDeps(t, falAnswering(t, &call, "edited", `{"images":[{"url":"IMAGE_URL"}]}`))
	deps.SourceImageURLs = []string{"data:image/png;base64,attached"}
	deps.RecentImages = map[int]string{7: "data:image/png;base64,recent"}
	dispatchImageTool(t, deps, "generate_image", `{"prompt":"put them together","image_numbers":[7]}`)

	if call.path != "/fal-ai/nano-banana-2/edit" {
		t.Errorf("path = %q, want the edit endpoint", call.path)
	}
	if got, want := fmt.Sprint(call.body["image_urls"]), "[data:image/png;base64,recent data:image/png;base64,attached]"; got != want {
		t.Errorf("image_urls = %s, want %s", got, want)
	}
}

func TestImageGenHTTPError(t *testing.T) {
	deps, sent := newImageGenDeps(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
	})
	dispatchImageTool(t, deps, "generate_image", `{"prompt":"test"}`)

	if len(sent.texts) != 1 || !strings.Contains(sent.texts[0], "Failed") {
		t.Errorf("expected error message containing 'Failed', got %q", sent.texts)
	}
}

func TestImageGenNetworkErrorHidesProviderAddress(t *testing.T) {
	deps, sent := newImageGenDeps(t, http.NotFound)
	deps.BaseURL = "http://127.0.0.1:1"
	dispatchImageTool(t, deps, "generate_image", `{"prompt":"test"}`)

	if len(sent.texts) != 1 || !strings.Contains(sent.texts[0], "Failed to generate image") || strings.Contains(sent.texts[0], "127.0.0.1") {
		t.Errorf("expected a failure message without the provider address, got %q", sent.texts)
	}
}

func TestImageGenOversizedImageIsNotSentCut(t *testing.T) {
	oversized := strings.Repeat("x", 20<<20+1)
	deps, sent := newImageGenDeps(t, falAnswering(t, &falCall{}, oversized, `{"images":[{"url":"IMAGE_URL"}],"has_nsfw_concepts":[false]}`))
	dispatchImageTool(t, deps, "generate_image", `{"prompt":"test"}`)

	if sent.filename != "" {
		t.Errorf("sent %d bytes of a %d byte image", len(sent.image), len(oversized))
	}
	if len(sent.texts) != 1 || !strings.Contains(sent.texts[0], "larger than 20 MB") {
		t.Errorf("expected a message about the size, got %q", sent.texts)
	}
}

func TestImageGenFilenameWithSafetyCheckerOff(t *testing.T) {
	for name, tt := range map[string]struct{ response, want string }{
		"flagged":                  {`{"images":[{"url":"IMAGE_URL"}],"has_nsfw_concepts":[true]}`, "SPOILER_generated.png"},
		"not flagged":              {`{"images":[{"url":"IMAGE_URL"}],"has_nsfw_concepts":[false]}`, "generated.png"},
		"has_nsfw_concepts absent": {`{"images":[{"url":"IMAGE_URL"}]}`, "generated.png"},
	} {
		t.Run(name, func(t *testing.T) {
			deps, sent := newImageGenDeps(t, falAnswering(t, &falCall{}, "jpeg", tt.response))
			deps.SafetyChecker = false
			dispatchImageTool(t, deps, "generate_image", `{"prompt":"test"}`)

			if sent.filename != tt.want {
				t.Errorf("filename = %q, want %q", sent.filename, tt.want)
			}
		})
	}
}

func TestImageGenSuccess(t *testing.T) {
	var call falCall
	deps, sent := newImageGenDeps(t, falAnswering(t, &call, "sunset", `{"images":[{"url":"IMAGE_URL"}],"has_nsfw_concepts":[false]}`))
	dispatchImageTool(t, deps, "generate_image", `{"prompt":"a sunset"}`)

	if sent.filename != "generated.png" {
		t.Errorf("expected filename 'generated.png', got %q", sent.filename)
	}
	for field, want := range map[string]string{"aspect_ratio": "auto", "resolution": "2K", "output_format": "png"} {
		if call.body[field] != want {
			t.Errorf("%s = %#v, want %q", field, call.body[field], want)
		}
	}
	if sent.image != "sunset" {
		t.Errorf("image data = %q", sent.image)
	}
}

func TestImageGenOmittedModeWithSourceImagesDefaultsToGenerate(t *testing.T) {
	var call falCall
	deps, sent := newImageGenDeps(t, falAnswering(t, &call, "landscape", `{"images":[{"url":"IMAGE_URL"}],"has_nsfw_concepts":[false]}`))
	deps.SourceImageURLs = []string{"data:image/png;base64,abc123"}
	dispatchImageTool(t, deps, "generate_image", `{"prompt":"a fresh landscape"}`)

	if call.path != "/text-model" {
		t.Errorf("expected generate endpoint path, got %q", call.path)
	}
	if _, ok := call.body["image_urls"]; ok {
		t.Errorf("did not expect source image URLs for omitted mode generation: %#v", call.body["image_urls"])
	}
	if sent.image != "landscape" {
		t.Errorf("image data = %q", sent.image)
	}
}

func TestImageGenEditModeUsesEditModelAndSourceImages(t *testing.T) {
	var call falCall
	deps, sent := newImageGenDeps(t, falAnswering(t, &call, "edited", `{"images":[{"url":"IMAGE_URL"}],"description":""}`))
	deps.SourceImageURLs = []string{"data:image/png;base64,abc123"}
	dispatchImageTool(t, deps, "generate_image", `{"prompt":"make it cinematic","mode":"edit","aspect_ratio":"1:1"}`)

	if call.path != "/fal-ai/nano-banana-2/edit" {
		t.Errorf("expected edit endpoint path, got %q", call.path)
	}
	imageURLs, ok := call.body["image_urls"].([]any)
	if !ok || len(imageURLs) != 1 || imageURLs[0] != "data:image/png;base64,abc123" {
		t.Errorf("unexpected image_urls payload: %#v", call.body["image_urls"])
	}
	if call.body["prompt"] != "make it cinematic" {
		t.Errorf("expected prompt in request body, got %#v", call.body["prompt"])
	}
	if sent.image != "edited" {
		t.Errorf("image data = %q", sent.image)
	}
}

func saveAliceReference(t *testing.T, store *memory.Store) string {
	t.Helper()
	save, err := store.SaveVisual(context.Background(), memory.VisualSaveOptions{
		Label:       "Alice",
		Description: "Alice in a red jacket",
		ServerID:    "srv1",
		ContentType: "image/png",
		Data:        []byte("alice"),
	})
	if err != nil {
		t.Fatalf("SaveVisual() error: %v", err)
	}
	return save.ID
}

func TestVisualMemorySaveToolStoresCurrentSourceImages(t *testing.T) {
	deps, _ := newImageGenDeps(t, http.NotFound)
	deps.VisualStore, deps.ServerID = newToolTestStore(t), "srv1"
	deps.SourceImageURLs = []string{"data:image/png;base64,YWxpY2U="}
	result, _ := dispatchImageTool(t, deps, "visual_memory_save", `{"label":"Alice","description":"Alice in a red jacket","user_id":"user1"}`)

	if !strings.Contains(result, "Visual memory saved") {
		t.Fatalf("unexpected result: %q", result)
	}
	rows, total, err := deps.VisualStore.ListVisual(context.Background(), memory.VisualListOptions{ServerID: "srv1", Query: "alice", Limit: 10})
	if err != nil {
		t.Fatalf("ListVisual() error: %v", err)
	}
	if total != 1 || len(rows) != 1 || rows[0].Label != "Alice" {
		t.Fatalf("expected saved visual memory for Alice, got total=%d rows=%+v", total, rows)
	}
}

func TestVisualMemoryRecallToolReturnsReferenceIDs(t *testing.T) {
	deps, _ := newImageGenDeps(t, http.NotFound)
	deps.VisualStore, deps.ServerID = newToolTestStore(t), "srv1"
	id := saveAliceReference(t, deps.VisualStore)
	result, _ := dispatchImageTool(t, deps, "visual_memory_recall", `{"query":"alice"}`)

	if !strings.Contains(result, id) || !strings.Contains(result, "Alice in a red jacket") {
		t.Fatalf("recall result did not include saved reference: %q", result)
	}
}

func TestVisualMemoryRecallWithoutMatchListsSavedLabels(t *testing.T) {
	deps, _ := newImageGenDeps(t, http.NotFound)
	deps.VisualStore, deps.ServerID = newToolTestStore(t), "srv1"
	saveAliceReference(t, deps.VisualStore)
	result, _ := dispatchImageTool(t, deps, "visual_memory_recall", `{"query":"her sister"}`)

	if want := "Nothing matches. Saved labels: Alice"; result != want {
		t.Errorf("result = %q, want %q", result, want)
	}
}

func TestImageGenUsesStoredReferenceImageIDs(t *testing.T) {
	var call falCall
	deps, _ := newImageGenDeps(t, falAnswering(t, &call, "detective", `{"images":[{"url":"IMAGE_URL"}],"has_nsfw_concepts":[false]}`))
	deps.VisualStore, deps.ServerID = newToolTestStore(t), "srv1"
	id := saveAliceReference(t, deps.VisualStore)
	dispatchImageTool(t, deps, "generate_image", fmt.Sprintf(`{"prompt":"Alice as a detective","reference_image_ids":["%s"]}`, id))

	if call.path != "/fal-ai/nano-banana-2/edit" {
		t.Errorf("expected edit endpoint for references, got %q", call.path)
	}
	imageURLs, ok := call.body["image_urls"].([]any)
	if !ok || len(imageURLs) != 1 {
		t.Fatalf("expected one reference image URL, got %#v", call.body["image_urls"])
	}
	if got := imageURLs[0].(string); !strings.HasPrefix(got, "data:image/png;base64,") {
		t.Fatalf("expected stored reference as png data URL, got %q", got)
	}
}

const contentPolicyRefusal = `{"detail":[{"loc":["body"],"msg":"The content could not be processed because it contained material flagged by a content checker.","type":"content_policy_violation","url":"https://docs.fal.ai/errors#content_policy_violation","input":"","categories":["model_moderated"]}]}`

const noMediaGeneratedRefusal = `{"detail":[{"loc":["body"],"msg":"The model did not generate the expected output for this prompt. This may occur for several reasons, including unsafe content, a prompt that is incompatible with the selected media type (e.g., prompting an image model to generate audio), references to missing attachments, or other cases where the input cannot be processed as the requested output type. Please review your inputs and try again. If the issue persists, contact support.","type":"no_media_generated","url":"https://docs.fal.ai/errors#no_media_generated","input":{"history":[],"context":[],"return_history":false,"prompt":"Star Wars game cover parody"}}]}`

func TestImageGenRefusedPromptRetriesWithSeedream(t *testing.T) {
	for name, refusal := range map[string]string{
		"content_policy_violation": contentPolicyRefusal,
		"no_media_generated":       noMediaGeneratedRefusal,
	} {
		t.Run(name, func(t *testing.T) {
			var requestPaths []string
			var fallback falCall
			seedream := falAnswering(t, &fallback, "seedream", `{"images":[{"url":"IMAGE_URL","content_type":"image/jpeg"}],"seed":1}`)
			deps, sent := newImageGenDeps(t, func(w http.ResponseWriter, r *http.Request) {
				requestPaths = append(requestPaths, r.URL.Path)
				if r.URL.Path == "/fal-ai/nano-banana-2" {
					w.WriteHeader(http.StatusUnprocessableEntity)
					fmt.Fprint(w, refusal)
					return
				}
				seedream(w, r)
			})
			deps.Model = "fal-ai/nano-banana-2"
			deps.SafetyChecker = false
			dispatchImageTool(t, deps, "generate_image", `{"prompt":"Star Wars game cover parody","aspect_ratio":"16:9"}`)

			wantPaths := []string{"/fal-ai/nano-banana-2", "/fal-ai/bytedance/seedream/v4.5/text-to-image"}
			if !slices.Equal(requestPaths, wantPaths) {
				t.Fatalf("request paths = %v, want %v", requestPaths, wantPaths)
			}
			if fallback.body["prompt"] != "Star Wars game cover parody" {
				t.Errorf("fallback prompt = %#v", fallback.body["prompt"])
			}
			size, ok := fallback.body["image_size"].(map[string]any)
			if !ok || size["width"].(float64) <= size["height"].(float64) {
				t.Errorf("fallback image_size = %#v, want a landscape width and height", fallback.body["image_size"])
			}
			if len(sent.texts) != 0 {
				t.Errorf("expected no error message, got %q", sent.texts)
			}
			if sent.filename != "generated.jpg" {
				t.Errorf("filename = %q, want generated.jpg", sent.filename)
			}
			if sent.image != "seedream" {
				t.Errorf("image data = %q", sent.image)
			}
		})
	}
}

func TestImageGenContentPolicyRefusalWithSafetyCheckerSaysWhy(t *testing.T) {
	var requestPaths []string
	deps, sent := newImageGenDeps(t, func(w http.ResponseWriter, r *http.Request) {
		requestPaths = append(requestPaths, r.URL.Path)
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, contentPolicyRefusal)
	})
	deps.Model = "fal-ai/nano-banana-2"
	dispatchImageTool(t, deps, "generate_image", `{"prompt":"Star Wars game cover parody"}`)

	if len(requestPaths) != 1 {
		t.Errorf("expected no fallback request with the safety checker on, got paths %v", requestPaths)
	}
	if len(sent.texts) != 1 || !strings.Contains(sent.texts[0], "refused this prompt") {
		t.Errorf("expected refusal message, got %q", sent.texts)
	}
	if sent.filename != "" {
		t.Error("SendImage should not be called for a refused prompt")
	}
}
