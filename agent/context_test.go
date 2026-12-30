package agent

import (
	"context"
	"encoding/base64"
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

	"github.com/bwmarrin/discordgo"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/schedule"
	"github.com/tomasmach/vespra/tools"
)

// contextTestServer is the gateway and Discord in one. It serves those of
// channelMessages (Discord messages as JSON, newest first) whose ID is below a
// history request's "before", if it has one, and answers each chat request with the next of
// replies, then with empty content. "{repeat}" in a reply stands for the arguments
// of the last tool call the request shows, as a JSON string.
type contextTestServer struct {
	mu              sync.Mutex
	requests        [][]string // per chat request: the content of each message after the system prompt; content parts stay JSON
	historyRequests int
	sent            []string // text, or "file: " and the content of the file, of each message the bot sent to Discord
	quoted          []string // IDs of the messages those reply to
	reacted         []string // IDs of the messages the bot reacted to
	postStatus      int      // HTTP status that refuses each message of the bot; 0 accepts them
	messageDeleted  bool     // Discord refuses reactions, because the message is gone
	reactions       []string // emoji of each reaction the bot added, as Discord got it
}

func newContextTestAgent(t *testing.T, mode, modelList string, channelMessages []string, replies ...string) (*ChannelAgent, *contextTestServer) {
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
					Content   json.RawMessage `json:"content"`
					ToolCalls []llm.ToolCall  `json:"tool_calls"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(req.Body).Decode(&chat); err != nil {
				t.Error(err)
			}
			var contents []string
			var lastArguments string
			for _, m := range chat.Messages[1:] {
				if len(m.ToolCalls) > 0 {
					lastArguments = m.ToolCalls[0].Function.Arguments
				}
				var text string
				if err := json.Unmarshal(m.Content, &text); err != nil {
					text = string(m.Content)
				}
				contents = append(contents, text)
			}
			rec.requests = append(rec.requests, contents)
			reply := `{"role":"assistant","content":""}`
			if n := len(rec.requests); n <= len(replies) {
				quoted, _ := json.Marshal(lastArguments)
				reply = strings.ReplaceAll(replies[n-1], `"{repeat}"`, string(quoted))
			}
			fmt.Fprintf(w, `{"choices":[{"message":%s}]}`, reply)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/messages"):
			rec.historyRequests++
			var older []string
			for _, m := range channelMessages {
				var id struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal([]byte(m), &id); err != nil {
					t.Error(err)
				}
				if before := req.URL.Query().Get("before"); before == "" || newerID(before, id.ID) {
					older = append(older, strings.ReplaceAll(m, "{server}", srv.URL))
				}
			}
			fmt.Fprint(w, "["+strings.Join(older, ",")+"]")
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/messages") && rec.postStatus != 0:
			w.WriteHeader(rec.postStatus)
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/messages"):
			if strings.HasPrefix(req.Header.Get("Content-Type"), "multipart/") {
				file, _, err := req.FormFile("files[0]")
				if err != nil {
					t.Error(err)
					return
				}
				image, err := io.ReadAll(file)
				if err != nil {
					t.Error(err)
				}
				rec.sent = append(rec.sent, "file: "+string(image))
				fmt.Fprint(w, `{"id":"image"}`)
				return
			}
			var message struct {
				Content   string `json:"content"`
				Reference *struct {
					MessageID string `json:"message_id"`
				} `json:"message_reference"`
			}
			if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
				t.Error(err)
			}
			rec.sent = append(rec.sent, message.Content)
			if message.Reference != nil {
				rec.quoted = append(rec.quoted, message.Reference.MessageID)
			}
			fmt.Fprint(w, `{"id":"reply"}`)
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/reactions/") && rec.messageDeleted:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"Unknown Message","code":10008}`)
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/reactions/"):
			_, message, _ := strings.Cut(req.URL.Path, "/messages/")
			messageID, _, _ := strings.Cut(message, "/")
			rec.reacted = append(rec.reacted, messageID)
			_, emoji, _ := strings.Cut(req.URL.Path, "/reactions/")
			rec.reactions = append(rec.reactions, strings.TrimSuffix(emoji, "/@me"))
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(req.URL.Path, "/guilds/server/messages/search"):
			fmt.Fprint(w, `{"total_results":1,"messages":[[{"id":"m1","channel_id":"channel","timestamp":"2026-10-20T14:03:00Z","content":"na pivo jdu v osm","author":{"id":"1","username":"roytak"}}]]}`)
		case strings.HasSuffix(req.URL.Path, ".png"):
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "\x89PNG\r\n\x1a\nPIXELS")
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	cfgStore := config.NewStoreFromConfig(&config.Config{
		LLM:      config.LLMConfig{BaseURL: srv.URL, Model: "main-model", RequestTimeoutSeconds: 2},
		Agent:    config.TurnConfig{HistoryLimit: 20, HistoryBackfillLimit: 5, MaxToolIterations: 5, MaxReplyParts: 2, MemoryRecallLimit: 5, SendRateLimit: 20, SendRateWindowSeconds: 60},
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
	a := newChannelAgent("channel", "server", cfgStore, client, &imageCache{}, &AgentResources{Memory: mem, Session: session})
	a.httpClient = srv.Client()
	return a, rec
}

func guildMsg(id, userID, username, content string, sent time.Time) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{Message: &discordgo.Message{
		ID: id, ChannelID: "channel", GuildID: "server", Content: content, Timestamp: sent,
		Author: &discordgo.User{ID: userID, Username: username},
	}}
}

