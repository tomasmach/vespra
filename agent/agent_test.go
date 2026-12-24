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

func attachmentWithSize(contentType, url string, size int) *discordgo.MessageAttachment {
	return &discordgo.MessageAttachment{ContentType: contentType, URL: url, Size: size}
}

// imageServer starts a test HTTP server that serves fakeData for any request.
// Returns the server and a cleanup func.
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

	m := buildUserMessage(context.Background(), srv.Client(), msg("look", attachment("image/webp", srv.URL+"/shot.webp")), "", "")

	var got string
	if len(m.ContentParts) == 2 && m.ContentParts[1].ImageURL != nil {
		got = m.ContentParts[1].ImageURL.URL
	}
	if want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png); got != want {
		t.Errorf("image part = %q, want %q", got, want)
	}
}

func TestBuildUserMessageTextOnly(t *testing.T) {
	m := buildUserMessage(context.Background(), nil, msg("hello"), "", "")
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

func TestBuildUserMessageWithImage(t *testing.T) {
	fakeData := []byte("fake png bytes")
	srv, cleanup := imageServer(t, fakeData)
	defer cleanup()

	a := attachment("image/png", srv.URL+"/img.png")
	m := buildUserMessage(context.Background(), srv.Client(), msg("look", a), "", "")
	if len(m.ContentParts) != 2 {
		t.Fatalf("expected 2 content parts, got %d", len(m.ContentParts))
	}
	if m.ContentParts[0].Type != "text" {
		t.Errorf("expected first part type=text, got %q", m.ContentParts[0].Type)
	}
	if m.ContentParts[1].Type != "image_url" {
		t.Errorf("expected second part type=image_url, got %q", m.ContentParts[1].Type)
	}
	wantURL := fmt.Sprintf("data:image/png;base64,%s", base64.StdEncoding.EncodeToString(fakeData))
	if m.ContentParts[1].ImageURL.URL != wantURL {
		t.Errorf("unexpected image URL: %q", m.ContentParts[1].ImageURL.URL)
	}
}

func TestBuildUserMessageNamesNonImageAttachment(t *testing.T) {
	pdf := &discordgo.MessageAttachment{ContentType: "application/pdf", URL: "https://cdn.example.com/doc.pdf", Filename: "doc.pdf"}
	m := buildUserMessage(context.Background(), nil, msg("file", pdf), "", "")
	if len(m.ContentParts) != 0 {
		t.Errorf("expected no content parts for non-image, got %d", len(m.ContentParts))
	}
	if m.Content != "alice (<@1>): file [file: doc.pdf]" {
		t.Errorf("unexpected content: %q", m.Content)
	}
}

func TestBuildUserMessageMixedAttachments(t *testing.T) {
	fakeData := []byte("fake image bytes")
	srv, cleanup := imageServer(t, fakeData)
	defer cleanup()

	m := buildUserMessage(context.Background(), srv.Client(), msg("mixed",
		attachment("image/jpeg", srv.URL+"/photo.jpg"),
		attachment("application/pdf", "https://cdn.example.com/doc.pdf"),
		attachment("image/webp", srv.URL+"/pic.webp"),
	), "", "")
	if len(m.ContentParts) != 3 { // text + 2 images
		t.Fatalf("expected 3 content parts (text + 2 images), got %d", len(m.ContentParts))
	}
}

func TestBuildUserMessageImageDownloadFails(t *testing.T) {
	// Use an unreachable URL to simulate download failure
	a := attachment("image/png", "http://127.0.0.1:1") // nothing listening
	m := buildUserMessage(context.Background(), &http.Client{}, msg("look", a), "", "")
	// All images failed → falls back to plain text
	if len(m.ContentParts) != 0 {
		t.Errorf("expected no content parts when download fails, got %d", len(m.ContentParts))
	}
	if m.Content != "alice (<@1>): look [image]" {
		t.Errorf("unexpected content: %q", m.Content)
	}
}

func TestBuildUserMessageEmptyText(t *testing.T) {
	fakeData := []byte("fake gif bytes")
	srv, cleanup := imageServer(t, fakeData)
	defer cleanup()

	m := buildUserMessage(context.Background(), srv.Client(), msg("", attachment("image/gif", srv.URL+"/anim.gif")), "", "")
	if len(m.ContentParts) != 2 {
		t.Fatalf("expected 2 parts, got %d", len(m.ContentParts))
	}
	// the text part names the author and what the message carries
	if m.ContentParts[0].Text != "alice (<@1>): [image]" {
		t.Errorf("unexpected text part: %q", m.ContentParts[0].Text)
	}
	if !strings.HasPrefix(m.ContentParts[1].ImageURL.URL, "data:image/gif;base64,") {
		t.Errorf("expected base64 data URL, got: %q", m.ContentParts[1].ImageURL.URL)
	}
}

func TestHistoryUserContentNoReply(t *testing.T) {
	m := &discordgo.Message{
		Author:  &discordgo.User{ID: "1", Username: "alice"},
		Content: "hello",
	}
	got := historyUserContent(m, "", "")
	want := "alice (<@1>): hello"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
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
	m := &discordgo.Message{
		Author:  &discordgo.User{ID: "1", Username: "alice"},
		Content: "I agree",
		ReferencedMessage: &discordgo.Message{
			Author:  &discordgo.User{ID: "2", Username: "bob"},
			Content: "What do you think?",
		},
	}
	got := historyUserContent(m, "", "")
	want := `alice (<@1>) (replying to bob (<@2>): "What do you think?"): I agree`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHistoryUserContentReplyWithImageOnly(t *testing.T) {
	m := &discordgo.Message{
		Author:  &discordgo.User{ID: "1", Username: "alice"},
		Content: "nice",
		ReferencedMessage: &discordgo.Message{
			Author:  &discordgo.User{ID: "2", Username: "bob"},
			Content: "",
			Attachments: []*discordgo.MessageAttachment{
				{ContentType: "image/png", URL: "https://cdn.example.com/img.png"},
			},
		},
	}
	got := historyUserContent(m, "", "")
	want := `alice (<@1>) (replying to bob (<@2>): "[image]"): nice`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHistoryUserContentReplyNoAuthor(t *testing.T) {
	// ReferencedMessage exists but author is nil (deleted user) — should not panic
	m := &discordgo.Message{
		Author:            &discordgo.User{ID: "1", Username: "alice"},
		Content:           "hello",
		ReferencedMessage: &discordgo.Message{},
	}
	got := historyUserContent(m, "", "")
	want := "alice (<@1>): hello"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBuildUserMessageReferencedImage(t *testing.T) {
	fakeData := []byte("fake ref image bytes")
	srv, cleanup := imageServer(t, fakeData)
	defer cleanup()

	refMsg := &discordgo.Message{
		Author:  &discordgo.User{ID: "2", Username: "bob"},
		Content: "",
		Attachments: []*discordgo.MessageAttachment{
			{ContentType: "image/jpeg", URL: srv.URL + "/ref.jpg"},
		},
	}
	m := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Content:           "look at this",
			Author:            &discordgo.User{ID: "1", Username: "alice"},
			ReferencedMessage: refMsg,
		},
	}
	result := buildUserMessage(context.Background(), srv.Client(), m, "", "")
	if len(result.ContentParts) != 2 {
		t.Fatalf("expected 2 content parts (text + ref image), got %d", len(result.ContentParts))
	}
	if result.ContentParts[0].Type != "text" {
		t.Errorf("expected first part type=text, got %q", result.ContentParts[0].Type)
	}
	if result.ContentParts[1].Type != "image_url" {
		t.Errorf("expected second part type=image_url, got %q", result.ContentParts[1].Type)
	}
	wantURL := fmt.Sprintf("data:image/jpeg;base64,%s", base64.StdEncoding.EncodeToString(fakeData))
	if result.ContentParts[1].ImageURL.URL != wantURL {
		t.Errorf("unexpected image URL: %q", result.ContentParts[1].ImageURL.URL)
	}
}

func TestCollectImageDataURLsIncludesCurrentAndReferencedAttachments(t *testing.T) {
	currentData := []byte("current image")
	refData := []byte("referenced image")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/current.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(currentData)
		case "/ref.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(refData)
		default:
			t.Fatalf("unexpected image request path %q", r.URL.Path)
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
		},
		ReferencedMessage: refMsg,
	}

	got := collectImageDataURLs(context.Background(), srv.Client(), m)

	wantCurrent := fmt.Sprintf("data:image/png;base64,%s", base64.StdEncoding.EncodeToString(currentData))
	wantRef := fmt.Sprintf("data:image/jpeg;base64,%s", base64.StdEncoding.EncodeToString(refData))
	if len(got) != 2 {
		t.Fatalf("expected 2 image data URLs, got %d: %#v", len(got), got)
	}
	if got[0] != wantCurrent {
		t.Errorf("first image URL = %q, want %q", got[0], wantCurrent)
	}
	if got[1] != wantRef {
		t.Errorf("second image URL = %q, want %q", got[1], wantRef)
	}
}

