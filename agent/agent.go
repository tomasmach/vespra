// Package agent manages per-channel conversation goroutines and the agent router.
package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/bwmarrin/discordgo"
	"golang.org/x/text/unicode/norm"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/schedule"
	"github.com/tomasmach/vespra/soul"
	"github.com/tomasmach/vespra/tools"
)

// maxMediaDescriptionRunes is the maximum length of a media description before
// truncation. It leaves room for text transcribed from screenshots.
const maxMediaDescriptionRunes = 3000

// mediaDescriptionLabel prefixes the vision model's description in the user
// message. The wording tells the main model that it saw the media itself.
const mediaDescriptionLabel = "[What you see in the attached media: "

// mediaGoneNote replaces media in history when no description of it exists.
const mediaGoneNote = "[Media was attached here. It is no longer visible to you.]"

// toolCallRecord is used to log tool calls made during a conversation turn.
type toolCallRecord struct {
	Name   string `json:"name"`
	Result string `json:"result"`
}

const extractionPrompt = `You are a memory extraction assistant. Your only job is to analyze the conversation and save important information to long-term memory.

Save a memory for each of the following you find:
- User preferences or opinions (favourites, dislikes, how they like to be addressed)
- Personal facts (location, job, age, relationships, pronouns, pets, hobbies, skills)
- Decisions made or actions agreed upon
- Goals, plans, or ongoing projects
- Tasks or follow-ups the user wants to remember
- Anything the user explicitly asked to be remembered

Before saving each memory, call memory_recall to check if it already exists. Skip duplicates.
Do not save trivial small talk or anything unlikely to be useful later.
When you have finished saving all notable memories, stop.`

// sanitizeHistory drops leading messages that are not role "user", preventing
// orphaned tool-result or partial tool-call messages from corrupting history
// after a HistoryLimit trim.
func sanitizeHistory(msgs []llm.Message) []llm.Message {
	dropped := 0
	for len(msgs) > 0 && msgs[0].Role != "user" {
		msgs = msgs[1:]
		dropped++
	}
	if dropped > 0 {
		slog.Debug("dropped leading non-user messages after history trim", "count", dropped)
	}
	// Merge consecutive plain-text assistant messages (no tool calls) into one.
	// Back-to-back assistant entries confuse some models and can cause empty responses.
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		last := len(out) - 1
		if m.Role == "assistant" && len(m.ToolCalls) == 0 &&
			last >= 0 && out[last].Role == "assistant" && len(out[last].ToolCalls) == 0 {
			if out[last].Content != "" && m.Content != "" {
				out[last].Content += "\n\n" + m.Content
			} else if m.Content != "" {
				out[last].Content = m.Content
			}
			continue
		}
		out = append(out, m)
	}
	return out
}

type queuedMessage struct {
	*discordgo.MessageCreate
	arrivedAt time.Time
}

// ChannelAgent is a per-channel conversation goroutine.
type ChannelAgent struct {
	channelID string
	serverID  string
	parentID  string // parent channel of a thread or forum post; set at the start of run()

	cfgStore      *config.Store
	llm           *llm.Client
	httpClient    *http.Client
	images        *imageCache
	scheduleStore *schedule.Store
	resources     *AgentResources
	logger        *slog.Logger

	soulText          string
	history           []llm.Message  // capped to cfg.Agent.HistoryLimit
	turnCount         int            // incremented each completed turn; triggers background extraction
	lastActive        atomic.Int64   // UnixNano; written by agent goroutine, read by Status()
	extractionRunning atomic.Bool    // prevents concurrent extraction goroutines from piling up
	extractionWg      sync.WaitGroup // tracks in-flight memory extraction goroutines
	searchRunning     atomic.Bool    // prevents concurrent web searches
	searchWg          sync.WaitGroup // tracks in-flight web search goroutines
	imageRunning      atomic.Bool    // prevents concurrent image generations
	imageWg           sync.WaitGroup // tracks in-flight image generation goroutines
	sendMu            sync.Mutex     // guards sendTimestamps
	sendTimestamps    []time.Time    // sliding window for outgoing rate limit
	awaitsAnswer      atomic.Bool    // true from a post of the bot, or the start of the agent, to the next message

	lastSeenID string // newest channel message history already covers; catchUp loads what came after it

	ctx        context.Context    // for background work of a turn; set at the start of run()
	msgCh      chan queuedMessage // buffered 100
	waitingCh  chan queuedMessage // buffered 100; messages a scheduled turn found in msgCh, answered right after it
	taskCh     chan schedule.Task
	internalCh chan string        // buffered; receives system messages (e.g., web search results)
	reactionCh chan reactionNote  // buffered; reactions to the bot's messages, recorded without a reply
	cancel     context.CancelFunc // stops this agent and aborts its running turn
}

// authorLabel prefers the server nickname, which Discord sends only with live
// messages, so history fetched over REST falls back to the display name.
func authorLabel(m *discordgo.Message) string {
	name := m.Author.DisplayName()
	if m.Member != nil && m.Member.Nick != "" {
		name = m.Member.Nick
	}
	return name + " (<@" + m.Author.ID + ">)"
}

// isModelImage reports whether models take images of contentType. One image of
// another type makes the provider refuse the whole request.
func isModelImage(contentType string) bool {
	switch contentType {
	case "image/png", "image/apng", "image/jpeg", "image/jpg", "image/gif", "image/webp":
		return true
	}
	return false
}

// hasImageAttachments reports whether the message has at least one image attachment that models take.
func hasImageAttachments(m *discordgo.Message) bool {
	for _, a := range m.Attachments {
		if isModelImage(a.ContentType) {
			return true
		}
	}
	return false
}

// hasVideoAttachments reports whether the message has at least one video attachment.
func hasVideoAttachments(m *discordgo.Message) bool {
	for _, a := range m.Attachments {
		if strings.HasPrefix(a.ContentType, "video/") {
			return true
		}
	}
	return false
}

// hasGifEmbeds reports whether the message has at least one gifv embed with a thumbnail.
func hasGifEmbeds(m *discordgo.Message) bool {
	return len(gifEmbedURLs(m)) > 0
}

// gifEmbedURLs returns the thumbnail URLs of all gifv embeds in the message,
// preferring ProxyURL for Discord CDN stability.
func gifEmbedURLs(m *discordgo.Message) []string {
	var urls []string
	for _, e := range m.Embeds {
		if e.Type != discordgo.EmbedTypeGifv || e.Thumbnail == nil {
			continue
		}
		thumbnailURL := e.Thumbnail.ProxyURL
		if thumbnailURL == "" {
			thumbnailURL = e.Thumbnail.URL
		}
		if thumbnailURL != "" {
			urls = append(urls, thumbnailURL)
		}
	}
	return urls
}

// formatMessageContent replaces raw Discord mention syntax (<@ID> and <@!ID>)
// for the bot with a human-readable "@botName" so the LLM sees natural text.
func formatMessageContent(content, botID, botName string) string {
	content = strings.ReplaceAll(content, "<@"+botID+">", "@"+botName)
	content = strings.ReplaceAll(content, "<@!"+botID+">", "@"+botName)
	return content
}

// messageNotes names what a message carries besides its text, so a message
// without text still tells the model what was posted.
func messageNotes(m *discordgo.Message) []string {
	var notes []string
	if hasImageAttachments(m) {
		notes = append(notes, "[image]")
	}
	if hasVideoAttachments(m) {
		notes = append(notes, "[video]")
	}
	if hasGifEmbeds(m) {
		notes = append(notes, "[gif]")
	}
	for _, a := range m.Attachments {
		if !isModelImage(a.ContentType) && !strings.HasPrefix(a.ContentType, "video/") {
			notes = append(notes, "[file: "+a.Filename+"]")
		}
	}
	for _, s := range m.StickerItems {
		notes = append(notes, "[sticker: "+s.Name+"]")
	}
	return notes
}

const maxQuotedRunes = 200

func truncateRunes(s string, limit int) string {
	if runes := []rune(s); len(runes) > limit {
		return string(runes[:limit]) + "..."
	}
	return s
}

// messageBody is the message text with bot mentions made readable, followed by
// the text of a forwarded message and by notes for attachments and stickers.
func messageBody(m *discordgo.Message, botID, botName string) string {
	var parts []string
	if text := tools.ResolveMentions(formatMessageContent(m.Content, botID, botName), m.Mentions); text != "" {
		parts = append(parts, text)
	}
	for _, s := range m.MessageSnapshots {
		if s.Message != nil && s.Message.Content != "" {
			parts = append(parts, fmt.Sprintf("[forwarded message: %q]", truncateRunes(s.Message.Content, maxQuotedRunes)))
		}
	}
	if notes := messageNotes(m); len(notes) > 0 {
		parts = append(parts, strings.Join(notes, ", "))
	}
	return strings.Join(parts, " ")
}

// messageLine formats a message as "author: text", naming the message it
// replies to when it is a Discord reply.
func messageLine(m *discordgo.Message, botID, botName string) string {
	body := messageBody(m, botID, botName)
	if m.ReferencedMessage != nil && m.ReferencedMessage.Author != nil {
		return fmt.Sprintf("%s (replying to %s: %q): %s",
			authorLabel(m),
			authorLabel(m.ReferencedMessage),
			truncateRunes(messageBody(m.ReferencedMessage, botID, botName), maxQuotedRunes),
			body)
	}
	return fmt.Sprintf("%s: %s", authorLabel(m), body)
}

const messageTimeLayout = "Jan 2 15:04"

// historyUserContent is messageLine with the local time the message was sent
// in front, so the model can tell a pause of minutes from one of hours.
func historyUserContent(m *discordgo.Message, botID, botName string) string {
	line := messageLine(m, botID, botName)
	if m.Timestamp.IsZero() {
		return line
	}
	return "[" + m.Timestamp.Local().Format(messageTimeLayout) + "] " + line
}

const maxVideoBytes = 50 * 1024 * 1024 // 50 MB
const maxImageEditSourceImages = 14

// internalTurnMaxIter caps LLM completion round-trips for system-generated turns (e.g. web search
// results). Each iteration may produce multiple tool calls. Assumes at most one web_fetch call per
// internal turn; chaining two web_fetch calls before replying would tighten the budget unexpectedly.
const internalTurnMaxIter = 3

// scheduledTaskMinIter keeps room in a scheduled task turn for a history search,
// a reply and the step after it, even when max_tool_iterations is set lower.
const scheduledTaskMinIter = 4

const toolLimitNote = "[SYSTEM:tool_limit] You have used every tool round of this turn. Answer now with the reply tool from what you already found; no other tool is available. If you could not find everything, say what you found and what is missing."

// classifyAttachments partitions attachments into images that models take and
// videos, skipping videos that exceed maxVideoBytes.
func classifyAttachments(attachments []*discordgo.MessageAttachment) (images, videos []*discordgo.MessageAttachment) {
	for _, a := range attachments {
		if isModelImage(a.ContentType) {
			images = append(images, a)
		} else if strings.HasPrefix(a.ContentType, "video/") {
			if a.Size > maxVideoBytes {
				slog.Warn("skipping oversized video attachment", "size", a.Size, "url", a.URL)
				continue
			}
			videos = append(videos, a)
		}
	}
	return images, videos
}

func buildUserMessage(ctx context.Context, httpClient *http.Client, cache *imageCache, msg *discordgo.MessageCreate, botID, botName string) llm.Message {
	text := historyUserContent(msg.Message, botID, botName)
	return userMessageWithMedia(text, downloadMediaParts(ctx, httpClient, cache, true, msg.Message, msg.ReferencedMessage))
}

func userMessageWithMedia(text string, media []llm.ContentPart) llm.Message {
	if len(media) == 0 {
		return llm.Message{Role: "user", Content: text}
	}
	parts := make([]llm.ContentPart, 0, 1+len(media))
	parts = append(parts, llm.ContentPart{Type: "text", Text: text})
	parts = append(parts, media...)
	return llm.Message{Role: "user", ContentParts: parts}
}

