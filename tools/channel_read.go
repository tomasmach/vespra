package tools

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
)

const (
	// Discord returns at most this many channel messages per request.
	readPageSize = 100
	maxReadPages = 15
	// maxReadRunes is what the reads of one turn may return together, so that a
	// recap of a whole week fits into the context of the model.
	maxReadRunes      = 120000
	maxReadLineRunes  = 400
	minShownReactions = 2
)

// The model follows this note where the general advice to write one to three
// sentences made it squeeze hours into one paragraph.
const recapNote = `
[If you were asked for a recap, it may be longer than your usual answer: 4 to 6 lines, each starting with "- " and covering one topic in one or two short sentences. No introduction and no closing line. Pick the topics from the whole time, first the ones people spent the most messages on, and prefer what people did and laughed at among themselves to what they asked you. One topic per line, not a list of everything. Tell it in your own voice, like a friend who sat there and is telling somebody who was away. Call yourself "I".
"A to B" means that A answers B. Write only what a line above says: who did it, to whom, and what came of it. Jokes, threats and plans did not happen. Your memories do not count here.
When the request or the task asks for another form, or for a tag of somebody, that comes first.]`

const readLimitNote = "You cannot read more of the channel in this answer. Answer from what you have."

var customEmojiRe = regexp.MustCompile(`<a?:(\w+):\d+>`)

// readChannel returns the messages with IDs from afterID up to beforeID (0 means
// until now), oldest first. The lines are shorter than search results, so one
// call covers days. When there are too many messages, the oldest are left out:
// the model often did not call again for a second part, and lost the newest.
func (t *searchMessagesTool) readChannel(ctx context.Context, afterID, beforeID int64) (string, error) {
	if t.readRunes >= maxReadRunes-maxReadLineRunes {
		return readLimitNote, nil
	}
	var msgs []*discordgo.Message // newest first
	complete := false
	last := ""
	if beforeID > 0 {
		last = strconv.FormatInt(beforeID, 10)
	}
	for page := 0; page < maxReadPages && !complete; page++ {
		found, err := t.session.ChannelMessages(t.channelID, readPageSize, last, "", "", discordgo.WithContext(ctx))
		if err != nil {
			if page == 0 {
				return "", fmt.Errorf("read channel: %w", err)
			}
			slog.Warn("channel read stopped before its end", "error", err, "channel_id", t.channelID)
			break
		}
		complete = len(found) < readPageSize
		for _, m := range found {
			id, err := strconv.ParseInt(m.ID, 10, 64)
			if err != nil {
				return "", fmt.Errorf("message ID %q: %w", m.ID, err)
			}
			if id < afterID {
				complete = true
				break
			}
			msgs = append(msgs, m)
			last = m.ID
		}
	}

	type channelLine struct {
		sent time.Time
		text string
	}
	var lines []channelLine // newest first
	var people []string
	for _, m := range msgs {
		body := readBody(m)
		if m.Author == nil || body == "" {
			continue
		}
		sent := m.Timestamp.In(time.Local)
		line := sent.Format("15:04 ") + t.readAuthor(m) + ": " + body + "\n"
		size := utf8.RuneCountInString(line)
		if t.readRunes+size > maxReadRunes {
			complete = false
			break
		}
		t.readRunes += size
		lines = append(lines, channelLine{sent, line})
		if person := t.readName(m.Author) + " (<@" + m.Author.ID + ">)"; !slices.Contains(people, person) {
			people = append(people, person)
		}
	}
	switch {
	case len(lines) == 0 && complete:
		return "Nobody wrote in this channel in that time.", nil
	case len(lines) == 0:
		return readLimitNote, nil
	}
	var text strings.Builder
	var day string
	for _, line := range slices.Backward(lines) {
		if d := line.sent.Format("2006-01-02"); d != day {
			day = d
			text.WriteString(d + "\n")
		}
		text.WriteString(line.text)
	}

	header := fmt.Sprintf("All %d messages of this channel from that time, oldest first.", len(lines))
	if !complete {
		header = fmt.Sprintf("Only the newest %d messages of this channel from that time, oldest first. The ones before %s did not fit, so say that you looked only from then on.", len(lines), lines[len(lines)-1].sent.Format("2006-01-02 15:04"))
	}
	return fmt.Sprintf("%s For a link to a message, find it by content.\nPeople: %s\n\n%s%s", header, strings.Join(people, ", "), text.String(), recapNote), nil
}

func (t *searchMessagesTool) readAuthor(m *discordgo.Message) string {
	if m.ReferencedMessage != nil && m.ReferencedMessage.Author != nil {
		return t.readName(m.Author) + " to " + t.readName(m.ReferencedMessage.Author)
	}
	return t.readName(m.Author)
}

// readName marks the bot, because the model otherwise writes about itself as
// about somebody else.
func (t *searchMessagesTool) readName(u *discordgo.User) string {
	if bot := t.session.State.User; bot != nil && u.ID == bot.ID {
		return u.DisplayName() + " (you)"
	}
	return u.DisplayName()
}

// readBody is the text of a message on one line, with names instead of tags,
// followed by what else it carries.
func readBody(m *discordgo.Message) string {
	text := m.Content
	for _, s := range m.MessageSnapshots {
		if s.Message != nil {
			text += " [forwarded] " + s.Message.Content
		}
	}
	for _, u := range m.Mentions {
		text = strings.NewReplacer("<@"+u.ID+">", "@"+u.DisplayName(), "<@!"+u.ID+">", "@"+u.DisplayName()).Replace(text)
	}
	text = strings.Join(strings.Fields(customEmojiRe.ReplaceAllString(text, ":$1:")), " ")
	if runes := []rune(text); len(runes) > maxReadLineRunes {
		text = string(runes[:maxReadLineRunes]) + "..."
	}
	parts := []string{text}
	for _, a := range m.Attachments {
		kind, _, _ := strings.Cut(a.ContentType, "/")
		if kind != "image" && kind != "video" {
			kind = "file " + a.Filename
		}
		parts = append(parts, "["+kind+"]")
	}
	for _, s := range m.StickerItems {
		parts = append(parts, "[sticker "+s.Name+"]")
	}
	body := strings.TrimSpace(strings.Join(parts, " "))
	reactions := 0
	for _, r := range m.Reactions {
		reactions += r.Count
	}
	if body != "" && reactions >= minShownReactions {
		body += fmt.Sprintf(" [%d reactions]", reactions)
	}
	return body
}