// msgAt creates a MessageCreate with the given username, content, and timestamp.
func msgAt(username, content string, ts time.Time) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Content:   content,
			Author:    &discordgo.User{ID: username, Username: username},
			Timestamp: ts,
		},
	}
}

func TestBuildCombinedContentHeader(t *testing.T) {
	now := time.Now()
	msgs := []*discordgo.MessageCreate{
		msgAt("alice", "hello", now),
		msgAt("bob", "world", now),
		msgAt("alice", "again", now),
	}
	got := buildCombinedContent(msgs, "", "")
	firstLine := strings.Split(got, "\n")[0]
	want := "[3 messages arrived rapidly in quick succession]"
	if firstLine != want {
		t.Errorf("got header %q, want %q", firstLine, want)
	}
}

func TestBuildCombinedContentMessageLines(t *testing.T) {
	now := time.Now()
	msgs := []*discordgo.MessageCreate{
		msgAt("alice", "hello", now),
		msgAt("bob", "world", now),
		msgAt("alice", "again", now),
	}
	got := buildCombinedContent(msgs, "", "")
	lines := strings.Split(got, "\n")
	// lines[0] = header, lines[1] = blank, lines[2..4] = messages
	if len(lines) != 5 {
		t.Fatalf("expected 5 lines, got %d: %q", len(lines), got)
	}
	if lines[1] != "" {
		t.Errorf("expected blank separator line, got %q", lines[1])
	}
	sent := "[" + now.Format(messageTimeLayout) + "] "
	for i, want := range []string{"alice (<@alice>): hello", "bob (<@bob>): world", "alice (<@alice>): again"} {
		if lines[i+2] != sent+want {
			t.Errorf("expected %q, got %q", sent+want, lines[i+2])
		}
	}
}