// The reported case: after the bot's own turn someone asks a question nobody
// put to the bot, and a short message then passes it on to the bot. The bot
// can answer only when it reads what was written since its last turn.
func TestMentionChannelReadsMessagesSinceTheLastTurn(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 11, 15, minute, 0, 0, time.Local) }
	channelMsg := func(id, userID, username, content string, minute int) string {
		return fmt.Sprintf(`{"id":%q,"content":%q,"author":{"id":%q,"username":%q},"timestamp":%q}`, id, content, userID, username, at(minute).Format(time.RFC3339))
	}
	a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`,
		[]string{channelMsg("105", "u1", "retard", "kolik je midnight", 35), channelMsg("090", "u9", "roytak", "kup si midnight", 30)},
		`{"role":"assistant","content":"Ahoj."}`, `{"role":"assistant","content":"Základ stojí 50 eur."}`)

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u2", "jacky32", "<@bot> ahoj", at(31))})
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("105", "u1", "retard", "kolik je midnight", at(35))})
	if len(rec.requests) != 1 || rec.historyRequests != 1 {
		t.Fatalf("a message not addressed to the bot caused a request: %d chat, %d Discord, want 1 and 1 from the turn before", len(rec.requests), rec.historyRequests)
	}
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("110", "u2", "jacky32", "<@bot> kolik", at(36))})

	want := []string{
		"[Dec 11 15:30] roytak (<@u9>): kup si midnight",
		"[Dec 11 15:31] jacky32 (<@u2>): @Vespra ahoj",
		"Ahoj.",
		"[Dec 11 15:35] retard (<@u1>): kolik je midnight",
		"[Dec 11 15:36] jacky32 (<@u2>): @Vespra kolik",
	}
	if len(rec.requests) != 2 || !slices.Equal(rec.requests[1], want) {
		t.Fatalf("model got %q, want %q", rec.requests, want)
	}
}

// Messages that waited out the debounce behind a running turn are answered at
// once and together, and an agent stopped in that moment does not lose them.
func TestQueuedMessagesAreAnsweredTogetherWithoutAnotherWait(t *testing.T) {
	for name, stopped := range map[string]bool{"running": false, "stopped": true} {
		t.Run(name, func(t *testing.T) {
			a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, nil, `{"role":"assistant","content":"Jasně."}`)
			turnCfg := &a.cfgStore.Get().Agent
			turnCfg.IdleTimeoutMinutes, turnCfg.CoalesceDebounceMs, turnCfg.CoalesceMaxWaitMs = 10, 60_000, 120_000
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var want []string
			for i := range 12 {
				text := fmt.Sprintf("<@bot> zpráva %d.", i)
				want = append(want, strings.Replace(text, "<@bot>", "@Vespra", 1))
				msg := guildMsg(fmt.Sprint(100+i), "u2", "jacky32", text, time.Time{})
				a.msgCh <- queuedMessage{MessageCreate: msg, arrivedAt: time.Now().Add(-2 * time.Minute)}
			}
			answered := func() string {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				var all []string
				for _, request := range rec.requests {
					all = append(all, request[len(request)-1])
				}
				return strings.Join(all, "\n---\n")
			}
			if stopped {
				cancel()
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.run(ctx, ctx)
			}()
			for deadline := time.Now().Add(5 * time.Second); answered() == "" && time.Now().Before(deadline); {
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			<-done

			got := answered()
			if !stopped && strings.Contains(got, "\n---\n") {
				t.Errorf("queued messages were split into several turns: %q", got)
			}
			for _, text := range want {
				before, after, found := strings.Cut(got, text)
				if !found {
					t.Fatalf("%q is missing or out of order in the rest of the requests %q", text, before)
				}
				got = after
			}
		})
	}
}

// Images from earlier messages reach the model as their own message in front
// of the conversation, and history keeps no trace of them.
func TestEarlierMediaStaysOutOfTheNewMessageAndHistory(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention,
		`{"data":[{"id":"main-model","architecture":{"input_modalities":["image","text"]}}]}`,
		[]string{`{"id":"090","content":"koukej","author":{"id":"u9","username":"roytak"},"attachments":[{"id":"a1","filename":"menza.png","content_type":"image/png","url":"{server}/menza.png"}]}`},
		`{"role":"assistant","content":"Mám se dobře."}`)

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("101", "u2", "jacky32", "<@bot> jak se máš", time.Time{})})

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

type countingTransport struct{ requests atomic.Int32 }

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.requests.Add(1)
	return http.DefaultTransport.RoundTrip(req)
}

type failFirstTransport struct {
	countingTransport
	failures int32
}

func (f *failFirstTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := f.countingTransport.RoundTrip(req)
	if err == nil && f.requests.Load() <= f.failures {
		resp.StatusCode = http.StatusInternalServerError
	}
	return resp, err
}

func TestImageDownloadThatFailsOnceStillReachesTheModel(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, seesImagesModelList, nil, `{"role":"assistant","content":"Hezký."}`)
	a.httpClient = &http.Client{Transport: &failFirstTransport{failures: 1}}

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{imageMsg(a)})

	if len(rec.requests) != 1 || !strings.Contains(rec.requests[0][0], `"image_url"`) {
		t.Errorf("model got %.300q, want the attached image", rec.requests)
	}
}

// A download that failed twice is tried again on the next turn. Once the image is here,
// later turns reuse it even though Discord has signed its URL anew.
func TestEarlierImageIsDownloadedOnce(t *testing.T) {
	signed := func(signature string) string {
		return fmt.Sprintf(`{"id":"090","content":"koukej","author":{"id":"u9","username":"roytak"},"attachments":[{"id":"a1","filename":"menza.png","content_type":"image/png","url":"{server}/menza.png?ex=%[1]s&is=%[1]s&hm=%[1]s"}]}`, signature)
	}
	reply := `{"role":"assistant","content":"Jasně."}`
	channelMessages := []string{signed("1")}
	a, rec := newContextTestAgent(t, config.ModeMention,
		`{"data":[{"id":"main-model","architecture":{"input_modalities":["image","text"]}}]}`, channelMessages, reply, reply, reply)
	downloads := &failFirstTransport{failures: 2}
	a.httpClient = &http.Client{Transport: downloads}

	for i, turn := range []struct {
		wantImage     bool
		wantDownloads int32
	}{{false, 2}, {true, 3}, {true, 3}} {
		rec.mu.Lock()
		channelMessages[0] = signed(fmt.Sprint(i + 1))
		rec.mu.Unlock()
		a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg(fmt.Sprint(101+i), "u2", "jacky32", "<@bot> co je na obrázku", time.Time{})})

		if len(rec.requests) != i+1 {
			t.Fatalf("turn %d: %d chat requests in total, want %d", i+1, len(rec.requests), i+1)
		}
		if got := strings.Contains(rec.requests[i][0], `"image_url"`); got != turn.wantImage {
			t.Errorf("turn %d: model got the image = %v, want %v", i+1, got, turn.wantImage)
		}
		if n := downloads.requests.Load(); n != turn.wantDownloads {
			t.Errorf("turn %d: %d downloads in total, want %d", i+1, n, turn.wantDownloads)
		}
	}
}

func TestErrorPageServedAsImageIsNotKept(t *testing.T) {
	encode := func(data string) string {
		return "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(data))
	}
	long := strings.Repeat("x", 2000)
	if holdsImage(encode("<html><body>Bad gateway</body></html>" + long)) {
		t.Error("an HTML page declared as image/png counts as an image")
	}
	if !holdsImage(encode("\x89PNG\r\n\x1a\n" + long)) {
		t.Error("a PNG does not count as an image")
	}
}

func TestImageCacheDropsLeastRecentlyUsedOverBudget(t *testing.T) {
	image := strings.Repeat("x", maxCachedImageBytes/2)
	cache := &imageCache{}
	cache.add("a", image)
	cache.add("b", image)
	cache.get("a")
	cache.add("too big", image+image+"x")
	cache.add("c", image)

	for key, want := range map[string]bool{"a": true, "b": false, "c": true, "too big": false} {
		if _, got := cache.get(key); got != want {
			t.Errorf("%q cached = %v, want %v", key, got, want)
		}
	}
	if cache.size != maxCachedImageBytes {
		t.Errorf("size = %d, want %d", cache.size, maxCachedImageBytes)
	}
}

func TestEarlierImagesNobodyCanSeeAreNotDownloaded(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[{"id":"main-model","architecture":{"input_modalities":["text"]}}]}`,
		[]string{`{"id":"090","content":"koukej","author":{"id":"u9","username":"roytak"},"attachments":[{"id":"a1","filename":"menza.png","content_type":"image/png","url":"{server}/menza.png"}]}`},
		`{"role":"assistant","content":"Mám se dobře."}`)
	downloads := &countingTransport{}
	a.httpClient = &http.Client{Transport: downloads}

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("101", "u2", "jacky32", "<@bot> jak se máš", time.Time{})})

	if n := downloads.requests.Load(); n != 0 {
		t.Errorf("downloaded %d images for a text-only model without a vision model, want 0", n)
	}
	if len(rec.requests) != 1 {
		t.Errorf("%d chat requests, want 1", len(rec.requests))
	}
}

