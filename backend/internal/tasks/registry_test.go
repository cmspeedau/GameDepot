package tasks

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// blockFn returns a task body that waits until the test releases it, so "running"
// state is deterministic rather than a race against a sleep.
func blockFn(release <-chan struct{}) func(context.Context, *Task) error {
	return func(ctx context.Context, t *Task) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func waitFor(t *testing.T, r *Registry, id uuid.UUID, state State) *Task {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if task, ok := r.Get(id); ok && task.View().State == state {
			return task
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("task %s never reached %s", id, state)
	return nil
}

func TestStartRunsAndCompletes(t *testing.T) {
	r := New()
	release := make(chan struct{})
	task := r.Start("publish", uuid.Nil, blockFn(release))
	if task.View().State != StateRunning {
		t.Fatalf("state = %s, want running immediately", task.View().State)
	}
	close(release)
	waitFor(t, r, task.ID, StateDone)
}

func TestFailureIsRecorded(t *testing.T) {
	r := New()
	task := r.Start("publish", uuid.Nil, func(ctx context.Context, task *Task) error {
		return errors.New("boom")
	})
	got := waitFor(t, r, task.ID, StateFailed)
	if got.View().Error != "boom" {
		t.Fatalf("error = %q", got.View().Error)
	}
}

func TestStartForDeduplicatesSameTarget(t *testing.T) {
	r := New()
	release := make(chan struct{})
	first := r.StartFor("ingest", "gog:1711765822:windows", uuid.Nil, blockFn(release))
	startedSecond := false
	second := r.StartFor("ingest", "gog:1711765822:windows", uuid.Nil, func(ctx context.Context, task *Task) error {
		startedSecond = true
		return nil
	})
	if first.ID != second.ID {
		t.Fatalf("got two tasks %s and %s for the same kind and target", first.ID, second.ID)
	}
	close(release)
	time.Sleep(20 * time.Millisecond)
	if startedSecond {
		t.Fatal("the duplicate request started a second run")
	}
}

func TestStartForSeparatesDifferentTargets(t *testing.T) {
	r := New()
	release := make(chan struct{})
	a := r.StartFor("ingest", "gog:1", uuid.Nil, blockFn(release))
	b := r.StartFor("ingest", "gog:2", uuid.Nil, blockFn(release))
	if a.ID == b.ID {
		t.Fatal("different products must not share a task")
	}
	c := r.StartFor("publish", "gog:1", uuid.Nil, blockFn(release))
	if c.ID == a.ID {
		t.Fatal("the same target under a different kind is a different job")
	}
	close(release)
}

func TestStartForEmptyTargetNeverDeduplicates(t *testing.T) {
	r := New()
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	body := func(ctx context.Context, task *Task) error {
		wg.Done()
		<-release
		return nil
	}
	a := r.StartFor("integrity", "", uuid.Nil, body)
	b := r.StartFor("integrity", "", uuid.Nil, body)
	if a.ID == b.ID {
		t.Fatal("an empty target means no dedupe")
	}
	// Both bodies are running; release them so the goroutines finish.
	release <- struct{}{}
	release <- struct{}{}
	close(release)
	wg.Wait()
}

func TestCompletedTaskIsNotReused(t *testing.T) {
	r := New()
	first := r.StartFor("ingest", "gog:1", uuid.Nil, func(ctx context.Context, task *Task) error { return nil })
	waitFor(t, r, first.ID, StateDone)
	second := r.StartFor("ingest", "gog:1", uuid.Nil, func(ctx context.Context, task *Task) error { return nil })
	if second.ID == first.ID {
		t.Fatal("a finished task must not swallow a new request")
	}
}

func TestRunningTaskCanBeCancelled(t *testing.T) {
	r := New()
	release := make(chan struct{})
	task := r.Start("publish", uuid.Nil, blockFn(release))
	if task.View().State != StateRunning {
		t.Fatalf("state = %s, want running", task.View().State)
	}
	tk, ok := r.Get(task.ID)
	if !ok || tk != task {
		t.Fatalf("registry task %v differs from started task %v", tk, task)
	}
	if task.Cancel() != true {
		t.Fatal("a running task must be cancellable")
	}
	waitFor(t, r, task.ID, StateFailed)
	if task.View().State == StateRunning {
		t.Fatal("the task should not still be running after cancel")
	}
	close(release)
}

func TestCancelOnlyRunningTasks(t *testing.T) {
	r := New()
	task := r.Start("publish", uuid.Nil, func(ctx context.Context, task *Task) error { return nil })
	waitFor(t, r, task.ID, StateDone)
	if task.Cancel() {
		t.Fatal("a finished task must not be cancellable")
	}
}

func TestProgressAndLogAreSynchronized(t *testing.T) {
	r := New()
	task := r.Start("ingest", uuid.Nil, func(ctx context.Context, task *Task) error {
		var wg sync.WaitGroup
		for i := 1; i <= 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				task.SetProgress(float64(i) / 8)
				task.AppendLog("line")
			}(i)
		}
		wg.Wait()
		return nil
	})
	got := waitFor(t, r, task.ID, StateDone)
	if got.View().Progress != 1 {
		t.Fatalf("progress = %v, want Done() to settle at 1", got.View().Progress)
	}
	if lines := len(splitLines(got.View().Log)); lines != 8 {
		t.Fatalf("log has %d lines, want 8", lines)
	}
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func TestListSnapshotsNewestFirstWithTargets(t *testing.T) {
	r := New()
	release := make(chan struct{})
	older := r.StartFor("ingest", "gog:1001:windows", uuid.Nil, blockFn(release))
	// A short gap keeps CreatedAt distinct on a coarse clock; the tie-break is covered
	// separately below so the two behaviours are tested apart.
	time.Sleep(5 * time.Millisecond)
	newer := r.StartFor("ingest", "epic:2002:linux", uuid.Nil, blockFn(release))

	views := r.List()
	if len(views) != 2 {
		t.Fatalf("List() returned %d tasks, want 2", len(views))
	}
	if views[0].ID != newer.ID || views[1].ID != older.ID {
		t.Errorf("List() is not newest first: got %s then %s", views[0].ID, views[1].ID)
	}
	// The target is what distinguishes two ingests on one page. Without it the list is
	// a column of identical "ingest running" rows.
	if views[0].Target != "epic:2002:linux" || views[1].Target != "gog:1001:windows" {
		t.Errorf("List() lost the targets: %q, %q", views[0].Target, views[1].Target)
	}

	close(release)
}

func TestListTieBreakIsStable(t *testing.T) {
	r := New()
	release := make(chan struct{})
	ids := map[uuid.UUID]bool{}
	for i := 0; i < 6; i++ {
		// Same kind, no target: nothing deduplicates them and they can share a timestamp.
		task := r.Start("integrity", uuid.Nil, blockFn(release))
		ids[task.ID] = true
	}
	first := r.List()
	for i := 0; i < 20; i++ {
		got := r.List()
		for j := range got {
			if got[j].ID != first[j].ID {
				t.Fatalf("List() reordered between calls at %d: %s vs %s", j, got[j].ID, first[j].ID)
			}
		}
	}
	if len(first) != 6 {
		t.Fatalf("List() returned %d tasks, want 6", len(first))
	}
	close(release)
}

// TestListIsSafeWhileTasksRun is the reason List returns View rather than *Task: a
// worker mutates progress under the task's own lock while a page reads the list. Run
// under -race, this fails if List ever hands out live pointers.
func TestListIsSafeWhileTasksRun(t *testing.T) {
	r := New()
	release := make(chan struct{})
	for i := 0; i < 8; i++ {
		r.Start("publish", uuid.Nil, func(ctx context.Context, task *Task) error {
			for j := 0; j < 200; j++ {
				task.SetProgress(float64(j) / 200)
				task.AppendLog("step")
			}
			<-release
			return nil
		})
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				for _, v := range r.List() {
					_ = v.Progress + float64(len(v.Log))
				}
			}
		}()
	}
	wg.Wait()
	close(release)
}

