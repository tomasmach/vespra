package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/soul"
	"github.com/tomasmach/vespra/tools"
)

func msg(content string, attachments ...*discordgo.MessageAttachment) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Content:     content,
			Author:      &discordgo.User{ID: "1", Username: "alice"},
			Attachments: attachments,
		},
	}
}

func attachment(contentType, url string) *discordgo.MessageAttachment {
	return &discordgo.MessageAttachment{ContentType: contentType, URL: url}
}

func imageServer(t *testing.T, fakeData []byte) (*httptest.Server, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write(fakeData) //nolint:errcheck
	}))
	return srv, srv.Close
}

func TestBuildUserMessageLabelsImageByItsBytes(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	srv, cleanup := imageServer(t, png)
	defer cleanup()

	m := buildUserMessage(context.Background(), srv.Client(), &imageCache{}, msg("look", attachment("image/webp", srv.URL+"/shot.webp")), "", "")

	var got string
	if len(m.ContentParts) == 2 && m.ContentParts[1].ImageURL != nil {
		got = m.ContentParts[1].ImageURL.URL
	}
	if want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png); got != want {
		t.Errorf("image part = %q, want %q", got, want)
	}
}

// One image in a format the provider refuses fails every request that carries
// it, so the bot would stay silent in the channel.
func TestImagesModelsDoNotTakeStayOut(t *testing.T) {
	heic := "\x00\x00\x00\x18ftypheic"
	for _, tc := range []struct{ contentType, filename, data, wantText string }{
		{"image/svg+xml", "logo.svg", "<svg/>", "alice (<@1>): look [file: logo.svg]"},
		{"image/heic", "photo.heic", heic, "alice (<@1>): look [file: photo.heic]"},
		{"image/png", "renamed.png", heic, "alice (<@1>): look [image]\n" + mediaUnseenNote},
	} {
		t.Run(tc.filename, func(t *testing.T) {
			srv, cleanup := imageServer(t, []byte(tc.data))
			defer cleanup()
			a := &discordgo.MessageAttachment{ContentType: tc.contentType, Filename: tc.filename, URL: srv.URL + "/" + tc.filename}

			m := buildUserMessage(context.Background(), srv.Client(), &imageCache{}, msg("look", a), "", "")

			if len(m.ContentParts) != 0 || m.Content != tc.wantText {
				t.Errorf("got %d parts and content %q, want only the text %q", len(m.ContentParts), m.Content, tc.wantText)
			}
		})
	}
}

func TestBuildUserMessageTextOnly(t *testing.T) {
	m := buildUserMessage(context.Background(), nil, &imageCache{}, msg("hello"), "", "")
	if m.Role != "user" {
		t.Errorf("expected role=user, got %q", m.Role)
	}
	if m.Content != "alice (<@1>): hello" {
		t.Errorf("unexpected content: %q", m.Content)
	}
	if len(m.ContentParts) != 0 {
		t.Errorf("expected no content parts, got %d", len(m.ContentParts))
	}
}