func TestReminderSurvivesAFailedTurn(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, nil,
		toolStep("Mrknu.", "search_messages", `{"content":"tram"}`), `"not a message, so the step after the search fails"`)
	a.scheduleStore = openTestScheduleStore(t)
	task, err := a.scheduleStore.Create(context.Background(), "server", "channel", "u1", "remind me about the tram", time.Now().Add(time.Hour).Format("2006-01-02 15:04"), "")
	if err != nil {
		t.Fatal(err)
	}
	aborted, restart := context.WithCancel(context.Background())
	restart()

	a.handleScheduledTask(aborted, task)
	if kept, err := a.scheduleStore.Exists(context.Background(), task.ID); err != nil || !kept {
		t.Fatalf("reminder kept after a turn that failed before sending = %v, %v, want true", kept, err)
	}
	a.handleScheduledTask(context.Background(), task)
	if kept, err := a.scheduleStore.Exists(context.Background(), task.ID); err != nil || !kept || len(rec.requests) != 2 || len(rec.sent) != 0 {
		t.Fatalf("reminder kept after its search but not the answer = %v, %v, want true; %d requests, sent %q", kept, err, len(rec.requests), rec.sent)
	}
	a.handleScheduledTask(context.Background(), task)
	if kept, err := a.scheduleStore.Exists(context.Background(), task.ID); err != nil || kept {
		t.Errorf("reminder kept after a finished turn = %v, %v, want false", kept, err)
	}
}

func TestWebSearchKeepsOtherModelsAwayFromGLM(t *testing.T) {
	for model, want := range map[string]string{"google/gemini-3-pro": "", "glm-5": "glm-5"} {
		a := &ChannelAgent{serverID: "server", cfgStore: config.NewStoreFromConfig(&config.Config{
			LLM:    config.LLMConfig{GLMKey: "key", Model: "google/gemini-3-pro"},
			Agents: []config.AgentConfig{{ServerID: "server", Model: model}},
		})}
		if got := a.webSearchDeps().Model; got != want {
			t.Errorf("agent model %q: search model = %q, want %q", model, got, want)
		}
	}
}

// Text the model adds after its reply never reaches Discord, so history and the
// conversation log must keep the reply instead.
func TestTextAddedAfterTheReplyIsNotRecordedAsTheAnswer(t *testing.T) {
	a, _ := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, nil,
		`{"role":"assistant","tool_calls":[{"id":"r1","type":"function","function":{"name":"reply","arguments":"{\"content\":\"Midnight stojí 50 eur.\"}"}}]}`,
		`{"role":"assistant","content":"Odpověděl jsem uživateli."}`)

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u2", "jacky32", "<@bot> kolik stojí midnight", time.Time{})})

	for _, m := range a.history {
		if strings.Contains(m.Content, "Odpověděl jsem") {
			t.Errorf("history kept text nobody saw: %+v", m)
		}
	}
	logged, _, err := a.resources.Memory.ListConversations(context.Background(), "channel", 10, 0)
	if err != nil || len(logged) != 1 || logged[0].Response != "Midnight stojí 50 eur." {
		t.Errorf("conversation log = %+v, %v, want the reply that was sent", logged, err)
	}
}

// The reported case: somebody deleted the message, so the reaction after the
// answer failed, and the bot posted its remark about the finished work.
func TestFailedReactionDoesNotAddAMessageAfterTheAnswer(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, nil,
		toolStep("", "reply", `{"content":"Padesát."}`), toolStep("", "react", `{"emoji":"👍"}`), textStep("I have replied to the message."))
	rec.messageDeleted = true
	sayInChannel(a, 100, "<@bot> kolik stojí pivo?")
	if want := []string{"Padesát."}; !slices.Equal(rec.sent, want) {
		t.Errorf("sent %q, want %q", rec.sent, want)
	}
}

func TestReplySentBeforeTheModelFailedIsRemembered(t *testing.T) {
	a, _ := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, nil,
		`{"role":"assistant","tool_calls":[{"id":"r1","type":"function","function":{"name":"reply","arguments":"{\"content\":\"Midnight stojí 50 eur.\"}"}}]}`,
		`"not a message, so the second step fails to decode"`)

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u2", "jacky32", "<@bot> kolik stojí midnight", time.Time{})})

	if len(a.history) != 3 || a.history[0].Content != "jacky32 (<@u2>): @Vespra kolik stojí midnight" || !strings.Contains(fmt.Sprint(a.history[1].ToolCalls), "50 eur") {
		t.Errorf("history = %+v, want the question and the reply that was sent", a.history)
	}
	logged, _, err := a.resources.Memory.ListConversations(context.Background(), "channel", 10, 0)
	if err != nil || len(logged) != 1 || logged[0].Response != "Midnight stojí 50 eur." {
		t.Errorf("conversation log = %+v, %v, want the reply that was sent", logged, err)
	}
}

func TestBotRemembersItsOwnPostsAfterARestart(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`,
		[]string{`{"id":"090","content":"Připomínka: tramvaj v 16:06","author":{"id":"bot","username":"Vespra","bot":true}}`},
		`{"role":"assistant","content":"V 16:06."}`, `{"role":"assistant","content":"Není zač."}`)

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u1", "roytak", "<@bot> v kolik že to jede?", time.Time{})})
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("101", "u1", "roytak", "<@bot> dík", time.Time{})})

	want := []string{ownPostsNote, "Připomínka: tramvaj v 16:06", "roytak (<@u1>): @Vespra v kolik že to jede?", "V 16:06.", "roytak (<@u1>): @Vespra dík"}
	if len(rec.requests) != 2 || !slices.Equal(rec.requests[1], want) {
		t.Errorf("model got %q, want the second request to be %q", rec.requests, want)
	}
}

func TestScheduledTurnLeavesQueuedMessagesToTheirOwnTurn(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeAll, `{"data":[]}`,
		[]string{`{"id":"101","content":"kde jste?","author":{"id":"u1","username":"roytak"}}`, `{"id":"100","content":"jdeme na pivo","author":{"id":"u1","username":"roytak"}}`},
		`{"role":"assistant","content":"Za chvíli jede tramvaj."}`, `{"role":"assistant","content":"Na zastávce."}`)
	queued := queuedMessage{MessageCreate: guildMsg("101", "u1", "roytak", "kde jste?", time.Time{}), arrivedAt: time.Now().Add(-time.Minute)}
	a.msgCh <- queued

	a.handleScheduledTask(context.Background(), schedule.Task{ServerID: "server", ChannelID: "channel", UserID: "u1", Prompt: "remind about the tram", Cron: "0 16 * * *"})
	waiting := <-a.waitingCh
	if waiting != queued {
		t.Errorf("message set aside as %+v, want it with its arrival time: %+v", waiting, queued)
	}
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{waiting.MessageCreate})

	if len(rec.requests) != 2 || len(rec.requests[0]) != 2 || rec.requests[0][0] != "roytak (<@u1>): jdeme na pivo" {
		t.Fatalf("model got %q, want the scheduled turn to see only the message before the queued one", rec.requests)
	}
	if n := strings.Count(strings.Join(rec.requests[1], "\n"), "kde jste?"); n != 1 {
		t.Errorf("the queued message is in its own turn %d times, want 1: %q", n, rec.requests[1])
	}
}

// Image generation can outlast the idle timeout, and the router keeps sending
// messages to the agent until it ends.
func TestMessageAfterTheIdleTimeoutIsAnswered(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeAll, `{"data":[]}`, nil, `{"role":"assistant","content":"Ahoj."}`)
	a.cfgStore.Get().Agent.CoalesceDisabled = true
	a.imagesPending.Store(1)
	stopped := make(chan struct{})
	go func() {
		a.run(context.Background(), context.Background())
		close(stopped)
	}()
	time.Sleep(50 * time.Millisecond) // the test config has no idle timeout, so it expires at once
	a.msgCh <- queuedMessage{MessageCreate: guildMsg("100", "u1", "roytak", "ahoj", time.Time{}), arrivedAt: time.Now()}
	a.imagesPending.Store(0)
	<-stopped

	if len(rec.requests) != 1 {
		t.Errorf("%d chat requests, want 1 for the message that came after the idle timeout", len(rec.requests))
	}
}

// toolStep is a chat answer with text next to tool calls, given as names and
// their arguments in turn.
func toolStep(content string, namesAndArgs ...string) string {
	var calls []string
	for call := range slices.Chunk(namesAndArgs, 2) {
		calls = append(calls, fmt.Sprintf(`{"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}`, call[0], call[0], call[1]))
	}
	return fmt.Sprintf(`{"role":"assistant","content":%q,"tool_calls":[%s]}`, content, strings.Join(calls, ","))
}