func TestBuildCombinedContentTimestampOnlyWhenGapAtLeastOneSecond(t *testing.T) {
	base := time.Now()
	msgs := []*discordgo.MessageCreate{
		msgAt("alice", "first", base),
		msgAt("bob", "quick", base.Add(500*time.Millisecond)),
		msgAt("alice", "later", base.Add(2*time.Second)),
	}
	got := buildCombinedContent(msgs, "", "")
	lines := strings.Split(got, "\n")
	// lines[2] = first message (no timestamp, it is the reference)
	// lines[3] = second message (gap < 1s, no timestamp)
	// lines[4] = third message (gap >= 1s, timestamp appended)
	if strings.Contains(lines[2], "(+") {
		t.Errorf("first message should not have timestamp, got %q", lines[2])
	}
	if strings.Contains(lines[3], "(+") {
		t.Errorf("second message (gap < 1s) should not have timestamp, got %q", lines[3])
	}
	if !strings.HasSuffix(lines[4], "(+2s)") {
		t.Errorf("third message (gap 2s) should end with (+2s), got %q", lines[4])
	}
}

func TestBuildCombinedContentSingleMessage(t *testing.T) {
	// handleMessages delegates to handleMessage for single messages, but
	// buildCombinedContent itself should still work correctly with one message.
	now := time.Now()
	msgs := []*discordgo.MessageCreate{
		msgAt("alice", "solo", now),
	}
	got := buildCombinedContent(msgs, "", "")
	if !strings.HasPrefix(got, "[1 messages arrived rapidly in quick succession]") {
		t.Errorf("unexpected output for single message: %q", got)
	}
	if !strings.Contains(got, "alice (<@alice>): solo") {
		t.Errorf("expected message line in output, got %q", got)
	}
	// No timestamp suffix for the only (first) message
	if strings.Contains(got, "(+") {
		t.Errorf("single message should not have timestamp suffix, got %q", got)
	}
}

func TestHistoryUserContentReplyWithVideoOnly(t *testing.T) {
	m := &discordgo.Message{
		Author:  &discordgo.User{ID: "1", Username: "alice"},
		Content: "nice",
		ReferencedMessage: &discordgo.Message{
			Author:  &discordgo.User{ID: "2", Username: "bob"},
			Content: "",
			Attachments: []*discordgo.MessageAttachment{
				{ContentType: "video/mp4", URL: "https://cdn.example.com/clip.mp4"},
			},
		},
	}
	got := historyUserContent(m, "", "")
	want := `alice (<@1>) (replying to bob (<@2>): "[video]"): nice`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHistoryUserContentReplyWithImageAndVideo(t *testing.T) {
	m := &discordgo.Message{
		Author:  &discordgo.User{ID: "1", Username: "alice"},
		Content: "cool",
		ReferencedMessage: &discordgo.Message{
			Author:  &discordgo.User{ID: "2", Username: "bob"},
			Content: "",
			Attachments: []*discordgo.MessageAttachment{
				{ContentType: "image/png", URL: "https://cdn.example.com/img.png"},
				{ContentType: "video/mp4", URL: "https://cdn.example.com/clip.mp4"},
			},
		},
	}
	got := historyUserContent(m, "", "")
	want := `alice (<@1>) (replying to bob (<@2>): "[image], [video]"): cool`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBuildUserMessageWithVideo(t *testing.T) {
	fakeData := []byte("fake video bytes")
	srv, cleanup := imageServer(t, fakeData)
	defer cleanup()

	a := attachment("video/mp4", srv.URL+"/clip.mp4")
	m := buildUserMessage(context.Background(), srv.Client(), msg("watch this", a), "", "")
	if len(m.ContentParts) != 2 {
		t.Fatalf("expected 2 content parts, got %d", len(m.ContentParts))
	}
	if m.ContentParts[0].Type != "text" {
		t.Errorf("expected first part type=text, got %q", m.ContentParts[0].Type)
	}
	if m.ContentParts[1].Type != "video_url" {
		t.Errorf("expected second part type=video_url, got %q", m.ContentParts[1].Type)
	}
	wantURL := fmt.Sprintf("data:video/mp4;base64,%s", base64.StdEncoding.EncodeToString(fakeData))
	if m.ContentParts[1].VideoURL.URL != wantURL {
		t.Errorf("unexpected video URL: %q", m.ContentParts[1].VideoURL.URL)
	}
}

func TestBuildUserMessageReferencedVideo(t *testing.T) {
	fakeData := []byte("fake ref video bytes")
	srv, cleanup := imageServer(t, fakeData)
	defer cleanup()

	refMsg := &discordgo.Message{
		Author:  &discordgo.User{ID: "2", Username: "bob"},
		Content: "",
		Attachments: []*discordgo.MessageAttachment{
			{ContentType: "video/mp4", URL: srv.URL + "/ref.mp4"},
		},
	}
	m := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Content:           "check this out",
			Author:            &discordgo.User{ID: "1", Username: "alice"},
			ReferencedMessage: refMsg,
		},
	}
	result := buildUserMessage(context.Background(), srv.Client(), m, "", "")
	if len(result.ContentParts) != 2 {
		t.Fatalf("expected 2 content parts (text + ref video), got %d", len(result.ContentParts))
	}
	if result.ContentParts[0].Type != "text" {
		t.Errorf("expected first part type=text, got %q", result.ContentParts[0].Type)
	}
	if result.ContentParts[1].Type != "video_url" {
		t.Errorf("expected second part type=video_url, got %q", result.ContentParts[1].Type)
	}
	wantURL := fmt.Sprintf("data:video/mp4;base64,%s", base64.StdEncoding.EncodeToString(fakeData))
	if result.ContentParts[1].VideoURL.URL != wantURL {
		t.Errorf("unexpected video URL: %q", result.ContentParts[1].VideoURL.URL)
	}
}

