package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tomasmach/vespra/memory"
)

type visualMemorySaveTool struct {
	store           *memory.Store
	serverID        string
	channelID       string
	messageID       string
	sourceImageURLs []string
	recentImages    map[int]string
}

func (t *visualMemorySaveTool) Name() string { return ToolNameVisualMemorySave }
func (t *visualMemorySaveTool) Description() string {
	return "Remember how a person or thing looks, when someone says who or what is in the image. " +
		"Saves the attached or replied-to images, or recent ones by number."
}
func (t *visualMemorySaveTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"label": {"type": "string", "description": "Name of the person or thing."},
			"description": {"type": "string", "description": "How they look."},
			"user_id": {"type": "string", "description": "Who it is: 123 from <@123>."},
			"importance": {"type": "number", "description": "0 to 1, default 0.5."},
			"image_numbers": {"type": "array", "items": {"type": "integer"}, "description": "Save these recent images instead: 7 for (image 7)."}
		},
		"required": ["label"]
	}`)
}
func (t *visualMemorySaveTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Label        string  `json:"label"`
		Description  string  `json:"description"`
		UserID       string  `json:"user_id"`
		Importance   float64 `json:"importance"`
		ImageNumbers []int   `json:"image_numbers"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if strings.TrimSpace(p.Label) == "" {
		return "Error: label is required", nil
	}
	sourceImageURLs := t.sourceImageURLs
	if len(p.ImageNumbers) > 0 {
		var err error
		if sourceImageURLs, err = numberedImages(t.recentImages, p.ImageNumbers); err != nil {
			return "", err
		}
	}
	if len(sourceImageURLs) == 0 {
		return "", errors.New("visual memory requires an attached or replied-to image, or image_numbers")
	}

	var saved int
	var ids []string
	for _, source := range sourceImageURLs {
		contentType, data, err := parseDataURL(source)
		if err != nil {
			return "", fmt.Errorf("parse source image: %w", err)
		}
		result, err := t.store.SaveVisual(ctx, memory.VisualSaveOptions{
			Label:       p.Label,
			Description: p.Description,
			ServerID:    t.serverID,
			UserID:      p.UserID,
			ChannelID:   t.channelID,
			MessageID:   t.messageID,
			ContentType: contentType,
			Data:        data,
			Importance:  p.Importance,
		})
		if err != nil {
			return "", err
		}
		ids = append(ids, result.ID)
		if result.Status != memory.SaveStatusExists {
			saved++
		}
	}
	if saved == 0 {
		return fmt.Sprintf("Visual memory already exists (id: %s)", strings.Join(ids, ", ")), nil
	}
	return fmt.Sprintf("Visual memory saved (id: %s)", strings.Join(ids, ", ")), nil
}

type visualMemoryRecallTool struct {
	store    *memory.Store
	serverID string
}

func (t *visualMemoryRecallTool) Name() string { return ToolNameVisualMemoryRecall }
func (t *visualMemoryRecallTool) Description() string {
	return "Search long-term visual references by person/object label or description. " +
		"Use this before generate_image when a requested image may involve someone or something visually remembered."
}
func (t *visualMemoryRecallTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "Name, <@123> tag or look."},
			"top_n": {"type": "integer"}
		},
		"required": ["query"]
	}`)
}
func (t *visualMemoryRecallTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Query string `json:"query"`
		TopN  int    `json:"top_n"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	rows, err := t.store.RecallVisual(ctx, p.Query, t.serverID, p.TopN)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return t.savedLabels(ctx)
	}
	var sb strings.Builder
	for _, row := range rows {
		fmt.Fprintf(&sb, "[%s] %s", row.ID, row.Label)
		if row.Description != "" {
			fmt.Fprintf(&sb, " — %s", row.Description)
		}
		fmt.Fprintln(&sb)
	}
	return sb.String(), nil
}

const maxListedLabels = 50

func (t *visualMemoryRecallTool) savedLabels(ctx context.Context) (string, error) {
	rows, _, err := t.store.ListVisual(ctx, memory.VisualListOptions{ServerID: t.serverID, Limit: -1})
	if err != nil {
		return "", err
	}
	var labels []string
	seen := make(map[string]bool)
	for _, row := range rows {
		if !seen[row.NormalizedLabel] && len(labels) < maxListedLabels {
			seen[row.NormalizedLabel] = true
			labels = append(labels, row.Label)
		}
	}
	if len(labels) == 0 {
		return "No visual memories found.", nil
	}
	return "Nothing matches. Saved labels: " + strings.Join(labels, ", "), nil
}

func parseDataURL(value string) (string, []byte, error) {
	header, encoded, ok := strings.Cut(value, ",")
	if !ok || !strings.HasPrefix(header, "data:") || !strings.Contains(header, ";base64") {
		return "", nil, fmt.Errorf("expected base64 data URL")
	}
	contentType := strings.TrimPrefix(strings.TrimSuffix(header, ";base64"), "data:")
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", nil, err
	}
	return contentType, data, nil
}