func textStep(content string) string {
	return fmt.Sprintf(`{"role":"assistant","content":%q}`, content)
}

// Text the model writes next to a tool call or after a status reply reaches the
// channel once, after the model has seen the results.
func TestTurnPostsWhatTheModelWrote(t *testing.T) {
	const (
		recall = `{"query":"narozeniny"}`
		save   = `{"content":"roytak má rád pivo"}`
		status = `{"content":"Mrknu."}`
	)
	statusAndRecall := toolStep("", "reply", status, "memory_recall", recall)
	for name, tc := range map[string]struct {
		mode    string
		replies []string
		want    []string
	}{
		"answer after a status reply and a recall": {config.ModeAll,
			[]string{statusAndRecall, textStep("Máš je 5. 3.")},
			[]string{"Mrknu.", "Máš je 5. 3."}},
		"correction after a status reply and a failed call": {config.ModeAll,
			[]string{toolStep("", "reply", `{"content":"Nastaveno."}`, "schedule_task", `{"prompt":"pivo","at":"2000-01-01 10:00"}`), textStep("To už bylo.")},
			[]string{"Nastaveno.", "To už bylo."}},
		"answer after a memory saved without a word": {config.ModeAll,
			[]string{statusAndRecall, toolStep("", "memory_recall", recall), toolStep("", "memory_save", save), textStep("Máš je 5. 3.")},
			[]string{"Mrknu.", "Máš je 5. 3."}},
		"remark after the answer and a look into memory": {config.ModeAll,
			[]string{toolStep("", "reply", `{"content":"Máš je 5. 3."}`), toolStep("", "memory_recall", recall), textStep("Odpověď už odešla přes tool.")},
			[]string{"Máš je 5. 3."}},
		"second reply after the answer and a look into memory": {config.ModeAll,
			[]string{toolStep("", "reply", `{"content":"Máš je 5. 3."}`), toolStep("", "memory_recall", recall, "reply", `{"content":"Hotovo."}`), toolStep("", "reply", `{"content":"Hotovo."}`), textStep("Hotovo.")},
			[]string{"Máš je 5. 3."}},
		"answer after a reply and a search": {config.ModeAll,
			[]string{toolStep("", "reply", status), toolStep("", "search_messages", `{"content":"narozeniny"}`), textStep("Máš je 5. 3.")},
			[]string{"Mrknu.", "Máš je 5. 3."}},
		"answer next to a call after a status reply": {config.ModeAll,
			[]string{statusAndRecall, toolStep("Máš je 5. 3.", "memory_save", save)},
			[]string{"Mrknu.", "Máš je 5. 3."}},
		"answer after three status replies": {config.ModeAll,
			[]string{statusAndRecall, toolStep("", "reply", `{"content":"Ještě."}`, "memory_recall", recall), toolStep("", "reply", `{"content":"Moment."}`, "memory_recall", recall), textStep("Máš je 5. 3.")},
			[]string{"Mrknu.", "Ještě.", "Moment.", "Máš je 5. 3."}},
		"one line next to a call and nothing after it": {config.ModeAll,
			[]string{toolStep("Zapamatuju si to.", "memory_save", save)},
			[]string{"Zapamatuju si to."}},
		"one line next to a call and again after it": {config.ModeAll,
			[]string{toolStep("Haha.", "react", `{"emoji":"👍"}`), textStep("Haha.")},
			[]string{"Haha."}},
		"several lines next to a call that fails": {config.ModeAll,
			[]string{toolStep("Jasně.\nZrušeno.", "cancel_task", `{"task_id":99}`), textStep("Ten úkol tu není.")},
			[]string{"Ten úkol tu není."}},
		"several lines next to a call that worked": {config.ModeAll,
			[]string{toolStep("Jasně.\nPamatuju si.", "memory_save", save), textStep("Tohle už nikdo nechtěl.")},
			[]string{"Jasně.\nPamatuju si."}},
		"plain text in smart mode": {config.ModeSmart,
			[]string{textStep(decisionSpeakUp), textStep("Stojí 50.")},
			[]string{"Stojí 50."}},
		"silence in smart mode": {config.ModeSmart, []string{textStep(decisionSpeakUp), textStep("")}, nil},
		"one line next to a call before silence in smart mode": {config.ModeSmart,
			[]string{textStep(decisionSpeakUp), toolStep("Baví se spolu, jen si to uložím.", "memory_save", save), textStep("")}, nil},
		"several lines next to a call before silence in smart mode": {config.ModeSmart,
			[]string{textStep(decisionSpeakUp), toolStep("Baví se spolu.\nJen si to uložím.", "memory_save", save), textStep("")}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			a, rec := newContextTestAgent(t, tc.mode, `{"data":[]}`, nil, tc.replies...)
			a.scheduleStore = openTestScheduleStore(t)
			a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u1", "roytak", "ahoj", time.Time{})})
			if !slices.Equal(rec.sent, tc.want) {
				t.Errorf("sent %q, want %q", rec.sent, tc.want)
			}
			if len(tc.want) == 0 {
				return
			}
			answer := tc.want[len(tc.want)-1]
			var lastSaid string
			for i, m := range a.history {
				if m.Role == "assistant" && m.Content != "" {
					lastSaid = m.Content
					if m.Content == answer && len(m.ToolCalls) > 0 && strings.Contains(a.history[i+len(m.ToolCalls)].Content, notPostedNote) {
						lastSaid = "" // history says nobody saw it
					}
				}
				for j, call := range m.ToolCalls {
					if call.Function.Name == "reply" && strings.HasPrefix(a.history[i+1+j].Content, "Replied.") {
						var sent struct{ Content string }
						if err := json.Unmarshal([]byte(call.Function.Arguments), &sent); err != nil {
							t.Fatal(err)
						}
						lastSaid = sent.Content
					}
				}
			}
			if lastSaid != answer {
				t.Errorf("history does not end with the posted answer: %+v", a.history)
			}
		})
	}
}

