// Package memory provides SQLite-backed persistent memory storage with hybrid search.
package memory

import (
	"context"
	crand "crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mattn/go-sqlite3"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
)

// ErrMemoryNotFound is returned when a memory operation targets an ID that does
// not exist or belongs to a different server.
var ErrMemoryNotFound = errors.New("memory not found")

const migrationSQL = `
CREATE TABLE IF NOT EXISTS memories (
    id          TEXT PRIMARY KEY,
    content     TEXT NOT NULL,
    importance  REAL DEFAULT 0.5,
    server_id   TEXT NOT NULL,
    user_id     TEXT,
    channel_id  TEXT,
    created_at  DATETIME NOT NULL,
    updated_at  DATETIME NOT NULL,
    forgotten   INTEGER DEFAULT 0
);

CREATE TABLE IF NOT EXISTS embeddings (
    memory_id   TEXT PRIMARY KEY REFERENCES memories(id) ON DELETE CASCADE,
    vector      BLOB NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_memories_server ON memories(server_id);
CREATE INDEX IF NOT EXISTS idx_memories_user   ON memories(server_id, user_id);

CREATE TABLE IF NOT EXISTS visual_memories (
    id               TEXT PRIMARY KEY,
    label            TEXT NOT NULL,
    normalized_label TEXT NOT NULL,
    description      TEXT,
    importance       REAL DEFAULT 0.5,
    server_id        TEXT NOT NULL,
    user_id          TEXT,
    channel_id       TEXT,
    message_id       TEXT,
    content_type     TEXT NOT NULL,
    file_path        TEXT NOT NULL,
    sha256           TEXT NOT NULL,
    size_bytes       INTEGER NOT NULL,
    created_at       DATETIME NOT NULL,
    updated_at       DATETIME NOT NULL,
    forgotten        INTEGER DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_visual_memories_server ON visual_memories(server_id);
CREATE INDEX IF NOT EXISTS idx_visual_memories_label ON visual_memories(server_id, normalized_label);
CREATE INDEX IF NOT EXISTS idx_visual_memories_hash ON visual_memories(server_id, normalized_label, sha256);

CREATE TABLE IF NOT EXISTS conversations (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    channel_id TEXT NOT NULL,
    user_msg   TEXT NOT NULL,
    tool_calls TEXT,  -- JSON array [{name, result}]
    response   TEXT NOT NULL,
    ts         DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_conv_channel ON conversations(channel_id);

CREATE TABLE IF NOT EXISTS emoji_meanings (
    server_id TEXT NOT NULL,
    emoji_id  TEXT NOT NULL,
    name      TEXT NOT NULL,
    meaning   TEXT NOT NULL,
    uses      INTEGER NOT NULL,
    due_at    DATETIME NOT NULL,
    PRIMARY KEY (server_id, emoji_id)
);
`

// driverName is SQLite with a unicode_lower function, because SQLite's own
// lower and LIKE fold the case of ASCII letters only.
const driverName = "sqlite3_unicode"

func init() {
	sql.Register(driverName, &sqlite3.SQLiteDriver{
		ConnectHook: func(conn *sqlite3.SQLiteConn) error {
			return conn.RegisterFunc("unicode_lower", strings.ToLower, true)
		},
	})
}

type Store struct {
	db          *sql.DB
	llm         *llm.Client
	mediaDir    string
	fts5Enabled bool // true when the SQLite build includes FTS5 support
	needsVacuum atomic.Bool
	stopCleanUp context.CancelFunc // for testing
}

