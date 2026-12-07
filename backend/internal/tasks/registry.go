package tasks

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

type State string

const (
	StateQueued  State = "queued"
	StateRunning State = "running"
	StateDone    State = "done"
	StateFailed  State = "failed"
)

// fileTail bounds what a task remembers about completed files. A 40 GB title has tens of
// thousands of them, and a page that polls every two seconds must not grow without limit
// or render a list nobody reads. The count and byte total stay exact; the names are the
// most recent arrivals.
const fileTail = 60

type CompletedFile struct {
	Path string
	Size int64
}

type Task struct {
	ID        uuid.UUID
	Kind      string
	Target    string
	State     State
	Progress  float64
	Log       string
	Error     string
	OwnerID   uuid.UUID
	CreatedAt time.Time
	UpdatedAt time.Time

	filesDone int
	bytesDone int64
	recent    []CompletedFile

	mu     sync.Mutex
	cancel context.CancelFunc
}

// RecordFile notes one completed file. Providers call it as each file is renamed into
// place, so the task page can show what has actually landed rather than a bare bar.
func (t *Task) RecordFile(path string, size int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.filesDone++
	t.bytesDone += size
	t.recent = append(t.recent, CompletedFile{Path: path, Size: size})
	if len(t.recent) > fileTail {
		// Keep the newest entries; the page shows progress, not an archive.
		t.recent = append([]CompletedFile(nil), t.recent[len(t.recent)-fileTail:]...)
	}
	t.UpdatedAt = time.Now()
}

func (t *Task) SetProgress(p float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Progress = p
	t.UpdatedAt = time.Now()
}

func (t *Task) AppendLog(s string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.Log != "" {
		t.Log += "\n"
	}
	t.Log += s
	t.UpdatedAt = time.Now()
}

func (t *Task) Fail(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.State = StateFailed
	t.Error = err.Error()
	t.UpdatedAt = time.Now()
}

func (t *Task) Done() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.State = StateDone
	t.Progress = 1
	t.UpdatedAt = time.Now()
}

// Cancel asks a running task to stop. It reports whether a running task was
// actually asked to stop; finished tasks are never cancellable.
func (t *Task) Cancel() bool {
	t.mu.Lock()
	canCancel := t.State == StateRunning && t.cancel != nil
	if canCancel {
		t.cancel()
	}
	t.mu.Unlock()
	return canCancel
}

type View struct {
	ID        uuid.UUID
	Kind      string
	Target    string
	State     State
	Progress  float64
	Log       string
	Error     string
	FilesDone int
	BytesDone int64
	Recent    []CompletedFile
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (t *Task) View() View {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Copied, not handed out: the caller renders while workers keep appending.
	recent := append([]CompletedFile(nil), t.recent...)
	return View{
		ID:        t.ID,
		Kind:      t.Kind,
		Target:    t.Target,
		State:     t.State,
		Progress:  t.Progress,
		Log:       t.Log,
		Error:     t.Error,
		FilesDone: t.filesDone,
		BytesDone: t.bytesDone,
		Recent:    recent,
		CreatedAt: t.CreatedAt,
		UpdatedAt: t.UpdatedAt,
	}
}

type Registry struct {
	mu    sync.Mutex
	tasks map[uuid.UUID]*Task
}

func New() *Registry {
	return &Registry{tasks: make(map[uuid.UUID]*Task)}
}

func (r *Registry) Start(kind string, owner uuid.UUID, fn func(context.Context, *Task) error) *Task {
	return r.StartFor(kind, "", owner, fn)
}

// StartFor starts a task tagged with a target, and returns the already-running task
// when one for the same kind and target exists. A store ingest of a 40 GB title must
// not run twice because someone refreshed the dashboard, and the caller does not need
// to know whether it got a new task or the existing one: the redirect goes to the same
// task page either way. An empty target means "no dedupe".
func (r *Registry) StartFor(kind, target string, owner uuid.UUID, fn func(context.Context, *Task) error) *Task {
	r.mu.Lock()
	if target != "" {
		for _, existing := range r.tasks {
			if existing.Kind == kind && existing.Target == target && existing.State == StateRunning {
				r.mu.Unlock()
				return existing
			}
		}
	}
	t := &Task{
		ID:        uuid.New(),
		Kind:      kind,
		Target:    target,
		State:     StateRunning,
		OwnerID:   owner,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	r.tasks[t.ID] = t
	r.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	t.cancel = cancel
	go func() {
		if err := fn(ctx, t); err != nil {
			t.Fail(err)
			// The failure is otherwise only visible on a task page that lives in this
			// process and disappears on restart, so a background job could die with no
			// trace in the log at all. That is what made a failed ingest undiagnosable.
			slog.Error("task failed",
				"task_id", t.ID.String(), "kind", t.Kind, "target", t.Target, "err", err.Error())
			return
		}
		t.Done()
	}()
	return t
}

func (r *Registry) Get(id uuid.UUID) (*Task, bool) {
	r.mu.Lock()
	t, ok := r.tasks[id]
	r.mu.Unlock()
	return t, ok
}

// List returns snapshots of every task this process knows about, newest first.
//
// Snapshots rather than *Task, because a worker goroutine mutates progress and log under
// each task's own lock while a page reads them. The registry is process-local and nothing
// writes the tasks table, so a restart forgets all of it: the page that shows this says so
// instead of implying a durable history it does not have.
func (r *Registry) List() []View {
	r.mu.Lock()
	tasks := make([]*Task, 0, len(r.tasks))
	for _, t := range r.tasks {
		tasks = append(tasks, t)
	}
	r.mu.Unlock()

	views := make([]View, 0, len(tasks))
	for _, t := range tasks {
		views = append(views, t.View())
	}
	sort.Slice(views, func(a, b int) bool {
		if !views[a].CreatedAt.Equal(views[b].CreatedAt) {
			return views[a].CreatedAt.After(views[b].CreatedAt)
		}
		// Two tasks can share a timestamp on a coarse clock, and map iteration order is
		// randomised, so a tie has to break somewhere stable or the list reorders itself
		// between two-second polls.
		return views[a].ID.String() > views[b].ID.String()
	})
	return views
}
