// Package bot provides the Discord gateway wrapper and message routing.
package bot

import (
	"log/slog"
	"sync"

	"github.com/bwmarrin/discordgo"

	"github.com/tomasmach/vespra/agent"
	"github.com/tomasmach/vespra/config"
)

// AgentOps abstracts agent configuration operations so the bot package
// does not depend on the web package directly.
type AgentOps interface {
	UpsertAgent(input config.AgentConfig) error
	UpdateAgentMode(serverID, mode string) error
	UpdateAgentChannel(serverID, channelID, mode string) error
	UpdateAgentLanguage(serverID, language string) error
	CfgStore() *config.Store
}

// Bot wraps the Discord session and message routing.
type Bot struct {
	session          *discordgo.Session
	router           *agent.Router
	ops              AgentOps
	wizard           *wizardHandler
	registeredGuilds sync.Map // tracks guild IDs that have had commands registered
}

// New creates a new Bot, configures intents, and registers message handlers.
// The router must be set via SetRouter before the bot starts receiving messages.
func New(token string) (*Bot, error) {
	session, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, err
	}

	session.Identify.Intents = discordgo.IntentsGuilds |
		discordgo.IntentsGuildMessages |
		discordgo.IntentsDirectMessages |
		discordgo.IntentsMessageContent |
		discordgo.IntentsGuildEmojis |
		discordgo.IntentsGuildMessageReactions |
		discordgo.IntentsDirectMessageReactions

	b := &Bot{session: session}
	session.AddHandler(b.onMessageCreate)
	session.AddHandler(b.onMessageReactionAdd)
	session.AddHandler(b.onInteractionCreate)
	session.AddHandler(b.onGuildCreate)

	return b, nil
}

// Session returns the underlying Discord session.
func (b *Bot) Session() *discordgo.Session {
	return b.session
}

// SetRouter wires a Router into the bot for message dispatch.
func (b *Bot) SetRouter(r *agent.Router) {
	b.router = r
}

// SetOps wires an AgentOps implementation into the bot, enabling slash command handling.
// Must be called before the bot starts receiving interactions.
func (b *Bot) SetOps(ops AgentOps) {
	b.ops = ops
	b.wizard = newWizardHandler(ops)
}

// onGuildCreate registers slash commands when the bot joins a guild for the first time
// in this process lifetime. Unavailable guilds (Discord outages or unresolved stubs)
// are skipped, and already-registered guilds are skipped to avoid redundant API calls
// on reconnect (command definitions are static so BulkOverwrite need not be repeated).
// A failed registration is tried again the next time Discord sends the guild.
func (b *Bot) onGuildCreate(s *discordgo.Session, g *discordgo.GuildCreate) {
	if g.Unavailable {
		return
	}
	if _, loaded := b.registeredGuilds.LoadOrStore(g.ID, struct{}{}); loaded {
		return
	}
	if err := RegisterCommands(s, g.ID); err != nil {
		b.registeredGuilds.Delete(g.ID)
		slog.Error("register commands", "error", err, "guild_id", g.ID)
	}
}

func (b *Bot) onInteractionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	switch i.Type {
	case discordgo.InteractionApplicationCommand:
		b.handleSlashCommand(s, i)
	case discordgo.InteractionMessageComponent:
		b.wizard.handleComponent(s, i)
	}
}

// Start opens the Discord gateway connection.
func (b *Bot) Start() error {
	return b.session.Open()
}

// Stop closes the Discord gateway connection.
func (b *Bot) Stop() error {
	return b.session.Close()
}

func (b *Bot) onMessageCreate(s *discordgo.Session, msg *discordgo.MessageCreate) {
	if msg.Author == nil {
		return
	}
	if msg.Author.ID == s.State.User.ID || msg.Author.Bot {
		return
	}
	// Skip Discord system messages (pins, joins, boosts, etc.); only handle actual user messages.
	if msg.Type != discordgo.MessageTypeDefault && msg.Type != discordgo.MessageTypeReply {
		return
	}
	b.router.Route(s, msg)
}

// onMessageReactionAdd hands reactions to the router, which keeps only those
// from people on this bot's own messages.
func (b *Bot) onMessageReactionAdd(s *discordgo.Session, r *discordgo.MessageReactionAdd) {
	if r.MessageReaction == nil || r.UserID == s.State.User.ID {
		return
	}
	b.router.RouteReaction(s, r)
}
