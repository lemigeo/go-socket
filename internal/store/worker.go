package store

import (
	"context"
	"io"
	"log/slog"
	"time"
)

const opTimeout = 5 * time.Second

// Worker runs database jobs on one goroutine, in the order they were
// submitted, so the lobby never waits for the database and a player's
// requests (leave, then join) reach it in order. A job gets a context with a
// timeout of its own.
type Worker struct {
	log  *slog.Logger
	jobs chan func(ctx context.Context)
}

// NewWorker creates a Worker with room for queue pending jobs.
func NewWorker(queue int, log *slog.Logger) *Worker {
	if queue <= 0 {
		queue = 4096
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Worker{log: log, jobs: make(chan func(ctx context.Context), queue)}
}

// Submit queues a job. It returns false, without queueing, when the queue is full.
func (w *Worker) Submit(job func(ctx context.Context)) bool {
	select {
	case w.jobs <- job:
		return true
	default:
		return false
	}
}

// Run executes jobs until ctx is cancelled, then runs what is still queued
// and returns. Jobs submitted after Run has returned are never run.
func (w *Worker) Run(ctx context.Context) {
	for {
		select {
		case job := <-w.jobs:
			w.run(job)
		case <-ctx.Done():
			for {
				select {
				case job := <-w.jobs:
					w.run(job)
				default:
					return
				}
			}
		}
	}
}

func (w *Worker) run(job func(ctx context.Context)) {
	// Not derived from Run's context: a cancelled context must not turn the
	// final flush into a pile of failures.
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	job(ctx)
}