func TestBuildUserMessageVideoSkippedWhenTooLarge(t *testing.T) {
	srv, cleanup := imageServer(t, []byte("fake video bytes"))
	defer cleanup()

	a := attachmentWithSize("video/mp4", srv.URL+"/huge.mp4", maxVideoBytes+1)
	m := buildUserMessage(context.Background(), srv.Client(), msg("big video", a), "", "")
	if len(m.ContentParts) != 0 {
		t.Errorf("expected no content parts for oversized video, got %d", len(m.ContentParts))
	}
	if m.Content != "alice (<@1>): big video [video]" {
		t.Errorf("unexpected content: %q", m.Content)
	}
}

func TestHasGifEmbeds(t *testing.T) {
	gifv := &discordgo.Message{
		Embeds: []*discordgo.MessageEmbed{
			{Type: discordgo.EmbedTypeGifv, Thumbnail: &discordgo.MessageEmbedThumbnail{URL: "https://tenor.com/thumb.jpg"}},
		},
	}
	if !hasGifEmbeds(gifv) {
		t.Error("expected hasGifEmbeds=true for gifv embed with thumbnail")
	}

	noThumb := &discordgo.Message{
		Embeds: []*discordgo.MessageEmbed{
			{Type: discordgo.EmbedTypeGifv},
		},
	}
	if hasGifEmbeds(noThumb) {
		t.Error("expected hasGifEmbeds=false for gifv embed without thumbnail")
	}

	rich := &discordgo.Message{
		Embeds: []*discordgo.MessageEmbed{
			{Type: discordgo.EmbedTypeRich, Thumbnail: &discordgo.MessageEmbedThumbnail{URL: "https://example.com/img.jpg"}},
		},
	}
	if hasGifEmbeds(rich) {
		t.Error("expected hasGifEmbeds=false for non-gifv embed")
	}

	empty := &discordgo.Message{}
	if hasGifEmbeds(empty) {
		t.Error("expected hasGifEmbeds=false for message with no embeds")
	}
}

func TestHistoryUserContentReplyWithGif(t *testing.T) {
	m := &discordgo.Message{
		Author:  &discordgo.User{ID: "1", Username: "alice"},
		Content: "look",
		ReferencedMessage: &discordgo.Message{
			Author:  &discordgo.User{ID: "2", Username: "bob"},
			Content: "",
			Embeds: []*discordgo.MessageEmbed{
				{Type: discordgo.EmbedTypeGifv, Thumbnail: &discordgo.MessageEmbedThumbnail{URL: "https://tenor.com/thumb.jpg"}},
			},
		},
	}
	got := historyUserContent(m, "", "")
	want := `alice (<@1>) (replying to bob (<@2>): "[gif]"): look`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBuildUserMessageWithGifEmbed(t *testing.T) {
	fakeData := []byte("fake jpeg thumbnail bytes")
	srv, cleanup := imageServer(t, fakeData)
	defer cleanup()

	gifMsg := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Content: "check this gif",
			Author:  &discordgo.User{ID: "1", Username: "alice"},
			Embeds: []*discordgo.MessageEmbed{
				{
					Type: discordgo.EmbedTypeGifv,
					Thumbnail: &discordgo.MessageEmbedThumbnail{
						ProxyURL: srv.URL + "/thumb.jpg",
						URL:      "https://tenor.com/original.gif",
					},
				},
			},
		},
	}
	m := buildUserMessage(context.Background(), srv.Client(), gifMsg, "", "")
	if len(m.ContentParts) != 2 {
		t.Fatalf("expected 2 content parts (text + gif thumbnail), got %d", len(m.ContentParts))
	}
	if m.ContentParts[0].Type != "text" {
		t.Errorf("expected first part type=text, got %q", m.ContentParts[0].Type)
	}
	if m.ContentParts[1].Type != "image_url" {
		t.Errorf("expected second part type=image_url, got %q", m.ContentParts[1].Type)
	}
	if m.ContentParts[1].ImageURL == nil {
		t.Fatal("expected non-nil ImageURL")
	}
	if !strings.HasPrefix(m.ContentParts[1].ImageURL.URL, "data:") {
		t.Errorf("expected base64 data URL, got: %q", m.ContentParts[1].ImageURL.URL)
	}
}

func TestBuildUserMessageGifEmbedNoThumbnail(t *testing.T) {
	gifMsg := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Content: "a gif with no thumbnail",
			Author:  &discordgo.User{ID: "1", Username: "alice"},
			Embeds: []*discordgo.MessageEmbed{
				{Type: discordgo.EmbedTypeGifv}, // nil Thumbnail
			},
		},
	}
	m := buildUserMessage(context.Background(), nil, gifMsg, "", "")
	if len(m.ContentParts) != 0 {
		t.Errorf("expected no content parts for gifv embed with nil thumbnail, got %d", len(m.ContentParts))
	}
	if m.Content != "alice (<@1>): a gif with no thumbnail" {
		t.Errorf("unexpected content: %q", m.Content)
	}
}