// downloadMediaParts downloads image attachments, GIF embed thumbnails, and,
// when withVideos is set, video attachments from msgs as base64 data URL
// content parts. Discord CDN URLs require authentication, so media must be
// fetched server-side. Media shared by several messages (e.g. two replies to
// the same message) is included once, and media that fails to download is
// skipped. Images in cache are not downloaded, and downloaded ones are added to
// it. Nil messages are ignored.
func downloadMediaParts(ctx context.Context, httpClient *http.Client, cache *imageCache, withVideos bool, msgs ...*discordgo.Message) []llm.ContentPart {
	var parts []llm.ContentPart
	seen := make(map[string]bool)
	add := func(partType, url, contentType, cacheKey string) {
		if seen[url] {
			return
		}
		seen[url] = true
		dataURL, cached := cache.get(cacheKey)
		if !cached {
			var err error
			dataURL, err = downloadURLAsDataURL(ctx, httpClient, url, contentType)
			if err != nil {
				slog.Warn("failed to download media, skipping", "error", err, "url", url)
				return
			}
			if detected := dataURLType(dataURL); partType == "image_url" && !isModelImage(detected) {
				slog.Warn("image format not supported by models, skipping", "content_type", detected, "url", url)
				return
			}
			if holdsImage(dataURL) {
				cache.add(cacheKey, dataURL)
			}
		}
		part := llm.ContentPart{Type: partType}
		if partType == "video_url" {
			part.VideoURL = &llm.VideoURL{URL: dataURL}
		} else {
			part.ImageURL = &llm.ImageURL{URL: dataURL, SourceURL: url}
		}
		parts = append(parts, part)
	}
	for _, m := range msgs {
		if m == nil {
			continue
		}
		images, videos := classifyAttachments(m.Attachments)
		for _, a := range images {
			// Discord signs attachment URLs anew over time; the path alone identifies the file.
			unsignedURL, _, _ := strings.Cut(a.URL, "?")
			add("image_url", a.URL, a.ContentType, unsignedURL)
		}
		if withVideos {
			for _, a := range videos {
				add("video_url", a.URL, a.ContentType, a.URL)
			}
		}
		for _, u := range gifEmbedURLs(m) {
			add("image_url", u, "", u)
		}
	}
	return parts
}

const (
	earlierMediaLookback    = 30
	maxEarlierMediaRequests = 4
)

// earlierMediaHeader and earlierMediaDescribedHeader open the message that
// carries media from earlier channel messages, so the model does not take that
// media for part of the newest message.
const (
	earlierMediaHeader          = "[Images and GIFs from recent messages in this channel, oldest first, each after the message it was posted with. They belong to the conversation below; look at them when the conversation refers to them.]"
	earlierMediaDescribedHeader = "[What the images and GIFs in recent messages of this channel show. They belong to the conversation below; use this when the conversation refers to them.]"
)

// messagesWithEarlierMedia returns those of msgs that carry an image or GIF.
// Videos are left out because a few of them push a request past OpenRouter's
// 30 MB media limit. Messages in attached are skipped because the user message
// already has their media.
func messagesWithEarlierMedia(msgs, attached []*discordgo.Message) []*discordgo.Message {
	var withMedia []*discordgo.Message
	for _, m := range msgs {
		if m.Author == nil || slices.ContainsFunc(attached, func(a *discordgo.Message) bool { return a != nil && a.ID == m.ID }) {
			continue
		}
		if hasImageAttachments(m) || hasGifEmbeds(m) {
			withMedia = append(withMedia, m)
		}
	}
	return withMedia
}

// earlierMediaParts downloads the images and GIFs in msgs, which are newest
// first as Discord returns them, from up to maxEarlierMediaRequests messages
// at once. Each message's media follows a text part with its time, author and
// text, and messages are in chronological order.
func earlierMediaParts(ctx context.Context, httpClient *http.Client, cache *imageCache, msgs []*discordgo.Message, botID, botName string) []llm.ContentPart {
	media := make([][]llm.ContentPart, len(msgs))
	slots := make(chan struct{}, maxEarlierMediaRequests)
	var wg sync.WaitGroup
	for i, m := range msgs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			media[i] = downloadMediaParts(ctx, httpClient, cache, false, m)
		}()
	}
	wg.Wait()

	var parts []llm.ContentPart
	for i, m := range slices.Backward(msgs) {
		if len(media[i]) == 0 {
			continue
		}
		parts = append(parts, llm.ContentPart{Type: "text", Text: historyUserContent(m, botID, botName)})
		parts = append(parts, media[i]...)
	}
	return parts
}

// earlierMedia returns a message with the images from recent, the channel
// messages before the current one, newest first, so the bot sees every recent
// image in the channel. It looks at the newest earlierMediaLookback of them.
// The message goes to the model in front of the conversation and is left out of
// history: the next turn looks the images up again. attached are the messages
// whose media the user message already has. A main model that sees images gets
// them as they are; a text-only one gets the vision model's description,
// written with question, the user message, in view. The result is nil when
// there is nothing to show.
func (a *ChannelAgent) earlierMedia(ctx context.Context, cfg *config.Config, question string, recent []*discordgo.Message, botID, botName string, attached ...*discordgo.Message) *llm.Message {
	msgs := messagesWithEarlierMedia(recent[:min(len(recent), earlierMediaLookback)], attached)
	if len(msgs) == 0 {
		return nil
	}
	if !describesMedia(cfg) && !a.llm.SeesImages(ctx, a.chatOptions()) {
		return nil
	}
	parts := earlierMediaParts(ctx, a.httpClient, a.images, msgs, botID, botName)
	if len(parts) == 0 {
		return nil
	}
	if a.llm.SeesImages(ctx, a.chatOptions()) {
		return &llm.Message{Role: "user", ContentParts: append([]llm.ContentPart{{Type: "text", Text: earlierMediaHeader}}, parts...)}
	}
	desc := a.describeMedia(ctx, cfg, append([]llm.ContentPart{{Type: "text", Text: question}}, parts...))
	if desc == "" {
		return nil
	}
	return &llm.Message{Role: "user", Content: earlierMediaDescribedHeader + "\n" + desc}
}

// startEarlierMedia runs earlierMedia in the background, so a text-only main
// model does not wait for two vision model calls in a row. The caller must
// receive the result before the turn ends.
func (a *ChannelAgent) startEarlierMedia(ctx context.Context, cfg *config.Config, question string, recent []*discordgo.Message, botID, botName string, attached ...*discordgo.Message) <-chan *llm.Message {
	media := make(chan *llm.Message, 1)
	go func() { media <- a.earlierMedia(ctx, cfg, question, recent, botID, botName, attached...) }()
	return media
}

// describesMedia reports whether the vision model describes media in text.
func describesMedia(cfg *config.Config) bool {
	return cfg.LLM.VisionModel != "" && (cfg.LLM.MediaDescriptions == nil || *cfg.LLM.MediaDescriptions)
}

// downloadURLAsDataURL fetches url and returns it encoded as a base64 data URL.
// When contentType is empty or an image type and the bytes show a known image
// type, the bytes win. Otherwise contentType is used, or, when it is empty, the
// response Content-Type header, defaulting to "image/jpeg".
func downloadURLAsDataURL(ctx context.Context, client *http.Client, url, contentType string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch url: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("fetch url: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}
	// Discord can declare a PNG as image/webp, and Anthropic rejects an image whose bytes do not match its declared type.
	if contentType == "" || strings.HasPrefix(contentType, "image/") {
		if detected := http.DetectContentType(data); strings.HasPrefix(detected, "image/") {
			contentType = detected
		}
	}
	if contentType == "" {
		contentType, _, _ = strings.Cut(resp.Header.Get("Content-Type"), ";")
		contentType = strings.TrimSpace(contentType)
		if contentType == "" {
			contentType = "image/jpeg"
		}
	}
	return fmt.Sprintf("data:%s;base64,%s", contentType, base64.StdEncoding.EncodeToString(data)), nil
}

// dataURLType returns the content type that the bytes of a base64 data URL show.
func dataURLType(dataURL string) string {
	_, encoded, _ := strings.Cut(dataURL, ";base64,")
	head, _ := io.ReadAll(io.LimitReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded)), 512))
	return http.DetectContentType(head)
}

// downloadImageAsDataURL fetches an image attachment and returns it encoded as a base64 data URL.
func downloadImageAsDataURL(ctx context.Context, client *http.Client, a *discordgo.MessageAttachment) (string, error) {
	ct := a.ContentType
	if ct == "" {
		ct = "image/jpeg"
	}
	return downloadURLAsDataURL(ctx, client, a.URL, ct)
}

// downloadedImage returns the data URL of the image in parts that was
// downloaded from sourceURL, or "" when there is none.
func downloadedImage(parts []llm.ContentPart, sourceURL string) string {
	for _, p := range parts {
		if p.ImageURL != nil && p.ImageURL.SourceURL == sourceURL {
			return p.ImageURL.URL
		}
	}
	return ""
}

// collectImageDataURLs returns the image attachments of a message and its
// referenced message for use as fal.ai edit inputs. It takes them from
// downloaded, the media parts of the user message, and downloads only those
// that are missing there.
func collectImageDataURLs(ctx context.Context, client *http.Client, msg *discordgo.Message, downloaded []llm.ContentPart) []string {
	if msg == nil {
		return nil
	}
	var urls []string
	collect := func(attachments []*discordgo.MessageAttachment) {
		for _, a := range attachments {
			if len(urls) >= maxImageEditSourceImages {
				return
			}
			if !strings.HasPrefix(a.ContentType, "image/") {
				continue
			}
			if dataURL := downloadedImage(downloaded, a.URL); dataURL != "" {
				urls = append(urls, dataURL)
				continue
			}
			dataURL, err := downloadImageAsDataURL(ctx, client, a)
			if err != nil {
				slog.Warn("failed to download image edit source, skipping", "error", err, "url", a.URL)
				continue
			}
			urls = append(urls, dataURL)
		}
	}
	collect(msg.Attachments)
	if msg.ReferencedMessage != nil {
		collect(msg.ReferencedMessage.Attachments)
	}
	return urls
}

func collectImageDataURLsFromMessages(ctx context.Context, client *http.Client, msgs []*discordgo.MessageCreate, downloaded []llm.ContentPart) []string {
	var urls []string
	for _, m := range msgs {
		if len(urls) >= maxImageEditSourceImages {
			return urls
		}
		urls = append(urls, collectImageDataURLs(ctx, client, m.Message, downloaded)...)
		if len(urls) > maxImageEditSourceImages {
			urls = urls[:maxImageEditSourceImages]
		}
	}
	return urls
}

// sendAllowed checks whether sending a message is within the configured rate
// limit. It prunes expired timestamps and records the current send if allowed.
// Background image generation calls it too, to report its errors.
//
// Budget note: a single turn can consume up to 4 slots (2 reply-tool calls ×
// 2 Discord message parts each). With the default limit of 4 per 60s, a
// follow-up turn within the same window may have its reply dropped — this
// tight budget is intentional to prevent bot flooding.
func (a *ChannelAgent) sendAllowed() bool {
	cfg := a.cfgStore.Get()
	limit := cfg.Agent.SendRateLimit
	window := time.Duration(cfg.Agent.SendRateWindowSeconds) * time.Second

	a.sendMu.Lock()
	defer a.sendMu.Unlock()
	now := time.Now()
	cutoff := now.Add(-window)
	valid := a.sendTimestamps[:0]
	for _, ts := range a.sendTimestamps {
		if ts.After(cutoff) {
			valid = append(valid, ts)
		}
	}
	a.sendTimestamps = valid

	if len(a.sendTimestamps) >= limit {
		return false
	}
	a.sendTimestamps = append(a.sendTimestamps, now)
	return true
}

// rateLimitedSendFn wraps a raw send function with the per-channel rate limiter.
func (a *ChannelAgent) rateLimitedSendFn(raw func(string) error) func(string) error {
	return func(content string) error {
		if !a.sendAllowed() {
			a.logger.Warn("outgoing rate limit exceeded, dropping message", "channel_id", a.channelID)
			// Return nil so the LLM does not see an error and retry — the LLM
			// may believe it communicated successfully, which is acceptable because
			// surfacing an error would trigger retry loops that worsen flooding.
			return nil
		}
		return raw(content)
	}
}

// safeMentions lets bot messages ping users but never @everyone, @here or
// roles, whatever a fetched web page or the model puts into the text.
// RepliedUser keeps Discord's default ping of the author a reply quotes.
func safeMentions() *discordgo.MessageAllowedMentions {
	return &discordgo.MessageAllowedMentions{
		Parse:       []discordgo.AllowedMentionType{discordgo.AllowedMentionTypeUsers},
		RepliedUser: true,
	}
}

// replyReference quotes trigger only in a server channel where other messages
// arrived after it. Otherwise a plain message is clear, as a person would answer.
func replyReference(trigger *discordgo.Message, newerMessages bool) *discordgo.MessageReference {
	if trigger == nil || trigger.GuildID == "" || !newerMessages {
		return nil
	}
	return trigger.SoftReference()
}

