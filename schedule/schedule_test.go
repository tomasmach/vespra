package schedule

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "schedule.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	store.pollEvery = 20 * time.Millisecond
	return store
}

func createTask(t *testing.T, store *Store, serverID, cronSpec string) Task {
	t.Helper()
	at := ""
	if cronSpec == "" {
		at = time.Now().Add(time.Hour).Format("2006-01-02 15:04")
	}
	task, err := store.Create(context.Background(), serverID, "channel", "user", "remind <@user> about the tram", at, cronSpec)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func setDue(t *testing.T, store *Store, task Task, when time.Time) Task {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(), `UPDATE tasks SET next_run = ? WHERE id = ?`, when.Unix(), task.ID); err != nil {
		t.Fatal(err)
	}
	task.NextRun = when
	return task
}

func TestStorePersistsAndScopesTasks(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "schedule.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	task := createTask(t, store, "server1", "")
	createTask(t, store, "server2", "0 9 * * *")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	listed, err := store.List(ctx, "server1")
	if err != nil || len(listed) != 1 {
		t.Fatalf("list after restart: %v, %v", listed, err)
	}
	if listed[0] != task {
		t.Errorf("stored task = %+v, want %+v", listed[0], task)
	}
	if err := store.Cancel(ctx, "server2", task.ID); err == nil {
		t.Error("cross-server cancellation succeeded")
	}
	if err := store.Cancel(ctx, "server1", task.ID); err != nil {
		t.Fatal(err)
	}
	listed, err = store.List(ctx, "server1")
	if err != nil || len(listed) != 0 {
		t.Fatalf("list after cancel: %v, %v", listed, err)
	}
	listed, err = store.List(ctx, "server2")
	if err != nil || len(listed) != 1 {
		t.Fatalf("other server affected: %v, %v", listed, err)
	}
}

func TestDueAndFinish(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	oneShot := setDue(t, store, createTask(t, store, "server", ""), now.Add(-time.Hour))
	recurring := setDue(t, store, createTask(t, store, "server", "*/15 * * * *"), now.Add(-time.Minute))
	future := createTask(t, store, "server", "")
	due, err := store.Due(ctx, now)
	if err != nil || len(due) != 2 || due[0].ID != oneShot.ID || due[1].ID != recurring.ID {
		t.Fatalf("due: %+v, %v", due, err)
	}
	for _, task := range due {
		if err := store.Finish(ctx, task, now); err != nil {
			t.Fatal(err)
		}
	}
	if due, err := store.Due(ctx, now); err != nil || len(due) != 0 {
		t.Fatalf("still due after firing: %+v, %v", due, err)
	}
	listed, err := store.List(ctx, "server")
	if err != nil || len(listed) != 3 {
		t.Fatalf("after firing: %+v, %v", listed, err)
	}
	parsed, err := cron.ParseStandard(recurring.Cron)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range listed {
		if task.ID == oneShot.ID && !task.NextRun.Equal(now.Add(oneShotRetry)) {
			t.Errorf("one-shot retry = %s, want %s", task.NextRun, now.Add(oneShotRetry))
		}
		if task.ID == recurring.ID && !task.NextRun.Equal(parsed.Next(now.In(time.Local))) {
			t.Errorf("next recurring run = %s", task.NextRun)
		}
		if task.ID == future.ID && task.NextRun != future.NextRun {
			t.Error("future task changed")
		}
	}
}

