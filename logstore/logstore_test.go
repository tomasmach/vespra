package logstore

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open in-memory store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestWriteAndList(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	s.write(ctx, time.Now(), "INFO", "hello world", "srv1", "chan1", "")

	rows, total, err := s.List(ctx, "srv1", "", 10, 0)
	if err != nil {
		t.Fatalf("List() error: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected total=1, got %d", total)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	if rows[0].Msg != "hello world" {
		t.Errorf("expected msg %q, got %q", "hello world", rows[0].Msg)
	}
	if rows[0].Level != "INFO" {
		t.Errorf("expected level %q, got %q", "INFO", rows[0].Level)
	}
	if rows[0].ServerID != "srv1" {
		t.Errorf("expected server_id %q, got %q", "srv1", rows[0].ServerID)
	}
	if rows[0].ChannelID != "chan1" {
		t.Errorf("expected channel_id %q, got %q", "chan1", rows[0].ChannelID)
	}
}

func TestListFiltersByServerID(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	s.write(ctx, time.Now(), "INFO", "msg for srv1", "srv1", "", "")
	s.write(ctx, time.Now(), "INFO", "msg for srv2", "srv2", "", "")

	rowsSrv1, total1, err := s.List(ctx, "srv1", "", 10, 0)
	if err != nil {
		t.Fatalf("List() error: %v", err)
	}
	if total1 != 1 {
		t.Errorf("expected 1 row for srv1, got %d", total1)
	}
	for _, r := range rowsSrv1 {
		if r.ServerID != "srv1" {
			t.Errorf("got row with unexpected server_id %q", r.ServerID)
		}
	}
}

func TestListFiltersByLevel(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	s.write(ctx, time.Now(), "DEBUG", "debug msg", "srv1", "", "")
	s.write(ctx, time.Now(), "INFO", "info msg", "srv1", "", "")
	s.write(ctx, time.Now(), "WARN", "warn msg", "srv1", "", "")
	s.write(ctx, time.Now(), "ERROR", "error msg", "srv1", "", "")

	for level, want := range map[string]int{"debug": 4, "info": 3, "warn": 2, "error": 1} {
		rows, total, err := s.List(ctx, "srv1", level, 10, 0)
		if err != nil {
			t.Fatalf("List(level=%s) error: %v", level, err)
		}
		if total != want || len(rows) != want {
			t.Fatalf("level %s: got total=%d, %d rows, want %d", level, total, len(rows), want)
		}
		if lowest := rows[want-1].Level; lowest != strings.ToUpper(level) {
			t.Errorf("level %s: lowest returned level is %s", level, lowest)
		}
	}
}

func TestPruneKeepsOtherServers(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// Insert 10001 rows for srv1 (exceeds the 10000 row limit)
	const overLimit = 10001
	for i := range overLimit {
		s.write(ctx, time.Now(), "INFO", fmt.Sprintf("srv1 msg %d", i), "srv1", "", "")
	}

	const srv2Count = 5
	for i := range srv2Count {
		s.write(ctx, time.Now(), "INFO", fmt.Sprintf("srv2 msg %d", i), "srv2", "", "")
	}

	s.prune(ctx)

	_, totalSrv1, err := s.List(ctx, "srv1", "", 1, 0)
	if err != nil {
		t.Fatalf("List(srv1) error: %v", err)
	}
	if totalSrv1 > 10000 {
		t.Errorf("expected srv1 rows <= 10000 after prune, got %d", totalSrv1)
	}

	_, totalSrv2, err := s.List(ctx, "srv2", "", 1, 0)
	if err != nil {
		t.Fatalf("List(srv2) error: %v", err)
	}
	if totalSrv2 != srv2Count {
		t.Errorf("expected srv2 rows=%d after prune, got %d", srv2Count, totalSrv2)
	}
}