func TestHistorySaysWhenDiscordRefusedTheAnswer(t *testing.T) {
	const save = `{"content":"roytak má rád pivo"}`
	for name, text := range map[string]string{"posted at once": "Jasně.\nPamatuju si.", "posted at the end": "Pamatuju si."} {
		t.Run(name, func(t *testing.T) {
			a, rec := newContextTestAgent(t, config.ModeAll, `{"data":[]}`, nil, toolStep(text, "memory_save", save))
			rec.postStatus = http.StatusInternalServerError
			a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u1", "roytak", "ahoj", time.Time{})})
			if last := a.history[len(a.history)-1]; last.Role != "tool" || strings.Count(last.Content, notPostedNote) != 1 {
				t.Errorf("history ends with %+v, want the tool result with one note that the text was not posted", last)
			}
		})
	}
}

func TestReminderDiscordRefusesIsRetriedOnlyWhenItCanSucceed(t *testing.T) {
	reply := toolStep("", "reply", `{"content":"Jede tramvaj."}`)
	for name, tc := range map[string]struct {
		step   string
		status int
		kept   bool
	}{
		"reply tool, server error":    {reply, http.StatusInternalServerError, true},
		"reply tool, may not write":   {reply, http.StatusForbidden, false},
		"reply tool, channel deleted": {reply, http.StatusNotFound, false},
		"plain text, server error":    {textStep("Jede tramvaj."), http.StatusInternalServerError, true},
		"plain text, may not write":   {textStep("Jede tramvaj."), http.StatusForbidden, false},
		"plain text, channel deleted": {textStep("Jede tramvaj."), http.StatusNotFound, false},
		"reply tool, thread locked":   {reply, http.StatusBadRequest, false},
		"plain text, thread locked":   {textStep("Jede tramvaj."), http.StatusBadRequest, false},
		"plain text, token revoked":   {textStep("Jede tramvaj."), http.StatusUnauthorized, true},
		"plain text, rate limit":      {textStep("Jede tramvaj."), http.StatusTooManyRequests, true},
	} {
		t.Run(name, func(t *testing.T) {
			a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, nil, tc.step)
			rec.postStatus = tc.status
			a.scheduleStore = openTestScheduleStore(t)
			task, err := a.scheduleStore.Create(context.Background(), "server", "channel", "u1", "tram", time.Now().Add(time.Hour).Format("2006-01-02 15:04"), "")
			if err != nil {
				t.Fatal(err)
			}
			a.handleScheduledTask(context.Background(), task)
			if kept, err := a.scheduleStore.Exists(context.Background(), task.ID); err != nil || kept != tc.kept {
				t.Errorf("reminder kept = %v, %v, want %v", kept, err, tc.kept)
			}
		})
	}
}

func TestReactionAndQuoteGoToThePersonWhoAskedTheBot(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeAll, `{"data":[]}`, nil, toolStep("", "react", `{"emoji":"👍"}`), textStep("V osm."))
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{
		guildMsg("100", "u1", "roytak", "<@bot> v kolik?", time.Time{}),
		guildMsg("101", "u2", "jacky32", "jdu spát", time.Time{}),
	})
	if !slices.Equal(rec.reacted, []string{"100"}) || !slices.Equal(rec.quoted, []string{"100"}) {
		t.Errorf("reacted to %q and quoted %q, want message 100 for both", rec.reacted, rec.quoted)
	}
}

func TestAnswersOverTheSendLimitWaitInOrder(t *testing.T) {
	for name, stopped := range map[string]bool{"running": false, "stopped while waiting": true} {
		t.Run(name, func(t *testing.T) {
			want := []string{"první", "druhá", "třetí"}
			a, rec := newContextTestAgent(t, config.ModeAll, `{"data":[]}`, nil, textStep(want[0]), textStep(want[1]), textStep(want[2]))
			turnCfg := &a.cfgStore.Get().Agent
			turnCfg.CoalesceDisabled, turnCfg.IdleTimeoutMinutes = true, 10
			turnCfg.SendRateLimit, turnCfg.SendRateWindowSeconds = 1, 1
			if stopped {
				turnCfg.SendRateWindowSeconds = 3600
			}
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			for i := range want {
				a.msgCh <- queuedMessage{MessageCreate: guildMsg(fmt.Sprint(100+i), "u1", "roytak", "ahoj", time.Time{}), arrivedAt: time.Now()}
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.run(ctx, context.Background())
			}()
			posted := func() int {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				return len(rec.sent)
			}
			waitFor := len(want)
			if stopped {
				waitFor = 1
			}
			for deadline := time.Now().Add(5 * time.Second); posted() < waitFor && time.Now().Before(deadline); {
				time.Sleep(5 * time.Millisecond)
			}
			stop()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the agent did not stop")
			}
			if !slices.Equal(rec.sent, want) {
				t.Errorf("sent %q, want %q", rec.sent, want)
			}
		})
	}
}

const seesImagesModelList = `{"data":[{"id":"main-model","architecture":{"input_modalities":["image","text"]}}]}`

func describeImagesWith(t *testing.T, a *ChannelAgent, handler http.HandlerFunc) {
	t.Helper()
	vision := httptest.NewServer(handler)
	t.Cleanup(vision.Close)
	llmCfg := &a.cfgStore.Get().LLM
	llmCfg.VisionModel, llmCfg.VisionBaseURL = "vision-model", vision.URL
}

func imageMsg(a *ChannelAgent) *discordgo.MessageCreate {
	msg := guildMsg("100", "u2", "jacky32", "<@bot> koukej", time.Time{})
	msg.Attachments = []*discordgo.MessageAttachment{{ID: "a1", Filename: "menza.png", ContentType: "image/png", URL: a.cfgStore.Get().LLM.BaseURL + "/menza.png?ex=1"}}
	return msg
}

func TestNextTurnDoesNotWaitForDescriptionOfVisibleImage(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, seesImagesModelList,
		[]string{`{"id":"100","content":"<@bot> koukej","author":{"id":"u2","username":"jacky32"},"attachments":[{"id":"a1","filename":"menza.png","content_type":"image/png","url":"{server}/menza.png?ex=2"}]}`},
		`{"role":"assistant","content":"Hezký."}`, `{"role":"assistant","content":"Guláš."}`, `{"role":"assistant","content":"Jo."}`)
	describe := make(chan struct{})
	describeImagesWith(t, a, func(w http.ResponseWriter, _ *http.Request) {
		<-describe
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"Guláš v menze."}}]}`)
	})

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{imageMsg(a)})
	a.history = recordReaction(a.history, reactionNote{userLabel: "roytak", emoji: "👍", snippet: "Hezký."}, 20)
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("101", "u2", "jacky32", "<@bot> co to je", time.Time{})})
	pending := a.history[0].MediaNote
	close(describe)
	if pending == nil {
		t.Fatal("history lost the description that was still being written")
	}
	<-pending.Ready
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("102", "u2", "jacky32", "<@bot> fakt", time.Time{})})

	if len(rec.requests) != 3 {
		t.Fatalf("%d chat requests, want 3", len(rec.requests))
	}
	bare := "jacky32 (<@u2>): @Vespra koukej [image]"
	if second := rec.requests[1]; !strings.Contains(second[0], `"image_url"`) || second[1] != bare {
		t.Errorf("second turn got %.300q, want the image itself and the message without a note", second)
	}
	if got, want := rec.requests[2][1], bare+"\n"+mediaDescriptionLabel+"Guláš v menze.]"; got != want {
		t.Errorf("third turn got %q, want %q", got, want)
	}
}

func TestNextTurnWaitsForDescriptionOfImageItCannotSee(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, seesImagesModelList, nil,
		`{"role":"assistant","content":"Hezký."}`, `{"role":"assistant","content":"Guláš."}`)
	describeImagesWith(t, a, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"Guláš v menze."}}]}`)
	})

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{imageMsg(a)})
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("101", "u2", "jacky32", "<@bot> co to je", time.Time{})})

	want := "jacky32 (<@u2>): @Vespra koukej [image]\n" + mediaDescriptionLabel + "Guláš v menze.]"
	if len(rec.requests) != 2 || rec.requests[1][0] != want {
		t.Errorf("model got %q, want the second turn to start with %q", rec.requests, want)
	}
}

