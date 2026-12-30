package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	maxVisualImageBytes       = 10 * 1024 * 1024
	maxVisualMemoriesPerLabel = 5
)

// VisualSaveOptions describes an image reference to persist as visual memory.
type VisualSaveOptions struct {
	Label       string
	Description string
	ServerID    string
	UserID      string
	ChannelID   string
	MessageID   string
	ContentType string
	Data        []byte
	Importance  float64
}

// VisualListOptions filters visual memories returned by ListVisual.
type VisualListOptions struct {
	ServerID string
	UserID   string
	Query    string
	Limit    int
	Offset   int
}

// VisualMemoryRow is metadata for a persisted visual reference.
type VisualMemoryRow struct {
	ID              string    `json:"id"`
	Label           string    `json:"label"`
	NormalizedLabel string    `json:"normalized_label"`
	Description     string    `json:"description,omitempty"`
	Importance      float64   `json:"importance"`
	ServerID        string    `json:"server_id"`
	UserID          string    `json:"user_id,omitempty"`
	ChannelID       string    `json:"channel_id,omitempty"`
	MessageID       string    `json:"message_id,omitempty"`
	ContentType     string    `json:"content_type"`
	FilePath        string    `json:"-"`
	SHA256          string    `json:"sha256"`
	SizeBytes       int64     `json:"size_bytes"`
	CreatedAt       time.Time `json:"created_at"`
}

func normalizeVisualLabel(label string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(label)), " "))
}

func visualFileExtension(contentType string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(contentType)) {
	case "image/jpeg", "image/jpg":
		return ".jpg", nil
	case "image/png":
		return ".png", nil
	case "image/webp":
		return ".webp", nil
	case "image/gif":
		return ".gif", nil
	default:
		return "", fmt.Errorf("unsupported visual memory content type %q", contentType)
	}
}