// chanHandler captures log records for a test that must observe a goroutine's logging.
type chanHandler struct{ ch chan slog.Record }

func (chanHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h chanHandler) Handle(_ context.Context, r slog.Record) error {
	h.ch <- r
	return nil
}
func (h chanHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h chanHandler) WithGroup(string) slog.Handler      { return h }

// TestTaskFailureIsLogged guards the gap that made a failed ingest undiagnosable: the
// error lived only on an in-memory task page, so the log showed a 302 and nothing else.
func TestTaskFailureIsLogged(t *testing.T) {
	records := make(chan slog.Record, 64)
	prev := slog.Default()
	slog.SetDefault(slog.New(chanHandler{records}))
	defer slog.SetDefault(prev)

	r := New()
	boom := errors.New("staging write refused")
	task := r.StartFor("ingest", "gog:1001:windows", uuid.Nil,
		func(context.Context, *Task) error { return boom })

	deadline := time.After(2 * time.Second)
	for {
		select {
		case rec := <-records:
			if rec.Message != "task failed" {
				continue
			}
			got := map[string]string{}
			rec.Attrs(func(a slog.Attr) bool {
				got[a.Key] = a.Value.String()
				return true
			})
			if got["kind"] != "ingest" || got["target"] != "gog:1001:windows" {
				t.Errorf("log identifies %v, want kind=ingest target=gog:1001:windows", got)
			}
			if got["task_id"] != task.ID.String() {
				t.Errorf("log task_id = %q, want %q", got["task_id"], task.ID)
			}
			if !strings.Contains(got["err"], boom.Error()) {
				t.Errorf("log err = %q, want it to contain %q", got["err"], boom)
			}
			return
		case <-deadline:
			t.Fatal("a failed task logged nothing")
		}
	}
}

