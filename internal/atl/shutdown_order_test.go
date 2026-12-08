package atl

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestStopOrderKeepsProviderForSurvivingCycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	releaseCycle := make(chan struct{})
	cycleStarted := make(chan int, 2)
	var mu sync.Mutex
	stopped := make([]bool, 5)
	stillRunning := errors.New("writer ignored the signal")
	done := make(chan []error, 1)
	go func() {
		done <- stopInDependencyOrder(ctx, [][]int{{1, 2}, {0}, nil, {4}, nil}, func(ctx context.Context, i int) error {
			if i == 0 || i == 1 {
				cycleStarted <- i
				select {
				case <-releaseCycle:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if i == 1 {
				return stillRunning
			}
			mu.Lock()
			defer mu.Unlock()
			if i == 4 && !stopped[3] {
				return errors.New("provider was stopped before its consumer")
			}
			stopped[i] = true
			return nil
		})
	}()
	for range 2 {
		select {
		case <-cycleStarted:
		case <-ctx.Done():
			t.Fatal("cycle members did not receive overlapping observation windows")
		}
	}
	close(releaseCycle)
	outcomes := <-done
	if outcomes[0] != nil || !errors.Is(outcomes[1], stillRunning) ||
		!errors.Is(outcomes[2], errShutdownDependency) || outcomes[3] != nil || outcomes[4] != nil || stopped[2] {
		t.Fatalf("unexpected stop outcomes: %+v, stopped %v", outcomes, stopped)
	}
}