// channelSendFn returns a send function for channelID. Only its first message
// may quote replyTo; later parts and a nil replyTo are sent plainly.
func (a *ChannelAgent) channelSendFn(channelID string, replyTo *discordgo.Message) func(string) error {
	var sent atomic.Bool // image generation sends its errors from a background goroutine
	return func(content string) error {
		var ref *discordgo.MessageReference
		if !sent.Swap(true) {
			// Messages that arrived while this turn ran wait in the channels.
			ref = replyReference(replyTo, len(a.msgCh)+len(a.waitingCh) > 0)
		}
		return a.sendText(channelID, content, ref)
	}
}

func newChannelAgent(channelID, serverID string, cfgStore *config.Store, llmClient *llm.Client, images *imageCache, resources *AgentResources) *ChannelAgent {
	a := &ChannelAgent{
		channelID:  channelID,
		serverID:   serverID,
		cfgStore:   cfgStore,
		llm:        llmClient,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		images:     images,
		resources:  resources,
		soulText:   soul.Load(cfgStore.Get(), serverID),
		msgCh:      make(chan queuedMessage, 100),
		waitingCh:  make(chan queuedMessage, 100),
		internalCh: make(chan string, 10),
		reactionCh: make(chan reactionNote, 100),
		taskCh:     make(chan schedule.Task, 100),
		logger:     slog.With("server_id", serverID, "channel_id", channelID),
	}
	a.awaitsAnswer.Store(true)
	return a
}

// threadParentID returns the parent channel ID when the agent's channel is a
// thread or forum post, so the thread inherits the parent's response mode.
func (a *ChannelAgent) threadParentID(ctx context.Context) string {
	if a.resources == nil || a.resources.Session == nil || strings.HasPrefix(a.serverID, "DM:") {
		return ""
	}
	session := a.resources.Session
	ch, err := session.State.Channel(a.channelID)
	if err != nil {
		ch, err = session.Channel(a.channelID, discordgo.WithContext(ctx))
		if err != nil {
			a.logger.Warn("look up channel for thread parent", "error", err)
			return ""
		}
	}
	if !ch.IsThread() {
		return ""
	}
	return ch.ParentID
}

func (a *ChannelAgent) run(ctx, turnCtx context.Context) {
	turnCtx, abortBackground := context.WithCancel(turnCtx)
	a.ctx = turnCtx
	a.parentID = a.threadParentID(ctx)
	// Wait for all in-flight background goroutines before returning,
	// so that SQLite connections are not closed while they are still running.
	defer a.extractionWg.Wait()
	defer abortBackground() // nobody waits for a memory extraction, so it must not hold a shutdown
	defer a.searchWg.Wait()
	defer a.imageWg.Wait()

	idleTimeout := time.Duration(a.cfgStore.Get().Agent.IdleTimeoutMinutes) * time.Minute
	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()

	var (
		coalesceBuffer []*discordgo.MessageCreate
		debounceTimer  *time.Timer
		deadlineTimer  *time.Timer
		// An answer that skipped time already waited in the queue ends sooner.
		// The maximum wait of the messages after it still counts from when that
		// answer would have ended, or it would cut a quick series in two.
		maxWaitFrom time.Time
		fullWaitEnd time.Time // debounce end counted from when the last message was read
	)

	stopTimer := func(t *time.Timer) {
		if t == nil {
			return
		}
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
	}

	resetIdleTimer := func() {
		stopTimer(idleTimer)
		idleTimer.Reset(idleTimeout)
	}

	flush := func(fctx context.Context) {
		a.recordPendingReactions()
		if len(coalesceBuffer) == 0 {
			return
		}
		msgs := coalesceBuffer
		coalesceBuffer = nil
		stopTimer(debounceTimer)
		debounceTimer = nil
		stopTimer(deadlineTimer)
		deadlineTimer = nil
		a.handleMessages(fctx, msgs)
	}

	// timerC returns the timer channel or nil. A nil channel blocks forever
	// in a select, which is the desired "disabled" behavior.
	timerC := func(t *time.Timer) <-chan time.Time {
		if t == nil {
			return nil
		}
		return t.C
	}

	for {
		incoming, tasks := a.msgCh, a.taskCh
		if len(a.waitingCh) > 0 {
			incoming, tasks = a.waitingCh, nil // the next task would load them into history
		}
		select {
		case msg := <-incoming:
			resetIdleTimer()

			cfg := a.cfgStore.Get()
			if cfg.Agent.CoalesceDisabled {
				a.recordPendingReactions()
				a.handleMessage(turnCtx, msg.MessageCreate)
			} else {
				coalesceBuffer = append(coalesceBuffer, msg.MessageCreate)
				stopTimer(debounceTimer)
				debounce := time.Duration(cfg.Agent.CoalesceDebounceMs) * time.Millisecond
				debounceTimer = time.NewTimer(time.Until(msg.arrivedAt.Add(debounce)))
				readAt := time.Now()
				fullWaitEnd = readAt.Add(debounce)
				if readAt.Before(maxWaitFrom) {
					readAt = maxWaitFrom
				}
				if deadlineTimer == nil {
					maxWait := time.Duration(cfg.Agent.CoalesceMaxWaitMs) * time.Millisecond
					deadlineTimer = time.NewTimer(time.Until(readAt.Add(maxWait)))
				}
			}

		case task := <-tasks:
			flush(turnCtx)
			resetIdleTimer()
			a.handleScheduledTask(turnCtx, task)

		case intMsg := <-a.internalCh:
			flush(turnCtx)
			resetIdleTimer()
			// Wait for all in-flight searches to finish, then drain any
			// additional results so everything is handled in one turn.
			a.searchWg.Wait()
			for {
				select {
				case extra := <-a.internalCh:
					intMsg += "\n\n" + extra
				default:
					goto drained
				}
			}
		drained:
			a.handleInternalMessage(turnCtx, intMsg)

		case note := <-a.reactionCh:
			a.history = recordReaction(a.history, note, a.cfgStore.Get().Agent.HistoryLimit)

		case <-timerC(debounceTimer):
			moreQueued := len(a.msgCh)+len(a.waitingCh) > 0
			stopping := ctx.Err() != nil
			if moreQueued || stopping {
				continue
			}
			skipped := time.Until(fullWaitEnd)
			flush(turnCtx)
			maxWaitFrom = time.Now().Add(skipped)
			resetIdleTimer()

		case <-timerC(deadlineTimer):
			flush(turnCtx)
			resetIdleTimer()

		case <-idleTimer.C:
			if len(coalesceBuffer) > 0 || ctx.Err() != nil || a.hasWork() {
				idleTimer.Reset(idleTimeout)
				continue
			}
			a.logger.Info("channel agent idle timeout")
			return

		case <-ctx.Done():
			drainCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			flush(drainCtx)
			for len(a.waitingCh)+len(a.taskCh) > 0 {
				select {
				case msg := <-a.waitingCh:
					a.handleMessage(drainCtx, msg.MessageCreate)
				default:
					a.handleScheduledTask(drainCtx, <-a.taskCh)
				}
			}
			n := len(a.msgCh)
			for i := 0; i < n; i++ {
				msg := <-a.msgCh
				a.handleMessage(drainCtx, msg.MessageCreate)
			}
			a.searchWg.Wait()
			for turnCtx.Err() == nil && len(a.internalCh) > 0 {
				a.handleInternalMessage(drainCtx, <-a.internalCh)
			}
			return
		}
	}
}

// hasWork reports whether something waits in a queue or runs in the background.
// The router keeps handing messages to an agent until run has waited for its
// background work, so stopping before that work ends would lose them.
func (a *ChannelAgent) hasWork() bool {
	running := a.extractionRunning.Load() || a.searchRunning.Load() || a.imageRunning.Load()
	// A search puts its result in the queue before it stops running, so the queues are read last.
	return running || len(a.msgCh)+len(a.waitingCh)+len(a.taskCh)+len(a.internalCh) > 0
}

// newerID reports whether Discord message ID id is newer than than. IDs are
// decimal snowflakes that grow over time; "" is older than every ID.
func newerID(id, than string) bool {
	return len(id) > len(than) || (len(id) == len(than) && id > than)
}

// catchUp adds to history the channel messages it does not cover yet: those
// older than firstID, the first message of the turn ("" when no message started
// it: then the first one waiting for its own turn), and newer than lastSeenID,
// up to history_backfill_limit of them. Reading them from Discord at the start of a turn, not when they arrive,
// costs nothing for a message nobody addressed to the bot and gives the text as
// it stands now, without messages deleted since. The bot's own messages are
// taken only on the first load; later ones are in history from the turns that
// sent them. inTurn is how many messages of the turn precede lastID; the fetch
// is that much larger so they do not use up the limit. It returns the messages
// before lastID, newest first, for earlierMedia.
func (a *ChannelAgent) catchUp(ctx context.Context, cfg *config.Config, firstID, lastID string, inTurn int) []*discordgo.Message {
	backfill := min(max(cfg.Agent.HistoryBackfillLimit, 0), 100) // Discord API max
	msgs, err := a.resources.Session.ChannelMessages(a.channelID, min(max(backfill, earlierMediaLookback)+inTurn, 100), lastID, "", "", discordgo.WithContext(ctx))
	if err != nil {
		a.logger.Warn("failed to fetch channel messages", "error", err)
		return nil
	}
	botID := a.resources.Session.State.User.ID
	botName := a.resources.Session.State.User.Username
	if firstID == "" {
		firstID = a.setWaitingMessagesAside()
	}
	firstLoad := a.lastSeenID == ""
	var unseen []*discordgo.Message
	for _, m := range msgs {
		if len(unseen) == backfill {
			break
		}
		if newerID(m.ID, a.lastSeenID) && (firstID == "" || newerID(firstID, m.ID)) {
			unseen = append(unseen, m)
		}
	}
	if len(unseen) > 0 {
		a.lastSeenID = unseen[0].ID
	}
	// unseen is newest-first; reverse to chronological order
	for _, m := range slices.Backward(unseen) {
		switch {
		case m.Author == nil:
		case m.Author.ID == botID:
			if firstLoad && m.Content != "" {
				a.history = append(a.history, llm.Message{Role: "assistant", Content: m.Content})
			}
		case !m.Author.Bot && !a.ignores(m.Author.ID) && messageBody(m, botID, botName) != "":
			a.history = append(a.history, llm.Message{Role: "user", Content: historyUserContent(m, botID, botName)})
		}
	}
	if firstLoad {
		a.history = introduceOwnPosts(a.history, cfg.Agent.HistoryLimit)
	}
	a.history = capHistory(a.history, cfg.Agent.HistoryLimit)
	return msgs
}

const ownPostsNote = "[Your earlier messages in this channel]"

// introduceOwnPosts puts a user note in front of history when its newest limit
// messages start with the bot's own, such as a reminder nobody answered.
// sanitizeHistory drops everything before the first user message.
func introduceOwnPosts(history []llm.Message, limit int) []llm.Message {
	newest := history
	if limit > 0 && len(history) >= limit {
		newest = history[len(history)-limit+1:]
	}
	if len(newest) == 0 || newest[0].Role != "assistant" {
		return history
	}
	return append([]llm.Message{{Role: "user", Content: ownPostsNote}}, newest...)
}

// setWaitingMessagesAside moves the messages queued for a later turn to
// waitingCh and returns the ID of the first one, "" when there is none.
func (a *ChannelAgent) setWaitingMessagesAside() string {
	firstID := ""
	for n := len(a.msgCh); n > 0 && len(a.waitingCh) < cap(a.waitingCh); n-- {
		msg := <-a.msgCh
		if firstID == "" {
			firstID = msg.ID
		}
		a.waitingCh <- msg
	}
	return firstID
}

// ignores reports whether userID is on the agent's ignore list, whose messages
// the router drops.
func (a *ChannelAgent) ignores(userID string) bool {
	return a.resources.Config != nil && slices.Contains(a.resources.Config.IgnoreUsers, userID)
}

// capHistory keeps the newest limit messages and repairs what the cut left behind.
func capHistory(history []llm.Message, limit int) []llm.Message {
	if limit > 0 && len(history) > limit {
		history = history[len(history)-limit:]
	}
	return sanitizeHistory(history)
}

// recordPendingReactions records queued reactions before a turn. select picks
// ready channels at random, so a message can be read before a reaction that
// arrived earlier.
func (a *ChannelAgent) recordPendingReactions() {
	for {
		select {
		case note := <-a.reactionCh:
			a.history = recordReaction(a.history, note, a.cfgStore.Get().Agent.HistoryLimit)
		default:
			return
		}
	}
}

