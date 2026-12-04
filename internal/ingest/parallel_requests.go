package ingest

import (
	"context"
	"sync"
)

// requestInParallel runs do for each job of todo with workers workers and
// streams the outcomes. A per-video backend step (on-screen text, SPEC
// §8.12; faces, §8.14) sends its requests through it and keeps the store
// writes on the calling goroutine: one writer, no concurrent SQLite
// transactions. A cancelled context stops the workers from starting a new
// job; the channel closes when every started job has returned.
func requestInParallel[J, O any](ctx context.Context, workers int, todo []J, do func(J) O) <-chan O {
	jobs := make(chan J)
	out := make(chan O)
	var wg sync.WaitGroup
	for range max(workers, 1) {
		wg.Go(func() {
			for job := range jobs {
				out <- do(job)
			}
		})
	}
	go func() {
		defer close(jobs)
		for _, job := range todo {
			select {
			case jobs <- job:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(out)
	}()
	return out
}
