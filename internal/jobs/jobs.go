// Package jobs runs long operations (provision, rotate, sync, …) in the
// background, persisting state and logs so the UI can follow them live and a
// restart resumes them instead of losing them.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"runtime/debug"
	"sync"
	"time"

	"gorm.io/gorm"

	"microserver/internal/models"
)

type Handler func(ctx context.Context, r *Run) error

var ErrPaused = errors.New("همگام‌سازی متوقف است. از صفحهٔ کارها آن را ادامه دهید")

type runningJob struct {
	kind   string
	cancel context.CancelFunc
}

type Engine struct {
	db       *gorm.DB
	Broker   *Broker
	handlers map[string]Handler
	queue    chan uint
	workers  int
	paused   func(string) bool

	mu       sync.Mutex
	busy     map[uint]bool   // servers with a job running
	waiting  map[uint][]uint // jobs parked until their server is free
	cancels  map[uint]runningJob
	onFinish []func(*models.Job)
}

func NewEngine(db *gorm.DB, workers int) *Engine {
	return &Engine{
		db: db, Broker: NewBroker(), handlers: map[string]Handler{},
		queue: make(chan uint, 1024), workers: workers,
		busy: map[uint]bool{}, waiting: map[uint][]uint{}, cancels: map[uint]runningJob{},
	}
}

func (e *Engine) Register(kind string, h Handler) { e.handlers[kind] = h }

// SetPauseCheck configures admission for paused job kinds before workers start.
func (e *Engine) SetPauseCheck(paused func(string) bool) { e.paused = paused }

func (e *Engine) isPaused(kind string) bool { return e.paused != nil && e.paused(kind) }

// OnFinish registers a callback for jobs that ended (done, failed, canceled).
func (e *Engine) OnFinish(f func(*models.Job)) { e.onFinish = append(e.onFinish, f) }

// Enqueue stores a job and schedules it.
func (e *Engine) Enqueue(kind string, serverID *uint, params any, source string) (*models.Job, error) {
	j, err := e.CreateQueued(e.db, kind, serverID, params, source)
	if err != nil {
		return nil, err
	}
	e.Dispatch(j)
	return j, nil
}

// CreateQueued persists a job alongside its resource in the caller's transaction.
func (e *Engine) CreateQueued(db *gorm.DB, kind string, serverID *uint, params any, source string) (*models.Job, error) {
	if e.isPaused(kind) {
		return nil, ErrPaused
	}
	if _, ok := e.handlers[kind]; !ok {
		return nil, fmt.Errorf("unknown job kind %q", kind)
	}
	p, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	j := &models.Job{Kind: kind, Status: models.JobQueued, ServerID: serverID, Params: string(p), State: "{}", Source: source}
	if err := db.Create(j).Error; err != nil {
		return nil, err
	}
	return j, nil
}

// Dispatch makes a persisted job runnable after its transaction commits.
func (e *Engine) Dispatch(j *models.Job) {
	e.Broker.Publish(Event{Type: "job", JobID: j.ID, ServerID: j.ServerID, Data: j})
	e.queue <- j.ID
}

// Start resumes interrupted jobs and launches the workers.
func (e *Engine) Start(ctx context.Context) error {
	if err := e.db.Model(&models.Job{}).Where("status = ?", models.JobRunning).
		Update("status", models.JobQueued).Error; err != nil {
		return err
	}
	var pending []models.Job
	if err := e.db.Where("status = ?", models.JobQueued).Order("id").Find(&pending).Error; err != nil {
		return err
	}
	for _, j := range pending {
		e.queue <- j.ID
	}
	for i := 0; i < e.workers; i++ {
		go e.worker(ctx)
	}
	return nil
}

func (e *Engine) Cancel(id uint) error {
	e.mu.Lock()
	job, running := e.cancels[id]
	e.mu.Unlock()
	if running {
		job.cancel()
		return nil
	}
	res := e.cancelQueued(e.db.Where("id = ?", id))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errors.New("job is not queued or running")
	}
	e.Broker.Publish(Event{Type: "job", JobID: id})
	return nil
}

func (e *Engine) cancelQueued(q *gorm.DB) *gorm.DB {
	return q.Model(&models.Job{}).Where("status = ?", models.JobQueued).
		Updates(map[string]any{"status": models.JobCanceled, "finished_at": time.Now()})
}

// CancelKinds cancels queued jobs and signals running handlers to stop. Pause
// admission first so a worker cannot start another run in the meantime.
func (e *Engine) CancelKinds(kinds map[string]bool) error {
	names := make([]string, 0, len(kinds))
	for kind := range kinds {
		names = append(names, kind)
	}
	res := e.cancelQueued(e.db.Where("kind IN ?", names))
	e.mu.Lock()
	for _, job := range e.cancels {
		if kinds[job.kind] {
			job.cancel()
		}
	}
	e.mu.Unlock()
	if res.RowsAffected != 0 {
		e.Broker.Publish(Event{Type: "job"})
	}
	return res.Error
}

// acquire takes the server for a job. When another job holds it, the job is
// parked and the worker stays free: a worker waiting here would be lost to
// every other server for as long as that job runs.
func (e *Engine) acquire(serverID, jobID uint) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.busy[serverID] {
		e.waiting[serverID] = append(e.waiting[serverID], jobID)
		return false
	}
	e.busy[serverID] = true
	return true
}

