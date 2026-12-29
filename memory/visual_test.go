package memory

import (
	"context"
	"os"
	"slices"
	"testing"
)

func TestSaveVisualMemoryPersistsFileAndMetadata(t *testing.T) {
	store := newTestStore(t, nil)
	ctx := context.Background()

	result, err := store.SaveVisual(ctx, VisualSaveOptions{
		Label:       "Alice",
		Description: "Alice smiling in a red jacket",
		ServerID:    "srv1",
		UserID:      "user1",
		ChannelID:   "chan1",
		MessageID:   "msg1",
		ContentType: "image/png",
		Data:        []byte("png-bytes"),
	})
	if err != nil {
		t.Fatalf("SaveVisual() error: %v", err)
	}
	if result.ID == "" || result.Status != SaveStatusSaved {
		t.Fatalf("unexpected save result: %+v", result)
	}

	rows, total, err := store.ListVisual(ctx, VisualListOptions{ServerID: "srv1", Query: "alice", Limit: 10})
	if err != nil {
		t.Fatalf("ListVisual() error: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("expected one visual memory, got total=%d len=%d", total, len(rows))
	}
	if rows[0].Label != "Alice" || rows[0].NormalizedLabel != "alice" || rows[0].Description != "Alice smiling in a red jacket" {
		t.Fatalf("unexpected row: %+v", rows[0])
	}
	if _, err := os.Stat(rows[0].FilePath); err != nil {
		t.Fatalf("saved file missing: %v", err)
	}
}

func TestSaveVisualMemoryDedupesByHashAndCapsPerLabel(t *testing.T) {
	store := newTestStore(t, nil)
	ctx := context.Background()

	first, err := store.SaveVisual(ctx, VisualSaveOptions{
		Label:       "Alice",
		ServerID:    "srv1",
		ContentType: "image/jpeg",
		Data:        []byte("same-image"),
	})
	if err != nil {
		t.Fatalf("SaveVisual() first error: %v", err)
	}
	dup, err := store.SaveVisual(ctx, VisualSaveOptions{
		Label:       "alice",
		ServerID:    "srv1",
		ContentType: "image/jpeg",
		Data:        []byte("same-image"),
	})
	if err != nil {
		t.Fatalf("SaveVisual() duplicate error: %v", err)
	}
	if dup.ID != first.ID || dup.Status != SaveStatusExists {
		t.Fatalf("expected duplicate to return existing id, got first=%+v dup=%+v", first, dup)
	}

	for i := 0; i < maxVisualMemoriesPerLabel+2; i++ {
		_, err := store.SaveVisual(ctx, VisualSaveOptions{
			Label:       "Alice",
			ServerID:    "srv1",
			ContentType: "image/png",
			Data:        []byte{byte(i), byte(i + 1), byte(i + 2)},
		})
		if err != nil {
			t.Fatalf("SaveVisual() cap insert %d error: %v", i, err)
		}
	}

	rows, total, err := store.ListVisual(ctx, VisualListOptions{ServerID: "srv1", Query: "alice", Limit: 20})
	if err != nil {
		t.Fatalf("ListVisual() error: %v", err)
	}
	if total != maxVisualMemoriesPerLabel || len(rows) != maxVisualMemoriesPerLabel {
		t.Fatalf("expected cap of %d active rows, got total=%d len=%d", maxVisualMemoriesPerLabel, total, len(rows))
	}
}

func TestForgetVisualHidesAndRemovesFile(t *testing.T) {
	store := newTestStore(t, nil)
	ctx := context.Background()

	result, err := store.SaveVisual(ctx, VisualSaveOptions{
		Label:       "Bob",
		ServerID:    "srv1",
		ContentType: "image/png",
		Data:        []byte("bob-image"),
	})
	if err != nil {
		t.Fatalf("SaveVisual() error: %v", err)
	}
	row, err := store.GetVisual(ctx, "srv1", result.ID)
	if err != nil {
		t.Fatalf("GetVisual() error: %v", err)
	}

	if err := store.ForgetVisual(ctx, "srv1", result.ID); err != nil {
		t.Fatalf("ForgetVisual() error: %v", err)
	}
	if _, err := store.GetVisual(ctx, "srv1", result.ID); err != ErrMemoryNotFound {
		t.Fatalf("expected ErrMemoryNotFound after forget, got %v", err)
	}
	if _, err := os.Stat(row.FilePath); !os.IsNotExist(err) {
		t.Fatalf("expected file removal, got stat err %v", err)
	}
}

func TestRecallVisualFindsMemoriesByUserTag(t *testing.T) {
	store := newTestStore(t, nil)
	ctx := context.Background()
	for label, userID := range map[string]string{"Alice": "1001", "Bob": "<@1002>", "Rex": ""} {
		if _, err := store.SaveVisual(ctx, VisualSaveOptions{
			Label: label, UserID: userID, ServerID: "srv1", ContentType: "image/png", Data: []byte(label),
		}); err != nil {
			t.Fatal(err)
		}
	}

	for query, want := range map[string]string{"<@1001>": "Alice", "photo of <@!1002>": "Bob", "1001": "Alice"} {
		rows, err := store.RecallVisual(ctx, query, "srv1", 5)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Label != want {
			t.Errorf("RecallVisual(%q) = %+v, want only %s", query, rows, want)
		}
	}
}

func TestRecallVisualFindsMemoriesFromAPhrase(t *testing.T) {
	store := newTestStore(t, nil)
	ctx := context.Background()

	for label, description := range map[string]string{
		"Bob":   "Šimonův bratr in a red jacket",
		"Alice": "group photo at the lake",
		"Rex":   "brown dog",
	} {
		if _, err := store.SaveVisual(ctx, VisualSaveOptions{
			Label: label, Description: description, ServerID: "srv1", ContentType: "image/png", Data: []byte(label),
		}); err != nil {
			t.Fatalf("SaveVisual(%q) error: %v", label, err)
		}
	}

	for query, want := range map[string][]string{
		"red jacket":       {"Bob"},
		"Bob red jacket":   {"Bob"},
		"photo of Bob":     {"Bob", "Alice"},
		"ŠIMONŮV bratr":    {"Bob"},
		"unrelated words":  nil,
		"picture of a cat": nil,
	} {
		rows, err := store.RecallVisual(ctx, query, "srv1", 5)
		if err != nil {
			t.Fatalf("RecallVisual(%q) error: %v", query, err)
		}
		var got []string
		for _, row := range rows {
			got = append(got, row.Label)
		}
		if !slices.Equal(got, want) {
			t.Errorf("RecallVisual(%q) = %v, want %v", query, got, want)
		}
	}
}
