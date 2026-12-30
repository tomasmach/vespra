package memory

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
)

// openStore opens the database at path like the bot does. Every text gets its
// own embedding.
func openStore(t *testing.T, path string) *Store {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input string `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": testVector(body.Input)}}})
	}))
	t.Cleanup(srv.Close)
	client := llm.New(config.NewStoreFromConfig(&config.Config{
		LLM: config.LLMConfig{ExplabsKey: "test", EmbeddingModel: "test", BaseURL: srv.URL, RequestTimeoutSeconds: 5},
	}))
	store, err := New(&config.MemoryConfig{DBPath: path}, client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		store.stopCleanUp()
		store.db.Close()
	})
	return store
}

func testVector(text string) []float32 {
	vec := make([]float32, 64)
	for i, b := range []byte(text) {
		vec[i%len(vec)] += float32(b) + 0.123
	}
	return vec
}

// openRaw opens the database without the Store, so nothing filters its rows.
func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func checkCount(t *testing.T, db *sql.DB, want int, query string, args ...any) {
	t.Helper()
	var got int
	if err := db.QueryRow(query, args...).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got != want {
		t.Errorf("%s %v = %d, want %d", query, args, got, want)
	}
}

// checkErased looks for each text in the bytes of the SQLite files.
func checkErased(t *testing.T, path string, texts ...string) {
	t.Helper()
	for _, file := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range texts {
			if bytes.Contains(data, []byte(text)) {
				t.Errorf("%s still contains %.40q", filepath.Base(file), text)
			}
		}
	}
}

func TestForgetErasesMemoryFromDatabaseFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	store := openStore(t, path)
	ctx := context.Background()
	kept, err := store.Save(ctx, "Anna plays the violin", "srv1", "1", "", 0.5, 0)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := store.Save(ctx, "Petr hides a zirconium ring", "srv1", "2", "", 0.5, 0)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Forget(ctx, "srv1", secret.ID); err != nil {
		t.Fatal(err)
	}

	checkErased(t, path, "zirconium", secret.ID, string(llm.VectorToBlob(testVector("Petr hides a zirconium ring"))))
	raw := openRaw(t, path)
	for id, want := range map[string]int{secret.ID: 0, kept.ID: 1} {
		checkCount(t, raw, want, `SELECT COUNT(*) FROM memories WHERE id = ?`, id)
		checkCount(t, raw, want, `SELECT COUNT(*) FROM embeddings WHERE memory_id = ?`, id)
		if store.fts5Enabled {
			checkCount(t, raw, want, `SELECT COUNT(*) FROM memories_fts WHERE memory_id = ?`, id)
		}
	}
}

func TestForgottenAndPrunedImagesAreErased(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	store := openStore(t, path)
	ctx := context.Background()
	var ids []string
	for i := range maxVisualMemoriesPerLabel + 1 {
		result, err := store.SaveVisual(ctx, VisualSaveOptions{
			Label: "Alice", Description: fmt.Sprintf("portrait%d", i), ServerID: "srv1", UserID: fmt.Sprintf("99900%d", i),
			ContentType: "image/png", Data: []byte{byte(i)},
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, result.ID)
	}
	if err := store.ForgetVisual(ctx, "srv1", ids[1]); err != nil {
		t.Fatal(err)
	}

	checkErased(t, path, ids[0], "portrait0", "999000", ids[1], "portrait1", "999001")
	checkCount(t, openRaw(t, path), maxVisualMemoriesPerLabel-1, `SELECT COUNT(*) FROM visual_memories`)
	files, err := os.ReadDir(store.mediaDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != maxVisualMemoriesPerLabel-1 {
		t.Errorf("%d image files left, want %d", len(files), maxVisualMemoriesPerLabel-1)
	}
}

func TestNewErasesWhatOlderVersionsOnlyMarkedAsForgotten(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "memory.db")
	mediaDir := filepath.Join(dir, "media", "visual")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// What versions before this change wrote, without secure_delete.
	old := openRaw(t, path+"?_foreign_keys=on&_journal_mode=WAL")
	mustExec(t, old, migrationSQL)
	_, ftsErr := old.Exec(`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, content)`)
	const count = 200
	for i := range count {
		id, content := fmt.Sprintf("memory%03d", i), fmt.Sprintf("kept%03d fact", i)
		if i%2 == 0 {
			content = fmt.Sprintf("secret%03d fact", i)
		}
		mustExec(t, old, `INSERT INTO memories (id, content, server_id, created_at, updated_at) VALUES (?, ?, 'srv1', ?, ?)`, id, content, time.Now(), time.Now())
		mustExec(t, old, `INSERT INTO embeddings (memory_id, vector) VALUES (?, ?)`, id, llm.VectorToBlob(testVector(content)))
		if ftsErr == nil {
			mustExec(t, old, `INSERT INTO memories_fts (memory_id, content) VALUES (?, ?)`, id, content)
		}
		if i%2 == 0 {
			mustExec(t, old, `UPDATE memories SET forgotten = 1 WHERE id = ?`, id)
			if ftsErr == nil && i > 0 { // an update at the same time could index a forgotten memory again
				mustExec(t, old, `DELETE FROM memories_fts WHERE memory_id = ?`, id)
			}
		}
	}
	for id, forgotten := range map[string]int{"secretimage": 1, "keptimage": 0} {
		if err := os.WriteFile(filepath.Join(mediaDir, id+".png"), []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		// The data folder was moved since, so the file is no longer at the stored path.
		mustExec(t, old, `INSERT INTO visual_memories
			(id, label, normalized_label, server_id, content_type, file_path, sha256, size_bytes, created_at, updated_at, forgotten)
			VALUES (?, ?, ?, 'srv1', 'image/png', ?, ?, 1, ?, ?, ?)`,
			id, id, id, "/moved/media/visual/"+id+".png", id, time.Now(), time.Now(), forgotten)
	}
	old.Close()

	store := openStore(t, path)

	checkErased(t, path, "secret", string(llm.VectorToBlob(testVector("secret000 fact"))))
	raw := openRaw(t, path)
	checkCount(t, raw, count/2, `SELECT COUNT(*) FROM memories`)
	checkCount(t, raw, count/2, `SELECT COUNT(*) FROM memories WHERE content LIKE 'kept%'`)
	checkCount(t, raw, count/2, `SELECT COUNT(*) FROM embeddings`)
	checkCount(t, raw, 1, `SELECT COUNT(*) FROM visual_memories`)
	rows, err := store.Recall(context.Background(), "kept001", "srv1", 1, 0)
	if err != nil || len(rows) != 1 || rows[0].ID != "memory001" {
		t.Errorf("Recall() after the upgrade = %+v, %v", rows, err)
	}
	if _, err := os.Stat(filepath.Join(mediaDir, "secretimage.png")); !os.IsNotExist(err) {
		t.Errorf("forgotten image file is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mediaDir, "keptimage.png")); err != nil {
		t.Errorf("kept image file: %v", err)
	}
}

func TestOldConversationsAreErasedWithoutNewWrites(t *testing.T) {
	previous := cleanUpInterval
	cleanUpInterval = 50 * time.Millisecond
	t.Cleanup(func() { cleanUpInterval = previous })
	path := filepath.Join(t.TempDir(), "memory.db")
	store := openStore(t, path)
	ctx := context.Background()
	raw := openRaw(t, path)
	for text, age := range map[string]time.Duration{"expired": conversationRetention + time.Minute, "recent": conversationRetention - time.Hour} {
		if err := store.LogConversation(ctx, "chan1", text+"-question", `[{"name":"`+text+`-tool"}]`, text+"-answer"); err != nil {
			t.Fatal(err)
		}
		mustExec(t, raw, `UPDATE conversations SET ts = ? WHERE user_msg = ?`, time.Now().UTC().Add(-age), text+"-question")
	}

	deadline := time.Now().Add(10 * time.Second)
	for left := 2; left > 1; time.Sleep(20 * time.Millisecond) {
		if err := raw.QueryRow(`SELECT COUNT(*) FROM conversations`).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the old conversation was not deleted")
		}
	}
	checkCount(t, raw, 1, `SELECT COUNT(*) FROM conversations WHERE user_msg = 'recent-question'`)

	store.stopCleanUp()
	store.cleanUp(ctx)
	checkErased(t, path, "expired")
}

func TestCleanUpKeepsNewest10000Conversations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	store := openStore(t, path)
	raw := openRaw(t, path)
	mustExec(t, raw, `
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 10003)
		INSERT INTO conversations (channel_id, user_msg, response, ts) SELECT 'chan1', 'msg' || i, 'resp', ? FROM n`, time.Now().UTC())

	store.cleanUp(context.Background())

	checkCount(t, raw, 10000, `SELECT COUNT(*) FROM conversations`)
	checkCount(t, raw, 0, `SELECT COUNT(*) FROM conversations WHERE user_msg IN ('msg1', 'msg2', 'msg3')`)
}