// release frees the server and puts its parked jobs back in the queue.
func (e *Engine) release(serverID uint) {
	e.mu.Lock()
	ids := e.waiting[serverID]
	delete(e.waiting, serverID)
	delete(e.busy, serverID)
	e.mu.Unlock()
	if len(ids) > 0 {
		go func() {
			for _, id := range ids {
				e.queue <- id
			}
		}()
	}
}

func (e *Engine) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-e.queue:
			e.run(ctx, id)
		}
	}
}

func (e *Engine) run(parent context.Context, id uint) {
	var j models.Job
	if err := e.db.First(&j, id).Error; err != nil || j.Status != models.JobQueued {
		return
	}
	// One job per server at a time: two rotations racing on one machine
	// would each think they own its IP.
	if j.ServerID != nil {
		sid := *j.ServerID
		if !e.acquire(sid, id) {
			return
		}
		defer e.release(sid)
		if err := e.db.First(&j, id).Error; err != nil || j.Status != models.JobQueued {
			return
		}
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	e.mu.Lock()
	e.cancels[id] = runningJob{kind: j.Kind, cancel: cancel}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.cancels, id)
		e.mu.Unlock()
	}()
	if e.isPaused(j.Kind) {
		if e.cancelQueued(e.db.Where("id = ?", id)).RowsAffected != 0 {
			e.Broker.Publish(Event{Type: "job", JobID: id, ServerID: j.ServerID})
		}
		return
	}

	now := time.Now()
	j.Status = models.JobRunning
	if j.StartedAt == nil {
		j.StartedAt = &now
	}
	claimed := e.db.Model(&j).Where("status = ?", models.JobQueued).
		Updates(map[string]any{"status": j.Status, "started_at": j.StartedAt, "error": ""})
	if claimed.Error != nil || claimed.RowsAffected == 0 {
		return
	}
	e.Broker.Publish(Event{Type: "job", JobID: j.ID, ServerID: j.ServerID, Data: j})

	r := &Run{Job: &j, e: e, state: map[string]any{}}
	_ = json.Unmarshal([]byte(j.State), &r.state)

	err := func() (err error) {
		if err := ctx.Err(); err != nil {
			return err
		}
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
				log.Printf("job %d panic: %v\n%s", id, p, debug.Stack())
			}
		}()
		return e.handlers[j.Kind](ctx, r)
	}()

	end := time.Now()
	j.FinishedAt = &end
	switch {
	case err == nil:
		j.Status = models.JobDone
		r.Logf("info", "done")
	case errors.Is(ctx.Err(), context.Canceled) && parent.Err() == nil:
		j.Status = models.JobCanceled
		j.Error = "canceled"
		r.Logf("warn", "canceled")
	case parent.Err() != nil:
		// Shutting down: leave it queued so the next start resumes it.
		e.db.Model(&j).Updates(map[string]any{"status": models.JobQueued})
		return
	default:
		j.Status = models.JobFailed
		j.Error = err.Error()
		r.Logf("error", "%v", err)
	}
	e.db.Model(&j).Updates(map[string]any{"status": j.Status, "error": j.Error, "finished_at": j.FinishedAt})
	e.Broker.Publish(Event{Type: "job", JobID: j.ID, ServerID: j.ServerID, Data: j})
	for _, f := range e.onFinish {
		go f(&j)
	}
}

// Run is a job in progress, handed to its handler.
type Run struct {
	Job   *models.Job
	e     *Engine
	mu    sync.Mutex
	state map[string]any
}

func (r *Run) Params(v any) error { return json.Unmarshal([]byte(r.Job.Params), v) }

func (r *Run) Logf(level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	l := models.JobLog{JobID: r.Job.ID, Level: level, Message: msg, CreatedAt: time.Now()}
	r.e.db.Create(&l)
	r.e.Broker.Publish(Event{Type: "log", JobID: r.Job.ID, ServerID: r.Job.ServerID, Data: l})
}

func (r *Run) Info(format string, args ...any) { r.Logf("info", format, args...) }

// Step records the current step name for the UI.
func (r *Run) Step(name string) {
	r.Job.Step = name
	r.e.db.Model(r.Job).Update("step", name)
	r.e.Broker.Publish(Event{Type: "job", JobID: r.Job.ID, ServerID: r.Job.ServerID, Data: r.Job})
	r.Info("▶ %s", name)
}

// Done reports whether a resumable step already completed in an earlier run.
func (r *Run) Done(step string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, _ := r.state["done:"+step].(bool)
	return v
}

// Mark persists that step completed.
func (r *Run) Mark(step string) { r.Set("done:"+step, true) }

func (r *Run) Set(key string, v any) {
	_ = r.setState(map[string]any{key: v})
}

// MarkWithValue checkpoints a completed step and its result together.
func (r *Run) MarkWithValue(step, key string, v any) error {
	return r.setState(map[string]any{"done:" + step: true, key: v})
}

func (r *Run) setState(values map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := maps.Clone(r.state)
	maps.Copy(next, values)
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := r.e.db.Model(r.Job).Update("state", string(b)).Error; err != nil {
		return err
	}
	r.state = next
	r.Job.State = string(b)
	return nil
}

func (r *Run) GetString(key string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, _ := r.state[key].(string)
	return s
}

// SetServer attaches the job to a server created during the job.
func (r *Run) SetServer(id uint) {
	r.Job.ServerID = &id
	r.e.db.Model(r.Job).Update("server_id", id)
}

// PublishServer tells live clients a server row changed.
func (r *Run) PublishServer(s *models.Server) {
	r.e.Broker.Publish(Event{Type: "server", ServerID: &s.ID, Data: s})
}