func addBotMember(t *testing.T, a *ChannelAgent) {
	t.Helper()
	member := &discordgo.Member{GuildID: "server", User: a.resources.Session.State.User, Nick: "Strejda Karel", Roles: []string{"r1"}}
	if err := a.resources.Session.State.GuildAdd(&discordgo.Guild{ID: "server", Members: []*discordgo.Member{member}}); err != nil {
		t.Fatal(err)
	}
}

func TestSmartModeSkipsMessagesToOthers(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`,
		[]string{`{"id":"100","content":"<@u3> jdeš na pivo?","author":{"id":"u1","username":"roytak"},"mentions":[{"id":"u3","username":"mylan"}]}`},
		`{"role":"assistant","content":"Jo, ptal se roytak."}`)
	toMylan := func(id string) *discordgo.MessageCreate {
		m := guildMsg(id, "u1", "roytak", "<@u3> jdeš na pivo?", time.Time{})
		m.Mentions = []*discordgo.User{{ID: "u3", Username: "mylan"}}
		return m
	}

	addBotMember(t, a)
	a.awaitsAnswer.Store(false)
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{toMylan("100")})
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{toMylan("100"), toMylan("101")})
	if len(rec.requests) != 0 || rec.historyRequests != 0 {
		t.Fatalf("%d chat and %d Discord requests for messages to someone else, want none", len(rec.requests), rec.historyRequests)
	}

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("110", "u2", "jacky32", "<@bot> ptal se někdo?", time.Time{})})
	if len(rec.requests) != 1 || !strings.Contains(strings.Join(rec.requests[0], "\n"), "jdeš na pivo?") {
		t.Errorf("model got %q, want the skipped message in it", rec.requests)
	}
}

func TestSmartModeStillReadsMessagesForTheBot(t *testing.T) {
	mylan := &discordgo.User{ID: "u3", Username: "mylan"}
	bot := &discordgo.User{ID: "bot", Username: "Vespra"}
	toBoth := func(content string, change func(*discordgo.MessageCreate)) *discordgo.MessageCreate {
		m := guildMsg("100", "u1", "roytak", content, time.Time{})
		m.Mentions = []*discordgo.User{mylan}
		if change != nil {
			change(m)
		}
		return m
	}
	toMylan := toBoth("<@u3> jdeš na pivo?", nil)
	for _, tc := range []struct {
		name string
		msgs []*discordgo.MessageCreate
	}{
		{"mention of the bot", []*discordgo.MessageCreate{toBoth("<@bot> <@u3> kdo má pravdu?", func(m *discordgo.MessageCreate) { m.Mentions = append(m.Mentions, bot) })}},
		{"reply to the bot", []*discordgo.MessageCreate{toBoth("<@u3> taky", func(m *discordgo.MessageCreate) {
			m.MessageReference = &discordgo.MessageReference{MessageID: "99"}
			m.ReferencedMessage = &discordgo.Message{ID: "99", Author: bot, Content: "Kdo jde?"}
		})}},
		{"name of the bot", []*discordgo.MessageCreate{toBoth("vespro, jde <@u3>?", nil)}},
		{"nickname of the bot", []*discordgo.MessageCreate{toBoth("Strejdo Karle, jde <@u3>?", nil)}},
		{"role of the bot", []*discordgo.MessageCreate{toBoth("<@&r1> jde <@u3>?", func(m *discordgo.MessageCreate) { m.MentionRoles = []string{"r1"} })}},
		{"batch with a message for everyone", []*discordgo.MessageCreate{toMylan, guildMsg("101", "u1", "roytak", "kdo další?", time.Time{})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`, nil)
			addBotMember(t, a)
			a.awaitsAnswer.Store(false)
			a.handleMessages(context.Background(), tc.msgs)
			if len(rec.requests) != 1 {
				t.Errorf("%d chat requests, want 1", len(rec.requests))
			}
		})
	}
}

