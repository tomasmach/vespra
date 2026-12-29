package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
)

// fakeEmbeddingServer returns a test server that responds to embedding requests
// with a fixed-dimension vector.
func fakeEmbeddingServer(t *testing.T, dim int) *httptest.Server {
	t.Helper()
	vec := make([]float64, dim)
	for i := range vec {
		vec[i] = float64(i) / float64(dim+1)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"embedding": vec},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestStore(t *testing.T, embSrv *httptest.Server) *Store {
	t.Helper()
	cfg := &config.Config{
		LLM: config.LLMConfig{
			ExplabsKey:            "test",
			EmbeddingModel:        "test-embed",
			RequestTimeoutSeconds: 5,
		},
		Memory: config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")},
	}
	if embSrv != nil {
		cfg.LLM.BaseURL = embSrv.URL
	}
	cfgStore := config.NewStoreFromConfig(cfg)
	llmClient := llm.New(cfgStore)

	store, err := New(&cfg.Memory, llmClient)
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}
	t.Cleanup(func() { store.db.Close() })
	return store
}

func TestSaveAndRecall(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	result, err := store.Save(ctx, "the cat sat on the mat", "srv1", "user1", "chan1", 0.5, 0)
	if err != nil {
		t.Fatalf("Save() error: %v", err)
	}
	if result.ID == "" {
		t.Fatal("Save() returned empty ID")
	}

	results, err := store.Recall(ctx, "cat mat", "srv1", 5, 0)
	if err != nil {
		t.Fatalf("Recall() error: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("Recall() returned no results")
	}

	found := false
	for _, r := range results {
		if r.ID == result.ID {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("saved memory %q not found in recall results: %v", result.ID, results)
	}
}

func TestForgetHidesFromRecall(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	result, err := store.Save(ctx, "secret memory", "srv1", "user1", "chan1", 0.5, 0)
	if err != nil {
		t.Fatalf("Save() error: %v", err)
	}

	if err := store.Forget(ctx, "srv1", result.ID); err != nil {
		t.Fatalf("Forget() error: %v", err)
	}

	results, err := store.Recall(ctx, "secret memory", "srv1", 5, 0)
	if err != nil {
		t.Fatalf("Recall() error: %v", err)
	}
	for _, r := range results {
		if r.ID == result.ID {
			t.Errorf("forgotten memory %q still appears in recall results", result.ID)
		}
	}
}

func TestSaveWithEmbeddingFailure(t *testing.T) {
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(failSrv.Close)

	store := newTestStore(t, failSrv)
	ctx := context.Background()

	result, err := store.Save(ctx, "keyword-only memory", "srv1", "user1", "chan1", 0.5, 0)
	if err != nil {
		t.Fatalf("Save() should succeed even when embedding fails, got error: %v", err)
	}
	if result.ID == "" {
		t.Fatal("Save() returned empty ID")
	}
}

func TestListLIKEEscaping(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	result, err := store.Save(ctx, "100% done with task_1", "srv1", "user1", "chan1", 0.5, 0)
	if err != nil {
		t.Fatalf("Save() error: %v", err)
	}

	if _, err := store.Save(ctx, "100 tasks done", "srv1", "user1", "chan1", 0.5, 0); err != nil {
		t.Fatalf("Save() error: %v", err)
	}

	rows, total, err := store.List(ctx, ListOptions{
		ServerID: "srv1",
		Query:    "100% done",
		Limit:    10,
	})
	if err != nil {
		t.Fatalf("List() error: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("expected only the memory containing a literal %%, got %d", total)
	}
	if rows[0].ID != result.ID {
		t.Errorf("expected memory %q, got %q", result.ID, rows[0].ID)
	}
}

func TestForgetWrongServerReturnsErrMemoryNotFound(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	result, err := store.Save(ctx, "cross-server memory", "srv1", "user1", "chan1", 0.5, 0)
	if err != nil {
		t.Fatalf("Save() error: %v", err)
	}

	// Attempt to forget using a different server_id.
	err = store.Forget(ctx, "srv2", result.ID)
	if !errors.Is(err, ErrMemoryNotFound) {
		t.Errorf("Forget() with wrong server_id should return ErrMemoryNotFound, got: %v", err)
	}
}

func TestUpdateContentRefreshesEmbedding(t *testing.T) {
	var embedCalls atomic.Int32
	embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"embedding":[%d,1]}]}`, embedCalls.Add(1))
	}))
	t.Cleanup(embSrv.Close)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	result, err := store.Save(ctx, "original content", "srv1", "user1", "chan1", 0.5, 0)
	if err != nil {
		t.Fatalf("Save() error: %v", err)
	}

	// Verify an embedding row exists after Save.
	var beforeBlob []byte
	if err := store.db.QueryRowContext(ctx,
		`SELECT vector FROM embeddings WHERE memory_id = ?`, result.ID,
	).Scan(&beforeBlob); err != nil {
		t.Fatalf("embedding not found after Save: %v", err)
	}

	if err := store.UpdateContent(ctx, result.ID, "srv1", "updated content"); err != nil {
		t.Fatalf("UpdateContent() error: %v", err)
	}

	var afterBlob []byte
	if err := store.db.QueryRowContext(ctx,
		`SELECT vector FROM embeddings WHERE memory_id = ?`, result.ID,
	).Scan(&afterBlob); err != nil {
		t.Fatalf("embedding not found after UpdateContent: %v", err)
	}
	if bytes.Equal(beforeBlob, afterBlob) {
		t.Error("embedding was not refreshed for the updated content")
	}

	// The content column should reflect the new value.
	var content string
	if err := store.db.QueryRowContext(ctx,
		`SELECT content FROM memories WHERE id = ?`, result.ID,
	).Scan(&content); err != nil {
		t.Fatalf("memory not found after UpdateContent: %v", err)
	}
	if content != "updated content" {
		t.Errorf("content not updated: got %q", content)
	}
}

func TestRecallDoesNotLeakCrossServer(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	_, err := store.Save(ctx, "srv1 private data", "srv1", "user1", "chan1", 0.5, 0)
	if err != nil {
		t.Fatalf("Save() error: %v", err)
	}

	results, err := store.Recall(ctx, "srv1 private data", "srv2", 10, 0)
	if err != nil {
		t.Fatalf("Recall() error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("cross-server leak: Recall for srv2 returned %d results from srv1", len(results))
	}
}

func TestListUnderscoreEscaping(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	// Save two memories: one matching, one that would match with unescaped _
	r1, err := store.Save(ctx, "task_done", "srv1", "u", "c", 0.5, 0)
	if err != nil {
		t.Fatalf("Save() error: %v", err)
	}
	r2, err := store.Save(ctx, "taskXdone", "srv1", "u", "c", 0.5, 0)
	if err != nil {
		t.Fatalf("Save() error: %v", err)
	}

	// Search for literal "task_done"; "taskXdone" should NOT appear
	rows, _, err := store.List(ctx, ListOptions{ServerID: "srv1", Query: "task_done", Limit: 10})
	if err != nil {
		t.Fatalf("List() error: %v", err)
	}
	foundID1 := false
	for _, r := range rows {
		if r.ID == r2.ID {
			t.Error("underscore was not escaped: 'taskXdone' matched 'task_done' query")
		}
		if r.ID == r1.ID {
			foundID1 = true
		}
	}
	if !foundID1 {
		t.Errorf("expected memory %q ('task_done') to appear in results, but it did not", r1.ID)
	}
}

func TestListIgnoresCaseOfAccentedLetters(t *testing.T) {
	store := newTestStore(t, fakeEmbeddingServer(t, 4))
	ctx := context.Background()

	if _, err := store.Save(ctx, "Šimon miluje svíčkovou", "srv1", "user1", "", 0.5, 0); err != nil {
		t.Fatalf("Save() error: %v", err)
	}
	if _, err := store.SaveVisual(ctx, VisualSaveOptions{
		Label: "Bob", Description: "Šimonův bratr", ServerID: "srv1", ContentType: "image/png", Data: []byte("image"),
	}); err != nil {
		t.Fatalf("SaveVisual() error: %v", err)
	}

	for _, query := range []string{"Šimon", "šimon", "ŠIMON"} {
		if _, total, err := store.List(ctx, ListOptions{ServerID: "srv1", Query: query}); err != nil || total != 1 {
			t.Errorf("List(%q) found %d memories, err %v, want 1", query, total, err)
		}
		if _, total, err := store.ListVisual(ctx, VisualListOptions{ServerID: "srv1", Query: query}); err != nil || total != 1 {
			t.Errorf("ListVisual(%q) found %d memories, err %v, want 1", query, total, err)
		}
	}
}

func TestSaveDedupSkipsIdentical(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	r1, err := store.Save(ctx, "Tomas likes coffee", "srv1", "user1", "", 0.5, 0.85)
	if err != nil {
		t.Fatalf("first Save() error: %v", err)
	}
	if r1.Status != "saved" {
		t.Fatalf("expected status 'saved', got %q", r1.Status)
	}

	r2, err := store.Save(ctx, "Tomas likes coffee", "srv1", "user1", "", 0.5, 0.85)
	if err != nil {
		t.Fatalf("second Save() error: %v", err)
	}
	if r2.Status != "exists" {
		t.Errorf("expected status 'exists', got %q", r2.Status)
	}
	if r2.ID != r1.ID {
		t.Errorf("expected existing ID %q, got %q", r1.ID, r2.ID)
	}
}

func TestSaveDedupUpdatesLongerContent(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	r1, err := store.Save(ctx, "Tomas likes coffee", "srv1", "user1", "", 0.5, 0.85)
	if err != nil {
		t.Fatalf("first Save() error: %v", err)
	}

	r2, err := store.Save(ctx, "Tomas likes dark roast coffee, especially Ethiopian", "srv1", "user1", "", 0.7, 0.85)
	if err != nil {
		t.Fatalf("second Save() error: %v", err)
	}
	if r2.Status != "updated" {
		t.Errorf("expected status 'updated', got %q", r2.Status)
	}
	if r2.ID != r1.ID {
		t.Errorf("expected same ID %q, got %q", r1.ID, r2.ID)
	}

	var content string
	if err := store.db.QueryRowContext(ctx, `SELECT content FROM memories WHERE id = ?`, r1.ID).Scan(&content); err != nil {
		t.Fatalf("fetch updated content: %v", err)
	}
	if content != "Tomas likes dark roast coffee, especially Ethiopian" {
		t.Errorf("content not updated: got %q", content)
	}
}

func TestSaveDedupKeepsFactsAboutDifferentUsersApart(t *testing.T) {
	store := newTestStore(t, fakeEmbeddingServer(t, 4))
	ctx := context.Background()

	save := func(content, userID string) SaveResult {
		t.Helper()
		result, err := store.Save(ctx, content, "srv1", userID, "", 0.5, 0.85)
		if err != nil {
			t.Fatalf("Save(%q) error: %v", content, err)
		}
		return result
	}
	petr := save("Petr likes coffee", "petr")
	if pavel := save("Pavel likes coffee", "pavel"); pavel.Status != SaveStatusSaved || pavel.ID == petr.ID {
		t.Fatalf("fact about another user was not saved on its own: %+v", pavel)
	}
	for _, userID := range []string{"petr", "<@petr>", "<@!petr>"} {
		if again := save("Petr likes coffee", userID); again.Status != SaveStatusExists || again.ID != petr.ID {
			t.Errorf("user ID %q: expected Petr's own memory to be found, got %+v", userID, again)
		}
	}

	rows, err := store.RecallByUser(ctx, "srv1", "petr", 5)
	if err != nil {
		t.Fatalf("RecallByUser() error: %v", err)
	}
	if len(rows) != 1 || rows[0].Content != "Petr likes coffee" {
		t.Errorf("memory about Petr changed: %+v", rows)
	}
}

func TestSaveDedupKeepsAFactWithoutAUserApartFromFactsAboutUsers(t *testing.T) {
	for name, order := range map[string][]string{
		"without a user first":   {"", "petr", "pavel"},
		"without a user between": {"petr", "", "pavel"},
		"without a user last":    {"petr", "pavel", ""},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t, fakeEmbeddingServer(t, 4))
			ctx := context.Background()
			facts := map[string]string{"": "Likes coffee", "petr": "Petr likes coffee", "pavel": "Pavel likes coffee a lot"}
			for _, userID := range slices.Concat(order, order) {
				if _, err := store.Save(ctx, facts[userID], "srv1", userID, "", 0.5, 0.85); err != nil {
					t.Fatal(err)
				}
			}

			rows, _, err := store.List(ctx, ListOptions{ServerID: "srv1", Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			got := make(map[string]string)
			for _, row := range rows {
				got[row.UserID] = row.Content
			}
			if len(rows) != len(facts) || !maps.Equal(got, facts) {
				t.Errorf("memories = %+v, want one for each of %v", rows, facts)
			}
		})
	}
}

func TestSaveDedupKeepsCorrectionsAndDetails(t *testing.T) {
	for name, tt := range map[string]struct {
		userID, stored, saved string
		want                  []string
	}{
		"shorter correction":             {"100", "Jana has her birthday on 12 May", "Jana has her birthday on 2 May", []string{"Jana has her birthday on 2 May"}},
		"correction without old details": {"100", "Jana works as a nurse in the hospital in Brno", "Jana works as a teacher in Brno", []string{"Jana works as a nurse in the hospital in Brno", "Jana works as a teacher in Brno"}},
		"vague text":                     {"100", "Jana has a dog named Rex, a black labrador", "Jana has a dog.", []string{"Jana has a dog named Rex, a black labrador"}},
		"vague text in other words":      {"100", "Jana has a dog named Rex, a black labrador", "Jana owns a dog", []string{"Jana has a dog named Rex, a black labrador", "Jana owns a dog"}},
		"another person, nobody named":   {"", "Jana has her birthday on 12 May", "Petr has his birthday on 12 May", []string{"Jana has her birthday on 12 May", "Petr has his birthday on 12 May"}},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t, fakeEmbeddingServer(t, 4))
			ctx := context.Background()
			for _, content := range []string{tt.stored, tt.saved, tt.saved} {
				if _, err := store.Save(ctx, content, "srv1", tt.userID, "", 0.5, 0.85); err != nil {
					t.Fatal(err)
				}
			}

			rows, _, err := store.List(ctx, ListOptions{ServerID: "srv1"})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, row := range rows {
				got = append(got, row.Content)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("memories = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSaveDedupReplacesOnlyTheMostSimilarMemory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("cat")) {
			w.Write([]byte(`{"data":[{"embedding":[0.9,0.4]}]}`))
			return
		}
		w.Write([]byte(`{"data":[{"embedding":[1,0]}]}`))
	}))
	t.Cleanup(srv.Close)
	store := newTestStore(t, srv)
	ctx := context.Background()
	facts := []string{"Jana has a dog named Rex, a black labrador from the shelter", "Jana has a cat", "Jana owns a dog"}
	for _, content := range facts {
		if _, err := store.Save(ctx, content, "srv1", "100", "", 0.5, 0.85); err != nil {
			t.Fatal(err)
		}
	}

	rows, _, err := store.List(ctx, ListOptions{ServerID: "srv1"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range rows {
		got = append(got, row.Content)
	}
	slices.Sort(got)
	slices.Sort(facts)
	if !slices.Equal(got, facts) {
		t.Errorf("memories = %q, want %q", got, facts)
	}
}

func TestRecallByUser(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	store.Save(ctx, "Tomas likes coffee", "srv1", "user1", "", 0.8, 0)
	store.Save(ctx, "Tomas works at Acme", "srv1", "user1", "", 0.6, 0)
	store.Save(ctx, "Alice likes tea", "srv1", "user2", "", 0.5, 0)

	results, err := store.RecallByUser(ctx, "srv1", "user1", 10)
	if err != nil {
		t.Fatalf("RecallByUser() error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results for user1, got %d", len(results))
	}
	// Should be ordered by importance DESC.
	if results[0].Importance < results[1].Importance {
		t.Errorf("expected results ordered by importance DESC")
	}

	store.Save(ctx, "Petr never wants to be pinged", "srv1", "<@200>", "", 0.5, 0)
	store.Save(ctx, "Olga argued with <@200>", "srv1", "<@300>", "", 0.9, 0)
	results, err = store.RecallByUser(ctx, "srv1", "200", 10)
	if err != nil {
		t.Fatalf("RecallByUser() error: %v", err)
	}
	if len(results) != 1 || results[0].Content != "Petr never wants to be pinged" {
		t.Errorf("memories about 200 = %+v, want only the one stored under <@200>", results)
	}
}

func TestRecallRespectsSimThreshold(t *testing.T) {
	embSrv := fakeEmbeddingServer(t, 4)
	store := newTestStore(t, embSrv)
	ctx := context.Background()

	store.Save(ctx, "Tomas likes coffee", "srv1", "user1", "", 0.5, 0)

	// With threshold 0, should return results.
	results, err := store.Recall(ctx, "anything", "srv1", 10, 0)
	if err != nil {
		t.Fatalf("Recall() error: %v", err)
	}
	if len(results) == 0 {
		t.Error("expected results with threshold 0")
	}

	results2, err := store.Recall(ctx, "anything", "srv1", 10, 0.35)
	if err != nil {
		t.Fatalf("Recall() with threshold error: %v", err)
	}
	if len(results2) == 0 {
		t.Error("expected results with threshold 0.35 (fake embeds have sim=1.0)")
	}

	results3, err := store.Recall(ctx, "anything", "srv1", 10, 1.01)
	if err != nil {
		t.Fatalf("Recall() with threshold error: %v", err)
	}
	if len(results3) != 0 {
		t.Errorf("expected no results above the similarity threshold, got %d", len(results3))
	}
}

func TestRecallSharedWordAloneIsNotEnough(t *testing.T) {
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case down.Load():
			w.WriteHeader(http.StatusBadRequest)
		case bytes.Contains(body, []byte("beer")):
			w.Write([]byte(`{"data":[{"embedding":[1,0]}]}`))
		default:
			w.Write([]byte(`{"data":[{"embedding":[0,1]}]}`))
		}
	}))
	t.Cleanup(srv.Close)
	store := newTestStore(t, srv)
	ctx := context.Background()
	const similar, sharedWord, noEmbedding = "Jana drinks only pale beer", "Petr rides his favourite bicycle", "favourite pub of the server"
	for _, content := range []string{similar, sharedWord, noEmbedding} {
		down.Store(content == noEmbedding)
		if _, err := store.Save(ctx, content, "srv1", "", "", 0.5, 0); err != nil {
			t.Fatal(err)
		}
	}

	for name, tt := range map[string]struct {
		threshold     float64
		embeddingDown bool
		want          []string
	}{
		"for the prompt":               {0.35, false, []string{similar, noEmbedding}},
		"for the prompt, no service":   {0.35, true, []string{similar, sharedWord, noEmbedding}},
		"asked for by memory_recall":   {0, false, []string{similar, sharedWord, noEmbedding}},
		"by memory_recall, no service": {0, true, []string{similar, sharedWord, noEmbedding}},
	} {
		t.Run(name, func(t *testing.T) {
			down.Store(tt.embeddingDown)
			rows, err := store.Recall(ctx, "favourite beer", "srv1", 8, tt.threshold)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, row := range rows {
				got = append(got, row.Content)
			}
			slices.Sort(got)
			want := slices.Sorted(slices.Values(tt.want))
			if !slices.Equal(got, want) {
				t.Errorf("recalled %q, want %q", got, want)
			}
		})
	}
}

func TestRecallSearchesKeywordsWhenEmbeddingHangs(t *testing.T) {
	var hang atomic.Bool
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() {
			<-release
			return
		}
		w.Write([]byte(`{"data":[{"embedding":[1,0]}]}`))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	store := newTestStore(t, srv)
	ctx := context.Background()
	if _, err := store.Save(ctx, "Tomas likes hiking", "srv1", "user1", "", 0.5, 0); err != nil {
		t.Fatalf("Save() error: %v", err)
	}
	original := recallEmbedTimeout
	recallEmbedTimeout = 50 * time.Millisecond
	t.Cleanup(func() { recallEmbedTimeout = original })
	hang.Store(true)

	start := time.Now()
	rows, err := store.Recall(ctx, "hiking", "srv1", 5, 0)
	if err != nil {
		t.Fatalf("Recall() error: %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("expected the memory found by keyword, got %d", len(rows))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Recall() waited %v for the hanging embedding", elapsed)
	}
}

func TestRecallNegativeTopNReturnsMemories(t *testing.T) {
	store := newTestStore(t, fakeEmbeddingServer(t, 4))
	ctx := context.Background()

	for _, content := range []string{"Tomas likes hiking", "Tomas has a dog"} {
		if _, err := store.Save(ctx, content, "srv1", "user1", "", 0.5, 0); err != nil {
			t.Fatalf("Save() error: %v", err)
		}
	}

	rows, err := store.Recall(ctx, "hiking", "srv1", -1, 0)
	if err != nil {
		t.Fatalf("Recall() error: %v", err)
	}
	if len(rows) != 2 {
		t.Errorf("expected both memories, got %d", len(rows))
	}
}

func TestKeywordSearchMatchesAnyQueryWord(t *testing.T) {
	store := newTestStore(t, nil)
	ctx := context.Background()

	insert := func(content string) string {
		t.Helper()
		id := newID()
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO memories (id, content, importance, server_id, created_at, updated_at, forgotten)
			 VALUES (?, ?, 0.5, 'srv1', datetime('now'), datetime('now'), 0)`,
			id, content,
		); err != nil {
			t.Fatalf("insert memory: %v", err)
		}
		if store.fts5Enabled {
			if _, err := store.db.ExecContext(ctx,
				`INSERT INTO memories_fts(memory_id, content) VALUES (?, ?)`, id, content,
			); err != nil {
				t.Fatalf("insert fts: %v", err)
			}
		}
		return id
	}
	petrID := insert("Petr si koupil nové kolo")
	simonID := insert("Šimon miluje svíčkovou")
	insert("Anna jezdí vlakem")
	insert("Jsem rád, že tady nikdo není")

	searches := map[string]func(context.Context, string, string, int) ([]string, error){
		"likeSearch": store.likeSearch,
	}
	if store.fts5Enabled {
		searches["ftsSearch"] = store.ftsSearch
	} else {
		t.Log("FTS5 not available; only LIKE search is tested (run with -tags sqlite_fts5)")
	}

	tests := []struct {
		query string
		want  []string
	}{
		{"co dělá Petr s tím svým kolem", []string{petrID}},
		{"koupil kolo", []string{petrID}},
		{`kde je "Šimon" -NEAR( OR * ?`, []string{simonID}},
		{"Šimon a Petr", []string{petrID, simonID}},
		{"svíčk", []string{simonID}},
		{"co s tím", nil},
		{"jsem tady a není to ono", nil},
	}
	for name, search := range searches {
		for _, tt := range tests {
			got, err := search(ctx, tt.query, "srv1", 10)
			if err != nil {
				t.Fatalf("%s(%q) error: %v", name, tt.query, err)
			}
			want := append([]string(nil), tt.want...)
			sort.Strings(got)
			sort.Strings(want)
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Errorf("%s(%q) = %v, want %v", name, tt.query, got, want)
			}
		}
	}
}