func New(cfg *config.MemoryConfig, llmClient *llm.Client) (*Store, error) {
	path := config.ExpandPath(cfg.DBPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	dsn := path + "?_foreign_keys=on&_journal_mode=WAL&_secure_delete=on"
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if _, err := db.ExecContext(context.Background(), migrationSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("run migration: %w", err)
	}

	// Attempt to create the FTS5 virtual table. FTS5 requires the SQLite binary
	// to be compiled with SQLITE_ENABLE_FTS5 (via -tags sqlite_fts5 at build time).
	// If FTS5 is not available, we fall back to LIKE-based keyword search transparently.
	fts5Enabled := true
	if _, err := db.ExecContext(context.Background(),
		`CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(memory_id UNINDEXED, content)`,
	); err != nil {
		slog.Warn("FTS5 not available, falling back to LIKE keyword search (rebuild with -tags sqlite_fts5 for better search)", "error", err)
		fts5Enabled = false
	}
	if fts5Enabled {
		// Without this FTS5 only marks deleted text as deleted and keeps its words in the index.
		if _, err := db.ExecContext(context.Background(),
			`INSERT INTO memories_fts(memories_fts, rank) VALUES('secure-delete', 1)`,
		); err != nil {
			db.Close()
			return nil, fmt.Errorf("enable fts secure delete: %w", err)
		}
	}

	s := &Store{
		db:          db,
		llm:         llmClient,
		mediaDir:    filepath.Join(filepath.Dir(path), "media", "visual"),
		fts5Enabled: fts5Enabled,
	}

	if fts5Enabled {
		// Backfill FTS index for existing memories that predate FTS5 migration.
		var missing int
		if err := db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM memories WHERE forgotten = 0 AND id NOT IN (SELECT memory_id FROM memories_fts)`,
		).Scan(&missing); err != nil {
			db.Close()
			return nil, fmt.Errorf("count missing fts entries: %w", err)
		}
		if missing > 0 {
			if _, err := db.ExecContext(context.Background(),
				`INSERT INTO memories_fts(memory_id, content)
				 SELECT id, content FROM memories WHERE forgotten = 0 AND id NOT IN (SELECT memory_id FROM memories_fts)`,
			); err != nil {
				db.Close()
				return nil, fmt.Errorf("backfill fts index: %w", err)
			}
		}
	}

	// An older version or a crash may have left deleted text in the file.
	s.needsVacuum.Store(true)
	cleanUpCtx, stop := context.WithCancel(context.Background())
	s.stopCleanUp = stop
	s.cleanUp(cleanUpCtx)
	go s.cleanUpEvery(cleanUpCtx, cleanUpInterval)

	return s, nil
}

func newID() string {
	b := make([]byte, 16)
	crand.Read(b) // never returns an error
	return hex.EncodeToString(b)
}

// countMissingWords returns how many different words of text are not in other.
func countMissingWords(text, other string) int {
	present := make(map[string]bool)
	for _, word := range splitWords(strings.ToLower(other)) {
		present[word] = true
	}
	missing := 0
	for _, word := range splitWords(strings.ToLower(text)) {
		if !present[word] {
			present[word] = true
			missing++
		}
	}
	return missing
}

// Save stores a memory unless a similar one about the same person already has
// all its words. A text that adds at least as many words as it leaves out is a
// correction or more detail and replaces the most similar one, never another
// that may hold a different fact. One that leaves out more can be a correction or
// just vaguer, so both stay. Both stay also when they name no person, because
// they can be about different people.
func (s *Store) Save(ctx context.Context, content, serverID, userID, channelID string, importance float64, dedupThreshold float64) (SaveResult, error) {
	vec, embedErr := s.llm.Embed(ctx, content)
	if embedErr != nil {
		slog.Warn("embed failed, skipping embedding", "error", embedErr)
	}

	// Dedup check: find an existing similar memory about the same user, or about
	// no user when this one names none.
	if embedErr == nil && dedupThreshold > 0 {
		matches, err := s.similar(ctx, serverID, vec, dedupThreshold)
		if err != nil {
			slog.Warn("dedup check failed, saving as new", "error", err)
		}
		const tagMarks = "<@!>" // models store a user as 123 or as the tag <@123>
		bareUserID := strings.Trim(userID, tagMarks)
		mostSimilar := true
		for _, match := range matches {
			var existingContent string
			err := s.db.QueryRowContext(ctx,
				`SELECT content FROM memories WHERE id = ? AND server_id = ? AND forgotten = 0
				 AND TRIM(COALESCE(user_id, ''), ?) = ?`,
				match.id, serverID, tagMarks, bareUserID,
			).Scan(&existingContent)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				slog.Warn("dedup fetch failed, saving as new", "error", err)
				break
			}
			added := countMissingWords(content, existingContent)
			if added == 0 {
				return SaveResult{ID: match.id, Status: SaveStatusExists, Content: existingContent}, nil
			}
			replaces := mostSimilar && bareUserID != "" && added >= countMissingWords(existingContent, content)
			mostSimilar = false
			if !replaces {
				continue
			}
			if err := s.update(ctx, match.id, serverID, content, &importance, vec); err != nil {
				return SaveResult{}, fmt.Errorf("dedup update: %w", err)
			}
			return SaveResult{ID: match.id, Status: SaveStatusUpdated, Content: content}, nil
		}
	}

	id := newID()
	now := time.Now().UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SaveResult{}, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if _, err = tx.ExecContext(ctx,
		`INSERT INTO memories (id, content, importance, server_id, user_id, channel_id, created_at, updated_at, forgotten)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		id, content, importance, serverID, userID, channelID, now, now,
	); err != nil {
		return SaveResult{}, fmt.Errorf("insert memory: %w", err)
	}

	if embedErr == nil {
		if _, err = tx.ExecContext(ctx,
			`INSERT INTO embeddings (memory_id, vector) VALUES (?, ?)`,
			id, llm.VectorToBlob(vec),
		); err != nil {
			return SaveResult{}, fmt.Errorf("insert embedding: %w", err)
		}
	}

	if s.fts5Enabled {
		if _, err = tx.ExecContext(ctx,
			`INSERT INTO memories_fts(memory_id, content) VALUES (?, ?)`,
			id, content,
		); err != nil {
			return SaveResult{}, fmt.Errorf("insert fts: %w", err)
		}
	}

	if err = tx.Commit(); err != nil {
		return SaveResult{}, fmt.Errorf("commit transaction: %w", err)
	}
	return SaveResult{ID: id, Status: SaveStatusSaved, Content: content}, nil
}

// update replaces a memory's content, embedding, and FTS entry, and its importance unless nil.
func (s *Store) update(ctx context.Context, id, serverID, content string, importance *float64, vec []float32) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	result, err := tx.ExecContext(ctx,
		`UPDATE memories SET content = ?, importance = COALESCE(?, importance), updated_at = ? WHERE id = ? AND server_id = ? AND forgotten = 0`,
		content, importance, time.Now().UTC(), id, serverID,
	)
	if err != nil {
		return fmt.Errorf("update memory: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if n == 0 {
		return ErrMemoryNotFound
	}

	if _, err = tx.ExecContext(ctx,
		`INSERT INTO embeddings (memory_id, vector) VALUES (?, ?)
		 ON CONFLICT(memory_id) DO UPDATE SET vector = excluded.vector`,
		id, llm.VectorToBlob(vec),
	); err != nil {
		return fmt.Errorf("upsert embedding: %w", err)
	}

	if s.fts5Enabled {
		if _, err = tx.ExecContext(ctx,
			`DELETE FROM memories_fts WHERE memory_id = ?`, id,
		); err != nil {
			return fmt.Errorf("delete old fts: %w", err)
		}
		if _, err = tx.ExecContext(ctx,
			`INSERT INTO memories_fts(memory_id, content) VALUES (?, ?)`, id, content,
		); err != nil {
			return fmt.Errorf("insert new fts: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	s.needsVacuum.Store(true)
	return nil
}

// Forget deletes a memory with its embedding and FTS entry.
func (s *Store) Forget(ctx context.Context, serverID, memoryID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// The embedding goes with the memory (ON DELETE CASCADE).
	result, err := tx.ExecContext(ctx,
		`DELETE FROM memories WHERE id = ? AND server_id = ?`, memoryID, serverID,
	)
	if err != nil {
		return fmt.Errorf("delete memory: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if n == 0 {
		return ErrMemoryNotFound
	}

	if s.fts5Enabled {
		if _, err = tx.ExecContext(ctx,
			`DELETE FROM memories_fts WHERE memory_id = ?`, memoryID,
		); err != nil {
			return fmt.Errorf("delete fts: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	s.eraseDeleted(ctx)
	return nil
}

type ListOptions struct {
	ServerID string
	UserID   string
	Limit    int
	Offset   int
	Query    string
}

func (s *Store) List(ctx context.Context, opts ListOptions) ([]MemoryRow, int, error) {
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
		where += ` AND unicode_lower(content) LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLIKE(strings.ToLower(opts.Query))+"%")
	}

	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM memories WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count memories: %w", err)
	}

	rows, err := s.db.QueryContext(ctx,
		"SELECT id, content, importance, server_id, COALESCE(user_id, ''), COALESCE(channel_id, ''), created_at FROM memories WHERE "+where+" ORDER BY created_at DESC LIMIT ? OFFSET ?",
		append(args, opts.Limit, opts.Offset)...,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list memories: %w", err)
	}
	out, err := scanMemories(rows)
	return out, total, err
}

func (s *Store) UpdateContent(ctx context.Context, id, serverID, content string) error {
	vec, err := s.llm.Embed(ctx, content)
	if err != nil {
		return fmt.Errorf("embed content: %w", err)
	}
	return s.update(ctx, id, serverID, content, nil, vec)
}

// ConversationRow holds a single persisted conversation turn returned by ListConversations.
type ConversationRow struct {
	ID        int64     `json:"id"`
	ChannelID string    `json:"channel_id"`
	UserMsg   string    `json:"user_msg"`
	ToolCalls string    `json:"tool_calls,omitempty"`
	Response  string    `json:"response"`
	CreatedAt time.Time `json:"ts"`
}

// LogConversation inserts a single conversation turn into the conversations table.
// toolCallsJSON may be empty if the LLM produced no tool calls.
// cleanUp deletes old turns later.
func (s *Store) LogConversation(ctx context.Context, channelID, userMsg, toolCallsJSON, response string) error {
	var tc any
	if toolCallsJSON != "" {
		tc = toolCallsJSON
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO conversations (channel_id, user_msg, tool_calls, response, ts) VALUES (?, ?, ?, ?, ?)`,
		channelID, userMsg, tc, response, time.Now().UTC(),
	)
	if err != nil {
		return fmt.Errorf("insert conversation: %w", err)
	}
	return nil
}

// ListConversations returns conversation rows, optionally filtered by channelID.
// Pass an empty channelID to list across all channels. Returns the total row count
// (before pagination) alongside the page of results.
func (s *Store) ListConversations(ctx context.Context, channelID string, limit, offset int) ([]ConversationRow, int, error) {
	var (
		where string
		args  []any
	)
	if channelID != "" {
		where = "WHERE channel_id = ?"
		args = []any{channelID}
	}

	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM conversations "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count conversations: %w", err)
	}

	rows, err := s.db.QueryContext(ctx,
		"SELECT id, channel_id, user_msg, COALESCE(tool_calls, ''), response, ts FROM conversations "+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(args, limit, offset)...,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list conversations: %w", err)
	}
	defer rows.Close()

	var out []ConversationRow
	for rows.Next() {
		var row ConversationRow
		if err := rows.Scan(&row.ID, &row.ChannelID, &row.UserMsg, &row.ToolCalls, &row.Response, &row.CreatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan conversation: %w", err)
		}
		out = append(out, row)
	}
	return out, total, rows.Err()
}

// escapeLIKE escapes SQL LIKE special characters (%, _, \) for literal matching.
func escapeLIKE(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func (s *Store) allEmbeddings(ctx context.Context, serverID string) (map[string][]float32, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT e.memory_id, e.vector FROM embeddings e
		 JOIN memories m ON m.id = e.memory_id
		 WHERE m.server_id = ? AND m.forgotten = 0`,
		serverID,
	)
	if err != nil {
		return nil, fmt.Errorf("query embeddings: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]float32)
	for rows.Next() {
		var memID string
		var blob []byte
		if err := rows.Scan(&memID, &blob); err != nil {
			return nil, fmt.Errorf("scan embedding: %w", err)
		}
		result[memID] = llm.BlobToVector(blob)
	}
	return result, rows.Err()
}
