package stop_order_finite_workers

import (
	"context"
	"sync"
)

// FinitePool models a dispatcher that closes its finite work queue. Workers
// inspect the context, but the owner can join them before deferred cleanup.
func FinitePool(parent context.Context, tasks []func()) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	jobs := make(chan func())
	var wg sync.WaitGroup
	wg.Go(func() {
		for job := range jobs {
			if ctx.Err() == nil {
				job()
			}
		}
	})
	go func() {
		defer close(jobs)
		for _, job := range tasks {
			select {
			case jobs <- job:
			case <-ctx.Done():
				return
			}
		}
	}()
	wg.Wait()
}

// FiniteAnalysis also allows a worker to cancel from an error path.
func FiniteAnalysis(parent context.Context, analyze func() error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	ready := make(chan struct{})
	close(ready)
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-ctx.Done():
			return
		case <-ready:
		}
		if analyze() != nil {
			cancel()
		}
	})
	wg.Wait()
}

// Blocked demonstrates a genuine wait-before-stop cycle when the parent
// remains active. Only the cancel deferred by the owner can release the worker.
func Blocked(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { <-ctx.Done() })
	wg.Wait()
}