// reactionNote is a reaction someone added to one of the bot's messages.
type reactionNote struct {
	userLabel string
	emoji     string
	snippet   string
}

const reactionNotePrefix = "[reaction] "

// recordReaction adds a reaction to history as a user note, so the next turn
// sees how people reacted without the reaction causing a reply. Reactions to
// the same message in a row share one note. An empty history stays empty,
// because the note would end up in front of the channel messages the next turn
// loads.
func recordReaction(history []llm.Message, note reactionNote, limit int) []llm.Message {
	if len(history) == 0 {
		return history
	}
	entry := note.userLabel + " reacted " + note.emoji
	target := " to your message: \"" + note.snippet + "\""
	if last := &history[len(history)-1]; last.Role == "user" && len(last.ContentParts) == 0 &&
		strings.HasPrefix(last.Content, reactionNotePrefix) && strings.HasSuffix(last.Content, target) {
		last.Content = strings.TrimSuffix(last.Content, target) + ", " + entry + target
		return history
	}
	return capHistory(append(history, llm.Message{Role: "user", Content: reactionNotePrefix + entry + target}), limit)
}

// reactionEmoji names a custom emoji, since the model cannot see its image.
func reactionEmoji(e discordgo.Emoji) string {
	if e.ID != "" {
		return ":" + e.Name + ":"
	}
	return e.Name
}

// reactionSnippet returns the start of the reacted message on one line.
func reactionSnippet(content string) string {
	content = strings.Join(strings.Fields(content), " ")
	if content == "" {
		return "(no text)"
	}
	if runes := []rune(content); len(runes) > 80 {
		return string(runes[:80]) + "…"
	}
	return content
}

// isAddressedToBot reports whether a Discord message is directly addressed to
// the bot via DM, @mention, reply, or plain-text name mention.
func isAddressedToBot(m *discordgo.MessageCreate, botID, botName string) bool {
	if m.GuildID == "" {
		return true // DMs are always addressed
	}
	if strings.Contains(m.Content, "<@"+botID+">") || strings.Contains(m.Content, "<@!"+botID+">") {
		return true
	}
	if m.MessageReference != nil &&
		m.ReferencedMessage != nil &&
		m.ReferencedMessage.Author != nil &&
		m.ReferencedMessage.Author.ID == botID {
		return true
	}
	return containsBotName(m.Content, botName)
}

// plainTextMentionRe matches a @Username-like pattern at the start of a message.
// The name must begin with a letter and can contain letters, digits, and underscores.
var plainTextMentionRe = regexp.MustCompile(`^@(\pL[\pL\pN_]*)[\s,:]`)

// isDirectedAtOther reports whether a Discord message is clearly directed at
// another specific user (not the bot). It checks for Discord @mentions of
// other users and plain-text @Name patterns at the start of the message.
func isDirectedAtOther(msg *discordgo.MessageCreate, botID, botName string) bool {
	if msg.GuildID == "" {
		return false // DMs are never directed at "other"
	}

	// Discord @mentions: other users mentioned but NOT the bot.
	if len(msg.Mentions) > 0 {
		var hasBotMention, hasOtherMention bool
		for _, u := range msg.Mentions {
			if u.ID == botID {
				hasBotMention = true
			} else {
				hasOtherMention = true
			}
		}
		return hasOtherMention && !hasBotMention
	}

	// No Discord mentions — check for plain-text @Name at start.
	m := plainTextMentionRe.FindStringSubmatch(msg.Content)
	if m == nil {
		return false
	}
	name := strings.ToLower(m[1])
	if name == "everyone" || name == "here" {
		return false
	}

	// If the name closely matches the bot's name, this is addressing the bot,
	// not another user. Prefix matching handles morphological forms common in
	// inflected languages (e.g. Czech: Machmonstrum → Machmonstře).
	if looksLikeBotName(name, strings.ToLower(botName)) {
		return false
	}

	return true
}

// isForSomeoneElse reports whether a message is meant for another person, so
// the bot does not have to look at it. It is stricter than isDirectedAtOther:
// a message that names the bot by its server nickname or role is not for
// someone else.
func (a *ChannelAgent) isForSomeoneElse(msg *discordgo.MessageCreate, botID, botName string) bool {
	if !isDirectedAtOther(msg, botID, botName) {
		return false
	}
	state := a.resources.Session.State
	member, err := state.Member(msg.GuildID, botID)
	if err != nil {
		return false
	}
	state.RLock()
	nick, roles := member.Nick, slices.Clone(member.Roles)
	state.RUnlock()
	namesRole := slices.ContainsFunc(msg.MentionRoles, func(role string) bool { return slices.Contains(roles, role) })
	namesNick := slices.ContainsFunc(strings.Fields(nick), func(word string) bool { return containsBotName(msg.Content, word) }) ||
		nick != "" && strings.Contains(strings.ToLower(msg.Content), strings.ToLower(nick))
	return !namesRole && !namesNick
}

// looksLikeBotName reports whether name is likely a morphological variant of
// botName by checking that the two share a long common prefix (≥75% of the
// longer string, minimum 4 runes). This handles declensions in inflected
// languages (e.g. Czech: Machmonstrum → Machmonstře) without false-positiving
// on short coincidental prefixes.
func looksLikeBotName(name, botName string) bool {
	return matchesBotNameRunes(name, []rune(norm.NFC.String(botName)))
}

// matchesBotNameRunes is the rune-level implementation of looksLikeBotName.
// Accepting pre-computed botRunes lets callers that compare many names against
// the same botName (e.g. containsBotName) avoid re-normalising it every iteration.
func matchesBotNameRunes(name string, botRunes []rune) bool {
	nr := []rune(norm.NFC.String(name))
	var shared int
	for shared < len(nr) && shared < len(botRunes) && nr[shared] == botRunes[shared] {
		shared++
	}
	longer := len(nr)
	if len(botRunes) > longer {
		longer = len(botRunes)
	}
	return shared >= 4 && shared*4 >= longer*3
}

// containsBotName reports whether any word in content looks like a
// morphological variant of botName (handles @-prefixed and punctuation-suffixed
// tokens). Note: bot names shorter than 4 runes will never match because the
// morphological matching threshold requires at least 4 shared leading runes.
func containsBotName(content, botName string) bool {
	if botName == "" {
		return false
	}
	botRunes := []rune(norm.NFC.String(strings.ToLower(botName)))
	for _, token := range strings.Fields(content) {
		// Secondary split on punctuation that users commonly omit spaces after
		// (e.g. "Botname,how are you?" → ["Botname", "how are you?"]).
		subTokens := strings.FieldsFunc(token, func(r rune) bool {
			return r == ',' || r == ';' || r == ':'
		})
		for _, sub := range subTokens {
			word := strings.TrimLeft(sub, "@")
			word = strings.TrimRight(word, `.,!?;:)'">\]}`)
			if word == "" {
				continue
			}
			if matchesBotNameRunes(strings.ToLower(word), botRunes) {
				return true
			}
		}
	}
	return false
}

// turnParams holds the inputs needed by processTurn, allowing handleMessage and
// handleMessages to share the tool-call loop and post-processing logic.
type turnParams struct {
	mode         string
	systemPrompt string
	sendFn       func(string) error
	reg          *tools.Registry
	llmMsgs      []llm.Message
	userMsgText  string // human-readable user input for conversation logging
	internal     bool   // true for system-generated turns (e.g., web search results); skips LogConversation
	maxIter      int    // override cfg.Agent.MaxToolIterations; 0 = use config default
	addressed    bool   // true when the user directly @mentioned the bot
	// earlierMedia goes to the model in front of llmMsgs and never enters
	// history; nil when there is none. Next to the newest message it drew a
	// text-only model away from that message.
	earlierMedia *llm.Message
	// lastMessageID is the newest channel message this turn answers; history
	// covers the channel up to it once the turn is stored. "" for turns that
	// no channel message started.
	lastMessageID string
}

func (a *ChannelAgent) handleMessage(ctx context.Context, msg *discordgo.MessageCreate) {
	a.lastActive.Store(time.Now().UnixNano())

	cfg := a.cfgStore.Get()
	mode := cfg.ResolveResponseMode(a.serverID, msg.ChannelID, a.parentID)
	botID := a.resources.Session.State.User.ID
	botName := a.resources.Session.State.User.Username
	addressed := isAddressedToBot(msg, botID, botName)

	switch mode {
	case config.ModeNone:
		return
	case config.ModeMention:
		if !addressed {
			return
		}
	}

	mayAnswerBot := a.awaitsAnswer.Swap(false)
	if !addressed && !mayAnswerBot && mode == config.ModeSmart && a.isForSomeoneElse(msg, botID, botName) {
		return
	}

	stopTyping := func() {}
	if mode != config.ModeSmart || addressed {
		stopTyping = a.startTyping(ctx)
	}
	defer stopTyping()

	var userID string
	if msg.Author != nil {
		userID = msg.Author.ID
	}
	memories := a.startRecall(ctx, cfg, userID, msg.Content)
	recent := a.catchUp(ctx, cfg, msg.ID, msg.ID, 0)

	sendFn := a.rateLimitedSendFn(a.channelSendFn(msg.ChannelID, msg.Message))
	reactFn := func(emoji string) error {
		return a.resources.Session.MessageReactionAdd(msg.ChannelID, msg.ID, emoji)
	}
	userMsg := buildUserMessage(ctx, a.httpClient, a.images, msg, botID, botName)
	var sourceImageURLs []string
	if a.imageGenConfigured(cfg) {
		sourceImageURLs = collectImageDataURLs(ctx, a.httpClient, msg.Message, userMsg.ContentParts)
	}
	reg := tools.NewDefaultRegistry(a.resources.Memory, a.serverID, cfg.Agent.MemoryDedupThreshold, cfg.Agent.MemoryRecallLimit, sendFn, reactFn, a.webSearchDeps(), a.imageGenDeps(a.makeSendImageFn(msg.ChannelID), sendFn, sourceImageURLs, msg.ChannelID, msg.ID), cfg.Agent.MaxReplyParts)
	if a.scheduleStore != nil {
		tools.RegisterScheduleTools(reg, a.scheduleStore, a.serverID, msg.ChannelID, userID)
	}
	if msg.GuildID != "" {
		tools.RegisterMessageSearch(reg, a.resources.Session, msg.GuildID, msg.ChannelID, msg.Mentions)
		tools.RegisterPoll(reg, a.resources.Session, msg.ChannelID)
	}

	earlierMedia := a.startEarlierMedia(ctx, cfg, historyUserContent(msg.Message, botID, botName), recent, botID, botName, msg.ReferencedMessage)
	a.prepareMedia(ctx, cfg, &userMsg)
	systemPrompt := a.buildSystemPrompt(cfg, mode, msg.ChannelID, <-memories, botName, addressed)
	llmMsgs := make([]llm.Message, len(a.history), len(a.history)+1)
	copy(llmMsgs, a.history)
	llmMsgs = append(llmMsgs, userMsg)

	a.processTurn(ctx, cfg, turnParams{
		mode:          mode,
		systemPrompt:  systemPrompt,
		sendFn:        sendFn,
		reg:           reg,
		llmMsgs:       llmMsgs,
		earlierMedia:  <-earlierMedia,
		lastMessageID: msg.ID,
		userMsgText:   messageLine(msg.Message, botID, botName),
		addressed:     addressed,
	})
}

func (a *ChannelAgent) prepareMedia(ctx context.Context, cfg *config.Config, msg *llm.Message) {
	if !hasMediaParts(msg.ContentParts) {
		return
	}
	describe := describesMedia(cfg)
	seesImages := a.llm.SeesImages(ctx, a.chatOptions())
	if seesImages && !hasVideoParts(msg.ContentParts) {
		if describe {
			msg.MediaNote = a.startMediaNote(ctx, cfg, slices.Clone(msg.ContentParts))
		}
		return
	}
	if describe {
		a.annotateMediaDescription(ctx, cfg, msg)
		stripMediaParts(msg, seesImages)
	}
}

func (a *ChannelAgent) startMediaNote(ctx context.Context, cfg *config.Config, parts []llm.ContentPart) *llm.MediaNote {
	note := &llm.MediaNote{SourceURLs: imageSources(parts), Ready: make(chan struct{})}
	go func() {
		defer close(note.Ready)
		note.Text = a.describeMedia(ctx, cfg, parts)
	}()
	return note
}