func TestBuildUserMessageMedia(t *testing.T) {
	srv := pathEchoServer(t)
	file := func(contentType, name string) *discordgo.MessageAttachment {
		return attachment(contentType, srv.URL+"/"+name)
	}
	replyTo := func(a *discordgo.MessageAttachment) *discordgo.MessageCreate {
		m := msg("look")
		m.ReferencedMessage = msg("", a).Message
		return m
	}
	gif := func(thumbnail *discordgo.MessageEmbedThumbnail) *discordgo.MessageCreate {
		m := msg("look")
		m.Embeds = []*discordgo.MessageEmbed{{Type: discordgo.EmbedTypeGifv, Thumbnail: thumbnail}}
		return m
	}
	part := func(partType, contentType, name string) string {
		return partType + " data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString([]byte("GIF89a/"+name))
	}
	for _, tt := range []struct {
		name string
		msg  *discordgo.MessageCreate
		want []string
	}{
		{"image", msg("look", file("image/png", "img.png")), []string{"text alice (<@1>): look [image]", part("image_url", "image/gif", "img.png")}},
		{"image without text", msg("", file("image/gif", "anim.gif")), []string{"text alice (<@1>): [image]", part("image_url", "image/gif", "anim.gif")}},
		{"images around a file", msg("look", file("image/jpeg", "a.jpg"), file("application/pdf", "doc.pdf"), file("image/webp", "b.webp")), []string{"text alice (<@1>): look [image], [file: ]", part("image_url", "image/gif", "a.jpg"), part("image_url", "image/gif", "b.webp")}},
		{"video", msg("look", file("video/mp4", "clip.mp4")), []string{"text alice (<@1>): look [video]", part("video_url", "video/mp4", "clip.mp4")}},
		{"replied-to image", replyTo(file("image/jpeg", "ref.jpg")), []string{`text alice (<@1>) (replying to alice (<@1>): "[image]"): look`, part("image_url", "image/gif", "ref.jpg")}},
		{"replied-to video", replyTo(file("video/mp4", "ref.mp4")), []string{`text alice (<@1>) (replying to alice (<@1>): "[video]"): look`, part("video_url", "video/mp4", "ref.mp4")}},
		{"gif", gif(&discordgo.MessageEmbedThumbnail{ProxyURL: srv.URL + "/thumb.jpg", URL: "https://tenor.com/original.gif"}), []string{"text alice (<@1>): look [gif]", part("image_url", "image/gif", "thumb.jpg")}},
		{"gif without thumbnail", gif(nil), []string{"alice (<@1>): look"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := buildUserMessage(context.Background(), srv.Client(), &imageCache{}, tt.msg, "", "")
			var got []string
			if m.Content != "" {
				got = append(got, m.Content)
			}
			for _, p := range m.ContentParts {
				switch {
				case p.Type == "image_url" && p.ImageURL != nil:
					got = append(got, p.Type+" "+p.ImageURL.URL)
				case p.Type == "video_url" && p.VideoURL != nil:
					got = append(got, p.Type+" "+p.VideoURL.URL)
				default:
					got = append(got, p.Type+" "+p.Text)
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBuildUserMessageNamesNonImageAttachment(t *testing.T) {
	pdf := &discordgo.MessageAttachment{ContentType: "application/pdf", URL: "https://cdn.example.com/doc.pdf", Filename: "doc.pdf"}
	m := buildUserMessage(context.Background(), nil, &imageCache{}, msg("file", pdf), "", "")
	if len(m.ContentParts) != 0 {
		t.Errorf("expected no content parts for non-image, got %d", len(m.ContentParts))
	}
	if m.Content != "alice (<@1>): file [file: doc.pdf]" {
		t.Errorf("unexpected content: %q", m.Content)
	}
}

func TestBuildUserMessageImageDownloadFails(t *testing.T) {
	a := attachment("image/png", "http://127.0.0.1:1") // nothing listening
	m := buildUserMessage(context.Background(), &http.Client{}, &imageCache{}, msg("look", a), "", "")
	if len(m.ContentParts) != 0 {
		t.Errorf("expected no content parts when download fails, got %d", len(m.ContentParts))
	}
	if m.Content != "alice (<@1>): look [image]\n"+mediaUnseenNote {
		t.Errorf("unexpected content: %q", m.Content)
	}
}

func TestHistoryUserContentShowsNicknameAndMentionTags(t *testing.T) {
	m := &discordgo.Message{
		Author:   &discordgo.User{ID: "1", Username: "machmonstrum", GlobalName: "Mach"},
		Member:   &discordgo.Member{Nick: "Jsem Mach"},
		Content:  "hele <@288374356944617472>, funguje to?",
		Mentions: []*discordgo.User{{ID: "288374356944617472", Username: "dr3n0", GlobalName: "Dr3n0"}},
	}
	got := historyUserContent(m, "", "")
	want := "Jsem Mach (<@1>): hele @Dr3n0 (<@288374356944617472>), funguje to?"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHistoryUserContentWithReply(t *testing.T) {
	bob := &discordgo.User{ID: "2", Username: "bob"}
	image, video := attachment("image/png", "https://cdn.example.com/img.png"), attachment("video/mp4", "https://cdn.example.com/clip.mp4")
	gif := &discordgo.MessageEmbed{Type: discordgo.EmbedTypeGifv, Thumbnail: &discordgo.MessageEmbedThumbnail{URL: "https://tenor.com/thumb.jpg"}}
	for _, tt := range []struct {
		name    string
		replyTo *discordgo.Message
		want    string
	}{
		{"no reply", nil, "alice (<@1>): I agree"},
		{"text", &discordgo.Message{Author: bob, Content: "What do you think?"}, `alice (<@1>) (replying to bob (<@2>): "What do you think?"): I agree`},
		{"image", &discordgo.Message{Author: bob, Attachments: []*discordgo.MessageAttachment{image}}, `alice (<@1>) (replying to bob (<@2>): "[image]"): I agree`},
		{"video", &discordgo.Message{Author: bob, Attachments: []*discordgo.MessageAttachment{video}}, `alice (<@1>) (replying to bob (<@2>): "[video]"): I agree`},
		{"image and video", &discordgo.Message{Author: bob, Attachments: []*discordgo.MessageAttachment{image, video}}, `alice (<@1>) (replying to bob (<@2>): "[image], [video]"): I agree`},
		{"gif", &discordgo.Message{Author: bob, Embeds: []*discordgo.MessageEmbed{gif}}, `alice (<@1>) (replying to bob (<@2>): "[gif]"): I agree`},
		{"deleted author", &discordgo.Message{}, "alice (<@1>): I agree"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := msg("I agree")
			m.ReferencedMessage = tt.replyTo
			if got := historyUserContent(m.Message, "", ""); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCollectImageDataURLsIncludesCurrentAndReferencedAttachments(t *testing.T) {
	currentData := []byte("\x89PNG\r\n\x1a\ncurrent image")
	refData := []byte("\xff\xd8\xff referenced image")
	var refDownloads, failedDownloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/current.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(currentData)
		case "/ref.jpg":
			if refDownloads.Add(1) > 1 {
				t.Error("an image the user message already has was downloaded again")
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(refData)
		case "/ignored.mp4":
		case "/photo.heic":
			w.Write([]byte("heic photo"))
		case "/failed.png":
			failedDownloads.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected image request path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	refMsg := &discordgo.Message{
		Author: &discordgo.User{ID: "2", Username: "bob"},
		Attachments: []*discordgo.MessageAttachment{
			{ContentType: "image/jpeg", URL: srv.URL + "/ref.jpg"},
			{ContentType: "video/mp4", URL: srv.URL + "/ignored.mp4"},
		},
	}
	m := &discordgo.Message{
		Content: "edit this",
		Author:  &discordgo.User{ID: "1", Username: "alice"},
		Attachments: []*discordgo.MessageAttachment{
			{ContentType: "image/png", URL: srv.URL + "/current.png"},
			{ContentType: "image/png", URL: srv.URL + "/failed.png"},
			{ContentType: "image/heic", URL: srv.URL + "/photo.heic"},
		},
		ReferencedMessage: refMsg,
	}

	downloaded := downloadMediaParts(context.Background(), srv.Client(), &imageCache{}, newDownloadSlots(), true, m, refMsg)
	triedForModel := failedDownloads.Load()
	got := collectImageDataURLs(context.Background(), srv.Client(), []*discordgo.MessageCreate{{Message: m}}, downloaded)

	wantCurrent := fmt.Sprintf("data:image/png;base64,%s", base64.StdEncoding.EncodeToString(currentData))
	wantRef := fmt.Sprintf("data:image/jpeg;base64,%s", base64.StdEncoding.EncodeToString(refData))
	if n := failedDownloads.Load(); n != triedForModel {
		t.Errorf("an image that just failed was tried %d more times", n-triedForModel)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 image data URLs, got %d: %#v", len(got), got)
	}
	if want := "data:image/heic;base64," + base64.StdEncoding.EncodeToString([]byte("heic photo")); got[1] != want {
		t.Errorf("image in a format models do not take = %q, want %q", got[1], want)
	}
	if got[0] != wantCurrent {
		t.Errorf("first image URL = %q, want %q", got[0], wantCurrent)
	}
	if got[2] != wantRef {
		t.Errorf("third image URL = %q, want %q", got[2], wantRef)
	}
}

func buildUserMessage(ctx context.Context, client *http.Client, cache *imageCache, m *discordgo.MessageCreate, botID, botName string) llm.Message {
	a := &ChannelAgent{httpClient: client, images: cache}
	return a.buildCombinedUserMessage(ctx, []*discordgo.MessageCreate{m}, botID, botName)
}

func msgAt(username, content string, ts time.Time) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Content:   content,
			Author:    &discordgo.User{ID: username, Username: username},
			Timestamp: ts,
		},
	}
}

func TestBuildCombinedContent(t *testing.T) {
	first := time.Now()
	quick, later := first.Add(500*time.Millisecond), first.Add(2*time.Second)
	got := buildCombinedContent([]*discordgo.MessageCreate{
		msgAt("alice", "hello", first),
		msgAt("bob", "world", quick),
		msgAt("alice", "again", later),
	}, "", "")
	want := "[3 new messages. Answer those meant for you.]\n" +
		"[" + first.Format(messageTimeLayout) + "] alice (<@alice>): hello\n" +
		"[" + quick.Format(messageTimeLayout) + "] bob (<@bob>): world\n" +
		"[" + later.Format(messageTimeLayout) + "] alice (<@alice>): again"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBuildCombinedContentSingleMessage(t *testing.T) {
	sent := time.Now()
	got := buildCombinedContent([]*discordgo.MessageCreate{msgAt("alice", "solo", sent)}, "", "")
	want := "[" + sent.Format(messageTimeLayout) + "] alice (<@alice>): solo"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBuildUserMessageVideoSkippedWhenTooLarge(t *testing.T) {
	srv, cleanup := imageServer(t, []byte("fake video bytes"))
	defer cleanup()

	a := &discordgo.MessageAttachment{ContentType: "video/mp4", URL: srv.URL + "/huge.mp4", Size: maxVideoBytes + 1}
	m := buildUserMessage(context.Background(), srv.Client(), &imageCache{}, msg("big video", a), "", "")
	if len(m.ContentParts) != 0 {
		t.Errorf("expected no content parts for oversized video, got %d", len(m.ContentParts))
	}
	if m.Content != "alice (<@1>): big video [video]\n"+mediaUnseenNote {
		t.Errorf("unexpected content: %q", m.Content)
	}
}

func TestHasGifEmbeds(t *testing.T) {
	rich := &discordgo.Message{
		Embeds: []*discordgo.MessageEmbed{
			{Type: discordgo.EmbedTypeRich, Thumbnail: &discordgo.MessageEmbedThumbnail{URL: "https://example.com/img.jpg"}},
		},
	}
	if len(gifEmbedURLs(rich)) > 0 {
		t.Error("expected no GIF URL for non-gifv embed")
	}
}

func TestBuildCombinedUserMessageIncludesReferencedImageOnce(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Write([]byte("GIF89a screenshot bytes")) //nolint:errcheck
	}))
	defer srv.Close()

	screenshot := &discordgo.Message{
		Author:      &discordgo.User{Username: "marko"},
		Content:     "The internet summarized in 3 comments",
		Attachments: []*discordgo.MessageAttachment{{ContentType: "image/png", URL: srv.URL + "/comments.png"}},
	}
	reply := func(content string) *discordgo.MessageCreate {
		return &discordgo.MessageCreate{Message: &discordgo.Message{
			Author:            &discordgo.User{Username: "mach"},
			Content:           content,
			ReferencedMessage: screenshot,
		}}
	}

	a := &ChannelAgent{httpClient: srv.Client(), images: &imageCache{}}
	m := a.buildCombinedUserMessage(context.Background(), []*discordgo.MessageCreate{
		msg(":DDDDD", attachment("image/png", srv.URL+"/own.png")),
		reply("read the comments in the picture"),
		reply("and draw those people"),
	}, "", "")

	if len(m.ContentParts) != 3 {
		t.Fatalf("expected text + own image + 1 referenced image, got %d parts", len(m.ContentParts))
	}
	if m.ContentParts[1].Type != "image_url" {
		t.Errorf("expected second part type=image_url, got %q", m.ContentParts[1].Type)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("expected each image to be downloaded once, got %d requests", n)
	}
}

// recordedChat is one chat completion request seen by fakeGateway.
type recordedChat struct {
	model string
	body  string
}

// fakeGateway serves a model list saying main-model takes images.
// vision-model answers with a transcript of the screenshot; main-model first
// replies through the reply tool and then stops. It records every chat request.
func fakeGateway(t *testing.T) (*httptest.Server, func() []recordedChat) {
	t.Helper()
	var mu sync.Mutex
	var chats []recordedChat
	mainCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			if r.URL.Path != "/models" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, `{"data":[{"id":"main-model","canonical_slug":"main-model","architecture":{"input_modalities":["file","image","text"]}}]}`)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		var body struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		chats = append(chats, recordedChat{model: body.Model, body: string(raw)})
		if body.Model == "main-model" {
			mainCalls++
		}
		call := mainCalls
		mu.Unlock()
		switch {
		case body.Model == "vision-model":
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"@krisstanton5736: I can fart in three octaves."}}]}`)
		case call == 1:
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"reply","arguments":"{\"content\":\"three octaves, respect\"}"}}]}}]}`)
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":""}}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedChat {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(chats)
	}
}

// runMediaTurn prepares userMsg's media and runs one addressed turn against
// fakeGateway, as handleMessages does. It returns the replies sent to Discord.
func runMediaTurn(t *testing.T, baseURL string, userMsg llm.Message) (*ChannelAgent, []string) {
	t.Helper()
	cfg := &config.Config{
		LLM: config.LLMConfig{
			BaseURL:               baseURL,
			Model:                 "main-model",
			VisionModel:           "vision-model",
			ReasoningEffort:       "high",
			RequestTimeoutSeconds: 5,
		},
		Agent: config.TurnConfig{HistoryLimit: 20, MaxToolIterations: 5, MaxReplyParts: 2},
	}
	store := config.NewStoreFromConfig(cfg)
	client := llm.New(store)
	mem, err := memory.New(&config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")}, client)
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	a := &ChannelAgent{channelID: "c1", serverID: "s1", cfgStore: store, llm: client, resources: &AgentResources{Memory: mem}, logger: slog.Default()}

	var sent []string
	send := func(s string) error {
		sent = append(sent, s)
		return nil
	}
	ctx := context.Background()
	a.prepareMedia(ctx, cfg, &userMsg)
	a.processTurn(ctx, cfg, turnParams{
		mode:         config.ModeAll,
		systemPrompt: "system",
		sendFn:       send,
		reg:          tools.NewDefaultRegistry(nil, "", 0, 0, send, nil, nil, nil, cfg.Agent.MaxReplyParts),
		llmMsgs:      []llm.Message{userMsg},
		userMsgText:  "mach: read the comments in the picture",
		addressed:    true,
	})
	return a, sent
}

func chatsFor(chats []recordedChat, model string) []recordedChat {
	var out []recordedChat
	for _, c := range chats {
		if c.model == model {
			out = append(out, c)
		}
	}
	return out
}

// assertHistoryRemembersMedia checks that history keeps the vision model's
// description of the media and no base64 media.
func assertHistoryRemembersMedia(t *testing.T, history []llm.Message) {
	t.Helper()
	if len(history) == 0 {
		t.Fatal("expected the turn in history")
	}
	addMediaNotes(history, nil)
	for _, m := range history {
		if len(m.ContentParts) > 0 || strings.Contains(m.Content, "base64") {
			t.Errorf("history must not keep media, got %+v", m)
		}
	}
	want := "mach: read the comments in the picture\n" + mediaDescriptionLabel + "@krisstanton5736: I can fart in three octaves.]"
	if history[0].Content != want {
		t.Errorf("history user message = %q, want %q", history[0].Content, want)
	}
}

func TestImageGoesToMainModelInEveryStepOfTurn(t *testing.T) {
	srv, chats := fakeGateway(t)
	a, sent := runMediaTurn(t, srv.URL, llm.Message{Role: "user", ContentParts: []llm.ContentPart{
		{Type: "text", Text: "mach: read the comments in the picture"},
		{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,SCREENSHOT"}},
	}})

	if len(sent) != 1 || sent[0] != "three octaves, respect" {
		t.Errorf("sent = %q, want the reply tool's text", sent)
	}
	main := chatsFor(chats(), "main-model")
	if len(main) != 2 {
		t.Fatalf("expected 2 main-model steps (reply tool call, then stop), got %d", len(main))
	}
	for i, c := range main {
		if !strings.Contains(c.body, `"image_url":{"url":"data:image/png;base64,SCREENSHOT"}`) {
			t.Errorf("main-model step %d did not get the image: %s", i, c.body)
		}
		if !strings.Contains(c.body, `"reasoning_effort":"high"`) {
			t.Errorf("main-model step %d lost reasoning effort: %s", i, c.body)
		}
		if strings.Contains(c.body, mediaDescriptionLabel) {
			t.Errorf("main-model step %d got the vision transcript instead of only the image: %s", i, c.body)
		}
	}
	assertHistoryRemembersMedia(t, a.history)
	if vision := chatsFor(chats(), "vision-model"); len(vision) != 1 || !strings.Contains(vision[0].body, "SCREENSHOT") {
		t.Errorf("expected one vision-model description of the image for history, got %v", vision)
	}
}

func TestVideoGoesToVisionModel(t *testing.T) {
	srv, chats := fakeGateway(t)
	a, sent := runMediaTurn(t, srv.URL, llm.Message{Role: "user", ContentParts: []llm.ContentPart{
		{Type: "text", Text: "mach: read the comments in the picture"},
		{Type: "video_url", VideoURL: &llm.VideoURL{URL: "data:video/mp4;base64,CLIP"}},
	}})

	if len(sent) != 1 {
		t.Errorf("sent = %q, want one reply", sent)
	}
	if vision := chatsFor(chats(), "vision-model"); len(vision) != 1 || !strings.Contains(vision[0].body, `"video_url":{"url":"data:video/mp4;base64,CLIP"}`) {
		t.Fatalf("expected the video to go to vision-model once, got %v", vision)
	}
	main := chatsFor(chats(), "main-model")
	if len(main) == 0 {
		t.Fatal("expected main-model to answer")
	}
	for i, c := range main {
		if strings.Contains(c.body, "video_url") {
			t.Errorf("main-model step %d got the video: %s", i, c.body)
		}
		if !strings.Contains(c.body, "I can fart in three octaves.") {
			t.Errorf("main-model step %d did not get the video description: %s", i, c.body)
		}
	}
	assertHistoryRemembersMedia(t, a.history)
}

// Anthropic models reject a conversation that ends with an assistant message.
func TestRequestsNeverEndWithAssistantMessage(t *testing.T) {
	srv, chats := fakeGateway(t)
	a, _ := runMediaTurn(t, srv.URL, llm.Message{Role: "user", Content: "mach: remember that I like oolong"})

	a.runMemoryExtraction(context.Background(), a.history)
	a.extractionWg.Wait()

	main := chatsFor(chats(), "main-model")
	if len(main) != 3 {
		t.Fatalf("expected the reply step, the step after it and the extraction, got %d requests", len(main))
	}
	for i, c := range main {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.Unmarshal([]byte(c.body), &req); err != nil {
			t.Fatalf("decode request %d: %v", i, err)
		}
		if last := req.Messages[len(req.Messages)-1]; last.Role == "assistant" {
			t.Errorf("request %d ends with an assistant message: %+v", i, last)
		}
	}
}

func TestFormatMessageContent(t *testing.T) {
	tests := []struct {
		name    string
		content string
		botID   string
		botName string
		want    string
	}{
		{
			name:    "basic mention replacement",
			content: "hello <@123456> how are you",
			botID:   "123456",
			botName: "BotName",
			want:    "hello @BotName how are you",
		},
		{
			name:    "nickname mention replacement",
			content: "hello <@!123456> how are you",
			botID:   "123456",
			botName: "BotName",
			want:    "hello @BotName how are you",
		},
		{
			name:    "multiple mentions in one message",
			content: "<@123456> said hi and <@!123456> waved",
			botID:   "123456",
			botName: "BotName",
			want:    "@BotName said hi and @BotName waved",
		},
		{
			name:    "no mentions content unchanged",
			content: "just a regular message with no mentions",
			botID:   "123456",
			botName: "BotName",
			want:    "just a regular message with no mentions",
		},
		{
			name:    "empty botID and botName content unchanged",
			content: "hello there, no mentions at all",
			botID:   "",
			botName: "",
			want:    "hello there, no mentions at all",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatMessageContent(tt.content, tt.botID, tt.botName)
			if got != tt.want {
				t.Errorf("formatMessageContent(%q, %q, %q) = %q, want %q",
					tt.content, tt.botID, tt.botName, got, tt.want)
			}
		})
	}
}

func TestSanitizeHistory(t *testing.T) {
	user := llm.Message{Role: "user", Content: "hello"}
	assistant := llm.Message{Role: "assistant", Content: "hi"}
	tool := llm.Message{Role: "tool", Content: "result"}

	tests := []struct {
		name string
		in   []llm.Message
		want []llm.Message
	}{
		{
			name: "empty input returns empty",
			in:   []llm.Message{},
			want: []llm.Message{},
		},
		{
			name: "already starts with user no change",
			in:   []llm.Message{user, assistant},
			want: []llm.Message{user, assistant},
		},
		{
			name: "starts with assistant drops it",
			in:   []llm.Message{assistant, user},
			want: []llm.Message{user},
		},
		{
			name: "starts with tool drops it",
			in:   []llm.Message{tool, user},
			want: []llm.Message{user},
		},
		{
			name: "multiple leading non-user messages all dropped",
			in:   []llm.Message{assistant, tool, assistant, user, assistant},
			want: []llm.Message{user, assistant},
		},
		{
			name: "all non-user messages returns empty",
			in:   []llm.Message{assistant, tool, assistant},
			want: []llm.Message{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeHistory(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("len(got)=%d, len(want)=%d; got=%v", len(got), len(tt.want), got)
			}
			for i := range got {
				if got[i].Role != tt.want[i].Role || got[i].Content != tt.want[i].Content {
					t.Errorf("got[%d]=%+v, want[%d]=%+v", i, got[i], i, tt.want[i])
				}
			}
		})
	}
}

func TestSendAllowedWindowExpiry(t *testing.T) {
	for _, limit := range []int{2, 3} {
		cfgStore := config.NewStoreFromConfig(&config.Config{
			Agent: config.TurnConfig{SendRateLimit: limit, SendRateWindowSeconds: 60},
		})
		a := &ChannelAgent{cfgStore: cfgStore}

		for i := range limit {
			if !a.sendAllowed() {
				t.Fatalf("limit %d: send %d should be allowed", limit, i+1)
			}
		}
		if a.sendAllowed() {
			t.Fatalf("limit %d: next send should be rate-limited", limit)
		}

		for i := range a.sendTimestamps {
			a.sendTimestamps[i] = a.sendTimestamps[i].Add(-time.Minute)
		}

		if !a.sendAllowed() {
			t.Errorf("limit %d: send should be allowed after window expires", limit)
		}
	}
}

func TestBuildSystemPromptSmartMode(t *testing.T) {
	const (
		smart  = "smart mode"
		decide = "Decide whether to respond"
	)
	for _, tt := range []struct {
		mode      string
		addressed bool
		want      []string
	}{
		{config.ModeSmart, true, nil},
		{config.ModeSmart, false, []string{smart, decide}},
		{config.ModeAll, false, nil},
	} {
		a := &ChannelAgent{soulText: "You are a test bot."}
		got, _ := a.buildSystemPrompt(&config.Config{}, tt.mode, "test-chan", nil, "TestBot", tt.addressed)
		for _, s := range []string{smart, decide} {
			if want := slices.Contains(tt.want, s); strings.Contains(got, s) != want {
				t.Errorf("mode %s, addressed %v: prompt contains %q = %v, want %v", tt.mode, tt.addressed, s, !want, want)
			}
		}
	}
}

func TestBuildSystemPromptServerChannelAnswersLatestMessage(t *testing.T) {
	const rule = "Answer only the last message."
	for _, tc := range []struct {
		serverID string
		want     bool
	}{
		{"server1", true},
		{"DM:user1", false},
	} {
		a := &ChannelAgent{serverID: tc.serverID, soulText: "You are a test bot."}
		got, _ := a.buildSystemPrompt(&config.Config{}, "mention", "test-chan", nil, "TestBot", true)
		if strings.Contains(got, rule) != tc.want {
			t.Errorf("serverID %q: prompt contains %q = %v, want %v", tc.serverID, rule, !tc.want, tc.want)
		}
	}
}

func TestBuildSystemPromptKeepsTheSameStartBetweenTurns(t *testing.T) {
	a := &ChannelAgent{serverID: "server", soulText: "You are a test bot."}
	beer := []memory.MemoryRow{{ID: "m1", Content: "likes beer", CreatedAt: time.Now()}}
	first, fixedLen := a.buildSystemPrompt(&config.Config{}, config.ModeSmart, "c1", beer, "TestBot", false)
	second, secondLen := a.buildSystemPrompt(&config.Config{}, config.ModeSmart, "c1", nil, "TestBot", true)

	fixed, changing := first[:fixedLen], first[fixedLen:]
	if fixed != second[:secondLen] {
		t.Errorf("the fixed part differs between turns:\n%s\n---\n%s", fixed, second[:secondLen])
	}
	for _, part := range []string{a.soulText, soul.Humanizer, soul.DiscordFormatting, channelContextPrompt} {
		if !strings.Contains(fixed, part) {
			t.Errorf("the fixed part lacks %.60q", part)
		}
	}
	for _, part := range []string{"Current date and time:", "likes beer", "Decide whether to respond"} {
		if !strings.Contains(changing, part) {
			t.Errorf("the part after the fixed one lacks %q", part)
		}
	}
}

// The prompt takes a few notes about the author and the people tagged in the
// message, and those that fit it, and says whom each is about.
func TestPromptGetsMemoriesThatFitTheMessage(t *testing.T) {
	var embedded []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Input string `json:"input"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		embedded = append(embedded, body.Input)
		switch {
		case strings.Contains(body.Input, "beer"):
			fmt.Fprint(w, `{"data":[{"embedding":[1,0,0]}]}`)
		case strings.Contains(body.Input, "you know"):
			fmt.Fprint(w, `{"data":[{"embedding":[0,1,0]}]}`)
		default:
			fmt.Fprint(w, `{"data":[{"embedding":[0,0,1]}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := &config.Config{
		LLM:   config.LLMConfig{BaseURL: srv.URL, RequestTimeoutSeconds: 2},
		Agent: config.TurnConfig{MemoryRecallLimit: 8, MemoryRecallThreshold: 0.35},
	}
	client := llm.New(config.NewStoreFromConfig(cfg))
	mem, err := memory.New(&config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")}, client)
	if err != nil {
		t.Fatal(err)
	}
	session, err := discordgo.New("Bot fake")
	if err != nil {
		t.Fatal(err)
	}
	session.State.User = &discordgo.User{ID: "1", Username: "Vespra"}
	a := &ChannelAgent{serverID: "DM:100", resources: &AgentResources{Memory: mem, Session: session}, logger: slog.Default()}
	ctx := context.Background()
	petr := &discordgo.User{ID: "200", Username: "petr", GlobalName: "Petr"}
	prompt := func(userID, message string, mentions ...*discordgo.User) string {
		got, _ := a.buildSystemPrompt(cfg, config.ModeAll, "channel", a.recallMemories(ctx, cfg, userID, message, mentions), "Vespra", true)
		return got
	}

	if got := prompt("100", "<@200> what beer?"); strings.Contains(got, "## Memories") {
		t.Errorf("prompt of a server without memories mentions them:\n%s", got)
	}
	for i, m := range []struct{ userID, content string }{
		{"100", "Jana has a cat"},
		{"100", "Jana plays chess"},
		{"100", "Jana collects stamps"},
		{"200", "Petr drinks only pale beer"},
		{"petr", "Petr brews beer at home"},
		{"300", "Olga heard what Petr said"},
		{"", "<@200> sings in a choir"},
		{"300", "Olga sails"},
		{"500", "Ivan paints"},
	} {
		if _, err := mem.Save(ctx, m.content, a.serverID, m.userID, "", 0.9-0.1*float64(i), 0); err != nil {
			t.Fatal(err)
		}
	}
	notes := func(prompt string) []string {
		var lines []string
		for line := range strings.Lines(prompt) {
			if strings.HasPrefix(line, "- (") {
				lines = append(lines, strings.TrimSpace(line))
			}
		}
		slices.Sort(lines)
		return lines
	}
	aboutJana := []string{"- (<@100>, today) Jana has a cat", "- (<@100>, today) Jana plays chess"}
	aboutPetr := []string{"- (<@200>, today) Petr drinks only pale beer", "- (today) <@200> sings in a choir"}
	aboutBeer := []string{"- (<@200>, today) Petr drinks only pale beer", "- (today) Petr brews beer at home"}
	for name, tt := range map[string]struct {
		userID, message string
		mentions        []*discordgo.User
		searched        string
		want            []string
	}{
		"author without memories":    {"400", "<@1> beer", nil, "beer", aboutBeer},
		"about a tagged person":      {"100", "<@1> what do you know about <@200>?", []*discordgo.User{petr}, "what do you know about Petr?", slices.Concat(aboutJana, aboutPetr)},
		"name not known":             {"400", "what do you know about <@200>?", nil, "what do you know about <@200>?", aboutPetr},
		"tag with the nickname mark": {"400", "<@1> <@!200> you know", []*discordgo.User{petr}, "Petr you know", aboutPetr},
		"more people than fit":       {"400", "<@200> <@300> <@500> you know", nil, "<@200> <@300> <@500> you know", slices.Concat([]string{aboutPetr[0], "- (<@300>, today) Olga heard what Petr said", "- (<@300>, today) Olga sails"}, aboutPetr[1:])},
		"only the bot":               {"100", "<@1>", nil, "", aboutJana},
	} {
		embedded = nil
		if got := notes(prompt(tt.userID, tt.message, tt.mentions...)); !slices.Equal(got, tt.want) {
			t.Errorf("%s: notes = %q, want %q", name, got, tt.want)
		}
		if got := strings.Join(embedded, "|"); got != tt.searched {
			t.Errorf("%s: searched for %q, want %q", name, got, tt.searched)
		}
	}
}

func TestIsDirectedAtOther(t *testing.T) {
	const botID = "bot123"
	const botName = "Machmonstrum"

	tests := []struct {
		name, guildID, content string
		mentions               []*discordgo.User
		want                   bool
	}{
		{"Discord mention of other user only", "g1", "<@999> dáme fotbálek?", []*discordgo.User{{ID: "999"}}, true},
		{"Discord mention of bot only", "g1", "<@bot123> help", []*discordgo.User{{ID: botID}}, false},
		{"both bot and other mentioned", "g1", "<@bot123> <@999> what?", []*discordgo.User{{ID: botID}, {ID: "999"}}, false},
		{"plain text @Name, at start", "g1", "@Petře, dáme fotbálek?", nil, true},
		{"plain text @Name: at start", "g1", "@Petr: kdy máš čas?", nil, true},
		{"plain text @Name space at start", "g1", "@Petr what time?", nil, true},
		{"plain text @BotName vocative form", "g1", "@Machmonstře, řekni vtip", nil, false},
		{"plain text @BotName exact match", "g1", "@Machmonstrum řekni vtip", nil, false},
		{"plain text @BotName case insensitive", "g1", "@machmonstrum hello", nil, false},
		{"no mentions general question", "g1", "Ví někdo jaký je počasí?", nil, false},
		{"no mentions statement", "g1", "Dal jsem si guláš", nil, false},
		{"DM with other mention", "", "<@999> hey", []*discordgo.User{{ID: "999"}}, false},
		{"lone @ with space", "g1", "@ something", nil, false},
		{"email mid-message", "g1", "send to user@example.com", nil, false},
		{"@everyone", "g1", "@everyone check this", nil, false},
		{"@here", "g1", "@here meeting now", nil, false},
		{"mid-message @name", "g1", "Hey @Petr, co říkáš?", nil, false},
		// plainTextMentionRe requires a trailing [\s,:] so a bare @Name at
		// end-of-message (no trailing character) does NOT match.
		{"bare @Name at end of message", "g1", "@Petr", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &discordgo.MessageCreate{Message: &discordgo.Message{GuildID: tt.guildID, Content: tt.content, Mentions: tt.mentions}}
			got := isDirectedAtOther(m, botID, botName)
			if got != tt.want {
				t.Errorf("isDirectedAtOther() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLooksLikeBotName(t *testing.T) {
	tests := []struct {
		name, botName string
		want          bool
	}{
		{"machmonstře", "machmonstrum", true},   // vocative (10/12 = 83%)
		{"machmonstrum", "machmonstrum", true},  // exact
		{"machmonstrume", "machmonstrum", true}, // another declension (12/13 = 92%)
		{"petr", "machmonstrum", false},         // completely different
		{"mac", "mac", false},                   // too short (shared 3 < min 4)
		{"ma", "machmonstrum", false},           // too short
		{"machmon", "machmonstrum", false},      // only 58% of longer
		{"vespro", "vespra", true},              // vocative feminine (5/6 = 83%)
		{"vespra", "vespra", true},              // exact
		{"botname", "botname", true},            // exact short name
		{"botnam", "botname", true},             // 1 rune off (6/7 = 86%)
		{"botn", "botname", false},              // only 57% of longer
		{"ve\u0301spra", "véspra", true},        // NFD decomposed é vs NFC precomposed é — exact match after normalization
	}
	for _, tt := range tests {
		t.Run(tt.name+"_vs_"+tt.botName, func(t *testing.T) {
			got := looksLikeBotName(tt.name, tt.botName)
			if got != tt.want {
				t.Errorf("looksLikeBotName(%q, %q) = %v, want %v", tt.name, tt.botName, got, tt.want)
			}
		})
	}
}

func TestContainsBotName(t *testing.T) {
	tests := []struct {
		content, botName string
		want             bool
	}{
		{"Machmonstře, řekni vtip", "Machmonstrum", true},
		{"Hey Machmonstrum!", "Machmonstrum", true},
		{"@Machmonstře hello", "Machmonstrum", true},
		{"petr dáme fotbálek", "Machmonstrum", false},
		{"mac co je?", "Machmonstrum", false},
		{"", "Machmonstrum", false},
		{"hello", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.content+"_"+tt.botName, func(t *testing.T) {
			got := containsBotName(tt.content, tt.botName)
			if got != tt.want {
				t.Errorf("containsBotName(%q, %q) = %v, want %v", tt.content, tt.botName, got, tt.want)
			}
		})
	}
}

func TestIsAddressedToBotNameMention(t *testing.T) {
	const botID = "bot123"
	const botName = "Machmonstrum"

	tests := []struct {
		name, guildID, content string
		repliedTo              *discordgo.Message
		want                   bool
	}{
		{"plain-text vocative in guild", "g1", "Machmonstře, řekni vtip", nil, true},
		{"exact name in guild", "g1", "Hey Machmonstrum!", nil, true},
		{"unrelated message in guild", "g1", "petr dáme fotbálek", nil, false},
		{"DM always true", "", "random message", nil, true},
		{"Discord @mention still works", "g1", "<@bot123> help", nil, true},
		{"reply to bot in guild", "g1", "yes exactly", &discordgo.Message{Author: &discordgo.User{ID: botID}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &discordgo.MessageCreate{Message: &discordgo.Message{GuildID: tt.guildID, Content: tt.content, ReferencedMessage: tt.repliedTo}}
			if tt.repliedTo != nil {
				m.MessageReference = &discordgo.MessageReference{MessageID: "ref1"}
			}
			got := isAddressedToBot(m, botID, botName)
			if got != tt.want {
				t.Errorf("isAddressedToBot() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProducedNoOutput(t *testing.T) {
	tests := []struct {
		name       string
		replied    bool
		imageGen   bool
		reacted    bool
		hasContent bool
		addressed  bool
		want       bool
	}{
		{
			name:      "addressed with no response produced no output",
			addressed: true,
			want:      true,
		},
		{
			name:      "react-only addressed turn produced output",
			addressed: true,
			reacted:   true,
			want:      false,
		},
		{
			name:      "replied produced output",
			addressed: true,
			replied:   true,
			want:      false,
		},
		{
			name:      "image gen produced output",
			addressed: true,
			imageGen:  true,
			want:      false,
		},
		{
			name:       "has content produced output",
			addressed:  true,
			hasContent: true,
			want:       false,
		},
		{
			name: "non-addressed produced output",
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := tools.NewRegistry()
			reg.Replied = tt.replied
			reg.ImageGenCalled = tt.imageGen
			reg.Reacted = tt.reacted
			got := producedNoOutput(reg, tt.hasContent, tt.addressed)
			if got != tt.want {
				t.Errorf("producedNoOutput() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildSystemPromptAlwaysIncludesHumanizer(t *testing.T) {
	a := &ChannelAgent{soulText: "You are a test bot."}
	for _, mode := range []string{config.ModeAll, config.ModeMention, config.ModeSmart} {
		got, _ := a.buildSystemPrompt(&config.Config{}, mode, "test-chan", nil, "TestBot", false)
		if !strings.Contains(got, soul.Humanizer) {
			t.Errorf("mode %q: system prompt is missing the humanizer block", mode)
		}
		if !strings.Contains(got, soul.DiscordFormatting) {
			t.Errorf("mode %q: system prompt is missing the Discord formatting block", mode)
		}
	}
}

func TestForgetMediaWithoutDescriptionLeavesNote(t *testing.T) {
	msgs := []llm.Message{{Role: "user", ContentParts: []llm.ContentPart{
		{Type: "text", Text: "mach: remember this"},
		{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,AAAA"}},
	}}}

	forgetMedia(msgs)

	if len(msgs[0].ContentParts) != 0 || msgs[0].Content != "mach: remember this\n"+mediaGoneNote {
		t.Errorf("got %+v, want user text and the no-longer-visible note", msgs[0])
	}
}

// pathEchoServer answers each request with a GIF made of its path, so a test can tell which
// attachment a downloaded data URL came from.
func pathEchoServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "GIF89a"+r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func channelMsg(id string, author *discordgo.User, content string, attachments ...*discordgo.MessageAttachment) *discordgo.Message {
	return &discordgo.Message{ID: id, Author: author, Content: content, Attachments: attachments}
}

func partSummaries(t *testing.T, parts []llm.ContentPart) []string {
	t.Helper()
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			out = append(out, "text:"+p.Text)
		case "image_url":
			_, encoded, _ := strings.Cut(p.ImageURL.URL, "base64,")
			body, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				t.Fatalf("decode image part: %v", err)
			}
			out = append(out, "image:"+strings.TrimPrefix(string(body), "GIF89a"))
		default:
			out = append(out, p.Type)
		}
	}
	return out
}

func TestEarlierMediaPartsIncludesAllRecentMedia(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other-bot.png" {
			time.Sleep(50 * time.Millisecond) // the oldest image arrives last and must still come first
		}
		fmt.Fprint(w, "GIF89a"+r.URL.Path)
	}))
	defer srv.Close()
	img := func(name string) *discordgo.MessageAttachment { return attachment("image/png", srv.URL+"/"+name) }
	bot := &discordgo.User{ID: "bot", Username: "Machmonstrum", Bot: true}
	otherBot := &discordgo.User{ID: "b2", Username: "imagebot", Bot: true}
	roytak := &discordgo.User{ID: "u1", Username: "roytak"}
	paulee := &discordgo.User{ID: "u2", Username: "paulee5"}
	mylan := &discordgo.User{ID: "u3", Username: "Mylan"}
	replied := channelMsg("1", paulee, "this one is replied to", img("replied.png"))
	// Newest first, as Discord returns them.
	msgs := []*discordgo.Message{
		channelMsg("7", mylan, "", img("tesla.png")),
		channelMsg("6", bot, "Tady žádný obrázek nevidím"),
		channelMsg("5", paulee, "vidíš tohoto chlapa?"),
		channelMsg("4", roytak, "ani na sekundu neverim", img("manpage.png")),
		channelMsg("3", otherBot, "", img("other-bot.png"), img("other-bot-2.png")),
		replied,
	}

	got := partSummaries(t, earlierMediaParts(context.Background(), srv.Client(), &imageCache{}, messagesWithEarlierMedia(msgs, []*discordgo.Message{nil, replied}), "bot", "Machmonstrum"))

	want := []string{
		"text:imagebot (<@b2>): [image]", "image:/other-bot.png", "image:/other-bot-2.png",
		"text:roytak (<@u1>): ani na sekundu neverim [image]", "image:/manpage.png",
		"text:Mylan (<@u3>): [image]", "image:/tesla.png",
	}
	if !slices.Equal(got, want) {
		t.Errorf("parts = %q, want %q", got, want)
	}
}

func TestEarlierMediaPartsSkipsVideos(t *testing.T) {
	var mu sync.Mutex
	var fetched []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetched = append(fetched, r.URL.Path)
		mu.Unlock()
		fmt.Fprint(w, "GIF89a"+r.URL.Path)
	}))
	defer srv.Close()
	roytak := &discordgo.User{ID: "u1", Username: "roytak"}
	// Newest first, as Discord returns them.
	msgs := []*discordgo.Message{
		channelMsg("2", roytak, "just a clip", attachment("video/mp4", srv.URL+"/clip.mp4")),
		channelMsg("1", roytak, "photo and clip", attachment("image/png", srv.URL+"/photo.png"), attachment("video/mp4", srv.URL+"/clip2.mp4")),
	}

	got := partSummaries(t, earlierMediaParts(context.Background(), srv.Client(), &imageCache{}, messagesWithEarlierMedia(msgs, nil), "bot", "Machmonstrum"))

	want := []string{"text:roytak (<@u1>): photo and clip [image], [video]", "image:/photo.png"}
	if !slices.Equal(got, want) {
		t.Errorf("parts = %q, want %q", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(fetched, []string{"/photo.png"}) {
		t.Errorf("downloaded %q, want only /photo.png", fetched)
	}
}

// Neither multi-line content nor a status reply sent alongside search_messages
// may end the turn before the model has read the results and answered.
func TestSearchMessagesTurnAnswersFromResults(t *testing.T) {
	const (
		search = `{"id":"s1","type":"function","function":{"name":"search_messages","arguments":"{\"content\":\"pivo\"}"}}`
		status = `{"id":"r1","type":"function","function":{"name":"reply","arguments":"{\"content\":\"Moment, hledám.\"}"}}`
		answer = "roytak jde na pivo v osm."
	)
	searchStep := `{"role":"assistant","content":"","tool_calls":[` + search + `]}`
	for _, tc := range []struct {
		name        string
		steps       []string
		plainAnswer bool
		wantSent    []string
	}{
		{"multi-line content", []string{`{"role":"assistant","content":"Moment.\nProjdu historii.","tool_calls":[` + search + `]}`}, false, []string{answer}},
		{"status reply before search", []string{`{"role":"assistant","content":"","tool_calls":[` + status + `,` + search + `]}`}, false, []string{"Moment, hledám.", answer}},
		{"status reply after search", []string{`{"role":"assistant","content":"","tool_calls":[` + search + `,` + status + `]}`}, false, []string{"Moment, hledám.", answer}},
		{"more searches after status reply", []string{`{"role":"assistant","content":"","tool_calls":[` + status + `,` + search + `]}`, searchStep, searchStep}, false, []string{"Moment, hledám.", answer}},
		{"plain-text answer after status reply", []string{`{"role":"assistant","content":"","tool_calls":[` + status + `,` + search + `]}`}, true, []string{"Moment, hledám.", answer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finalStep := `{"role":"assistant","content":"","tool_calls":[{"id":"r2","type":"function","function":{"name":"reply","arguments":"{\"content\":\"` + answer + `\"}"}}]}`
			if tc.plainAnswer {
				finalStep = `{"role":"assistant","content":"` + answer + `"}`
			}
			steps := append(tc.steps, finalStep)
			a, rec := newContextTestAgent(t, config.ModeAll, `{"data":[]}`, nil, steps...)

			a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("101", "u2", "mach", "<@bot> kdy jde roytak na pivo?", time.Time{})})

			if !slices.Equal(rec.sent, tc.wantSent) {
				t.Errorf("sent = %q, want %q", rec.sent, tc.wantSent)
			}
			if len(rec.requests) <= len(tc.steps) || !strings.Contains(strings.Join(rec.requests[len(tc.steps)], "\n"), "roytak (<@1>) [m1]: na pivo jdu v osm") {
				t.Errorf("the model never saw the search results in its %d steps", len(rec.requests))
			}
		})
	}
}

// channelTransport answers Discord's GET /channels/{id} without a network.
type channelTransport map[string]*discordgo.Channel

func (t channelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ch, ok := t[req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]]
	if !ok {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{"message":"Unknown Channel","code":10003}`)), Header: http.Header{}, Request: req}, nil
	}
	body, err := json.Marshal(ch)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{"Content-Type": {"application/json"}}, Request: req}, nil
}

func TestThreadParentID(t *testing.T) {
	session, err := discordgo.New("Bot fake")
	if err != nil {
		t.Fatal(err)
	}
	if err := session.State.GuildAdd(&discordgo.Guild{ID: "g1", Channels: []*discordgo.Channel{
		{ID: "chan1", GuildID: "g1", Type: discordgo.ChannelTypeGuildText},
		{ID: "cachedThread", GuildID: "g1", Type: discordgo.ChannelTypeGuildPublicThread, ParentID: "chan1"},
	}}); err != nil {
		t.Fatal(err)
	}
	session.Client = &http.Client{Transport: channelTransport{
		"restPost": {ID: "restPost", GuildID: "g1", Type: discordgo.ChannelTypeGuildPublicThread, ParentID: "forum1"},
		"restText": {ID: "restText", GuildID: "g1", Type: discordgo.ChannelTypeGuildText, ParentID: "category1"},
		"dm1":      {ID: "dm1", Type: discordgo.ChannelTypeGuildPublicThread, ParentID: "chan1"},
	}}

	tests := []struct {
		name      string
		serverID  string
		channelID string
		want      string
	}{
		{"cached thread", "g1", "cachedThread", "chan1"},
		{"cached text channel", "g1", "chan1", ""},
		{"forum post fetched over REST", "g1", "restPost", "forum1"},
		{"text channel under category is not a thread", "g1", "restText", ""},
		{"unknown channel", "g1", "missing", ""},
		{"DM", "DM:user1", "dm1", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &ChannelAgent{channelID: tt.channelID, serverID: tt.serverID, resources: &AgentResources{Session: session}, logger: slog.Default()}
			if got := a.threadParentID(context.Background()); got != tt.want {
				t.Errorf("threadParentID() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatServerEmoji(t *testing.T) {
	emojis := []*discordgo.Emoji{
		{ID: "111", Name: "kek", Available: true},
		{ID: "222", Name: "wave", Animated: true, Available: true},
		{ID: "333", Name: "gone", Available: false},
	}
	got := formatServerEmoji(emojis, nil, nil)
	for _, want := range []string{":kek:", ":wave:"} {
		if !strings.Contains(got, want) {
			t.Errorf("expected %q in output, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "gone") {
		t.Errorf("unavailable emoji should be skipped, got:\n%s", got)
	}
}

func TestFormatServerEmojiListsAllOrNothing(t *testing.T) {
	if got := formatServerEmoji([]*discordgo.Emoji{{ID: "1", Name: "x", Available: false}}, nil, nil); got != "" {
		t.Errorf("expected empty output when no emoji are usable, got %q", got)
	}
	var many []*discordgo.Emoji
	for i := range 190 {
		many = append(many, &discordgo.Emoji{ID: fmt.Sprint(1000 + i), Name: fmt.Sprintf("e%d", i), Available: true})
	}
	if got := formatServerEmoji(many, nil, nil); !strings.HasSuffix(got, " :e189:") {
		t.Errorf("the last of 190 emoji is missing in:\n%s", got)
	}
}

func TestHistoryWithoutHabits(t *testing.T) {
	reply := func(args string) llm.Message {
		return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: "reply", Arguments: args}}}}
	}
	msgs := []llm.Message{
		{Role: "user", Content: "[Dec 11 15:36] roy (<@7>): hi <:kek:1> @ann (<@8>)"},
		{Role: "assistant", Content: "<@7> hello <:kek:1> at 10:30:45 :kek:, `:kek:`"},
		{Role: "assistant", Content: "<@8> roy says hi"},
		{Role: "assistant", Content: "<a:wave:2>"},
		reply(`{"content":"<@7> sure <:kek:1>, ask <@8>"}`),
		reply(`{"content":":kek:"}`),
	}
	before := fmt.Sprintf("%+v", msgs)
	session := newTestDiscordSession("bot1", "Vespra")
	if err := session.State.GuildAdd(&discordgo.Guild{ID: "g1", Emojis: []*discordgo.Emoji{{ID: "1", Name: "kek", Available: true}}}); err != nil {
		t.Fatal(err)
	}
	a := &ChannelAgent{serverID: "g1", resources: &AgentResources{Session: session}}

	want := []llm.Message{
		msgs[0],
		{Role: "assistant", Content: "hello at 10:30:45, `:kek:`"},
		msgs[2],
		msgs[3],
		reply(`{"content":"sure, ask <@8>"}`),
		msgs[5],
	}
	if got := a.historyWithoutHabits(msgs); fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if after := fmt.Sprintf("%+v", msgs); after != before {
		t.Errorf("history itself changed to %s", after)
	}
}

func TestQuoteOfTheBotHasNoEmojiOrLeadingTag(t *testing.T) {
	m := msg("why?")
	m.ReferencedMessage = &discordgo.Message{Author: &discordgo.User{ID: "bot", Username: "Vespra"}, Content: "<@1> because <:kek:1>"}
	want := `alice (<@1>) (replying to Vespra (<@bot>): "because"): why?`
	if got := historyUserContent(m.Message, "bot", "Vespra"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBuildSystemPromptListsGuildEmojiFromState(t *testing.T) {
	session := newTestDiscordSession("bot1", "Vespra")
	if err := session.State.GuildAdd(&discordgo.Guild{ID: "g1", Emojis: []*discordgo.Emoji{{ID: "111", Name: "kek", Available: true}}}); err != nil {
		t.Fatal(err)
	}
	a := &ChannelAgent{serverID: "g1", soulText: "You are a test bot.", resources: &AgentResources{Session: session}}
	if got, _ := a.buildSystemPrompt(&config.Config{}, config.ModeAll, "c1", nil, "Vespra", false); !strings.Contains(got, ":kek:") {
		t.Errorf("expected guild emoji in system prompt, got:\n%s", got)
	}

	dm := &ChannelAgent{serverID: "DM:u1", soulText: "You are a test bot.", resources: &AgentResources{Session: session}}
	if got, _ := dm.buildSystemPrompt(&config.Config{}, config.ModeAll, "c1", nil, "Vespra", false); strings.Contains(got, "Server emoji") {
		t.Errorf("DM prompt should not list server emoji, got:\n%s", got)
	}
}

func TestRecordReaction(t *testing.T) {
	user := llm.Message{Role: "user", Content: "mach (<@1>): tell me a joke"}
	reply := llm.Message{Role: "assistant", Content: "Why did the gopher cross the road?"}
	laugh := reactionNote{userLabel: "mach (<@1>)", emoji: "😂", snippet: "Why did the gopher cross the road?"}
	clap := reactionNote{userLabel: "roytak (<@2>)", emoji: ":clap:", snippet: "Why did the gopher cross the road?"}
	other := reactionNote{userLabel: "roytak (<@2>)", emoji: "👍", snippet: "Earlier message"}

	t.Run("adds a user note after the reply", func(t *testing.T) {
		got := recordReaction([]llm.Message{user, reply}, laugh, 20)
		want := `[reaction] mach (<@1>) reacted 😂 to your message: "Why did the gopher cross the road?"`
		if len(got) != 3 || got[2].Role != "user" || got[2].Content != want {
			t.Fatalf("got %+v, want trailing user note %q", got, want)
		}
		if got[1].Role != "assistant" || got[1].Content != reply.Content {
			t.Errorf("assistant reply changed: %+v", got[1])
		}
	})

	t.Run("merges reactions to the same message", func(t *testing.T) {
		got := recordReaction(recordReaction([]llm.Message{user, reply}, laugh, 20), clap, 20)
		want := `[reaction] mach (<@1>) reacted 😂, roytak (<@2>) reacted :clap: to your message: "Why did the gopher cross the road?"`
		if len(got) != 3 || got[2].Content != want {
			t.Fatalf("got %+v, want one merged note %q", got, want)
		}
	})

	t.Run("keeps reactions to different messages apart", func(t *testing.T) {
		got := recordReaction(recordReaction([]llm.Message{user, reply}, laugh, 20), other, 20)
		if len(got) != 4 || !strings.Contains(got[3].Content, `"Earlier message"`) {
			t.Fatalf("got %+v, want a second note", got)
		}
	})

	t.Run("does not merge into a real user message", func(t *testing.T) {
		got := recordReaction([]llm.Message{user}, laugh, 20)
		if len(got) != 2 || got[0].Content != user.Content {
			t.Fatalf("got %+v, want the user message untouched and a new note", got)
		}
	})

	t.Run("leaves empty history for backfill", func(t *testing.T) {
		if got := recordReaction(nil, laugh, 20); len(got) != 0 {
			t.Fatalf("got %+v, want empty history", got)
		}
	})

	t.Run("trim keeps history starting with a user message", func(t *testing.T) {
		got := recordReaction([]llm.Message{user, reply}, laugh, 2)
		if len(got) != 1 || got[0].Role != "user" || !strings.HasPrefix(got[0].Content, reactionNotePrefix) {
			t.Fatalf("got %+v, want only the note after trimming the orphaned reply", got)
		}
	})
}

func TestRecordPendingReactionsBeforeTurn(t *testing.T) {
	a := &ChannelAgent{
		cfgStore:   config.NewStoreFromConfig(&config.Config{Agent: config.TurnConfig{HistoryLimit: 20}}),
		reactionCh: make(chan reactionNote, 2),
		history: []llm.Message{
			{Role: "user", Content: "mach (<@1>): tell me a joke"},
			{Role: "assistant", Content: "Why did the gopher cross the road?"},
		},
	}
	a.reactionCh <- reactionNote{userLabel: "mach (<@1>)", emoji: "😂", snippet: "Why did the gopher cross the road?"}
	a.recordPendingReactions()
	if len(a.history) != 3 || !strings.Contains(a.history[2].Content, "reacted 😂") {
		t.Fatalf("queued reaction not in history before the turn: %+v", a.history)
	}
	if len(a.reactionCh) != 0 {
		t.Errorf("reaction channel not drained")
	}
}

func TestReactionSnippet(t *testing.T) {
	if got := reactionSnippet("  line one\nline two "); got != "line one line two" {
		t.Errorf("got %q", got)
	}
	if got := reactionSnippet(""); got != "(no text)" {
		t.Errorf("got %q", got)
	}
	if got := reactionSnippet(strings.Repeat("é", 100)); got != strings.Repeat("é", 80)+"…" {
		t.Errorf("got %q", got)
	}
}

type endlessSearchTool struct{ calls *int }

func (endlessSearchTool) Name() string                { return tools.ToolNameSearchMessages }
func (endlessSearchTool) Description() string         { return "Search the channel history." }
func (endlessSearchTool) Parameters() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t endlessSearchTool) Call(context.Context, json.RawMessage) (string, error) {
	*t.calls++
	return "25 more messages match.", nil
}

// A model that keeps searching as long as it may answers in plain text once its
// tool rounds are used up, as the production models do, also after a status
// reply, and history keeps the request and the answer although the turn is
// longer than the history limit.
func TestTurnAnswersWhenToolRoundsRunOut(t *testing.T) {
	const answer = "Tohle jsem stihl najít."
	for _, tc := range []struct {
		name   string
		status bool
		want   []string
	}{
		{name: "without status reply", want: []string{answer}},
		{name: "after status reply", status: true, want: []string{"Moment, hledám.", answer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var round int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var body struct {
					Tools []llm.ToolDefinition `json:"tools"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode request: %v", err)
				}
				round++
				switch {
				case len(body.Tools) == 1 && body.Tools[0].Function.Name == tools.ToolNameReply:
					fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, answer)
				case round == 1 && tc.status:
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"r1","type":"function","function":{"name":"reply","arguments":"{\"content\":\"Moment, hledám.\"}"}},{"id":"s1","type":"function","function":{"name":"search_messages","arguments":"{}"}}]}}]}`)
				default:
					fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"s%d","type":"function","function":{"name":"search_messages","arguments":"{}"}}]}}]}`, round)
				}
			}))
			defer srv.Close()

			cfg := &config.Config{
				LLM:   config.LLMConfig{BaseURL: srv.URL, Model: "main-model", RequestTimeoutSeconds: 5},
				Agent: config.TurnConfig{HistoryLimit: 20, MaxToolIterations: 10, MaxReplyParts: 2},
			}
			store := config.NewStoreFromConfig(cfg)
			client := llm.New(store)
			mem, err := memory.New(&config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")}, client)
			if err != nil {
				t.Fatalf("memory.New: %v", err)
			}
			a := &ChannelAgent{channelID: "c1", serverID: "s1", cfgStore: store, llm: client, resources: &AgentResources{Memory: mem}, logger: slog.Default()}

			var sent []string
			send := func(s string) error {
				sent = append(sent, s)
				return nil
			}
			searches := 0
			reg := tools.NewDefaultRegistry(nil, "", 0, 0, send, nil, nil, nil, cfg.Agent.MaxReplyParts)
			reg.Register(endlessSearchTool{calls: &searches})
			request := llm.Message{Role: "user", Content: "mach (<@1>): <@bot> sepiš celou story"}
			a.processTurn(context.Background(), cfg, turnParams{
				mode:         config.ModeMention,
				systemPrompt: "system",
				sendFn:       send,
				reg:          reg,
				llmMsgs:      []llm.Message{request},
				userMsgText:  request.Content,
				addressed:    true,
			})

			if !slices.Equal(sent, tc.want) {
				t.Errorf("sent %q, want %q", sent, tc.want)
			}
			if searches != 10 {
				t.Errorf("searched %d times, want 10", searches)
			}
			want := []llm.Message{request, {Role: "assistant", Content: answer}}
			if !slices.EqualFunc(a.history, want, func(got, want llm.Message) bool {
				return got.Role == want.Role && got.Content == want.Content
			}) {
				t.Errorf("history = %+v, want the request and the answer", a.history)
			}
		})
	}
}