func TestRecordFileKeepsCountAndABoundedTail(t *testing.T) {
	task := &Task{ID: uuid.New(), Kind: "ingest"}
	const total = fileTail*3 + 7
	for i := 0; i < total; i++ {
		task.RecordFile("dir/file"+strconv.Itoa(i), int64(i))
	}
	v := task.View()
	if v.FilesDone != total {
		t.Errorf("FilesDone = %d, want the exact count %d", v.FilesDone, total)
	}
	if len(v.Recent) != fileTail {
		t.Fatalf("Recent = %d entries, want the tail bound %d", len(v.Recent), fileTail)
	}
	// The tail must hold the newest names, not the first ones.
	if v.Recent[len(v.Recent)-1].Path != "dir/file"+strconv.Itoa(total-1) {
		t.Errorf("newest entry = %q, want file %d", v.Recent[len(v.Recent)-1].Path, total-1)
	}
	if v.Recent[0].Path != "dir/file"+strconv.Itoa(total-fileTail) {
		t.Errorf("oldest kept entry = %q, want file %d", v.Recent[0].Path, total-fileTail)
	}
	var wantBytes int64
	for i := 0; i < total; i++ {
		wantBytes += int64(i)
	}
	if v.BytesDone != wantBytes {
		t.Errorf("BytesDone = %d, want %d (every file, not just the tail)", v.BytesDone, wantBytes)
	}
}

// TestViewRecentIsACopy guards the page against handing out the live slice: it renders
// while workers keep completing files.
func TestViewRecentIsACopy(t *testing.T) {
	task := &Task{ID: uuid.New()}
	task.RecordFile("a", 1)
	before := task.View()
	task.RecordFile("b", 2)
	if len(before.Recent) != 1 {
		t.Errorf("an earlier View changed to %d entries", len(before.Recent))
	}
	if got := task.View(); len(got.Recent) != 2 {
		t.Errorf("Recent = %d, want 2 after the second file", len(got.Recent))
	}
}

func TestRecordFileIsSafeUnderConcurrency(t *testing.T) {
	task := &Task{ID: uuid.New()}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				task.RecordFile("f", 1)
				_ = task.View()
			}
		}(i)
	}
	wg.Wait()
	if got := task.View().FilesDone; got != 32*40 {
		t.Errorf("FilesDone = %d, want %d", got, 32*40)
	}
}