func TestSmartModeReadsTheMessageAfterTheBotSpoke(t *testing.T) {
	toMylan := guildMsg("110", "u1", "roytak", "<@u3>", time.Time{})
	toMylan.Mentions = []*discordgo.User{{ID: "u3", Username: "mylan"}}
	later := *toMylan
	for _, tc := range []struct {
		name  string
		speak func(a *ChannelAgent)
	}{
		{"new agent", func(*ChannelAgent) {}},
		{"answer with a reaction to it", func(a *ChannelAgent) {
			a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u1", "roytak", "<@bot> pozvi někoho", time.Time{})})
			a.history = recordReaction(a.history, reactionNote{userLabel: "mylan", emoji: "👍", snippet: "Koho?"}, 20)
		}},
		{"scheduled task", func(a *ChannelAgent) {
			a.handleScheduledTask(context.Background(), schedule.Task{UserID: "u1", Prompt: "zeptej se, kdo jde"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`, nil, `{"role":"assistant","content":"Koho?"}`)
			addBotMember(t, a)
			tc.speak(a)
			before := len(rec.requests)

			a.handleMessages(context.Background(), []*discordgo.MessageCreate{toMylan})
			if n := len(rec.requests) - before; n != 1 {
				t.Errorf("%d chat requests for a possible answer to the bot, want 1", n)
			}
			if before == 0 {
				return
			}
			a.handleMessages(context.Background(), []*discordgo.MessageCreate{&later})
			if n := len(rec.requests) - before; n != 1 {
				t.Errorf("%d chat requests after the next message to someone else, want still 1", n)
			}
		})
	}
}

// The reported case: a member's tag of a subscriber-only :cat: has the ID of an
// emoji the bot may not use, and the server has a normal :cat: too.
func TestBotUsesTheServersOwnEmoji(t *testing.T) {
	const cat = "<:cat:111>"
	long := strings.Repeat("a", 1000) + " " + strings.Repeat("b", 990) + " :cat:"
	call := func(tool, key, value string) string {
		args, _ := json.Marshal(map[string]string{key: value})
		return fmt.Sprintf(`{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":%q,"arguments":%q}}]}`, tool, args)
	}
	newAgent := func(t *testing.T, reply string) (*ChannelAgent, *contextTestServer) {
		a, rec := newContextTestAgent(t, config.ModeAll, `{"data":[]}`, nil, reply)
		if err := a.resources.Session.State.GuildAdd(&discordgo.Guild{ID: "server", Emojis: []*discordgo.Emoji{
			{ID: "111", Name: "cat", Available: true},
			{ID: "222", Name: "wave", Animated: true, Available: true},
		}}); err != nil {
			t.Fatal(err)
		}
		return a, rec
	}

	for content, want := range map[string][]string{
		"hi <:cat:999> :cat: <:wave:222> <:other:999>": {"hi " + cat + " " + cat + " <a:wave:222> <:other:999>"},
		"at 10:30:45 :smile: :cat:":                    {"at 10:30:45 :smile: " + cat},
		"write `:cat:` or ``<:cat:9>`` for :cat:":      {"write `:cat:` or ``<:cat:9>`` for " + cat},
		"```yaml\na:cat:b\n```\n:cat:":                 {"```yaml\na:cat:b\n```\n" + cat},
		":cat: ```\ncut off :cat:":                     {cat + " ```\ncut off :cat:"},
		long:                                           {strings.Repeat("a", 1000) + " " + strings.Repeat("b", 990) + " ", cat},
	} {
		for name, reply := range map[string]string{
			"plain text": fmt.Sprintf(`{"role":"assistant","content":%q}`, content),
			"reply tool": call("reply", "content", content),
		} {
			a, rec := newAgent(t, reply)
			a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u1", "roytak", "ahoj <:cat:999>", time.Time{})})
			if !slices.Equal(rec.sent, want) {
				t.Errorf("%s: %q sent as %q, want %q", name, content, rec.sent, want)
			}
		}
	}

	a, rec := newAgent(t, `{"role":"assistant","content":"Good morning <:cat:999>"}`)
	a.handleScheduledTask(context.Background(), schedule.Task{UserID: "u1", Prompt: "say good morning with <:cat:999>"})
	if want := []string{"Good morning " + cat}; !slices.Equal(rec.sent, want) {
		t.Errorf("scheduled task sent %q, want %q", rec.sent, want)
	}

	for emoji, want := range map[string]string{
		":cat:": "cat:111", "cat": "cat:111", "<:cat:999>": "cat:111", "<a:wave:222>": "wave:222", "<:other:999>": "other:999", "👍": "👍",
	} {
		a, rec := newAgent(t, call("react", "emoji", emoji))
		a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u1", "roytak", "ahoj", time.Time{})})
		if want := []string{want}; !slices.Equal(rec.reactions, want) {
			t.Errorf("reaction %q sent as %q, want %q", emoji, rec.reactions, want)
		}
	}
}

// A subscriber-only emoji is in the server's list too, limited to a role.
func TestBotUsesARestrictedEmojiOnlyWithItsRole(t *testing.T) {
	restricted := &discordgo.Emoji{ID: "999", Name: "cat", Roles: []string{"sub"}, Managed: true, Available: true}
	normal := &discordgo.Emoji{ID: "111", Name: "cat", Available: true}
	for name, tc := range map[string]struct {
		members []*discordgo.Member
		sent    string
		listed  int
	}{
		"unknown member":   {nil, "hi <:cat:111> and <:cat:111>", 1},
		"without the role": {[]*discordgo.Member{{User: &discordgo.User{ID: "bot"}, Roles: []string{"mod"}}}, "hi <:cat:111> and <:cat:111>", 1},
		"with the role":    {[]*discordgo.Member{{User: &discordgo.User{ID: "bot"}, Roles: []string{"sub"}}}, "hi <:cat:999> and <:cat:999>", 2},
	} {
		t.Run(name, func(t *testing.T) {
			a, rec := newContextTestAgent(t, config.ModeAll, `{"data":[]}`, nil, `{"role":"assistant","content":"hi <:cat:999> and :cat:"}`)
			if err := a.resources.Session.State.GuildAdd(&discordgo.Guild{ID: "server", Emojis: []*discordgo.Emoji{restricted, normal}, Members: tc.members}); err != nil {
				t.Fatal(err)
			}
			prompt, _ := a.buildSystemPrompt(a.cfgStore.Get(), "channel", nil, "Vespra", false)
			_, list, _ := strings.Cut(prompt, "not in every message.\n")
			if got := strings.Count(list, ":cat:"); got != tc.listed {
				t.Errorf("prompt lists :cat: %d times, want %d", got, tc.listed)
			}
			a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "u1", "roytak", "ahoj", time.Time{})})
			if want := []string{tc.sent}; !slices.Equal(rec.sent, want) {
				t.Errorf("sent %q, want %q", rec.sent, want)
			}
		})
	}
}

// The model repeats the status reply it sees. The reply tool recognizes only an
// exact repeat, so the model must see its replies of this turn as it wrote them.
func TestRepeatedStatusReplyDoesNotReplaceTheAnswer(t *testing.T) {
	const search = `{"id":"s1","type":"function","function":{"name":"search_messages","arguments":"{\"content\":\"pivo\"}"}}`
	reply := func(arguments string) string {
		return `{"id":"r1","type":"function","function":{"name":"reply","arguments":"` + arguments + `"}}`
	}
	a, rec := newContextTestAgent(t, config.ModeAll, `{"data":[]}`, nil,
		`{"role":"assistant","tool_calls":[`+reply(`{\"content\":\"<@7> Looking <:cat:111>\"}`)+`,`+search+`]}`,
		`{"role":"assistant","tool_calls":[`+reply(`{repeat}`)+`,`+search+`]}`,
		`{"role":"assistant","tool_calls":[`+reply(`{\"content\":\"The answer is 42\"}`)+`]}`)
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("100", "7", "roytak", "kdy je pivo?", time.Time{})})
	if want := []string{"<@7> Looking <:cat:111>", "The answer is 42"}; !slices.Equal(rec.sent, want) {
		t.Errorf("sent %q, want %q", rec.sent, want)
	}
}