func imageSources(parts []llm.ContentPart) []string {
	var sources []string
	for _, p := range parts {
		if p.ImageURL != nil {
			withoutSignature, _, _ := strings.Cut(p.ImageURL.SourceURL, "?")
			sources = append(sources, withoutSignature)
		}
	}
	return sources
}

// hasMediaParts reports whether parts contains at least one image or video part.
func hasMediaParts(parts []llm.ContentPart) bool {
	for _, p := range parts {
		if p.Type == "image_url" || p.Type == "video_url" {
			return true
		}
	}
	return false
}

// hasVideoParts reports whether parts contains at least one video part.
func hasVideoParts(parts []llm.ContentPart) bool {
	return slices.ContainsFunc(parts, func(p llm.ContentPart) bool { return p.Type == "video_url" })
}

// stripMediaParts removes media parts from msg; keepImages leaves the image
// parts for a main model that sees them. A message left with text only becomes
// plain Content: while the current message has content parts and the main
// model cannot see images, Chat() routes the turn to the vision model.
func stripMediaParts(msg *llm.Message, keepImages bool) {
	var texts []string
	var images []llm.ContentPart
	for _, p := range msg.ContentParts {
		switch {
		case p.Type == "text":
			texts = append(texts, p.Text)
		case p.Type == "image_url" && keepImages:
			images = append(images, p)
		}
	}
	text := strings.Join(texts, "\n")
	if len(images) == 0 {
		msg.Content = text
		msg.ContentParts = nil
		return
	}
	parts := make([]llm.ContentPart, 0, 1+len(images))
	if text != "" {
		parts = append(parts, llm.ContentPart{Type: "text", Text: text})
	}
	msg.ContentParts = append(parts, images...)
}

func forgetMedia(msgs []llm.Message) {
	for i := range msgs {
		if !hasMediaParts(msgs[i].ContentParts) {
			continue
		}
		stripMediaParts(&msgs[i], false)
		if msgs[i].MediaNote == nil {
			appendMediaNote(&msgs[i], "")
		}
	}
}

func appendMediaNote(msg *llm.Message, description string) {
	note := mediaGoneNote
	if description != "" {
		note = mediaDescriptionLabel + description + "]"
	}
	msg.Content = strings.TrimSpace(msg.Content + "\n" + note)
}

func addMediaNotes(msgs []llm.Message, visibleSources []string) {
	for i := range msgs {
		note := msgs[i].MediaNote
		if note == nil || hasMediaParts(msgs[i].ContentParts) {
			continue
		}
		stillVisible := !slices.ContainsFunc(note.SourceURLs, func(source string) bool { return !slices.Contains(visibleSources, source) })
		select {
		case <-note.Ready:
		default:
			if stillVisible {
				continue
			}
			<-note.Ready
		}
		appendMediaNote(&msgs[i], note.Text)
		msgs[i].MediaNote = nil
	}
}

func visibleImageSources(tp turnParams) []string {
	var sources []string
	if tp.earlierMedia != nil {
		sources = imageSources(tp.earlierMedia.ContentParts)
	}
	for _, m := range tp.llmMsgs {
		sources = append(sources, imageSources(m.ContentParts)...)
	}
	return sources
}

// describeMedia asks the vision model to describe the media in parts and
// returns the trimmed, length-capped description, or "" when the call fails.
// parts includes the user's text on purpose: it tells the vision model what
// the user asked about.
func (a *ChannelAgent) describeMedia(ctx context.Context, cfg *config.Config, parts []llm.ContentPart) string {
	// 4x: 1 per retry attempt (up to 3 retries) plus 1 buffer for backoff delays.
	timeout := time.Duration(cfg.LLM.RequestTimeoutSeconds) * time.Second * 4
	descCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	desc, err := a.llm.DescribeMedia(descCtx, parts)
	if err != nil {
		a.logger.Warn("media description failed", "error", err)
		return ""
	}
	desc = strings.TrimSpace(desc)
	if runes := []rune(desc); len(runes) > maxMediaDescriptionRunes {
		desc = string(runes[:maxMediaDescriptionRunes]) + "..."
	}
	return desc
}

// annotateMediaDescription injects the vision model's description of the media
// in msg.ContentParts into its text part. The description survives
// stripMediaParts(), so the main model can answer from it and reference it later.
func (a *ChannelAgent) annotateMediaDescription(ctx context.Context, cfg *config.Config, msg *llm.Message) {
	desc := a.describeMedia(ctx, cfg, msg.ContentParts)
	if desc == "" {
		return
	}
	for i := range msg.ContentParts {
		if msg.ContentParts[i].Type == "text" {
			msg.ContentParts[i].Text += "\n" + mediaDescriptionLabel + desc + "]"
			return
		}
	}
	// No text part found (image-only message): prepend a new text part so the
	// description is not silently dropped.
	msg.ContentParts = append([]llm.ContentPart{{Type: "text", Text: mediaDescriptionLabel + desc + "]"}}, msg.ContentParts...)
	a.logger.Debug("prepended media description text part for image-only message")
}

