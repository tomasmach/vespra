package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
)

const (
	// Discord returns this many search results per page.
	searchPageSize  = 25
	maxSearchOffset = 9975
	// maxSearchPages is how many pages one call without a content filter reads.
	maxSearchPages       = 4
	maxSearchResultRunes = 11500
	// searchAttempts and maxIndexWait bound waiting while Discord is still indexing the server.
	searchAttempts     = 3
	maxIndexWait       = 5 * time.Second
	discordEpochMillis = 1420070400000
	minSnowflakeDigits = 17
)

// RegisterMessageSearch adds search_messages, which searches the whole history
// of channelID through Discord's guild message search. mentions are the users
// mentioned in the messages being answered.
func RegisterMessageSearch(reg *Registry, session *discordgo.Session, guildID, channelID string, mentions []*discordgo.User) {
	reg.Register(&searchMessagesTool{guildID: guildID, channelID: channelID, session: session, mentions: mentions})
}

type searchMessagesTool struct {
	guildID   string
	channelID string
	session   *discordgo.Session
	mentions  []*discordgo.User
	readRunes int // returned by readChannel in this turn
}

func (t *searchMessagesTool) Name() string { return ToolNameSearchMessages }
func (t *searchMessagesTool) Description() string {
	return "Search the whole history of this channel, including messages far older than this conversation. " +
		"Use it when someone asks what was said, who said something, or when. Filters combine. " +
		"Times are local; for a single day set after to that day and before to the next day. Returns up to 25 matches, or 100 without content, newest first. " +
		"With no filter but after (and before) it returns everything written in that time, oldest first: use that for a recap."
}
func (t *searchMessagesTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{` +
		`"content":{"type":"string","description":"One or two words the messages must contain."},` +
		`"author":{"type":"string","description":"Written by: tag <@123> or username."},` +
		`"mentions":{"type":"string","description":"Mentions: tag <@123> or username."},` +
		`"after":{"type":"string","description":"From this time on, YYYY-MM-DD or YYYY-MM-DD HH:MM."},` +
		`"before":{"type":"string","description":"Before this time, same format. For one day use the next day."},` +
		`"has":{"type":"string","enum":["image","video","sound","file","link","embed","sticker","poll"]},` +
		`"oldest_first":{"type":"boolean"},` +
		`"offset":{"type":"integer","description":"Matches to skip."}}}`)
}

func (t *searchMessagesTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Content     string `json:"content"`
		Author      string `json:"author"`
		Mentions    string `json:"mentions"`
		After       string `json:"after"`
		Before      string `json:"before"`
		Has         string `json:"has"`
		OldestFirst bool   `json:"oldest_first"`
		Offset      int    `json:"offset"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	var afterID, beforeID int64
	var err error
	if p.After != "" {
		if afterID, err = snowflakeAt(p.After); err != nil {
			return "", err
		}
	}
	if p.Before != "" {
		if beforeID, err = snowflakeAt(p.Before); err != nil {
			return "", err
		}
	}
	if p.After != "" && cmp.Or(p.Content, p.Author, p.Mentions, p.Has) == "" && p.Offset <= 0 {
		return t.readChannel(ctx, afterID, beforeID)
	}
	// Only this channel is searched, and everyone here can read it, so age-restricted channels are fine.
	query := url.Values{"channel_id": {t.channelID}, "include_nsfw": {"true"}}
	if p.Content != "" {
		query.Set("content", p.Content)
		query.Set("slop", "100") // the default 2 requires the words close to each other
	}
	for param, name := range map[string]string{"author_id": p.Author, "mentions": p.Mentions} {
		if name == "" {
			continue
		}
		userID, err := t.memberID(ctx, name)
		if err != nil {
			return "", err
		}
		query.Set(param, userID)
	}
	if p.After != "" {
		// min_id is exclusive, so start one below the first ID of that time.
		query.Set("min_id", strconv.FormatInt(afterID-1, 10))
	}
	if p.Before != "" {
		query.Set("max_id", strconv.FormatInt(beforeID, 10))
	}
	if p.Has != "" {
		query.Set("has", p.Has)
	}
	if p.OldestFirst {
		query.Set("sort_order", "asc")
	}

	pages := 1
	if p.Content == "" {
		pages = maxSearchPages
	}
	var results strings.Builder
	var total, shown, length int
	next := max(p.Offset, 0)
	for page := range pages {
		pageStart := next
		if pageStart > 0 {
			query.Set("offset", strconv.Itoa(pageStart))
		}
		firstPage := page == 0
		found, err := t.searchPage(ctx, query, discordgo.WithRetryOnRatelimit(firstPage))
		if err != nil {
			if firstPage {
				return "", err
			}
			slog.Warn("message search stopped before its last page", "error", err, "channel_id", t.channelID)
			break
		}
		total = found.TotalResults
		// Discord may return fewer messages than a page holds, so the offset moves by whole pages.
		next = pageStart + searchPageSize
		for i, m := range slices.Concat(found.Messages...) {
			line := formatMatch(m)
			length += utf8.RuneCountInString(line)
			if shown > 0 && length > maxSearchResultRunes {
				next = pageStart + i
				break
			}
			results.WriteString(line)
			shown++
		}
		if length > maxSearchResultRunes || next >= total || next > maxSearchOffset {
			break
		}
	}
	if shown == 0 && total == 0 {
		if p.Content != "" {
			return "No messages in this channel match. Try one word, another word form or no diacritics, then say you did not find it.", nil
		}
		return "No messages in this channel match.", nil
	}

	var header strings.Builder
	fmt.Fprintf(&header, "Showing %d of %d matches, only from this channel", shown, total)
	if p.Offset > 0 {
		fmt.Fprintf(&header, ", after skipping %d", p.Offset)
	}
	if next < total {
		if next <= maxSearchOffset {
			fmt.Fprintf(&header, "; call again with offset %d for more", next)
		} else {
			header.WriteString("; Discord pages no further, so narrow the time range for more")
		}
	}
	fmt.Fprintf(&header, ".\nA link to a message is https://discord.com/channels/%s/%s/ and the number in brackets.\n", t.guildID, t.channelID)
	return header.String() + results.String(), nil
}