// SaveVisual persists a user-provided reference image and searchable metadata.
func (s *Store) SaveVisual(ctx context.Context, opts VisualSaveOptions) (SaveResult, error) {
	label := strings.TrimSpace(opts.Label)
	normalizedLabel := normalizeVisualLabel(label)
	if len(opts.Data) == 0 {
		return SaveResult{}, fmt.Errorf("image data is required")
	}
	if len(opts.Data) > maxVisualImageBytes {
		return SaveResult{}, fmt.Errorf("image exceeds %d bytes", maxVisualImageBytes)
	}
	ext, err := visualFileExtension(opts.ContentType)
	if err != nil {
		return SaveResult{}, err
	}
	importance := opts.Importance
	if importance == 0 {
		importance = 0.5
	}

	sum := sha256.Sum256(opts.Data)
	hash := hex.EncodeToString(sum[:])
	var existingID string
	err = s.db.QueryRowContext(ctx,
		`SELECT id FROM visual_memories
		 WHERE server_id = ? AND normalized_label = ? AND sha256 = ? AND forgotten = 0
		 ORDER BY created_at DESC LIMIT 1`,
		opts.ServerID, normalizedLabel, hash,
	).Scan(&existingID)
	if err == nil {
		return SaveResult{ID: existingID, Status: SaveStatusExists}, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return SaveResult{}, fmt.Errorf("check visual duplicate: %w", err)
	}

	id := newID()
	if err := os.MkdirAll(s.mediaDir, 0o755); err != nil {
		return SaveResult{}, fmt.Errorf("create visual media dir: %w", err)
	}
	filePath := filepath.Join(s.mediaDir, id+ext)
	if err := os.WriteFile(filePath, opts.Data, 0o600); err != nil {
		return SaveResult{}, fmt.Errorf("write visual memory file: %w", err)
	}

	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		_ = os.Remove(filePath)
		return SaveResult{}, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if _, err = tx.ExecContext(ctx,
		`INSERT INTO visual_memories
		 (id, label, normalized_label, description, importance, server_id, user_id, channel_id, message_id, content_type, file_path, sha256, size_bytes, created_at, updated_at, forgotten)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		id, label, normalizedLabel, strings.TrimSpace(opts.Description), importance, opts.ServerID, opts.UserID, opts.ChannelID, opts.MessageID,
		strings.ToLower(opts.ContentType), filePath, hash, len(opts.Data), now, now,
	); err != nil {
		_ = os.Remove(filePath)
		return SaveResult{}, fmt.Errorf("insert visual memory: %w", err)
	}
	if err = tx.Commit(); err != nil {
		_ = os.Remove(filePath)
		return SaveResult{}, fmt.Errorf("commit visual memory: %w", err)
	}

	if err := s.pruneVisualLabel(ctx, opts.ServerID, normalizedLabel); err != nil {
		slog.Warn("prune visual memories failed", "error", err, "server_id", opts.ServerID, "label", normalizedLabel)
	}
	return SaveResult{ID: id, Status: SaveStatusSaved}, nil
}

func (s *Store) pruneVisualLabel(ctx context.Context, serverID, normalizedLabel string) error {
	n, err := s.deleteVisuals(ctx,
		`SELECT id, file_path FROM visual_memories
		 WHERE server_id = ? AND normalized_label = ? AND forgotten = 0
		 ORDER BY created_at DESC LIMIT -1 OFFSET ?`,
		serverID, normalizedLabel, maxVisualMemoriesPerLabel,
	)
	if n > 0 {
		s.eraseDeleted(ctx)
	}
	return err
}

// deleteVisuals deletes the visual memories whose id and file_path query
// selects and returns how many it deleted. One that fails does not stop the rest.
func (s *Store) deleteVisuals(ctx context.Context, query string, args ...any) (int, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("query visual memories to delete: %w", err)
	}
	defer rows.Close()

	filePaths := make(map[string]string)
	for rows.Next() {
		var id, filePath string
		if err := rows.Scan(&id, &filePath); err != nil {
			return 0, fmt.Errorf("scan visual memory to delete: %w", err)
		}
		filePaths[id] = filePath
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("read visual memories to delete: %w", err)
	}

	deleted := 0
	var errs []error
	for id, filePath := range filePaths {
		if err := s.deleteVisual(ctx, id, filePath); err != nil {
			errs = append(errs, err)
			continue
		}
		deleted++
	}
	return deleted, errors.Join(errs...)
}

// deleteVisual removes the file first, so that after a failure the row still
// says what is left to delete. The stored path is out of date when the data
// folder was moved since, and may then lead where the bot has no access.
func (s *Store) deleteVisual(ctx context.Context, id, filePath string) error {
	currentPath := filepath.Join(s.mediaDir, filepath.Base(filePath))
	if err := os.Remove(currentPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove visual memory file: %w", err)
	}
	if err := os.Remove(filePath); err != nil && !os.IsNotExist(err) && !os.IsPermission(err) {
		return fmt.Errorf("remove visual memory file at its old path: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM visual_memories WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete visual memory: %w", err)
	}
	return nil
}

// ListVisual returns visual memories, optionally filtered by user and query.
func (s *Store) ListVisual(ctx context.Context, opts VisualListOptions) ([]VisualMemoryRow, int, error) {
	if opts.Limit == 0 {
		opts.Limit = 50
	}

	where := "server_id = ? AND forgotten = 0"
	args := []any{opts.ServerID}
	if opts.UserID != "" {
		where += " AND user_id = ?"
		args = append(args, opts.UserID)
	}
	if opts.Query != "" {
		q := "%" + escapeLIKE(normalizeVisualLabel(opts.Query)) + "%"
		where += ` AND (normalized_label LIKE ? ESCAPE '\' OR unicode_lower(COALESCE(description, '')) LIKE ? ESCAPE '\')`
		args = append(args, q, q)
	}

	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM visual_memories WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count visual memories: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, label, normalized_label, COALESCE(description, ''), importance, server_id, COALESCE(user_id, ''),
		        COALESCE(channel_id, ''), COALESCE(message_id, ''), content_type, file_path, sha256, size_bytes, created_at
		 FROM visual_memories WHERE `+where+` ORDER BY created_at DESC LIMIT ? OFFSET ?`,
		append(args, opts.Limit, opts.Offset)...,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list visual memories: %w", err)
	}
	defer rows.Close()
	out, err := scanVisualRows(rows)
	if err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// RecallVisual returns the visual memories that match query, best match first,
// at most topN of them. A memory matches when it contains the whole query, when
// the query names its label or its user, or when it contains any keyword of the query.
func (s *Store) RecallVisual(ctx context.Context, query, serverID string, topN int) ([]VisualMemoryRow, error) {
	if topN == 0 {
		topN = maxVisualMemoriesPerLabel
	}
	rows, _, err := s.ListVisual(ctx, VisualListOptions{ServerID: serverID, Limit: -1})
	if err != nil {
		return nil, err
	}

	phrase := normalizeVisualLabel(query)
	queryWords := wordList(phrase)
	keywords := keywordTokens(phrase)
	scores := make(map[string]int, len(rows))
	for _, row := range rows {
		description := strings.ToLower(row.Description)
		words := wordList(row.NormalizedLabel + " " + description)
		for _, k := range keywords {
			if strings.Contains(words, " "+k) {
				scores[row.ID]++
			}
		}
		named := slices.ContainsFunc([]string{row.NormalizedLabel, row.UserID}, func(name string) bool {
			return wordList(name) != "" && strings.Contains(queryWords, wordList(name))
		})
		if named || strings.Contains(row.NormalizedLabel, phrase) || strings.Contains(description, phrase) {
			scores[row.ID] += len(keywords) + 1
		}
	}

	rows = slices.DeleteFunc(rows, func(row VisualMemoryRow) bool { return scores[row.ID] == 0 })
	slices.SortStableFunc(rows, func(a, b VisualMemoryRow) int { return scores[b.ID] - scores[a.ID] })
	if topN > 0 && len(rows) > topN {
		rows = rows[:topN]
	}
	return rows, nil
}

// wordList returns the words of text with a space around each, so a whole word
// or a word prefix can be found as a substring. It is empty without words.
func wordList(text string) string {
	words := splitWords(text)
	if len(words) == 0 {
		return ""
	}
	return " " + strings.Join(words, " ") + " "
}

// GetVisual returns one active visual memory by ID.
func (s *Store) GetVisual(ctx context.Context, serverID, id string) (VisualMemoryRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, label, normalized_label, COALESCE(description, ''), importance, server_id, COALESCE(user_id, ''),
		        COALESCE(channel_id, ''), COALESCE(message_id, ''), content_type, file_path, sha256, size_bytes, created_at
		 FROM visual_memories WHERE id = ? AND server_id = ? AND forgotten = 0`,
		id, serverID,
	)
	if err != nil {
		return VisualMemoryRow{}, fmt.Errorf("get visual memory: %w", err)
	}
	defer rows.Close()
	out, err := scanVisualRows(rows)
	if err != nil {
		return VisualMemoryRow{}, err
	}
	if len(out) == 0 {
		return VisualMemoryRow{}, ErrMemoryNotFound
	}
	return out[0], nil
}

// ForgetVisual deletes a visual memory and its stored file.
func (s *Store) ForgetVisual(ctx context.Context, serverID, id string) error {
	row, err := s.GetVisual(ctx, serverID, id)
	if err != nil {
		return err
	}
	if err := s.deleteVisual(ctx, id, row.FilePath); err != nil {
		return err
	}
	s.eraseDeleted(ctx)
	return nil
}

func scanVisualRows(rows *sql.Rows) ([]VisualMemoryRow, error) {
	var out []VisualMemoryRow
	for rows.Next() {
		var row VisualMemoryRow
		if err := rows.Scan(
			&row.ID,
			&row.Label,
			&row.NormalizedLabel,
			&row.Description,
			&row.Importance,
			&row.ServerID,
			&row.UserID,
			&row.ChannelID,
			&row.MessageID,
			&row.ContentType,
			&row.FilePath,
			&row.SHA256,
			&row.SizeBytes,
			&row.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan visual memory: %w", err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