func TestBuildCombinedUserMessageWithGifEmbed(t *testing.T) {
	fakeData := []byte("fake jpeg thumbnail bytes")
	srv, cleanup := imageServer(t, fakeData)
	defer cleanup()

	gifMsg := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Content: "check this gif",
			Author:  &discordgo.User{ID: "1", Username: "alice"},
			Embeds: []*discordgo.MessageEmbed{
				{
					Type: discordgo.EmbedTypeGifv,
					Thumbnail: &discordgo.MessageEmbedThumbnail{
						ProxyURL: srv.URL + "/thumb.jpg",
						URL:      "https://tenor.com/original.gif",
					},
				},
			},
		},
	}
	plainMsg := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Content: "just a regular message",
			Author:  &discordgo.User{ID: "2", Username: "bob"},
		},
	}

	a := &ChannelAgent{httpClient: srv.Client()}
	m := a.buildCombinedUserMessage(context.Background(), []*discordgo.MessageCreate{gifMsg, plainMsg}, "", "")

	if len(m.ContentParts) == 0 {
		t.Fatal("expected ContentParts to be non-empty")
	}
	if m.ContentParts[0].Type != "text" {
		t.Errorf("expected first part type=text, got %q", m.ContentParts[0].Type)
	}
	hasImageURL := false
	for _, part := range m.ContentParts {
		if part.Type == "image_url" {
			hasImageURL = true
			if part.ImageURL == nil {
				t.Fatal("expected non-nil ImageURL")
			}
			if !strings.HasPrefix(part.ImageURL.URL, "data:") {
				t.Errorf("expected base64 data URL, got: %q", part.ImageURL.URL)
			}
		}
	}
	if !hasImageURL {
		t.Error("expected an image_url part for the GIF thumbnail")
	}
}