// buildCombinedContent builds the combined user content string for a batch of coalesced messages.
func buildCombinedContent(msgs []*discordgo.MessageCreate, botID, botName string) string {
	firstTime := msgs[0].Timestamp
	lines := make([]string, 0, len(msgs)+2)
	lines = append(lines, fmt.Sprintf("[%d messages arrived rapidly in quick succession]", len(msgs)))
	lines = append(lines, "")
	for _, m := range msgs {
		line := historyUserContent(m.Message, botID, botName)
		gap := m.Timestamp.Sub(firstTime)
		if gap >= time.Second {
			secs := int(gap.Seconds())
			line += fmt.Sprintf(" (+%ds)", secs)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func (a *ChannelAgent) handleMessages(ctx context.Context, msgs []*discordgo.MessageCreate) {
	if len(msgs) == 1 {
		a.handleMessage(ctx, msgs[0])
		return
	}

	a.lastActive.Store(time.Now().UnixNano())

	cfg := a.cfgStore.Get()
	botID := a.resources.Session.State.User.ID
	botName := a.resources.Session.State.User.Username
	lastMsg := msgs[len(msgs)-1]
	mode := cfg.ResolveResponseMode(a.serverID, lastMsg.ChannelID, a.parentID)

	var anyAddressed bool
	var addressedAuthorID string
	for _, m := range msgs {
		if isAddressedToBot(m, botID, botName) {
			anyAddressed = true
			if m.Author != nil {
				addressedAuthorID = m.Author.ID
			}
		}
	}

	switch mode {
	case config.ModeNone:
		return
	case config.ModeMention:
		if !anyAddressed {
			return
		}
	}

	mayAnswerBot := a.awaitsAnswer.Swap(false)
	if !anyAddressed && !mayAnswerBot && mode == config.ModeSmart && !slices.ContainsFunc(msgs, func(m *discordgo.MessageCreate) bool { return !a.isForSomeoneElse(m, botID, botName) }) {
		return
	}

	stopTyping := func() {}
	if mode != config.ModeSmart || anyAddressed {
		stopTyping = a.startTyping(ctx)
	}
	defer stopTyping()

	recallParts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		recallParts = append(recallParts, m.Content)
	}
	recallQuery := strings.Join(recallParts, " ")

	var lastAuthorID string
	if lastMsg.Author != nil {
		lastAuthorID = lastMsg.Author.ID
	}
	memories := a.startRecall(ctx, cfg, lastAuthorID, recallQuery)

	// Fetching back from the last message also covers media posted between the
	// batch messages that never reached the agent, such as other bots'.
	recent := a.catchUp(ctx, cfg, msgs[0].ID, lastMsg.ID, len(msgs)-1)

	sendFn := a.rateLimitedSendFn(a.channelSendFn(lastMsg.ChannelID, lastMsg.Message))
	reactFn := func(emoji string) error {
		return a.resources.Session.MessageReactionAdd(lastMsg.ChannelID, lastMsg.ID, emoji)
	}
	combinedUserMsg := a.buildCombinedUserMessage(ctx, msgs, botID, botName)
	var sourceImageURLs []string
	if a.imageGenConfigured(cfg) {
		sourceImageURLs = collectImageDataURLsFromMessages(ctx, a.httpClient, msgs, combinedUserMsg.ContentParts)
	}
	reg := tools.NewDefaultRegistry(a.resources.Memory, a.serverID, cfg.Agent.MemoryDedupThreshold, cfg.Agent.MemoryRecallLimit, sendFn, reactFn, a.webSearchDeps(), a.imageGenDeps(a.makeSendImageFn(lastMsg.ChannelID), sendFn, sourceImageURLs, lastMsg.ChannelID, lastMsg.ID), cfg.Agent.MaxReplyParts)
	if a.scheduleStore != nil {
		// The person who addressed the bot asked for the task, not whoever wrote last.
		requesterID := lastAuthorID
		if addressedAuthorID != "" {
			requesterID = addressedAuthorID
		}
		tools.RegisterScheduleTools(reg, a.scheduleStore, a.serverID, lastMsg.ChannelID, requesterID)
	}
	if lastMsg.GuildID != "" {
		var mentions []*discordgo.User
		for _, m := range msgs {
			mentions = append(mentions, m.Mentions...)
		}
		tools.RegisterMessageSearch(reg, a.resources.Session, lastMsg.GuildID, lastMsg.ChannelID, mentions)
		tools.RegisterPoll(reg, a.resources.Session, lastMsg.ChannelID)
	}

	attached := make([]*discordgo.Message, 0, 2*len(msgs))
	for _, m := range msgs {
		attached = append(attached, m.Message, m.ReferencedMessage)
	}
	earlierMedia := a.startEarlierMedia(ctx, cfg, buildCombinedContent(msgs, botID, botName), recent, botID, botName, attached...)
	a.prepareMedia(ctx, cfg, &combinedUserMsg)
	systemPrompt := a.buildSystemPrompt(cfg, mode, lastMsg.ChannelID, <-memories, botName, anyAddressed)

	llmMsgs := make([]llm.Message, len(a.history), len(a.history)+1)
	copy(llmMsgs, a.history)
	llmMsgs = append(llmMsgs, combinedUserMsg)

	userLogLines := make([]string, 0, len(msgs))
	for _, m := range msgs {
		userLogLines = append(userLogLines, messageLine(m.Message, botID, botName))
	}

	a.processTurn(ctx, cfg, turnParams{
		mode:          mode,
		systemPrompt:  systemPrompt,
		sendFn:        sendFn,
		reg:           reg,
		llmMsgs:       llmMsgs,
		earlierMedia:  <-earlierMedia,
		lastMessageID: lastMsg.ID,
		userMsgText:   strings.Join(userLogLines, "\n"),
		addressed:     anyAddressed,
	})
}

// handleScheduledTask carries out a due scheduled task as an addressed turn in
// this channel. schedule_task is left out so a task cannot create more tasks;
// list_tasks and cancel_task stay so a recurring task can stop itself.
// A one-shot task is deleted here, once its message is sent or its attempt ends,
// and not when it fires. It stays for the scheduler's retry when a failed model
// call or a restart ended the attempt before anything was sent.
func (a *ChannelAgent) handleScheduledTask(ctx context.Context, task schedule.Task) {
	deleteOneShot := func() {}
	if a.scheduleStore != nil {
		if exists, err := a.scheduleStore.Exists(ctx, task.ID); err == nil && !exists {
			return // cancelled while it waited in the queue
		}
		if task.Cron == "" {
			deleteOneShot = sync.OnceFunc(func() {
				if err := a.scheduleStore.Cancel(context.WithoutCancel(ctx), task.ServerID, task.ID); err != nil {
					a.logger.Warn("delete finished scheduled task", "error", err, "task_id", task.ID)
				}
			})
		}
	}
	a.lastActive.Store(time.Now().UnixNano())
	cfg := a.cfgStore.Get()
	// Mode none still runs the task: a user scheduled it explicitly, and skipping
	// would delete a one-shot reminder without ever sending it.
	mode := cfg.ResolveResponseMode(a.serverID, a.channelID, a.parentID)
	stopTyping := a.startTyping(ctx)
	defer stopTyping()
	// A none channel is loaded once; later tasks there read it with
	// search_messages, so its messages do not keep flowing into history.
	if mode != config.ModeNone || len(a.history) == 0 {
		a.catchUp(ctx, cfg, "", "", 0)
	}
	botName := a.resources.Session.State.User.Username
	when := task.NextRun.Format("2006-01-02 15:04 MST (UTC-07:00)")
	if task.At != "" {
		when = task.At // a retried one-shot task has a later NextRun
	}
	content := fmt.Sprintf("[Scheduled task created by <@%s>, scheduled for %s]\n%s", task.UserID, when, task.Prompt)
	memories := a.recallMemories(ctx, cfg, task.UserID, task.Prompt)
	systemPrompt := a.buildSystemPrompt(cfg, mode, a.channelID, memories, botName, true)
	systemPrompt += fmt.Sprintf("\n\nCarry out this scheduled task now. You MUST post a text reply in this channel using the reply tool. If the task is for the person who created it, mention them as <@%s> so Discord notifies them.", task.UserID)
	guild := !strings.HasPrefix(a.serverID, "DM:")
	if guild {
		systemPrompt += " For a recap or a look back at earlier messages, search the channel history with search_messages before replying."
	}
	if task.Cron != "" {
		systemPrompt += fmt.Sprintf(" This task repeats. If it says when to stop and that time has come, cancel it with cancel_task (task ID %d).", task.ID)
	}
	// No send rate limit: tasks are capped per server, and a dropped reminder is lost.
	send := a.channelSendFn(a.channelID, nil)
	sendFn := func(content string) error {
		err := send(content)
		if err == nil {
			deleteOneShot() // the process can be killed before the turn ends, and a sent reminder must not repeat
		}
		return err
	}
	reactFn := func(emoji string) error {
		return fmt.Errorf("scheduled tasks have no message to react to; use reply")
	}
	reg := tools.NewDefaultRegistry(a.resources.Memory, a.serverID, cfg.Agent.MemoryDedupThreshold, cfg.Agent.MemoryRecallLimit, sendFn, reactFn, a.webSearchDeps(), a.imageGenDeps(a.makeSendImageFn(a.channelID), sendFn, nil, a.channelID, ""), cfg.Agent.MaxReplyParts)
	if a.scheduleStore != nil {
		tools.RegisterTaskManagementTools(reg, a.scheduleStore, a.serverID)
	}
	if guild {
		tools.RegisterMessageSearch(reg, a.resources.Session, a.serverID, a.channelID, nil)
	}
	llmMsgs := append(slices.Clone(a.history), llm.Message{Role: "user", Content: content})
	_, err := a.processTurn(ctx, cfg, turnParams{
		mode:         mode,
		systemPrompt: systemPrompt,
		sendFn:       sendFn,
		reg:          reg,
		llmMsgs:      llmMsgs,
		userMsgText:  content,
		addressed:    true,
		maxIter:      max(cfg.Agent.MaxToolIterations, scheduledTaskMinIter),
	})
	if err == nil {
		deleteOneShot()
	}
}

// handleInternalMessage processes a system-generated message (e.g., web search results)
// through the normal agent turn loop. Web search is NOT registered to prevent loops.
// Of this turn only the answer the bot sent stays in history.
func (a *ChannelAgent) handleInternalMessage(ctx context.Context, content string) {
	a.lastActive.Store(time.Now().UnixNano())

	cfg := a.cfgStore.Get()
	mode := cfg.ResolveResponseMode(a.serverID, a.channelID, a.parentID)
	stopTyping := a.startTyping(ctx)
	defer stopTyping()

	// Build a focused system prompt — no soul/personality/memories to avoid
	// the LLM re-generating its earlier conversational response.
	var sb strings.Builder
	botName := a.resources.Session.State.User.Username
	if botName != "" {
		fmt.Fprintf(&sb, "Your Discord username is %s.\n\n", botName)
	}
	sb.WriteString("You are receiving web search results. Summarize the findings for the user. Do NOT repeat or rephrase anything you said earlier in the conversation. Do NOT reference or claim to have previously told the user anything — you have not spoken to them yet in this context. Focus on presenting only the new information clearly, with relevant sources and links. Reply IMMEDIATELY with the data — do NOT send a status message first. You MUST call the reply tool exactly once with the complete answer.\n")
	sb.WriteString(soul.DiscordFormatting)
	if lang := cfg.ResolveLanguage(a.serverID, a.channelID); lang != "" {
		fmt.Fprintf(&sb, "\n\nAlways respond in %s.", lang)
	}

	sendFn := a.rateLimitedSendFn(a.channelSendFn(a.channelID, nil))
	reactFn := func(emoji string) error { return nil }
	// Minimal registry: only reply + react. No memory tools, no web_search/web_fetch.
	// The LLM's only job is to summarize the search snippets and reply.
	reg := tools.NewReplyOnlyRegistry(sendFn, reactFn, cfg.Agent.MaxReplyParts)

	userMsg := llm.Message{Role: "user", Content: content}
	llmMsgs := make([]llm.Message, len(a.history), len(a.history)+1)
	copy(llmMsgs, a.history)
	llmMsgs = append(llmMsgs, userMsg)

	// The search results are a transient system message and must not stay in
	// history. The answer does, so a follow-up question finds what the bot said.
	history := a.history
	answer, _ := a.processTurn(ctx, cfg, turnParams{
		mode:         mode,
		systemPrompt: sb.String(),
		sendFn:       sendFn,
		reg:          reg,
		llmMsgs:      llmMsgs,
		userMsgText:  content,
		internal:     true,
		maxIter:      internalTurnMaxIter,
	})
	a.history = history
	if answer != "" {
		a.history = capHistory(append(a.history, llm.Message{Role: "assistant", Content: answer}), cfg.Agent.HistoryLimit)
	}
}

// recallMemories runs the two-pass recall: user-specific memories first,
// then content-relevant memories, merged and capped at the configured limit.
func (a *ChannelAgent) recallMemories(ctx context.Context, cfg *config.Config, userID, contentQuery string) []memory.MemoryRow {
	limit := cfg.Agent.MemoryRecallLimit
	var userMems []memory.MemoryRow
	if userID != "" {
		var err error
		userMems, err = a.resources.Memory.RecallByUser(ctx, a.serverID, userID, limit/2)
		if err != nil {
			a.logger.Warn("user memory recall error", "error", err)
		}
	}
	contentMems, err := a.resources.Memory.Recall(ctx, contentQuery, a.serverID, limit, cfg.Agent.MemoryRecallThreshold)
	if err != nil {
		a.logger.Warn("content memory recall error", "error", err)
	}
	return mergeMemories(userMems, contentMems, limit)
}

// startRecall runs recallMemories in the background, so a turn does not wait
// for it and for Discord one after the other. The caller must receive the
// result before the turn ends.
func (a *ChannelAgent) startRecall(ctx context.Context, cfg *config.Config, userID, contentQuery string) <-chan []memory.MemoryRow {
	memories := make(chan []memory.MemoryRow, 1)
	go func() { memories <- a.recallMemories(ctx, cfg, userID, contentQuery) }()
	return memories
}

// mergeMemories combines user-specific and content-relevant memories,
// deduplicating by ID. User-specific memories appear first. Result is
// capped at limit.
func mergeMemories(userMems, contentMems []memory.MemoryRow, limit int) []memory.MemoryRow {
	seen := make(map[string]bool, len(userMems)+len(contentMems))
	out := make([]memory.MemoryRow, 0, limit)

	for _, m := range userMems {
		if len(out) >= limit {
			break
		}
		if !seen[m.ID] {
			seen[m.ID] = true
			out = append(out, m)
		}
	}
	for _, m := range contentMems {
		if len(out) >= limit {
			break
		}
		if !seen[m.ID] {
			seen[m.ID] = true
			out = append(out, m)
		}
	}
	return out
}

// buildSystemPrompt assembles the system prompt from the soul text, memories,
// language override, and response mode.
func (a *ChannelAgent) buildSystemPrompt(cfg *config.Config, mode, channelID string, memories []memory.MemoryRow, botName string, addressed bool) string {
	var sb strings.Builder
	if botName != "" {
		fmt.Fprintf(&sb, "Your Discord username is %s.\n\n", botName)
	}
	now := time.Now()
	fmt.Fprintf(&sb, "Current date and time: %s.\n\n", now.Format("Monday, January 2, 2006 15:04 MST (UTC-07:00)"))
	sb.WriteString(a.soulText)
	sb.WriteString("\n\nMessages name each person with their mention tag, like `Name (<@123>)`. Write a tag like `<@123>` only when you want to notify that person; otherwise use their name. A plain @Name notifies nobody.")
	if len(memories) > 0 {
		sb.WriteString("\n\n## Relevant Memories\n")
		for _, m := range memories {
			age := now.Sub(m.CreatedAt)
			var ageStr string
			switch {
			case age < 24*time.Hour:
				ageStr = "today"
			case age < 48*time.Hour:
				ageStr = "yesterday"
			case age < 7*24*time.Hour:
				ageStr = fmt.Sprintf("%d days ago", int(age.Hours()/24))
			case age < 30*24*time.Hour:
				weeks := int(age.Hours() / 24 / 7)
				if weeks == 1 {
					ageStr = "1 week ago"
				} else {
					ageStr = fmt.Sprintf("%d weeks ago", weeks)
				}
			default:
				months := int(age.Hours() / 24 / 30)
				if months == 1 {
					ageStr = "1 month ago"
				} else {
					ageStr = fmt.Sprintf("%d months ago", months)
				}
			}
			fmt.Fprintf(&sb, "- [%s] (importance: %.1f, %s) %s\n", m.ID, m.Importance, ageStr, m.Content)
		}
	}
	sb.WriteString("\n\n")
	sb.WriteString(soul.Humanizer)
	sb.WriteString("\n")
	sb.WriteString(soul.DiscordFormatting)
	if lang := cfg.ResolveLanguage(a.serverID, channelID); lang != "" {
		fmt.Fprintf(&sb, "\n\nAlways respond in %s.", lang)
	}
	if a.serverID != "" && !strings.HasPrefix(a.serverID, "DM:") && a.resources != nil {
		sb.WriteString(formatServerEmoji(a.resources.guildEmojis(a.serverID)))
	}
	if !strings.HasPrefix(a.serverID, "DM:") {
		sb.WriteString(channelContextPrompt)
	}
	if mode == config.ModeSmart {
		if addressed {
			sb.WriteString("\n\nYou are in smart mode but the user directly mentioned or replied to you — you MUST respond using the `reply` or `react` tools. Prefer `reply` — only use `react` alone when a reaction is clearly more appropriate than words.")
		} else {
			sb.WriteString("\n\nYou are in smart mode. Decide whether to respond:\n- RESPOND (via `reply` or `react` tools) when: someone asks a question to the channel, continues a conversation with you, mentions your name, shares something interesting or relevant to you\n- STAY SILENT (produce no output at all) when: people are clearly talking to each other, the message is not directed at you, it's a side conversation you're not part of\nUse `react` sparingly — only when the message genuinely resonates, is funny, or deserves acknowledgment. Do not react to most messages; silence is the default.\nDo NOT write meta-commentary about why you are staying silent.")
		}
	}
	return sb.String()
}

// channelContextPrompt tells the model how to read a server channel: the
// history is other people's conversation, and the last message is answered in
// the light of it.
const channelContextPrompt = `

## Reading the channel

The messages before the last one are this channel's recent conversation, oldest first. People's messages start with the time they were sent. People wrote most of them to each other, not to you. The assistant messages are yours.

The last message is the one you answer. Read it as the next line of that conversation. A short or vague message ("how much?", "and why?", "explain it to him") continues what people were just talking about, so work out from the messages before it what it refers to, including messages written by other people, and answer that. When someone repeats or passes on another person's question to you, answer that question. Ask what someone means only when the conversation gives no clue.

Answer only the last message. Do not reply to, revisit, or correct older messages on your own. A long gap before the last message usually means the older topic is over.`

const (
	maxPromptEmoji       = 50
	emojiRefreshInterval = 10 * time.Minute
)

// guildEmojis returns the guild's custom emoji, preferring the gateway state
// cache and falling back to REST. The result is cached so a busy server does
// not fetch the list on every turn.
func (r *AgentResources) guildEmojis(guildID string) []*discordgo.Emoji {
	if r.Session == nil {
		return nil
	}
	r.emojiMu.Lock()
	defer r.emojiMu.Unlock()
	if !r.emojiFetchedAt.IsZero() && time.Since(r.emojiFetchedAt) < emojiRefreshInterval {
		return r.emojis
	}
	r.emojiFetchedAt = time.Now()
	if guild, err := r.Session.State.Guild(guildID); err == nil {
		r.Session.State.RLock()
		r.emojis = slices.Clone(guild.Emojis)
		r.Session.State.RUnlock()
		return r.emojis
	}
	emojis, err := r.Session.GuildEmojis(guildID)
	if err != nil {
		slog.Warn("failed to fetch guild emoji", "guild_id", guildID, "error", err)
		r.emojis = nil
		return nil
	}
	r.emojis = emojis
	return r.emojis
}

// formatServerEmoji lists up to maxPromptEmoji usable custom emoji in the
// form the model must write them. Unavailable emoji are skipped because
// Discord does not render them.
func formatServerEmoji(emojis []*discordgo.Emoji) string {
	var tags []string
	for _, e := range emojis {
		if len(tags) >= maxPromptEmoji {
			break
		}
		if e == nil || e.ID == "" || e.Name == "" || !e.Available {
			continue
		}
		tags = append(tags, e.MessageFormat())
	}
	if len(tags) == 0 {
		return ""
	}
	return "\n\n## Server emoji\nThis server has its own custom emoji. To use one, write its tag exactly as listed, for example " + tags[0] + ". The react tool accepts the same tags. Use them now and then where a member of this server would, not in every message.\n" + strings.Join(tags, " ")
}

var emojiTagRe = regexp.MustCompile(`<a?:\w+:(\d+)>`)

// withServerEmoji rewrites each tag of a server emoji to that emoji's own tag.
// Discord replaces a tag whose animated flag does not match the emoji, such as
// <:name:id> for an animated one, with plain ":name:" text. Content the fixed
// tags would push over Discord's 2000-character limit is left as it is.
func (a *ChannelAgent) withServerEmoji(content string) string {
	if a.serverID == "" || strings.HasPrefix(a.serverID, "DM:") || !emojiTagRe.MatchString(content) {
		return content
	}
	tags := make(map[string]string)
	for _, e := range a.resources.guildEmojis(a.serverID) {
		if e != nil && e.Name != "" {
			tags[e.ID] = e.MessageFormat()
		}
	}
	fixed := emojiTagRe.ReplaceAllStringFunc(content, func(tag string) string {
		if own, ok := tags[emojiTagRe.FindStringSubmatch(tag)[1]]; ok {
			return own
		}
		return tag
	})
	if len(utf16.Encode([]rune(fixed))) > 2000 {
		return content
	}
	return fixed
}

func (a *ChannelAgent) buildCombinedUserMessage(ctx context.Context, msgs []*discordgo.MessageCreate, botID, botName string) llm.Message {
	sources := make([]*discordgo.Message, 0, 2*len(msgs))
	for _, m := range msgs {
		sources = append(sources, m.Message, m.ReferencedMessage)
	}
	return userMessageWithMedia(buildCombinedContent(msgs, botID, botName), downloadMediaParts(ctx, a.httpClient, a.images, true, sources...))
}

// currentAgentConfig looks up the current per-agent config from the live
// config store by server ID. This ensures running channel agents always use
// the latest config rather than the snapshot captured at creation time.
// Returns nil for DMs or unconfigured servers.
func (a *ChannelAgent) currentAgentConfig() *config.AgentConfig {
	cfg := a.cfgStore.Get()
	for i := range cfg.Agents {
		if cfg.Agents[i].ServerID == a.serverID {
			return &cfg.Agents[i]
		}
	}
	return nil
}

// chatOptions returns ChatOptions for main chat completion calls, carrying the
// configured max_tokens cap and any per-agent provider/model overrides.
// Auxiliary calls (vision descriptions, web search summarization) must NOT use
// this function — they should construct their own ChatOptions without MaxTokens.
func (a *ChannelAgent) chatOptions() *llm.ChatOptions {
	globalCfg := a.cfgStore.Get()
	agentCfg := a.currentAgentConfig()

	opts := &llm.ChatOptions{
		MaxTokens:       globalCfg.LLM.MaxTokens,
		ReasoningEffort: globalCfg.LLM.ReasoningEffort,
	}
	if agentCfg != nil {
		opts.Provider = agentCfg.Provider
		opts.Model = agentCfg.Model
	}
	return opts
}

// webSearchDeps returns the dependency bundle for the async web search tool,
// or nil if web search is not configured (no GLM key or Brave key).
func (a *ChannelAgent) webSearchDeps() *tools.WebSearchDeps {
	cfg := a.cfgStore.Get()

	// Check if search is configured at all
	hasGLM := cfg.LLM.GLMKey != ""
	hasBrave := cfg.Tools.Search.Provider == "brave" && cfg.Tools.Search.APIKey != ""

	if !hasGLM && !hasBrave {
		slog.Warn("web_search tool disabled: no search provider configured", "server_id", a.serverID)
		return nil
	}

	var glmModel string // "" lets the LLM client pick one the GLM API knows
	if agentCfg := a.currentAgentConfig(); agentCfg != nil && strings.HasPrefix(agentCfg.Model, "glm-") {
		glmModel = agentCfg.Model
	}

	// Use Brave timeout if configured, otherwise use web timeout
	timeout := cfg.Tools.WebTimeoutSeconds
	if cfg.Tools.Search.Timeout > 0 {
		timeout = cfg.Tools.Search.Timeout
	}

	return &tools.WebSearchDeps{
		DeliverResult: func(result string) {
			select {
			case a.internalCh <- result:
			default:
				a.logger.Warn("internal channel full, dropping web search result")
			}
		},
		LLM:            a.llm,
		Model:          glmModel,
		Ctx:            a.ctx,
		SearchWg:       &a.searchWg,
		SearchRunning:  &a.searchRunning,
		TimeoutSeconds: timeout,
		SearchProvider: cfg.Tools.Search.Provider,
		SearchAPIKey:   cfg.Tools.Search.APIKey,
	}
}

func (a *ChannelAgent) makeSendImageFn(channelID string) tools.SendImageFunc {
	return func(filename string, data io.Reader, caption string) error {
		_, err := a.resources.Session.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
			Content:         a.withServerEmoji(caption),
			Files:           []*discordgo.File{{Name: filename, Reader: data}},
			Flags:           discordgo.MessageFlagsSuppressEmbeds,
			AllowedMentions: safeMentions(),
		})
		if err == nil {
			a.awaitsAnswer.Store(true)
		}
		return err
	}
}