// Attached images download several at once, but the model gets them in the
// order they were posted, each once, without the one that failed.
func TestAttachedImagesDownloadTogetherInOrder(t *testing.T) {
	var running, most atomic.Int32
	allSlotsTaken := make(chan struct{})
	reportOnce := sync.OnceFunc(func() { close(allSlotsTaken) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := running.Add(1)
		defer running.Add(-1)
		for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
		}
		if now == maxImageDownloads {
			reportOnce()
		}
		select {
		case <-allSlotsTaken:
		case <-time.After(2 * time.Second):
		}
		if r.URL.Path == "/2.png" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, "\x89PNG\r\n\x1a\n"+r.URL.Path)
	}))
	defer srv.Close()
	image := func(i int) *discordgo.MessageAttachment {
		return attachment("image/png", fmt.Sprintf("%s/%d.png", srv.URL, i))
	}
	m := msg("look", image(0), image(1), image(2), image(1), image(3))
	m.ReferencedMessage = &discordgo.Message{Attachments: []*discordgo.MessageAttachment{image(4), image(0)}}

	parts := buildUserMessage(context.Background(), srv.Client(), &imageCache{}, m, "", "").ContentParts

	var got []string
	for _, p := range parts {
		if p.ImageURL != nil {
			got = append(got, strings.TrimPrefix(p.ImageURL.SourceURL, srv.URL))
		}
	}
	if want := []string{"/0.png", "/1.png", "/3.png", "/4.png"}; !slices.Equal(got, want) {
		t.Errorf("images = %q, want %q", got, want)
	}
	if most.Load() != maxImageDownloads {
		t.Errorf("%d downloads ran at once, want %d", most.Load(), maxImageDownloads)
	}
}
