package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/bwmarrin/discordgo"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/tools"
)

var manageGuildPerm = int64(discordgo.PermissionManageGuild)

// parentChannelTypes are the channels the setup wizard offers. Threads and
// forum posts without their own override inherit the override of their parent.
var parentChannelTypes = []discordgo.ChannelType{
	discordgo.ChannelTypeGuildText,
	discordgo.ChannelTypeGuildNews,
	discordgo.ChannelTypeGuildForum,
}

// overrideChannelTypes are the channels /channel can configure.
var overrideChannelTypes = append(slices.Clone(parentChannelTypes),
	discordgo.ChannelTypeGuildPublicThread,
	discordgo.ChannelTypeGuildPrivateThread,
	discordgo.ChannelTypeGuildNewsThread,
)

var modeChoices = []*discordgo.ApplicationCommandOptionChoice{
	{Name: "smart", Value: config.ModeSmart},
	{Name: "mention", Value: config.ModeMention},
	{Name: "all", Value: config.ModeAll},
	{Name: "none", Value: config.ModeNone},
}

var commandDefinitions = []*discordgo.ApplicationCommand{
	{
		Name:                     "init",
		Description:              "Set up Vespra for this server",
		DefaultMemberPermissions: &manageGuildPerm,
	},
	{
		Name:                     "mode",
		Description:              "Set the default response mode for this server",
		DefaultMemberPermissions: &manageGuildPerm,
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "mode",
				Description: "Response mode",
				Required:    true,
				Choices:     modeChoices,
			},
		},
	},
	{
		Name:                     "channel",
		Description:              "Configure per-channel response mode overrides",
		DefaultMemberPermissions: &manageGuildPerm,
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionSubCommand,
				Name:        "set",
				Description: "Set the response mode for a specific channel",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:         discordgo.ApplicationCommandOptionChannel,
						Name:         "channel",
						Description:  "The channel to configure",
						Required:     true,
						ChannelTypes: overrideChannelTypes,
					},
					{
						Type:        discordgo.ApplicationCommandOptionString,
						Name:        "mode",
						Description: "Response mode for this channel",
						Required:    true,
						Choices:     modeChoices,
					},
				},
			},
			{
				Type:        discordgo.ApplicationCommandOptionSubCommand,
				Name:        "remove",
				Description: "Remove the response mode override for a specific channel",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:         discordgo.ApplicationCommandOptionChannel,
						Name:         "channel",
						Description:  "The channel to remove the override from",
						Required:     true,
						ChannelTypes: overrideChannelTypes,
					},
				},
			},
		},
	},
	{
		Name:                     "language",
		Description:              "Set the language preference for this server",
		DefaultMemberPermissions: &manageGuildPerm,
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "language",
				Description: "Language name or code (leave empty to clear)",
			},
		},
	},
	{
		Name:                     "status",
		Description:              "Show current Vespra configuration for this server",
		DefaultMemberPermissions: &manageGuildPerm,
	},
	{
		Name:                     "memory",
		Description:              "Manage the bot's memories for this server",
		DefaultMemberPermissions: &manageGuildPerm,
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionSubCommand,
				Name:        "search",
				Description: "Search through stored memories",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:        discordgo.ApplicationCommandOptionString,
						Name:        "query",
						Description: "Search query",
						Required:    true,
					},
				},
			},
			{
				Type:        discordgo.ApplicationCommandOptionSubCommand,
				Name:        "forget",
				Description: "Delete a specific memory by ID",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:        discordgo.ApplicationCommandOptionString,
						Name:        "id",
						Description: "Memory ID to forget",
						Required:    true,
					},
				},
			},
		},
	},
	{
		Name:                     "restart",
		Description:              "Restart the agent, clearing all active channel sessions",
		DefaultMemberPermissions: &manageGuildPerm,
	},
}

// RegisterCommands bulk-overwrites all slash commands for a guild.
func RegisterCommands(s *discordgo.Session, guildID string) {
	_, err := s.ApplicationCommandBulkOverwrite(s.State.User.ID, guildID, commandDefinitions)
	if err != nil {
		slog.Error("register commands", "error", err, "guild_id", guildID)
	}
}

// respondEphemeral sends an ephemeral (only-visible-to-invoker) reply to an interaction.
// What does not fit in one Discord message follows in further ephemeral messages.
func respondEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	parts := tools.SplitMessage(content, 2000)
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: parts[0],
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	}); err != nil {
		slog.Error("reply to interaction", "error", err, "server_id", i.GuildID)
		return
	}
	for _, part := range parts[1:] {
		if _, err := s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
			Content: part,
			Flags:   discordgo.MessageFlagsEphemeral,
		}); err != nil {
			slog.Error("send rest of interaction reply", "error", err, "server_id", i.GuildID)
			return
		}
	}
}

func subcommandData(i *discordgo.InteractionCreate) (string, []*discordgo.ApplicationCommandInteractionDataOption) {
	data := i.ApplicationCommandData()
	if len(data.Options) > 0 && data.Options[0].Type == discordgo.ApplicationCommandOptionSubCommand {
		return data.Options[0].Name, data.Options[0].Options
	}
	return "", nil
}

