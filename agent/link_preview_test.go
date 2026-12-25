package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func TestBotMessagesSuppressLinkPreviewsButKeepImages(t *testing.T) {
	var mu sync.Mutex
	var flags []discordgo.MessageFlags
	var files []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload []byte
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
			}
			payload = []byte(r.FormValue("payload_json"))
			for _, fh := range r.MultipartForm.File {
				mu.Lock()
				files = append(files, fh[0].Filename)
				mu.Unlock()
			}
		} else {
			payload, _ = io.ReadAll(r.Body)
		}
		var sent struct {
			Flags           discordgo.MessageFlags `json:"flags"`
			AllowedMentions json.RawMessage        `json:"allowed_mentions"`
		}
		if err := json.Unmarshal(payload, &sent); err != nil {
			t.Error(err)
		}
		if got, want := string(sent.AllowedMentions), `{"parse":["users"],"replied_user":true}`; got != want {
			t.Errorf("allowed_mentions = %s, want %s", got, want)
		}
		mu.Lock()
		flags = append(flags, sent.Flags)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"sent"}`)
	}))
	defer srv.Close()
	session, err := discordgo.New("Bot fake")
	if err != nil {
		t.Fatal(err)
	}
	session.Client = &http.Client{Transport: scheduledTaskTransport{baseURL: srv.URL}, Timeout: 2 * time.Second}
	a := &ChannelAgent{resources: &AgentResources{Session: session}}

	if err := a.sendText("channel1", "see https://example.com", nil); err != nil {
		t.Fatal(err)
	}
	if err := a.makeSendImageFn("channel1")("cat.png", strings.NewReader("png"), "made at https://example.com"); err != nil {
		t.Fatal(err)
	}

	for i, f := range flags {
		if f&discordgo.MessageFlagsSuppressEmbeds == 0 {
			t.Errorf("message %d: flags = %d, want link previews suppressed", i, f)
		}
	}
	if len(flags) != 2 || !slices.Equal(files, []string{"cat.png"}) {
		t.Errorf("sent %d messages with files %v, want 2 messages and the image attached", len(flags), files)
	}
}

func TestBotMessagesFixServerEmojiTags(t *testing.T) {
	var mu sync.Mutex
	var contents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var sent struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		mu.Lock()
		contents = append(contents, sent.Content)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"sent"}`)
	}))
	defer srv.Close()
	session, err := discordgo.New("Bot fake")
	if err != nil {
		t.Fatal(err)
	}
	session.Client = &http.Client{Transport: scheduledTaskTransport{baseURL: srv.URL}, Timeout: 2 * time.Second}
	if err := session.State.GuildAdd(&discordgo.Guild{ID: "g1", Emojis: []*discordgo.Emoji{
		{ID: "222", Name: "MatoHups", Animated: true, Available: true},
		{ID: "333", Name: "COPIUM", Available: true},
	}}); err != nil {
		t.Fatal(err)
	}
	a := &ChannelAgent{serverID: "g1", resources: &AgentResources{Session: session}}

	long := "x" + strings.Repeat("😀", 992) + "<:MatoHups:222>"
	for _, content := range []string{"hehe <:MatoHups:222> <a:copium:333> <:COPIUM:333> <:other:999>", long} {
		if err := a.sendText("channel1", content, nil); err != nil {
			t.Fatal(err)
		}
	}

	want := []string{"hehe <a:MatoHups:222> <:COPIUM:333> <:COPIUM:333> <:other:999>", long}
	if !slices.Equal(contents, want) {
		t.Errorf("sent %q, want %q", contents, want)
	}
}