// sendText suppresses link previews so links stay plain text. Attachments are not embeds, so they still show.
func (a *ChannelAgent) sendText(channelID, content string, ref *discordgo.MessageReference) error {
	_, err := a.resources.Session.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Content:         a.withServerEmoji(content),
		Reference:       ref,
		Flags:           discordgo.MessageFlagsSuppressEmbeds,
		AllowedMentions: safeMentions(),
	})
	if err == nil {
		a.awaitsAnswer.Store(true)
	}
	return err
}

func (a *ChannelAgent) imageGenConfigured(cfg *config.Config) bool {
	if cfg.Tools.Image.APIKey != "" {
		return true
	}
	if agentCfg := a.currentAgentConfig(); agentCfg != nil && agentCfg.Image.APIKey != "" {
		return true
	}
	return false
}

func (a *ChannelAgent) imageGenDeps(sendImage tools.SendImageFunc, sendText tools.SendFunc, sourceImageURLs []string, sourceChannelID, sourceMessageID string) *tools.ImageGenDeps {
	cfg := a.cfgStore.Get()

	// Resolve per-agent overrides over global config.
	apiKey := cfg.Tools.Image.APIKey
	model := cfg.Tools.Image.Model
	editModel := cfg.Tools.Image.EditModel
	resolution := cfg.Tools.Image.Resolution
	safetyChecker := true
	if cfg.Tools.Image.EnableSafetyChecker != nil {
		safetyChecker = *cfg.Tools.Image.EnableSafetyChecker
	}
	if agentCfg := a.currentAgentConfig(); agentCfg != nil {
		if agentCfg.Image.APIKey != "" {
			apiKey = agentCfg.Image.APIKey
		}
		if agentCfg.Image.Model != "" {
			model = agentCfg.Image.Model
		}
		if agentCfg.Image.EditModel != "" {
			editModel = agentCfg.Image.EditModel
		}
		if agentCfg.Image.Resolution != "" {
			resolution = agentCfg.Image.Resolution
		}
		if agentCfg.Image.EnableSafetyChecker != nil {
			safetyChecker = *agentCfg.Image.EnableSafetyChecker
		}
	}

	if apiKey == "" {
		return nil
	}
	return &tools.ImageGenDeps{
		SendImage:       sendImage,
		SendText:        sendText,
		ImageWg:         &a.imageWg,
		ImageRunning:    &a.imageRunning,
		Ctx:             a.ctx,
		APIKey:          apiKey,
		Model:           model,
		EditModel:       editModel,
		SourceImageURLs: sourceImageURLs,
		Resolution:      resolution,
		SafetyChecker:   safetyChecker,
		TimeoutSeconds:  cfg.Tools.Image.TimeoutSeconds,
		VisualStore:     a.resources.Memory,
		ServerID:        a.serverID,
		SourceChannelID: sourceChannelID,
		SourceMessageID: sourceMessageID,
	}
}

