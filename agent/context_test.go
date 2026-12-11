package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
)

// contextTestServer is the gateway and Discord in one. It serves olderMessages
// (a Discord message list, newest first) to every channel history request and
// answers each chat request with the next of replies, then with empty content.
type contextTestServer struct {
	mu            sync.Mutex
	requests      [][]string // per chat request: the content of each message after the system prompt; content parts stay JSON
	historyBefore []string   // "before" of each channel history request, as "limit:before"
	sent          []string
}

func newContextTestAgent(t *testing.T, mode, modelList, olderMessages string, replies ...string) (*ChannelAgent, *contextTestServer) {
	t.Helper()
	rec := &contextTestServer{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rec.mu.Lock()
		defer rec.mu.Unlock()
		switch {
		case strings.HasSuffix(req.URL.Path, "/models"):
			fmt.Fprint(w, modelList)
		case strings.HasSuffix(req.URL.Path, "/embeddings"):
			fmt.Fprint(w, `{"data":[{"embedding":[0.1,0.2]}]}`)
		case strings.HasSuffix(req.URL.Path, "/chat/completions"):
			var chat struct {
				Messages []struct {
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(req.Body).Decode(&chat); err != nil {
				t.Error(err)
			}
			var contents []string
			for _, m := range chat.Messages[1:] {
				var text string
				if err := json.Unmarshal(m.Content, &text); err != nil {
					text = string(m.Content)
				}
				contents = append(contents, text)
			}
			rec.requests = append(rec.requests, contents)
			reply := `{"role":"assistant","content":""}`
			if n := len(rec.requests); n <= len(replies) {
				reply = replies[n-1]
			}
			fmt.Fprintf(w, `{"choices":[{"message":%s}]}`, reply)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/messages"):
			rec.historyBefore = append(rec.historyBefore, req.URL.Query().Get("limit")+":"+req.URL.Query().Get("before"))
			fmt.Fprint(w, strings.ReplaceAll(olderMessages, "{server}", srv.URL))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/messages"):
			var body struct {
				Content string `json:"content"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			rec.sent = append(rec.sent, body.Content)
			fmt.Fprint(w, `{"id":"reply"}`)
		case strings.HasSuffix(req.URL.Path, ".png"):
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "PIXELS")
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	cfgStore := config.NewStoreFromConfig(&config.Config{
		LLM:      config.LLMConfig{BaseURL: srv.URL, Model: "main-model", RequestTimeoutSeconds: 2},
		Agent:    config.TurnConfig{HistoryLimit: 20, HistoryBackfillLimit: 5, MaxToolIterations: 3, MaxReplyParts: 2, MemoryRecallLimit: 5, SendRateLimit: 20, SendRateWindowSeconds: 60},
		Response: config.ResponseConfig{DefaultMode: mode},
	})
	client := llm.New(cfgStore)
	mem, err := memory.New(&config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")}, client)
	if err != nil {
		t.Fatal(err)
	}
	session, err := discordgo.New("Bot fake")
	if err != nil {
		t.Fatal(err)
	}
	session.State.User = &discordgo.User{ID: "bot", Username: "Vespra"}
	session.Client = &http.Client{Transport: scheduledTaskTransport{baseURL: srv.URL}, Timeout: 2 * time.Second}
	a := newChannelAgent("channel", "server", cfgStore, client, &AgentResources{Memory: mem, Session: session})
	a.httpClient = srv.Client()
	return a, rec
}

func guildMsg(id, userID, username, content string, sent time.Time) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{Message: &discordgo.Message{
		ID: id, ChannelID: "channel", GuildID: "server", Content: content, Timestamp: sent,
		Author: &discordgo.User{ID: userID, Username: username},
	}}
}

// A question nobody put to the bot, followed by a short message that passes it
// on to the bot: the bot can answer only when it kept the question.
func TestMentionChannelKeepsMessagesTheBotDidNotAnswer(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`,
		`[{"id":"90","content":"kup si midnight","author":{"id":"u9","username":"roytak"},"timestamp":"`+time.Date(2026, 12, 11, 15, 34, 0, 0, time.Local).Format(time.RFC3339)+`"}]`,
		`{"role":"assistant","content":"Základ stojí 50 eur."}`)
	at := func(minute int) time.Time { return time.Date(2026, 12, 11, 15, minute, 0, 0, time.Local) }

	a.handleMessage(context.Background(), guildMsg("100", "u1", "retard", "kolik je midnight", at(35)))
	if len(rec.requests) != 0 || len(rec.historyBefore) != 0 {
		t.Fatalf("a message not addressed to the bot caused %d chat and %d Discord requests", len(rec.requests), len(rec.historyBefore))
	}
	a.handleMessage(context.Background(), guildMsg("101", "u2", "jacky32", "<@bot> kolik", at(36)))

	if len(rec.requests) == 0 {
		t.Fatal("the addressed message caused no chat request")
	}
	got := rec.requests[0]
	want := []string{
		"[Dec 11 15:34] roytak (<@u9>): kup si midnight",
		"[Dec 11 15:35] retard (<@u1>): kolik je midnight",
		"[Dec 11 15:36] jacky32 (<@u2>): @Vespra kolik",
	}
	if len(got) != len(want) {
		t.Fatalf("model got %d messages %q, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("message %d = %q, want %q", i, got[i], want[i])
		}
	}
	if rec.historyBefore[0] != "5:100" {
		t.Errorf("backfill asked for %q, want the 5 messages before the first one the agent received (5:100)", rec.historyBefore[0])
	}
	if len(rec.sent) != 1 || rec.sent[0] != "Základ stojí 50 eur." {
		t.Errorf("sent %q", rec.sent)
	}
}

// Images from earlier messages reach the model as their own message in front
// of the conversation, and history keeps no trace of them.
func TestEarlierMediaStaysOutOfTheNewMessageAndHistory(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention,
		`{"data":[{"id":"main-model","architecture":{"input_modalities":["image","text"]}}]}`,
		`[{"id":"90","content":"koukej","author":{"id":"u9","username":"roytak"},"attachments":[{"id":"a1","filename":"menza.png","content_type":"image/png","url":"{server}/menza.png"}]}]`,
		`{"role":"assistant","content":"Mám se dobře."}`)

	a.handleMessage(context.Background(), guildMsg("101", "u2", "jacky32", "<@bot> jak se máš", time.Time{}))

	if len(rec.requests) == 0 {
		t.Fatal("no chat request")
	}
	got := rec.requests[0]
	if len(got) != 3 {
		t.Fatalf("model got %d messages %q, want earlier media, backfill and the new message", len(got), got)
	}
	if !strings.Contains(got[0], earlierMediaHeader) || !strings.Contains(got[0], "koukej [image]") || !strings.Contains(got[0], `"image_url"`) {
		t.Errorf("first message = %.300s, want the labelled earlier image", got[0])
	}
	if got[2] != "jacky32 (<@u2>): @Vespra jak se máš" {
		t.Errorf("new message = %s, want only its own text", got[2])
	}
	for _, m := range a.history {
		if len(m.ContentParts) > 0 || strings.Contains(m.Content, earlierMediaHeader) {
			t.Errorf("history kept earlier media: %+v", m)
		}
	}
	if n := len(a.history); n != 3 || a.history[n-1].Content != "Mám se dobře." {
		t.Errorf("history = %+v, want backfill, the new message and the reply", a.history)
	}
}

// The answer to a web search stays in history so a follow-up question finds
// it; the raw search results do not.
func TestWebSearchAnswerStaysInHistory(t *testing.T) {
	a, _ := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, `[]`,
		`{"role":"assistant","tool_calls":[{"id":"r1","type":"function","function":{"name":"reply","arguments":"{\"content\":\"Midnight stojí 50 eur.\"}"}}]}`)
	a.history = []llm.Message{
		{Role: "user", Content: "jacky32 (<@u2>): @Vespra kolik stojí midnight"},
		{Role: "assistant", Content: "Mrknu na to."},
	}

	a.handleInternalMessage(context.Background(), "[Web search results]\nMidnight: 49.99 EUR")

	want := []llm.Message{
		{Role: "user", Content: "jacky32 (<@u2>): @Vespra kolik stojí midnight"},
		{Role: "assistant", Content: "Mrknu na to.\n\nMidnight stojí 50 eur."},
	}
	if len(a.history) != len(want) {
		t.Fatalf("history = %+v, want %+v", a.history, want)
	}
	for i := range want {
		if a.history[i].Role != want[i].Role || a.history[i].Content != want[i].Content {
			t.Errorf("history[%d] = %+v, want %+v", i, a.history[i], want[i])
		}
	}
}

func TestHistoryUserContentShowsTimeAndWhatTheMessageCarries(t *testing.T) {
	m := &discordgo.Message{
		Author:    &discordgo.User{ID: "1", Username: "alice"},
		Timestamp: time.Date(2026, 12, 11, 9, 5, 0, 0, time.Local),
		Attachments: []*discordgo.MessageAttachment{
			{ContentType: "image/png", Filename: "a.png"},
			{ContentType: "application/pdf", Filename: "smlouva.pdf"},
		},
		StickerItems:     []*discordgo.StickerItem{{Name: "pepe"}},
		MessageSnapshots: []discordgo.MessageSnapshot{{Message: &discordgo.Message{Content: "zítra v osm"}}},
	}
	got := historyUserContent(m, "", "")
	want := `[Dec 11 09:05] alice (<@1>): [forwarded message: "zítra v osm"] [image], [file: smlouva.pdf], [sticker: pepe]`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