func TestBuildCombinedUserMessageIncludesReferencedImageOnce(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Write([]byte("screenshot bytes")) //nolint:errcheck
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

	a := &ChannelAgent{httpClient: srv.Client()}
	m := a.buildCombinedUserMessage(context.Background(), []*discordgo.MessageCreate{
		msg(":DDDDD"),
		reply("read the comments in the picture"),
		reply("and draw those people"),
	}, "", "")

	if len(m.ContentParts) != 2 {
		t.Fatalf("expected text + 1 referenced image, got %d parts", len(m.ContentParts))
	}
	if m.ContentParts[1].Type != "image_url" {
		t.Errorf("expected second part type=image_url, got %q", m.ContentParts[1].Type)
	}
	if requests != 1 {
		t.Errorf("expected the shared referenced image to be downloaded once, got %d requests", requests)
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
// fakeGateway, as handleMessage does. It returns the replies sent to Discord.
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
	mediaDescription := a.prepareMedia(ctx, cfg, &userMsg)
	a.processTurn(ctx, cfg, turnParams{
		mode:             config.ModeAll,
		systemPrompt:     "system",
		sendFn:           send,
		reg:              tools.NewReplyOnlyRegistry(send, func(string) error { return nil }, cfg.Agent.MaxReplyParts),
		llmMsgs:          []llm.Message{userMsg},
		userMsgText:      "mach: read the comments in the picture",
		addressed:        true,
		mediaDescription: mediaDescription,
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
	if vision := chatsFor(chats(), "vision-model"); len(vision) != 1 || !strings.Contains(vision[0].body, "SCREENSHOT") {
		t.Errorf("expected one vision-model description of the image for history, got %v", vision)
	}
	assertHistoryRemembersMedia(t, a.history)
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

func TestShouldSuppressSmartMode(t *testing.T) {
	tests := []struct {
		name            string
		mode            string
		hasContent      bool
		replied         bool
		reacted         bool
		addressed       bool
		internal        bool
		webSearch       bool
		imageGen        bool
		directedAtOther bool
		want            bool
	}{
		{
			name:       "normal suppression: smart, non-addressed, no flags",
			mode:       "smart",
			hasContent: true,
			want:       true,
		},
		{
			name:       "internal messages not suppressed",
			mode:       "smart",
			hasContent: true,
			internal:   true,
			want:       false,
		},
		{
			name:       "web search not suppressed",
			mode:       "smart",
			hasContent: true,
			webSearch:  true,
			want:       false,
		},
		{
			name:       "image gen not suppressed",
			mode:       "smart",
			hasContent: true,
			imageGen:   true,
			want:       false,
		},
		{
			name:       "addressed not suppressed",
			mode:       "smart",
			hasContent: true,
			addressed:  true,
			want:       false,
		},
		{
			// Vision responses no longer bypass suppression — the vision model
			// is a pre-processing step, not the main chat model.
			name:       "image message suppressed in smart mode like any other",
			mode:       "smart",
			hasContent: true,
			want:       true,
		},
		{
			name:       "non-smart mode not suppressed",
			mode:       "always",
			hasContent: true,
			want:       false,
		},
		{
			name:       "replied not suppressed",
			mode:       "smart",
			hasContent: true,
			replied:    true,
			want:       false,
		},
		{
			// Reacted=true means the bot only reacted (emoji) and did not reply.
			// A react-only turn still suppresses smart mode — there is no text
			// response to deliver, so suppression is correct behaviour.
			name:       "reacted does not prevent suppression",
			mode:       "smart",
			hasContent: true,
			reacted:    true,
			want:       true,
		},
		{
			name: "no content not suppressed",
			mode: "smart",
			want: false,
		},
		{
			name:            "directed at other suppresses even with web search",
			mode:            "smart",
			hasContent:      true,
			webSearch:       true,
			directedAtOther: true,
			want:            true,
		},
		{
			name:            "directed at other suppresses even with image gen",
			mode:            "smart",
			hasContent:      true,
			imageGen:        true,
			directedAtOther: true,
			want:            true,
		},
		{
			name:            "directed at other does not override addressed",
			mode:            "smart",
			hasContent:      true,
			addressed:       true,
			directedAtOther: true,
			want:            false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := tools.NewRegistry()
			reg.Replied = tt.replied
			reg.Reacted = tt.reacted
			reg.WebSearchCalled = tt.webSearch
			reg.ImageGenCalled = tt.imageGen
			got := shouldSuppressSmartMode(tt.mode, tt.hasContent, reg, tt.addressed, tt.internal, tt.directedAtOther)
			if got != tt.want {
				t.Errorf("shouldSuppressSmartMode() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSendAllowed(t *testing.T) {
	cfgStore := config.NewStoreFromConfig(&config.Config{
		Agent: config.TurnConfig{
			SendRateLimit:         3,
			SendRateWindowSeconds: 60,
		},
	})
	a := &ChannelAgent{cfgStore: cfgStore}

	// First 3 sends are allowed.
	for i := 0; i < 3; i++ {
		if !a.sendAllowed() {
			t.Fatalf("send %d should be allowed", i+1)
		}
	}

	// 4th send exceeds the limit.
	if a.sendAllowed() {
		t.Error("4th send should be rate-limited")
	}
}

func TestSendAllowedWindowExpiry(t *testing.T) {
	cfgStore := config.NewStoreFromConfig(&config.Config{
		Agent: config.TurnConfig{
			SendRateLimit:         2,
			SendRateWindowSeconds: 1,
		},
	})
	a := &ChannelAgent{cfgStore: cfgStore}

	// Fill the window.
	a.sendAllowed()
	a.sendAllowed()
	if a.sendAllowed() {
		t.Fatal("should be rate-limited after 2 sends")
	}

	// Backdate timestamps to simulate window expiry.
	for i := range a.sendTimestamps {
		a.sendTimestamps[i] = a.sendTimestamps[i].Add(-2 * time.Second)
	}

	if !a.sendAllowed() {
		t.Error("send should be allowed after window expires")
	}
}

func TestBuildSystemPromptSmartAddressed(t *testing.T) {
	a := &ChannelAgent{soulText: "You are a test bot."}
	cfg := &config.Config{}
	got := a.buildSystemPrompt(cfg, "smart", "test-chan", nil, "TestBot", true, false)
	if !strings.Contains(got, "MUST respond") {
		t.Errorf("expected smart+addressed prompt to contain 'MUST respond', got:\n%s", got)
	}
}

func TestBuildSystemPromptSmartNotAddressed(t *testing.T) {
	a := &ChannelAgent{soulText: "You are a test bot."}
	cfg := &config.Config{}
	got := a.buildSystemPrompt(cfg, "smart", "test-chan", nil, "TestBot", false, false)
	if !strings.Contains(got, "Decide whether to respond") {
		t.Errorf("expected smart+not-addressed prompt to contain 'Decide whether to respond', got:\n%s", got)
	}
}

func TestBuildSystemPromptNonSmart(t *testing.T) {
	a := &ChannelAgent{soulText: "You are a test bot."}
	cfg := &config.Config{}
	got := a.buildSystemPrompt(cfg, "always", "test-chan", nil, "TestBot", false, false)
	if strings.Contains(got, "smart mode") {
		t.Errorf("non-smart prompt should not contain 'smart mode', got:\n%s", got)
	}
}

func TestBuildSystemPromptSmartDirectedAtOther(t *testing.T) {
	a := &ChannelAgent{soulText: "You are a test bot."}
	cfg := &config.Config{}
	got := a.buildSystemPrompt(cfg, "smart", "test-chan", nil, "TestBot", false, true)
	if !strings.Contains(got, "MUST stay silent") {
		t.Errorf("expected directed-at-other prompt to contain 'MUST stay silent', got:\n%s", got)
	}
	if !strings.Contains(got, "directed at another") {
		t.Errorf("expected directed-at-other prompt to contain 'directed at another', got:\n%s", got)
	}
}

func TestBuildSystemPromptSmartAddressedOverridesDirectedAtOther(t *testing.T) {
	a := &ChannelAgent{soulText: "You are a test bot."}
	cfg := &config.Config{}
	got := a.buildSystemPrompt(cfg, "smart", "test-chan", nil, "TestBot", true, true)
	if !strings.Contains(got, "MUST respond") {
		t.Errorf("addressed should override directedAtOther, expected 'MUST respond', got:\n%s", got)
	}
	if strings.Contains(got, "MUST stay silent") {
		t.Errorf("addressed should override directedAtOther, should not contain 'MUST stay silent', got:\n%s", got)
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
		got := a.buildSystemPrompt(&config.Config{}, "mention", "test-chan", nil, "TestBot", true, false)
		if strings.Contains(got, rule) != tc.want {
			t.Errorf("serverID %q: prompt contains %q = %v, want %v", tc.serverID, rule, !tc.want, tc.want)
		}
	}
}

func TestIsDirectedAtOther(t *testing.T) {
	const botID = "bot123"
	const botName = "Machmonstrum"

	tests := []struct {
		name string
		msg  *discordgo.MessageCreate
		want bool
	}{
		{
			name: "Discord mention of other user only",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID:  "g1",
				Content:  "<@999> dáme fotbálek?",
				Mentions: []*discordgo.User{{ID: "999"}},
			}},
			want: true,
		},
		{
			name: "Discord mention of bot only",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID:  "g1",
				Content:  "<@bot123> help",
				Mentions: []*discordgo.User{{ID: botID}},
			}},
			want: false,
		},
		{
			name: "both bot and other mentioned",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID:  "g1",
				Content:  "<@bot123> <@999> what?",
				Mentions: []*discordgo.User{{ID: botID}, {ID: "999"}},
			}},
			want: false,
		},
		{
			name: "plain text @Name, at start",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@Petře, dáme fotbálek?",
			}},
			want: true,
		},
		{
			name: "plain text @Name: at start",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@Petr: kdy máš čas?",
			}},
			want: true,
		},
		{
			name: "plain text @Name space at start",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@Petr what time?",
			}},
			want: true,
		},
		{
			name: "plain text @BotName vocative form",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@Machmonstře, řekni vtip",
			}},
			want: false,
		},
		{
			name: "plain text @BotName exact match",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@Machmonstrum řekni vtip",
			}},
			want: false,
		},
		{
			name: "plain text @BotName case insensitive",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@machmonstrum hello",
			}},
			want: false,
		},
		{
			name: "no mentions general question",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "Ví někdo jaký je počasí?",
			}},
			want: false,
		},
		{
			name: "no mentions statement",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "Dal jsem si guláš",
			}},
			want: false,
		},
		{
			name: "DM with other mention",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID:  "",
				Content:  "<@999> hey",
				Mentions: []*discordgo.User{{ID: "999"}},
			}},
			want: false,
		},
		{
			name: "lone @ with space",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@ something",
			}},
			want: false,
		},
		{
			name: "email mid-message",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "send to user@example.com",
			}},
			want: false,
		},
		{
			name: "@everyone",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@everyone check this",
			}},
			want: false,
		},
		{
			name: "@here",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@here meeting now",
			}},
			want: false,
		},
		{
			name: "mid-message @name",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "Hey @Petr, co říkáš?",
			}},
			want: false,
		},
		{
			// plainTextMentionRe requires a trailing [\s,:] so a bare @Name at
			// end-of-message (no trailing character) does NOT match.
			name: "bare @Name at end of message",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "@Petr",
			}},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isDirectedAtOther(tt.msg, botID, botName)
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
		name string
		msg  *discordgo.MessageCreate
		want bool
	}{
		{
			name: "plain-text vocative in guild",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "Machmonstře, řekni vtip",
			}},
			want: true,
		},
		{
			name: "exact name in guild",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "Hey Machmonstrum!",
			}},
			want: true,
		},
		{
			name: "unrelated message in guild",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "petr dáme fotbálek",
			}},
			want: false,
		},
		{
			name: "DM always true",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "",
				Content: "random message",
			}},
			want: true,
		},
		{
			name: "Discord @mention still works",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID: "g1",
				Content: "<@bot123> help",
			}},
			want: true,
		},
		{
			name: "reply to bot in guild",
			msg: &discordgo.MessageCreate{Message: &discordgo.Message{
				GuildID:          "g1",
				Content:          "yes exactly",
				MessageReference: &discordgo.MessageReference{MessageID: "ref1"},
				ReferencedMessage: &discordgo.Message{
					Author: &discordgo.User{ID: botID},
				},
			}},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isAddressedToBot(tt.msg, botID, botName)
			if got != tt.want {
				t.Errorf("isAddressedToBot() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProducedNoOutput(t *testing.T) {
	tests := []struct {
		name       string
		internal   bool
		replied    bool
		imageGen   bool
		webSearch  bool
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
			name:      "web search produced output",
			addressed: true,
			webSearch: true,
			want:      false,
		},
		{
			name:       "has content produced output",
			addressed:  true,
			hasContent: true,
			want:       false,
		},
		{
			name:      "internal produced output",
			internal:  true,
			addressed: true,
			want:      false,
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
			reg.WebSearchCalled = tt.webSearch
			reg.Reacted = tt.reacted
			got := producedNoOutput(tt.internal, reg, tt.hasContent, tt.addressed)
			if got != tt.want {
				t.Errorf("producedNoOutput() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildSystemPromptAlwaysIncludesHumanizer(t *testing.T) {
	a := &ChannelAgent{soulText: "You are a test bot."}
	for _, mode := range []string{"always", "mention", "smart"} {
		got := a.buildSystemPrompt(&config.Config{}, mode, "test-chan", nil, "TestBot", false, false)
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

	forgetMedia(msgs, nil)

	if len(msgs[0].ContentParts) != 0 || msgs[0].Content != "mach: remember this\n"+mediaGoneNote {
		t.Errorf("got %+v, want user text and the no-longer-visible note", msgs[0])
	}
}

// pathEchoServer answers each request with its path, so a test can tell which
// attachment a downloaded data URL came from.
func pathEchoServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.URL.Path)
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
			out = append(out, "image:"+string(body))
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
		fmt.Fprint(w, r.URL.Path)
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

	got := partSummaries(t, earlierMediaParts(context.Background(), srv.Client(), messagesWithEarlierMedia(msgs, []*discordgo.Message{nil, replied}), "bot", "Machmonstrum"))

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
		fmt.Fprint(w, r.URL.Path)
	}))
	defer srv.Close()
	roytak := &discordgo.User{ID: "u1", Username: "roytak"}
	// Newest first, as Discord returns them.
	msgs := []*discordgo.Message{
		channelMsg("2", roytak, "just a clip", attachment("video/mp4", srv.URL+"/clip.mp4")),
		channelMsg("1", roytak, "photo and clip", attachment("image/png", srv.URL+"/photo.png"), attachment("video/mp4", srv.URL+"/clip2.mp4")),
	}

	got := partSummaries(t, earlierMediaParts(context.Background(), srv.Client(), messagesWithEarlierMedia(msgs, nil), "bot", "Machmonstrum"))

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
		name     string
		steps    []string
		wantSent []string
	}{
		{"multi-line content", []string{`{"role":"assistant","content":"Moment.\nProjdu historii.","tool_calls":[` + search + `]}`}, []string{answer}},
		{"status reply before search", []string{`{"role":"assistant","content":"","tool_calls":[` + status + `,` + search + `]}`}, []string{"Moment, hledám.", answer}},
		{"status reply after search", []string{`{"role":"assistant","content":"","tool_calls":[` + search + `,` + status + `]}`}, []string{"Moment, hledám.", answer}},
		{"more searches after status reply", []string{`{"role":"assistant","content":"","tool_calls":[` + status + `,` + search + `]}`, searchStep, searchStep}, []string{"Moment, hledám.", answer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var chats []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/guilds/g1/messages/search") {
					fmt.Fprint(w, `{"total_results":1,"messages":[[{"id":"m1","channel_id":"c1","timestamp":"2026-10-20T14:03:00Z","content":"na pivo jdu v osm","author":{"id":"1","username":"roytak"}}]]}`)
					return
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request: %v", err)
				}
				mu.Lock()
				chats = append(chats, string(raw))
				call := len(chats)
				mu.Unlock()
				switch {
				case call <= len(tc.steps):
					fmt.Fprintf(w, `{"choices":[{"message":%s}]}`, tc.steps[call-1])
				case call == len(tc.steps)+1:
					fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"r2","type":"function","function":{"name":"reply","arguments":"{\"content\":\"%s\"}"}}]}}]}`, answer)
				default:
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":""}}]}`)
				}
			}))
			defer srv.Close()
			cfg := &config.Config{
				LLM:   config.LLMConfig{BaseURL: srv.URL, Model: "main-model", RequestTimeoutSeconds: 5},
				Agent: config.TurnConfig{HistoryLimit: 20, MaxToolIterations: 5, MaxReplyParts: 2},
			}
			store := config.NewStoreFromConfig(cfg)
			client := llm.New(store)
			mem, err := memory.New(&config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")}, client)
			if err != nil {
				t.Fatalf("memory.New: %v", err)
			}
			session, err := discordgo.New("Bot fake")
			if err != nil {
				t.Fatal(err)
			}
			session.Client = &http.Client{Transport: scheduledTaskTransport{baseURL: srv.URL}, Timeout: 2 * time.Second}
			a := &ChannelAgent{channelID: "c1", serverID: "g1", cfgStore: store, llm: client, resources: &AgentResources{Memory: mem}, logger: slog.Default()}
			var sent []string
			send := func(s string) error {
				sent = append(sent, s)
				return nil
			}
			reg := tools.NewReplyOnlyRegistry(send, func(string) error { return nil }, cfg.Agent.MaxReplyParts)
			tools.RegisterMessageSearch(reg, session, "g1", "c1", nil)

			a.processTurn(context.Background(), cfg, turnParams{
				mode:         config.ModeAll,
				systemPrompt: "system",
				sendFn:       send,
				reg:          reg,
				llmMsgs:      []llm.Message{{Role: "user", Content: "mach: kdy jde roytak na pivo?"}},
				userMsgText:  "mach: kdy jde roytak na pivo?",
				addressed:    true,
			})

			if !slices.Equal(sent, tc.wantSent) {
				t.Errorf("sent = %q, want %q", sent, tc.wantSent)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(chats) <= len(tc.steps) || !strings.Contains(chats[len(tc.steps)], `roytak (\u003c@1\u003e): na pivo jdu v osm`) {
				t.Errorf("the model never saw the search results in its %d steps", len(chats))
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
	got := formatServerEmoji(emojis)
	for _, want := range []string{"<:kek:111>", "<a:wave:222>", "react tool"} {
		if !strings.Contains(got, want) {
			t.Errorf("expected %q in output, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "gone") {
		t.Errorf("unavailable emoji should be skipped, got:\n%s", got)
	}
}

func TestFormatServerEmojiEmptyAndCapped(t *testing.T) {
	if got := formatServerEmoji([]*discordgo.Emoji{{ID: "1", Name: "x", Available: false}}); got != "" {
		t.Errorf("expected empty output when no emoji are usable, got %q", got)
	}
	var many []*discordgo.Emoji
	for i := range maxPromptEmoji + 10 {
		many = append(many, &discordgo.Emoji{ID: fmt.Sprint(1000 + i), Name: fmt.Sprintf("e%d", i), Available: true})
	}
	got := formatServerEmoji(many)
	lines := strings.Split(got, "\n")
	if n := strings.Count(lines[len(lines)-1], "<:e"); n != maxPromptEmoji {
		t.Errorf("expected %d emoji tags, got %d", maxPromptEmoji, n)
	}
}

func TestBuildSystemPromptListsGuildEmojiFromState(t *testing.T) {
	session := newTestDiscordSession("bot1", "Vespra")
	if err := session.State.GuildAdd(&discordgo.Guild{ID: "g1", Emojis: []*discordgo.Emoji{{ID: "111", Name: "kek", Available: true}}}); err != nil {
		t.Fatal(err)
	}
	a := &ChannelAgent{serverID: "g1", soulText: "You are a test bot.", resources: &AgentResources{Session: session}}
	if got := a.buildSystemPrompt(&config.Config{}, "always", "c1", nil, "Vespra", false, false); !strings.Contains(got, "<:kek:111>") {
		t.Errorf("expected guild emoji in system prompt, got:\n%s", got)
	}

	dm := &ChannelAgent{serverID: "DM:u1", soulText: "You are a test bot.", resources: &AgentResources{Session: session}}
	if got := dm.buildSystemPrompt(&config.Config{}, "always", "c1", nil, "Vespra", false, false); strings.Contains(got, "Server emoji") {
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
			reg := tools.NewReplyOnlyRegistry(send, func(string) error { return nil }, cfg.Agent.MaxReplyParts)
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
