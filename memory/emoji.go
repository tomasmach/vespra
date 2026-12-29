package memory

import (
	"context"
	"fmt"
	"time"
)

// EmojiMeaning is what the bot knows about one custom emoji of a server.
type EmojiMeaning struct {
	ID      string
	Name    string
	Meaning string // "" while unknown
	Uses    int    // recent uses by people that have some text with them, 0 while the meaning comes from the picture alone
	DueAt   time.Time
}

// EmojiMeanings returns the stored emoji of a server by emoji ID.
func (s *Store) EmojiMeanings(ctx context.Context, serverID string) (map[string]EmojiMeaning, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT emoji_id, name, meaning, uses, due_at FROM emoji_meanings WHERE server_id = ?`, serverID)
	if err != nil {
		return nil, fmt.Errorf("query emoji meanings: %w", err)
	}
	defer rows.Close()
	emojis := make(map[string]EmojiMeaning)
	for rows.Next() {
		var e EmojiMeaning
		if err := rows.Scan(&e.ID, &e.Name, &e.Meaning, &e.Uses, &e.DueAt); err != nil {
			return nil, fmt.Errorf("scan emoji meaning: %w", err)
		}
		emojis[e.ID] = e
	}
	return emojis, rows.Err()
}

// SaveEmojiMeanings adds or replaces the given emoji of a server.
func (s *Store) SaveEmojiMeanings(ctx context.Context, serverID string, emojis []EmojiMeaning) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	for _, e := range emojis {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO emoji_meanings (server_id, emoji_id, name, meaning, uses, due_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			serverID, e.ID, e.Name, e.Meaning, e.Uses, e.DueAt.UTC(),
		); err != nil {
			return fmt.Errorf("save emoji meaning: %w", err)
		}
	}
	return tx.Commit()
}
