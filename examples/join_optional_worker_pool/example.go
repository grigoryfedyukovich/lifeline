package join_optional_worker_pool

import "sync"

// StartJoined models a serial fallback and an optional worker pool. Workers
// only start after the queue is non-nil, so the queue guard cannot skip Wait
// after a start.
func StartJoined(workers int, work func()) {
	var wg sync.WaitGroup
	var jobs chan func()
	if workers <= 1 {
		work()
	} else {
		jobs = make(chan func(), workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for job := range jobs {
					job()
				}
			}()
		}
		jobs <- work
	}
	if jobs != nil {
		close(jobs)
		wg.Wait()
	}
}

// StartPartial has an early exit after workers start and before the join.
func StartPartial(parallel, interrupted bool) {
	var wg sync.WaitGroup
	var jobs chan struct{}
	if parallel {
		jobs = make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
			}
		}()
	}
	if interrupted {
		return
	}
	if jobs != nil {
		close(jobs)
		wg.Wait()
	}
}
