package agent

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/tomasmach/vespra/config"
)

func sayInChannel(a *ChannelAgent, id int, content string) {
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{guildMsg(strconv.Itoa(id), "u1", "roytak", content, time.Now())})
}

// The reported case: in smart mode the bot answered nearly every message of a
// talk between people. The limits hold even when the model always wants to write.
func TestSmartModeLimitsAnswersNobodyAskedFor(t *testing.T) {
	for name, tc := range map[string]struct {
		decision string
		want     int
	}{
		"joins in on its own":        {decisionSpeakUp, 1},
		"thinks people write to it":  {decisionAnswerBot, maxFollowUps},
		"answer that is no decision": {"Jasně, pomůžu!", 0},
	} {
		t.Run(name, func(t *testing.T) {
			var steps []string
			for i := range 20 {
				steps = append(steps, textStep(tc.decision))
				if i < tc.want {
					steps = append(steps, textStep(fmt.Sprintf("odpověď %d", i)))
				}
			}
			a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`, nil, steps...)
			for i := range 10 {
				sayInChannel(a, 100+i, "kolik stojí pivo?")
			}
			if len(rec.sent) != tc.want {
				t.Fatalf("sent %q, want %d messages", rec.sent, tc.want)
			}

			before := len(rec.requests)
			sayInChannel(a, 200, "<@bot> a teď?")
			if len(rec.requests) != before+1 {
				t.Errorf("%d requests for a message to the bot, want 1", len(rec.requests)-before)
			}
		})
	}
}

func TestSmartModeJoinsInAgainAfterAPause(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`, nil,
		textStep(decisionSpeakUp), textStep("Padesát."), textStep(decisionSpeakUp), textStep("Šedesát."))
	sayInChannel(a, 100, "kolik stojí pivo?")
	pause := -speakUpPause
	a.lastPost.Add(int64(pause))
	a.spokeUpAt = a.spokeUpAt.Add(pause)
	sayInChannel(a, 101, "a kolik víno?")
	if want := []string{"Padesát.", "Šedesát."}; !slices.Equal(rec.sent, want) {
		t.Errorf("sent %q, want %q", rec.sent, want)
	}
}

func TestSmartModeKnowsThePostFromBeforeARestart(t *testing.T) {
	post := fmt.Sprintf(`{"id":"90","content":"Padesát.","author":{"id":"bot","username":"Vespra","bot":true},"timestamp":%q}`, time.Now().Add(-5*time.Minute).Format(time.RFC3339))
	a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`, []string{post}, textStep(decisionSpeakUp), textStep("Šedesát."))
	sayInChannel(a, 100, "kolik stojí víno?")
	if len(rec.sent) != 0 {
		t.Errorf("sent %q five minutes after its last post, want nothing", rec.sent)
	}
	if len(rec.requests) != 1 || !strings.Contains(rec.requests[0][0], "Padesát.") {
		t.Errorf("requests %q, want one decision that shows the earlier post", rec.requests)
	}
}

func TestSmartModePostsOnlyTheFinalAnswerWhenItJoinsIn(t *testing.T) {
	a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`, nil, textStep(decisionSpeakUp),
		toolStep("Mrknu.", "reply", `{"content":"Hledám."}`, "memory_recall", `{"query":"pivo"}`), textStep("Padesát."))
	sayInChannel(a, 100, "kolik stojí pivo?")
	if want := []string{"Padesát."}; !slices.Equal(rec.sent, want) {
		t.Errorf("sent %q, want %q", rec.sent, want)
	}
}

func TestSmartModeDropsAnAnswerThatComesTooLate(t *testing.T) {
	for waiting, want := range map[int]int{maxNewerMessages: 1, maxNewerMessages + 1: 0} {
		a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`, nil, textStep(decisionSpeakUp), textStep("Padesát."))
		for i := range waiting {
			a.msgCh <- queuedMessage{MessageCreate: guildMsg(strconv.Itoa(101+i), "u2", "jacky32", "už vím", time.Now())}
		}
		sayInChannel(a, 100, "kolik stojí pivo?")
		if len(rec.sent) != want {
			t.Errorf("with %d newer messages sent %q, want %d messages", waiting, rec.sent, want)
		}
	}
}

func TestSmartModeWaitsLongerForATalkBetweenPeople(t *testing.T) {
	const debounce, maxWait = 1500 * time.Millisecond, 5 * time.Second
	for _, tc := range []struct {
		name, mode, content string
		sincePost           time.Duration
		longer              bool
	}{
		{"talk", config.ModeSmart, "jdeme na pivo", time.Hour, true},
		{"just after a post of the bot", config.ModeSmart, "a víno?", time.Second, false},
		{"message to the bot", config.ModeSmart, "vespro, kolik stojí pivo?", time.Hour, false},
		{"its nickname", config.ModeSmart, "Strejdo Karle, kolik stojí pivo?", time.Hour, false},
		{"other mode", config.ModeAll, "jdeme na pivo", time.Hour, false},
	} {
		a, _ := newContextTestAgent(t, tc.mode, `{"data":[]}`, nil)
		addBotMember(t, a)
		cfg := a.cfgStore.Get()
		cfg.Agent.CoalesceDebounceMs, cfg.Agent.CoalesceMaxWaitMs = int(debounce.Milliseconds()), int(maxWait.Milliseconds())
		a.lastPost.Store(time.Now().Add(-tc.sincePost).UnixNano())
		gotDebounce, gotMaxWait := a.waitTimes(cfg, []*discordgo.MessageCreate{guildMsg("100", "u1", "roytak", tc.content, time.Now())})
		if longer := gotDebounce == smartDebounce && gotMaxWait == smartMaxWait; longer != tc.longer || !longer && (gotDebounce != debounce || gotMaxWait != maxWait) {
			t.Errorf("%s: waits %v and at most %v, want longer = %v", tc.name, gotDebounce, gotMaxWait, tc.longer)
		}
	}
}

func TestSmartModeAnswersAPingOfTheBotsOwnRole(t *testing.T) {
	for name, managed := range map[string]bool{"role of the bot": true, "role people share with the bot": false} {
		t.Run(name, func(t *testing.T) {
			a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`, nil, textStep("Padesát."))
			addBotMember(t, a)
			if err := a.resources.Session.State.RoleAdd("server", &discordgo.Role{ID: "r1", Managed: managed}); err != nil {
				t.Fatal(err)
			}
			msg := guildMsg("100", "u1", "roytak", "<@&r1> kolik stojí pivo?", time.Now())
			msg.MentionRoles = []string{"r1"}
			a.handleMessages(context.Background(), []*discordgo.MessageCreate{msg})
			if answered := len(rec.sent) == 1; answered != managed {
				t.Errorf("sent %q, want an answer without a decision = %v", rec.sent, managed)
			}
		})
	}
}

func TestSmartDecisionShowsAPostOfTheBotBetweenNewMessages(t *testing.T) {
	post := fmt.Sprintf(`{"id":"101","content":"Padesát, chceš i víno?","author":{"id":"bot","username":"Vespra","bot":true},"timestamp":%q}`, time.Now().Format(time.RFC3339))
	a, rec := newContextTestAgent(t, config.ModeSmart, `{"data":[]}`, []string{post})
	a.handleMessages(context.Background(), []*discordgo.MessageCreate{
		guildMsg("100", "u2", "jacky32", "hm", time.Now()),
		guildMsg("102", "u1", "roytak", "jo, prosím", time.Now()),
	})
	if len(rec.requests) != 1 {
		t.Fatalf("%d requests, want one decision", len(rec.requests))
	}
	request := rec.requests[0][0]
	first, bot, answer := strings.Index(request, "hm"), strings.Index(request, "Padesát"), strings.Index(request, "jo, prosím")
	if first < 0 || bot < first || answer < bot {
		t.Errorf("decision request %q, want the post of the bot between the two messages", request)
	}
}