func (b *Bot) handleSlashCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	switch i.ApplicationCommandData().Name {
	case "init":
		b.wizard.startInit(s, i)
	case "mode":
		b.handleMode(s, i)
	case "channel":
		b.handleChannel(s, i)
	case "language":
		b.handleLanguage(s, i)
	case "status":
		b.handleStatus(s, i)
	case "memory":
		b.handleMemory(s, i)
	case "restart":
		b.handleRestart(s, i)
	}
}

func (b *Bot) handleMode(s *discordgo.Session, i *discordgo.InteractionCreate) {
	mode := i.ApplicationCommandData().Options[0].StringValue()
	if err := b.ops.UpdateAgentMode(i.GuildID, mode); err != nil {
		respondEphemeral(s, i, fmt.Sprintf("Failed to update mode: %v", err))
		return
	}
	respondEphemeral(s, i, fmt.Sprintf("Response mode updated to **%s**.", mode))
}

func (b *Bot) handleChannel(s *discordgo.Session, i *discordgo.InteractionCreate) {
	sub, opts := subcommandData(i)
	switch sub {
	case "set":
		var channelID, mode string
		for _, opt := range opts {
			switch opt.Name {
			case "channel":
				channelID = opt.ChannelValue(s).ID
			case "mode":
				mode = opt.StringValue()
			}
		}
		if err := b.ops.UpdateAgentChannel(i.GuildID, channelID, mode); err != nil {
			respondEphemeral(s, i, fmt.Sprintf("Failed to set channel mode: %v", err))
			return
		}
		respondEphemeral(s, i, fmt.Sprintf("Channel <#%s> mode set to **%s**.", channelID, mode))
	case "remove":
		channelID := opts[0].ChannelValue(s).ID
		if err := b.ops.UpdateAgentChannel(i.GuildID, channelID, ""); err != nil {
			respondEphemeral(s, i, fmt.Sprintf("Failed to remove channel override: %v", err))
			return
		}
		respondEphemeral(s, i, fmt.Sprintf("Channel override removed for <#%s>.", channelID))
	}
}

func (b *Bot) handleLanguage(s *discordgo.Session, i *discordgo.InteractionCreate) {
	var language string
	if opts := i.ApplicationCommandData().Options; len(opts) > 0 {
		language = opts[0].StringValue()
	}
	if err := b.ops.UpdateAgentLanguage(i.GuildID, language); err != nil {
		respondEphemeral(s, i, fmt.Sprintf("Failed to update language: %v", err))
		return
	}
	if language == "" {
		respondEphemeral(s, i, "Language preference cleared.")
	} else {
		respondEphemeral(s, i, fmt.Sprintf("Language updated to **%s**.", language))
	}
}

func (b *Bot) handleStatus(s *discordgo.Session, i *discordgo.InteractionCreate) {
	a := b.ops.CfgStore().Get().AgentByServerID(i.GuildID)
	if a == nil {
		respondEphemeral(s, i, "This server is not configured yet. Run `/init` to get started.")
		return
	}

	mode := a.ResponseMode
	if mode == "" {
		mode = "not configured"
	}
	lang := a.Language
	if lang == "" {
		lang = "default"
	}

	var channelLines string
	if len(a.Channels) == 0 {
		channelLines = "none"
	} else {
		for _, ch := range a.Channels {
			channelLines += fmt.Sprintf("\n  <#%s> (%s)", ch.ID, ch.ResponseMode)
		}
	}

	msg := fmt.Sprintf("**Vespra Configuration**\nResponse mode: %s\nLanguage: %s\nChannels: %s",
		mode, lang, channelLines)
	respondEphemeral(s, i, msg)
}

func (b *Bot) handleMemory(s *discordgo.Session, i *discordgo.InteractionCreate) {
	mem := b.router.MemoryForServer(i.GuildID)
	if mem == nil {
		respondEphemeral(s, i, "This server has no memory store.")
		return
	}

	sub, opts := subcommandData(i)
	switch sub {
	case "search":
		rows, total, err := mem.List(context.Background(), memory.ListOptions{
			ServerID: i.GuildID,
			Query:    opts[0].StringValue(),
			Limit:    10,
		})
		if err != nil {
			respondEphemeral(s, i, fmt.Sprintf("Failed to search memories: %v", err))
			return
		}
		if len(rows) == 0 {
			respondEphemeral(s, i, "No memories found for that query.")
			return
		}

		result := fmt.Sprintf("**Found %d memories** (showing %d)\n", total, len(rows))
		for _, row := range rows {
			content := row.Content
			if runes := []rune(content); len(runes) > 100 {
				content = string(runes[:100]) + "…"
			}
			result += fmt.Sprintf("\n> [%s] %s", row.ID, content)
		}
		respondEphemeral(s, i, result)

	case "forget":
		id := opts[0].StringValue()
		if err := mem.Forget(context.Background(), i.GuildID, id); err != nil {
			if errors.Is(err, memory.ErrMemoryNotFound) {
				respondEphemeral(s, i, "Memory not found.")
				return
			}
			respondEphemeral(s, i, fmt.Sprintf("Failed to forget memory: %v", err))
			return
		}
		respondEphemeral(s, i, fmt.Sprintf("Memory **%s** forgotten.", id))
	}
}

func (b *Bot) handleRestart(s *discordgo.Session, i *discordgo.InteractionCreate) {
	b.router.RestartAgent(i.GuildID)
	respondEphemeral(s, i, "Agent restarted. All channel sessions cleared.")
}
