package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// Handler runs one job. A returned error means the job is retried later.
type Handler func(ctx context.Context, payload []byte) error

// Worker runs queued jobs with their type's handler. It doesn't poll: it
// looks for work when Wake is called and when a waiting job comes due, so a
// quiet app sends the database no queries and Neon can let it sleep.
//
// This relies on jobs being queued by the same process that runs the worker,
// which holds while the API runs on one machine.
type Worker struct {
	store    *Store
	handlers map[string]Handler
	logger   *slog.Logger
	wake     chan struct{}
}

func NewWorker(store *Store, logger *slog.Logger) *Worker {
	return &Worker{store: store, handlers: map[string]Handler{}, logger: logger, wake: make(chan struct{}, 1)}
}

// Wake tells the worker a job was queued. It never blocks, and calls that
// arrive while the worker is busy still lead to one more look.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// retryLookup is how long to wait before asking again when the database
// couldn't say when the next job is due.
const retryLookup = time.Minute

func (w *Worker) Handle(jobType string, h Handler) {
	w.handlers[jobType] = h
}

// Run processes jobs until ctx is cancelled. It's started as a goroutine
// next to the HTTP server.
func (w *Worker) Run(ctx context.Context) {
	if err := w.store.resetStuck(ctx); err != nil {
		w.logger.Error("reset stuck jobs", "error", err)
	}

	for {
		// Drain everything that's due, then sleep until the next job is.
		for w.processNextJob(ctx) {
		}

		wait := time.Duration(-1)
		next, err := w.store.nextRunAt(ctx)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				w.logger.Error("find next job", "error", err)
			}
			wait = retryLookup
		case next != nil:
			wait = max(time.Until(*next), 0)
		}

		var due <-chan time.Time
		var timer *time.Timer
		if wait >= 0 {
			timer = time.NewTimer(wait)
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-w.wake:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// processNextJob runs one job and reports whether there was one to run.
func (w *Worker) processNextJob(ctx context.Context) bool {
	job, err := w.store.claim(ctx)
	if err != nil {
		if ctx.Err() == nil {
			w.logger.Error("claim job", "error", err)
		}
		return false
	}
	if job == nil {
		return false
	}

	log := w.logger.With("job_id", job.ID, "job_type", job.Type, "attempt", job.Attempts)
	start := time.Now()

	err = w.run(ctx, job)
	if err != nil {
		log.Error("job failed", "error", err, "duration_ms", time.Since(start).Milliseconds())
		if err := w.store.markFailed(ctx, job, err); err != nil {
			log.Error("mark job failed", "error", err)
		}
		return true
	}

	log.Info("job done", "duration_ms", time.Since(start).Milliseconds())
	if err := w.store.markDone(ctx, job.ID); err != nil {
		log.Error("mark job done", "error", err)
	}
	return true
}

func (w *Worker) run(ctx context.Context, job *Job) (err error) {
	h, ok := w.handlers[job.Type]
	if !ok {
		return fmt.Errorf("no handler for job type %q", job.Type)
	}
	// A panicking job shouldn't take the whole API down with it.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("job panicked: %v", r)
		}
	}()

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return h(ctx, job.Payload)
}