// processTurn runs the tool-call loop, applies content suppression, logs the
// conversation, sends the reply, and updates history. Both handleMessage and
// handleMessages delegate here after preparing their inputs. It returns the
// text the bot sent, "" when it sent none; a reply sent before the turn failed
// counts. The error is the LLM call that ended the turn early.
func (a *ChannelAgent) processTurn(ctx context.Context, cfg *config.Config, tp turnParams) (string, error) {
	chatOpts := a.chatOptions()

	maxIter := cfg.Agent.MaxToolIterations
	if tp.maxIter > 0 {
		maxIter = tp.maxIter
	}
	addMediaNotes(tp.llmMsgs, visibleImageSources(tp))
	turnStart := len(tp.llmMsgs)

	var toolCalls []toolCallRecord
	var assistantContent string
	var lastChoice llm.Choice // most recent LLM response, kept for diagnostics
	var chatErr error
	postReplyIter := -1 // iteration at which the reply tool first fired
	for iter := 0; ; iter++ {
		answerRound := iter == maxIter
		if answerRound && tp.reg.Replied && !tp.reg.WebFetchCalled {
			break
		}

		request := buildMessages(tp.systemPrompt, tp.llmMsgs)
		if tp.earlierMedia != nil {
			request = slices.Insert(request, 1, *tp.earlierMedia) // after the system prompt
		}
		defs := tp.reg.Definitions()
		if answerRound {
			a.logger.Warn("tool rounds used up; asking for an answer", append([]any{"max_iterations", maxIter}, lastChoice.LogAttrs()...)...)
			request = append(request, llm.Message{Role: "user", Content: toolLimitNote})
			defs = slices.DeleteFunc(defs, func(d llm.ToolDefinition) bool { return d.Function.Name != tools.ToolNameReply })
		}
		choice, err := a.llm.Chat(ctx, request, defs, chatOpts)
		if err != nil {
			effectiveModel := cfg.LLM.Model
			if chatOpts != nil && chatOpts.Model != "" {
				effectiveModel = chatOpts.Model
			}
			a.logger.Error("llm chat error", "error", err, "model", effectiveModel)
			nothingToRecord := !tp.reg.Replied && !tp.reg.Polled
			if nothingToRecord && (!answerRound || ctx.Err() != nil) {
				return "", err
			}
			chatErr = err
			break
		}
		lastChoice = choice

		if len(choice.Message.ToolCalls) == 0 {
			assistantContent = choice.Message.Content
			if answerRound && tp.reg.Replied && assistantContent != "" {
				repliesBefore := tp.reg.ReplyCount
				if !looksLikeToolCall(assistantContent, tp.reg.Definitions()) {
					a.replyAfterStatus(ctx, tp.reg, assistantContent)
				}
				if tp.reg.ReplyCount == repliesBefore {
					assistantContent = ""
				}
			}
			break
		}

		tp.llmMsgs = append(tp.llmMsgs, choice.Message)
		var hasFetchTool, readsContent bool
		var webFetches map[int]func() (string, error)
		if !answerRound {
			webFetches = tp.reg.StartWebFetches(ctx, choice.Message.ToolCalls)
		}
		for i, tc := range choice.Message.ToolCalls {
			if answerRound && tc.Function.Name != tools.ToolNameReply {
				tp.llmMsgs = append(tp.llmMsgs, llm.Message{Role: "tool", Content: "Not run: no tool rounds left in this turn.", ToolCallID: tc.ID})
				continue
			}
			switch tc.Function.Name {
			case tools.ToolNameWebFetch, tools.ToolNameSearchMessages:
				readsContent, hasFetchTool = true, true
			case tools.ToolNameWebSearch, tools.ToolNameImageGen:
				hasFetchTool = true
			}
			a.logger.Debug("tool call", "tool", tc.Function.Name)
			var result string
			var err error
			if fetchedPage := webFetches[i]; fetchedPage != nil {
				result, err = fetchedPage()
			} else {
				result, err = tp.reg.Dispatch(ctx, tc.Function.Name, []byte(tc.Function.Arguments))
			}
			if err != nil {
				a.logger.Warn("tool dispatch error", "tool", tc.Function.Name, "error", err)
				result = fmt.Sprintf("Error: %s", err)
			}
			toolCalls = append(toolCalls, toolCallRecord{Name: tc.Function.Name, Result: result})
			tp.llmMsgs = append(tp.llmMsgs, llm.Message{
				Role:       "tool",
				Content:    result,
				ToolCallID: tc.ID,
			})
		}

		// A reply sent alongside web_fetch or search_messages is a status message whatever
		// the call order, so the answer that follows the fetched content may still be sent.
		if readsContent && tp.reg.Replied {
			tp.reg.WebFetchCalled = true
		}

		if answerRound {
			if !tp.reg.Replied {
				assistantContent = choice.Message.Content
			}
			break
		}

		// If the LLM produced multi-line content alongside only side-effect tool calls
		// (memory ops, react, create_poll — not web_fetch, search_messages or web_search), treat it as the final reply
		// and stop. Multi-line content indicates a structured answer (e.g. a formatted
		// stock list); single-line content is a transitional status comment (e.g.
		// "Ukládám si tvoji strategii...") and should not be treated as a final reply.
		// Without this guard, the loop would continue and the LLM calls web_fetch
		// unnecessarily because it sees no sent reply in the context.
		if !tp.reg.Replied && !hasFetchTool && strings.Contains(choice.Message.Content, "\n") {
			assistantContent = choice.Message.Content
			break
		}

		// Immediate break: web_search was invoked — results arrive async via
		// handleInternalMessage. No need to wait for the reply tool; the LLM
		// often puts a short status message in content (not via the reply tool),
		// and continuing the loop lets it fire additional searches/fetches.
		// Capture the inline content so the post-loop code can send it as the
		// "searching" status message to Discord.
		if tp.reg.WebSearchCalled {
			if !tp.reg.Replied && choice.Message.Content != "" {
				assistantContent = choice.Message.Content
			}
			break
		}

		// Immediate break: generate_image was invoked — the image is sent
		// directly to Discord from the background goroutine.
		if tp.reg.ImageGenCalled {
			if !tp.reg.Replied && choice.Message.Content != "" {
				assistantContent = choice.Message.Content
			}
			break
		}

		searchAnswerSent := tp.internal && tp.reg.Replied && !readsContent
		if searchAnswerSent {
			break
		}

		// General post-reply cap: allow 1 more iteration for react/memory, then stop.
		if tp.reg.Replied && postReplyIter < 0 {
			postReplyIter = iter
		}
		// Content read after a status reply keeps the next step open for the answer.
		if tp.reg.Replied && readsContent {
			postReplyIter = max(postReplyIter, iter-1)
		}
		if postReplyIter >= 0 && iter > postReplyIter+1 {
			break
		}
	}

	if tp.mode == "smart" && !tp.reg.Replied && !tp.reg.Reacted && !tp.reg.Polled && assistantContent == "" {
		a.logger.Debug("smart mode: LLM chose not to respond", "addressed", tp.addressed)
	}

	if assistantContent != "" && looksLikeToolCall(assistantContent, tp.reg.Definitions()) {
		a.logger.Warn("suppressed tool-call syntax leaked into content", "content", assistantContent)
		assistantContent = ""
	}

	// In smart mode the model should only communicate via reply/react tools.
	// Suppress any leftover plain-text content that was not sent through a tool.
	if shouldSuppressSmartMode(tp.mode, assistantContent != "", tp.reg, tp.addressed, tp.internal) {
		a.logger.Debug("suppressed smart-mode plain-text non-reply", "content", assistantContent)
		assistantContent = ""
	}

	// Suppress stage-direction non-replies like "(staying silent)" in all modes.
	if assistantContent != "" && !tp.reg.Replied && tools.IsStageDirection(assistantContent) {
		a.logger.Debug("suppressed stage-direction non-reply", "content", assistantContent)
		assistantContent = ""
	}

	// Log conversation on success -- either plain-text reply or reply-tool response.
	// Internal turns (e.g., web search result delivery) are skipped to avoid polluting logs.
	if !tp.internal && (assistantContent != "" || tp.reg.Replied || tp.reg.Polled) {
		var toolCallsJSON string
		if len(toolCalls) > 0 {
			if b, err := json.Marshal(toolCalls); err == nil {
				toolCallsJSON = string(b)
			}
		}
		responseText := assistantContent
		if responseText == "" && tp.reg.Replied {
			responseText = tp.reg.ReplyText
		}
		// The answer is already in Discord, so an aborted turn must not keep it out of the log.
		if err := a.resources.Memory.LogConversation(context.WithoutCancel(ctx), a.channelID, tp.userMsgText, toolCallsJSON, responseText); err != nil {
			a.logger.Warn("log conversation error", "error", err)
		}
	}

	if assistantContent != "" && !tp.reg.Replied {
		parts := tools.FormatForDiscord(assistantContent, 2000, cfg.Agent.MaxReplyParts)
		for _, p := range parts {
			if err := tp.sendFn(p); err != nil {
				a.logger.Error("send message", "error", err)
			}
		}
	}

	// Never send a generic error message to Discord. When the bot was addressed but
	// produced nothing (empty content, refusal, token limit), stay silent and log
	// the response metadata so the cause can be diagnosed.
	if producedNoOutput(tp.internal, tp.reg, assistantContent != "", tp.addressed) {
		a.logger.Warn("LLM produced no output for addressed message; staying silent", lastChoice.LogAttrs()...)
	}

	if assistantContent != "" {
		tp.llmMsgs = append(tp.llmMsgs, llm.Message{Role: "assistant", Content: assistantContent})
	}
	trimCutsTurnRequest := len(tp.llmMsgs)-cfg.Agent.HistoryLimit >= turnStart
	if trimCutsTurnRequest {
		tp.llmMsgs = tp.llmMsgs[:turnStart]
		answer := assistantContent
		if tp.reg.Replied {
			answer = tp.reg.ReplyText
		}
		if answer != "" {
			tp.llmMsgs = append(tp.llmMsgs, llm.Message{Role: "assistant", Content: answer})
		}
	}
	forgetMedia(tp.llmMsgs)
	if len(tp.llmMsgs) > cfg.Agent.HistoryLimit {
		tp.llmMsgs = tp.llmMsgs[len(tp.llmMsgs)-cfg.Agent.HistoryLimit:]
	}
	tp.llmMsgs = sanitizeHistory(tp.llmMsgs)
	a.history = tp.llmMsgs
	// Discord can deliver two messages out of order; an older one must not
	// move lastSeenID back.
	if newerID(tp.lastMessageID, a.lastSeenID) {
		a.lastSeenID = tp.lastMessageID
	}
	if tp.reg.Polled {
		a.awaitsAnswer.Store(true)
	}
	if assistantContent != "" || tp.reg.Replied || tp.reg.Polled {
		a.turnCount++
		if interval := cfg.Agent.MemoryExtractionInterval; interval > 0 && a.turnCount%interval == 0 {
			a.runMemoryExtraction(ctx, a.history)
		}
	}
	if tp.reg.Replied {
		return tp.reg.ReplyText, chatErr
	}
	return assistantContent, chatErr
}

// shouldSuppressSmartMode reports whether plain-text content from the LLM should
// be dropped in smart mode. Content is preserved when:
//   - the reply tool was already used,
//   - the message was addressed (@mention),
//   - it's an internal turn (e.g. web search result delivery),
//   - the web_search or generate_image tool was invoked.
//
// Note: reg.Reacted is intentionally NOT an exemption. If the LLM only reacted
// (emoji reaction) without calling the reply tool, any trailing plain-text is
// still suppressed — the model should not leak text alongside a bare reaction
// in smart mode.
func shouldSuppressSmartMode(mode string, hasContent bool, reg *tools.Registry, addressed, internal bool) bool {
	if mode != config.ModeSmart || !hasContent || reg.Replied || addressed || internal {
		return false
	}
	return !reg.WebSearchCalled && !reg.ImageGenCalled
}

// producedNoOutput reports whether the bot was directly addressed but produced
// no visible output at all — no reply, no image, no reaction, no poll, and no plain-text
// content.
func producedNoOutput(internal bool, reg *tools.Registry, hasContent, addressed bool) bool {
	return !internal && !reg.Replied && !reg.ImageGenCalled && !reg.WebSearchCalled && !reg.Reacted && !reg.Polled && !hasContent && addressed
}

func (a *ChannelAgent) replyAfterStatus(ctx context.Context, reg *tools.Registry, content string) {
	args, err := json.Marshal(map[string]string{"content": content})
	if err == nil {
		_, err = reg.Dispatch(ctx, tools.ToolNameReply, args)
	}
	if err != nil {
		a.logger.Error("send answer after status reply", "error", err)
	}
}

// runMemoryExtraction launches a background goroutine that reviews recent history
// and saves any important information the main turn may have missed.
func (a *ChannelAgent) runMemoryExtraction(ctx context.Context, history []llm.Message) {
	if !a.extractionRunning.CompareAndSwap(false, true) {
		return // extraction already in progress
	}

	snapshot := slices.Clone(history)
	reg := tools.NewMemoryOnlyRegistry(a.resources.Memory, a.serverID, a.cfgStore.Get().Agent.MemoryDedupThreshold, a.cfgStore.Get().Agent.MemoryRecallLimit)

	a.extractionWg.Add(1)
	go func() {
		defer a.extractionWg.Done()
		defer a.extractionRunning.Store(false)

		addMediaNotes(snapshot, nil)
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()

		msgs := append(buildMessages(extractionPrompt, snapshot), llm.Message{
			Role:    "user",
			Content: "Save the important information from the conversation above.",
		})
		cfg := a.cfgStore.Get()

		for iter := 0; iter < cfg.Agent.MaxToolIterations; iter++ {
			choice, err := a.llm.Chat(ctx, msgs, reg.Definitions(), a.chatOptions())
			if err != nil {
				a.logger.Warn("memory extraction llm error", "error", err)
				return
			}
			if len(choice.Message.ToolCalls) == 0 {
				return
			}
			msgs = append(msgs, choice.Message)
			for _, tc := range choice.Message.ToolCalls {
				result, err := reg.Dispatch(ctx, tc.Function.Name, []byte(tc.Function.Arguments))
				if err != nil {
					a.logger.Warn("memory extraction dispatch error", "tool", tc.Function.Name, "error", err)
					result = fmt.Sprintf("Error: %s", err)
				}
				msgs = append(msgs, llm.Message{
					Role:       "tool",
					Content:    result,
					ToolCallID: tc.ID,
				})
			}
		}
		a.logger.Warn("memory extraction hit max iterations")
	}()
}

// startTyping sends a typing indicator immediately and refreshes every 8 seconds
// until the returned cancel function is called.
func (a *ChannelAgent) startTyping(ctx context.Context) context.CancelFunc {
	typingCtx, cancel := context.WithCancel(ctx)
	go func() {
		if err := a.resources.Session.ChannelTyping(a.channelID); err != nil {
			a.logger.Warn("channel typing error", "error", err, "channel_id", a.channelID)
		}
		ticker := time.NewTicker(8 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := a.resources.Session.ChannelTyping(a.channelID); err != nil {
					a.logger.Debug("channel typing refresh error", "error", err, "channel_id", a.channelID)
				}
			case <-typingCtx.Done():
				return
			}
		}
	}()
	return cancel
}

// looksLikeToolCall returns true when any line of s looks like a text-based
// tool-call invocation (e.g. memory_save(content="...", ...)) rather than prose.
// Checking per-line handles models that emit a preamble sentence before the call.
func looksLikeToolCall(s string, defs []llm.ToolDefinition) bool {
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, d := range defs {
			if strings.HasPrefix(trimmed, d.Function.Name+"(") {
				return true
			}
		}
	}
	return false
}

// buildMessages constructs the message slice for the LLM with system prompt prepended.
func buildMessages(systemPrompt string, history []llm.Message) []llm.Message {
	msgs := make([]llm.Message, 0, len(history)+1)
	msgs = append(msgs, llm.Message{Role: "system", Content: systemPrompt})
	msgs = append(msgs, history...)
	return msgs
}