// The model names a recent image by the number in its label. A number from an
// older turn must not lead to the image that took its place.
func TestRecentImageIsUsedByItsNumber(t *testing.T) {
	recentImage := func(id, name string) string {
		return fmt.Sprintf(`{"id":"%s","content":"koukej","author":{"id":"u9","username":"roytak"},"attachments":[{"id":"a1","filename":"%[2]s.png","content_type":"image/png","url":"{server}/%[2]s.png?ex=1"}]}`, id, name)
	}
	call := func(tool, args string) string {
		return fmt.Sprintf(`{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":%q,"arguments":%q}}]}`, tool, args)
	}
	channelMessages := []string{recentImage("090", "menza")}
	a, rec := newContextTestAgent(t, config.ModeMention, seesImagesModelList, channelMessages,
		call("visual_memory_save", `{"label":"Menza","image_numbers":[1]}`), `{"role":"assistant","content":"Pamatuju."}`,
		call("generate_image", `{"prompt":"darker","image_numbers":[1]}`), `{"role":"assistant","content":"Který?"}`)
	a.cfgStore.Get().Tools.Image.APIKey = "fake"
	noRequests, cancel := context.WithCancel(context.Background())
	cancel()
	a.ctx = noRequests
	downloads := &countingTransport{}
	a.httpClient = &http.Client{Transport: downloads}

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("101", "u2", "jacky32", "<@bot> tohle je menza", time.Time{})})
	rec.mu.Lock()
	channelMessages[0] = recentImage("102", "park")
	rec.mu.Unlock()
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("103", "u2", "jacky32", "<@bot> ztmav to", time.Time{})})

	if len(rec.requests) != 4 {
		t.Fatalf("%d chat requests, want 4", len(rec.requests))
	}
	if !strings.Contains(rec.requests[0][0], "koukej [image] (image 1)") || !strings.Contains(rec.requests[2][0], "koukej [image] (image 2)") {
		t.Errorf("labels = %.400s and %.400s, want image 1 and image 2", rec.requests[0][0], rec.requests[2][0])
	}
	rows, _, err := a.resources.Memory.ListVisual(context.Background(), memory.VisualListOptions{ServerID: "server"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Label != "Menza" {
		t.Errorf("saved images = %+v, want Menza", rows)
	}
	last := rec.requests[3]
	if got := last[len(last)-1]; !strings.Contains(got, "no recent image has number 1 now") {
		t.Errorf("result of the old number = %q, want an error", got)
	}
	if a.imagesPending.Load() > 0 || len(a.postedCh) > 0 {
		t.Error("an image was started for an old number")
	}
	if n := downloads.requests.Load(); n != 2 {
		t.Errorf("%d downloads, want one per image", n)
	}
}

func TestHistoryKeepsOnlyTheNewestLongChannelRead(t *testing.T) {
	var channelMessages []string
	for i := range 50 {
		channelMessages = append(channelMessages, fmt.Sprintf(`{"id":"%d","content":%q,"author":{"id":"u9","username":"roytak"}}`, 200-i, "pivo "+strings.Repeat("a", 390)))
	}
	read := toolStep("", "search_messages", `{"after":"2015-01-01"}`)
	a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, channelMessages,
		read, textStep("Bylo pivo."), read, textStep("Zase pivo."), textStep("Jo."))
	for i, question := range []string{"shrň to", "shrň to znovu", "fakt?"} {
		a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg(fmt.Sprint(201+i), "u2", "jacky32", "<@bot> "+question, time.Time{})})
	}

	if len(rec.requests) != 5 {
		t.Fatalf("%d chat requests, want 5", len(rec.requests))
	}
	for request, reads := range map[int]int{1: 1, 2: 1, 4: 1} {
		if got := strings.Count(strings.Join(rec.requests[request], "\n"), "All 50 messages of this channel"); got != reads {
			t.Errorf("request %d has %d channel reads, want %d", request+1, got, reads)
		}
	}
	last := strings.Join(rec.requests[4], "\n")
	if !strings.Contains(last, "Bylo pivo.") || !strings.Contains(last, longResultGoneNote) {
		t.Errorf("the last request lacks the first answer or the note for its messages: %.300s", last)
	}
}

func TestFailedImageTextReachesTheNextTurn(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, nil,
		`{"role":"assistant","content":"Kreslím."}`, `{"role":"assistant","content":"Nepovedlo se."}`)
	a.cfgStore.Get().Tools.Image.APIKey = "fake"
	a.cfgStore.Get().Tools.Image.TimeoutSeconds = 5
	a.ctx = context.Background()
	fal := httptest.NewServer(http.NotFoundHandler())
	defer fal.Close()
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("101", "u2", "jacky32", "<@bot> nakresli psa", time.Time{})})

	deps := a.imageGenDeps(a.makeSendImageFn("channel"), a.channelSendFn("channel", nil, false), nil, nil, "channel", "101")
	deps.BaseURL = fal.URL
	noop := func(string) error { return nil }
	reg := tools.NewDefaultRegistry(a.resources.Memory, "server", 0, 5, noop, noop, nil, deps, 2)
	if _, err := reg.Dispatch(context.Background(), tools.ToolNameImageGen, json.RawMessage(`{"prompt":"a dog"}`)); err != nil {
		t.Fatal(err)
	}
	a.imageWg.Wait()
	a.recordPendingReactions()
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("102", "u2", "jacky32", "<@bot> kde je", time.Time{})})

	const failure = "Failed to generate image (HTTP 404)."
	if !slices.Contains(rec.sent, failure) {
		t.Fatalf("sent = %q, want %q", rec.sent, failure)
	}
	if len(rec.requests) != 2 || !strings.Contains(strings.Join(rec.requests[1], "\n"), failure) {
		t.Errorf("second turn got %q, want %q in it", rec.requests, failure)
	}
}

// The reported case: the second person was told to wait and never got the image.
func TestImageAskedForDuringAnotherOneIsMadeAfterIt(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, nil,
		toolStep("Kreslím psa.", "generate_image", `{"prompt":"dog"}`),
		toolStep("Kreslím kočku.", "generate_image", `{"prompt":"cat"}`), textStep("Kočka je na řadě po psovi."))
	a.cfgStore.Get().Tools.Image.APIKey = "fake"
	a.cfgStore.Get().Tools.Image.TimeoutSeconds = 5
	a.ctx = context.Background()
	secondTurnOver := make(chan struct{})
	fal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, strings.TrimPrefix(r.URL.Path, "/"))
			return
		}
		<-secondTurnOver
		var body struct{ Prompt string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		fmt.Fprintf(w, `{"images":[{"url":"https://fal.media/%s"}]}`, body.Prompt)
	}))
	defer fal.Close()
	http.DefaultClient.Transport = scheduledTaskTransport{baseURL: fal.URL}
	defer func() { http.DefaultClient.Transport = nil }()

	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("101", "u1", "roytak", "<@bot> nakresli psa", time.Time{})})
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg("102", "u2", "jacky32", "<@bot> nakresli kočku", time.Time{})})
	if !a.hasWork() {
		t.Error("the agent may go idle while an image is waiting")
	}
	close(secondTurnOver)
	a.imageWg.Wait()

	if want := []string{"Kreslím psa.", "Kočka je na řadě po psovi.", "file: dog", "file: cat"}; !slices.Equal(rec.sent, want) {
		t.Errorf("sent %q, want %q", rec.sent, want)
	}
	if len(rec.requests) != 3 || !strings.Contains(strings.Join(rec.requests[2], "\n"), "Queued, not started yet") {
		t.Errorf("model got %q, want it to hear that the second image waits", rec.requests)
	}
}

func TestModelIsToldAboutImageItCouldNotSee(t *testing.T) {
	for name, tt := range map[string]struct {
		models   string
		failures int32
	}{
		"download failed":    {seesImagesModelList, 2},
		"description failed": {`{"data":[{"id":"main-model","architecture":{"input_modalities":["text"]}}]}`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			a, rec := newContextTestAgent(t, config.ModeMention, tt.models, nil, `{"role":"assistant","content":"Nevidím."}`)
			describeImagesWith(t, a, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) })
			a.httpClient = &http.Client{Transport: &failFirstTransport{failures: tt.failures}}

			a.handleMessages(context.Background(), []*discordgo.MessageCreate{imageMsg(a)})

			want := "jacky32 (<@u2>): @Vespra koukej [image]\n" + mediaUnseenNote
			if len(rec.requests) != 1 || rec.requests[0][0] != want {
				t.Errorf("model got %q, want %q", rec.requests, want)
			}
		})
	}
}