func formatMatch(m *discordgo.Message) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s %s (<@%s>) [%s]: %s", m.Timestamp.In(time.Local).Format("2006-01-02 15:04"), m.Author.DisplayName(), m.Author.ID, m.ID, cmp.Or(ResolveMentions(m.Content, m.Mentions), "(no text)"))
	for _, a := range m.Attachments {
		fmt.Fprintf(&sb, " [attachment %s]", a.Filename)
	}
	sb.WriteString("\n")
	return sb.String()
}

type searchPage struct {
	TotalResults int                    `json:"total_results"`
	Messages     [][]*discordgo.Message `json:"messages"`
}

func (t *searchMessagesTool) searchPage(ctx context.Context, query url.Values, options ...discordgo.RequestOption) (searchPage, error) {
	var page searchPage
	body, err := t.search(ctx, query, options...)
	if err != nil {
		return page, err
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return page, fmt.Errorf("decode search results: %w", err)
	}
	return page, nil
}

// search calls Discord's message search, waiting and retrying while Discord
// answers 202 because it has not indexed the server yet.
func (t *searchMessagesTool) search(ctx context.Context, query url.Values, options ...discordgo.RequestOption) ([]byte, error) {
	uri := discordgo.EndpointGuild(t.guildID) + "/messages/search"
	options = append(options, discordgo.WithContext(ctx))
	for attempt := 1; ; attempt++ {
		body, err := t.session.RequestWithBucketID(http.MethodGet, uri+"?"+query.Encode(), nil, uri, options...)
		var restErr *discordgo.RESTError
		if attempt == searchAttempts || !errors.As(err, &restErr) || restErr.Response.StatusCode != http.StatusAccepted {
			return body, err
		}
		var notReady struct {
			RetryAfter float64 `json:"retry_after"`
		}
		json.Unmarshal(restErr.ResponseBody, &notReady) //nolint:errcheck // a missing retry_after means the default wait
		wait := time.Duration(notReady.RetryAfter * float64(time.Second))
		if wait > maxIndexWait {
			return body, err
		}
		if wait <= 0 {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

var userTagRe = regexp.MustCompile(`<@!?(\d+)>`)

// memberID returns the user ID of the server member called name, which may be
// a tag like <@123>, a user ID, username, nickname or display name.
func (t *searchMessagesTool) memberID(ctx context.Context, name string) (string, error) {
	if m := userTagRe.FindStringSubmatch(name); m != nil {
		return m[1], nil
	}
	name = strings.TrimPrefix(strings.TrimSpace(name), "@")
	if _, err := strconv.ParseUint(name, 10, 64); err == nil && len(name) >= minSnowflakeDigits {
		return name, nil
	}
	// The model sees mentions as display names, which member search does not match.
	var mentioned []string
	for _, u := range t.mentions {
		if strings.EqualFold(u.Username, name) {
			return u.ID, nil
		}
		if strings.EqualFold(u.GlobalName, name) && !slices.Contains(mentioned, u.ID) {
			mentioned = append(mentioned, u.ID)
		}
	}
	switch len(mentioned) {
	case 0:
	case 1:
		return mentioned[0], nil
	default:
		return "", fmt.Errorf("%q is the display name of several mentioned people; call again with the tag like <@123> from the chat", name)
	}
	members, err := t.session.GuildMembersSearch(t.guildID, name, 10, discordgo.WithContext(ctx))
	if err != nil {
		return "", fmt.Errorf("search members: %w", err)
	}
	var named []*discordgo.Member
	usernames := make([]string, 0, len(members))
	for _, m := range members {
		if strings.EqualFold(m.User.Username, name) {
			return m.User.ID, nil
		}
		if strings.EqualFold(m.Nick, name) || strings.EqualFold(m.User.GlobalName, name) {
			named = append(named, m)
		}
		usernames = append(usernames, m.User.Username)
	}
	switch {
	case len(named) == 1:
		return named[0].User.ID, nil
	case len(named) == 0 && len(members) == 1:
		return members[0].User.ID, nil
	case len(members) == 0:
		return "", fmt.Errorf("no member of this server is called %q; use their tag like <@123> from the chat", name)
	}
	return "", fmt.Errorf("%q matches several members (%s); call again with one exact username", name, strings.Join(usernames, ", "))
}

// snowflakeAt returns the Discord ID of the first possible message at the local time value.
func snowflakeAt(value string) (int64, error) {
	t, err := time.ParseInLocation("2006-01-02 15:04", value, time.Local)
	if err != nil {
		t, err = time.ParseInLocation("2006-01-02", value, time.Local)
	}
	if err != nil {
		return 0, fmt.Errorf("%q is not YYYY-MM-DD or YYYY-MM-DD HH:MM", value)
	}
	return (t.UnixMilli() - discordEpochMillis) << 22, nil
}

// ResolveMentions adds display names to raw Discord mention syntax (<@ID> and
// <@!ID>) using the resolved User objects Discord provides, keeping the tag so
// the model can reuse it to ping that user.
func ResolveMentions(content string, mentions []*discordgo.User) string {
	for _, u := range mentions {
		tagged := "@" + u.DisplayName() + " (<@" + u.ID + ">)"
		content = strings.ReplaceAll(content, "<@"+u.ID+">", tagged)
		content = strings.ReplaceAll(content, "<@!"+u.ID+">", tagged)
	}
	return content
}
