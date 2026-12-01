package simulator

import (
	"sync"
)

// ParallelGroup runs fn(0) to fn(n-1) on n goroutines, none before all n are
// spawned (one closed channel releases them), and returns when all have.
func ParallelGroup(n int, fn func(i int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			fn(idx)
		}(i)
	}
	close(start)
	wg.Wait()
}