func TestSchedulerRestartSkipsRecurringAndFiresOverdueOneShot(t *testing.T) {
	store := openTestStore(t)
	now := time.Now().Truncate(time.Second)
	oneShot := setDue(t, store, createTask(t, store, "server", ""), now.Add(-48*time.Hour))
	setDue(t, store, createTask(t, store, "server", "*/15 * * * *"), now.Add(-48*time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fired := make(chan Task, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		store.Run(ctx, func(ctx context.Context, task Task) bool {
			fired <- task
			return true
		})
	}()
	select {
	case task := <-fired:
		if task.ID != oneShot.ID || !task.NextRun.Equal(oneShot.NextRun) {
			t.Errorf("fired %+v, want overdue one-shot %+v", task, oneShot)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("overdue one-shot did not fire")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		listed, err := store.List(context.Background(), "server")
		if err != nil {
			t.Fatal(err)
		}
		if len(listed) == 2 && listed[0].NextRun.After(now) && listed[1].NextRun.After(now) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scheduler did not finish tasks: %+v", listed)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop")
	}
	select {
	case task := <-fired:
		t.Errorf("overdue recurring task fired: %+v", task)
	default:
	}
}

func TestRunFiresOnceWhenNextRunCannotBeSaved(t *testing.T) {
	for name, cronSpec := range map[string]string{"recurring": "0 9 * * *", "one-shot": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := openTestStore(t)
			due := time.Now().Truncate(time.Second).Add(2 * time.Second)
			setDue(t, store, createTask(t, store, "server", cronSpec), due)
			if _, err := store.db.Exec(`CREATE TRIGGER disk_full BEFORE UPDATE ON tasks BEGIN SELECT RAISE(FAIL, 'disk full'); END`); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fired := make(chan Task, 10)
			go store.Run(ctx, func(_ context.Context, task Task) bool {
				fired <- task
				return true
			})
			time.Sleep(time.Until(due) + 300*time.Millisecond)
			if n := len(fired); n > 1 {
				t.Fatalf("fired %d times while its next run could not be saved", n)
			}
			if _, err := store.db.Exec(`DROP TRIGGER disk_full`); err != nil {
				t.Fatal(err)
			}
			select {
			case <-fired:
			case <-time.After(3 * time.Second):
				t.Fatal("did not fire once its next run could be saved")
			}
			select {
			case <-fired:
				t.Error("fired twice")
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
}

func TestRunSurvivesFailedFirstQuery(t *testing.T) {
	store := openTestStore(t)
	oneShot := setDue(t, store, createTask(t, store, "server", ""), time.Now().Add(-time.Hour))
	setDue(t, store, createTask(t, store, "server", "0 9 * * *"), time.Now().Add(-time.Hour))
	if _, err := store.db.Exec(`ALTER TABLE tasks RENAME TO unavailable`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fired := make(chan Task, 10)
	go store.Run(ctx, func(_ context.Context, task Task) bool {
		fired <- task
		return true
	})
	time.Sleep(500 * time.Millisecond)
	if _, err := store.db.Exec(`ALTER TABLE unavailable RENAME TO tasks`); err != nil {
		t.Fatal(err)
	}
	select {
	case task := <-fired:
		if task.ID != oneShot.ID {
			t.Errorf("fired task %d, want the one-shot task %d", task.ID, oneShot.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler stopped after its first query failed")
	}
	select {
	case task := <-fired:
		t.Errorf("also fired %+v, want the missed recurring run skipped", task)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestCreateChecksHowOftenCronRuns(t *testing.T) {
	store := openTestStore(t)
	for cronSpec, wantErr := range map[string]string{
		"0 9 29 2 *":   "",
		"0 9 31 2 *":   "cron has no next occurrence",
		"*/10 * * * *": "cron runs must be at least 15 minutes apart; do not split it into several tasks",
	} {
		task, err := store.Create(context.Background(), "server", "channel", "user", "wish a happy birthday", "", cronSpec)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != wantErr {
			t.Errorf("%s: error %q, want %q", cronSpec, got, wantErr)
		}
		if err == nil && (task.NextRun.Month() != time.February || task.NextRun.Day() != 29) {
			t.Errorf("%s: next run %s", cronSpec, task.NextRun)
		}
	}
}

func TestCreateLimitsTasksTaggingSomebodyElse(t *testing.T) {
	store := openTestStore(t)
	create := func(serverID, creatorID, prompt string) (Task, error) {
		return store.Create(context.Background(), serverID, "channel", creatorID, prompt, "", "0 9 * * *")
	}
	var first Task
	for i, creatorID := range []string{"1", "2", "3"} {
		task, err := create("server", creatorID, "ping <@!9> and <@9> about the tram")
		if err != nil {
			t.Fatalf("task %d: %v", i+1, err)
		}
		if i == 0 {
			first = task
		}
	}
	if _, err := create("server", "4", "tell <@8> and <@9> to hurry"); err == nil || !strings.Contains(err.Error(), "3 waiting tasks already tag <@9>") {
		t.Errorf("fourth task tagging the same person: %v", err)
	}
	for name, task := range map[string][3]string{
		"own reminder":   {"server", "9", "remind <@9> about the tram"},
		"another person": {"server", "4", "remind <@99> about the tram"},
		"another server": {"other", "4", "remind <@9> about the tram"},
	} {
		if _, err := create(task[0], task[1], task[2]); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The own reminder counts too, so two of the four have to go.
	pending, err := store.List(context.Background(), "server")
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range pending {
		if task.ID == first.ID || task.UserID == "9" {
			if err := store.Cancel(context.Background(), "server", task.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := create("server", "4", "tell <@9> to hurry"); err != nil {
		t.Errorf("after cancelling: %v", err)
	}
}
