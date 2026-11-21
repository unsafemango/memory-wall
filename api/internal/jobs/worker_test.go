package jobs

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestWorkerWakesWhenNeeded checks the worker runs a job as soon as it's
// woken, and a delayed job when it comes due, without polling in between.
func TestWorkerWakesWhenNeeded(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set, skipping database test")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(db.Close)

	// The worker takes any due job, so don't run next to someone else's.
	var others int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE status IN ('pending', 'running')`).Scan(&others); err != nil {
		t.Fatal(err)
	}
	if others > 0 {
		t.Skip("other jobs are waiting in this database")
	}

	const jobType = "worker_wake_test"
	t.Cleanup(func() { db.Exec(context.Background(), `DELETE FROM jobs WHERE type = $1`, jobType) })

	ran := make(chan time.Time, 4)
	store := NewStore(db)
	worker := NewWorker(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	worker.Handle(jobType, func(ctx context.Context, payload []byte) error {
		ran <- time.Now()
		return nil
	})
	go worker.Run(ctx)
	time.Sleep(200 * time.Millisecond)

	// Queued, then woken: runs straight away.
	if err := store.Enqueue(ctx, jobType, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	worker.Wake()
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("a woken worker should run the job right away")
	}

	// A job due later runs when it's due, not before.
	start := time.Now()
	if _, err := db.Exec(ctx, `INSERT INTO jobs (type, payload, run_at) VALUES ($1, '{}', now() + interval '1500 milliseconds')`, jobType); err != nil {
		t.Fatal(err)
	}
	worker.Wake()
	select {
	case at := <-ran:
		if waited := at.Sub(start); waited < time.Second {
			t.Fatalf("ran after %v, before it was due", waited)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("the delayed job never ran")
	}
}
