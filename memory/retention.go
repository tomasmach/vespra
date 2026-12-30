package memory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

const (
	conversationRetention = 30 * 24 * time.Hour
	maxConversations      = 10000
)

var cleanUpInterval = time.Hour

func (s *Store) cleanUpEvery(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.cleanUp(ctx)
		}
	}
}

// cleanUp deletes old conversations and what older versions only marked as
// forgotten, and erases deleted text from the database files. A failed step
// does not stop the others and runs again next time.
func (s *Store) cleanUp(ctx context.Context) {
	if err := s.purgeForgotten(ctx); err != nil {
		slog.Error("delete forgotten memories failed", "error", err)
	}
	if err := s.pruneConversations(ctx); err != nil {
		slog.Error("delete old conversations failed", "error", err)
	}
	if s.needsVacuum.Swap(false) {
		if err := s.vacuum(ctx); err != nil {
			s.needsVacuum.Store(true)
			slog.Error("erase deleted text from the database failed", "error", err)
		}
	}
	if err := s.truncateWAL(ctx); err != nil {
		slog.Warn("empty the write-ahead log failed", "error", err)
	}
}

func (s *Store) purgeForgotten(ctx context.Context) error {
	visuals, visualErr := s.deleteVisuals(ctx, `SELECT id, file_path FROM visual_memories WHERE forgotten = 1`)

	result, err := s.db.ExecContext(ctx, `DELETE FROM memories WHERE forgotten = 1`)
	if err != nil {
		return errors.Join(visualErr, fmt.Errorf("delete forgotten memories: %w", err))
	}
	memories, err := result.RowsAffected()
	if err != nil {
		return errors.Join(visualErr, fmt.Errorf("check rows affected: %w", err))
	}

	if s.fts5Enabled {
		// Older versions could index a memory again when it was forgotten during an update.
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM memories_fts WHERE memory_id NOT IN (SELECT id FROM memories)`,
		); err != nil {
			return errors.Join(visualErr, fmt.Errorf("delete fts of forgotten memories: %w", err))
		}
	}

	if memories > 0 || visuals > 0 {
		s.needsVacuum.Store(true)
		slog.Info("deleted memories forgotten earlier", "memories", memories, "images", visuals)
	}
	return visualErr
}

func (s *Store) pruneConversations(ctx context.Context) error {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM conversations
		 WHERE ts < ? OR id NOT IN (SELECT id FROM conversations ORDER BY id DESC LIMIT ?)`,
		time.Now().UTC().Add(-conversationRetention), maxConversations,
	)
	if err != nil {
		return fmt.Errorf("delete old conversations: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if n > 0 {
		s.needsVacuum.Store(true)
		slog.Info("deleted old conversations", "count", n)
	}
	return nil
}

// eraseDeleted takes just deleted rows out of the write-ahead log. SQLite has
// overwritten them in the database itself, except for rare copies it leaves in a
// page when it moves rows between pages; the next cleanUp removes those.
func (s *Store) eraseDeleted(ctx context.Context) {
	s.needsVacuum.Store(true)
	if err := s.truncateWAL(context.WithoutCancel(ctx)); err != nil {
		slog.Warn("empty the write-ahead log failed, trying again within an hour", "error", err)
	}
}

// vacuum rewrites the database from the rows it still has. The keyword index is
// built again first, because databases of older versions keep deleted words in it.
func (s *Store) vacuum(ctx context.Context) error {
	if s.fts5Enabled {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO memories_fts(memories_fts) VALUES('rebuild')`); err != nil {
			return fmt.Errorf("rebuild fts index: %w", err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		return fmt.Errorf("vacuum: %w", err)
	}
	return nil
}

// truncateWAL moves the write-ahead log into the database and empties it,
// because it keeps earlier versions of changed pages.
func (s *Store) truncateWAL(ctx context.Context) error {
	var busy, logFrames, checkpointed int
	if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	if busy != 0 {
		return errors.New("checkpoint: database is busy")
	}
	return nil
}
