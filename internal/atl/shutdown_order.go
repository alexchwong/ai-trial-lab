package atl

import (
	"context"
	"errors"
	"sync"
)

var errShutdownDependency = errors.New("a dependent runtime has not been observed stopped")

// stopInDependencyOrder runs one attempt against an already verified inventory.
// An edge from a consumer to a provider keeps the provider running until the
// entire consumer group is observed stopped. Cycles stop as one group.
func stopInDependencyOrder(ctx context.Context, providers [][]int, stop func(context.Context, int) error) []error {
	groups, membership := shutdownGroups(providers)
	consumers := make([][]int, len(groups))
	for consumer, deps := range providers {
		for _, provider := range deps {
			from, to := membership[consumer], membership[provider]
			if from != to {
				consumers[to] = append(consumers[to], from)
			}
		}
	}
	attempted := make([]bool, len(groups))
	stopped := make([]bool, len(groups))
	outcomes := make([]error, len(providers))
	for i := range outcomes {
		outcomes[i] = errShutdownDependency
	}
	for ctx.Err() == nil {
		var wave []int
		for group := range groups {
			if attempted[group] {
				continue
			}
			blocked := false
			for _, consumer := range consumers[group] {
				blocked = blocked || !stopped[consumer]
			}
			if blocked {
				continue
			}
			attempted[group] = true
			wave = append(wave, group)
		}
		if len(wave) == 0 {
			break
		}
		var running sync.WaitGroup
		for _, group := range wave {
			for _, member := range groups[group] {
				running.Add(1)
				go func() {
					defer running.Done()
					outcomes[member] = stop(ctx, member)
				}()
			}
		}
		running.Wait()
		for _, group := range wave {
			allStopped := true
			for _, member := range groups[group] {
				allStopped = allStopped && outcomes[member] == nil
			}
			stopped[group] = allStopped
		}
	}
	return outcomes
}

// shutdownGroups condenses cycles using strongly connected components.
func shutdownGroups(links [][]int) ([][]int, []int) {
	var groups [][]int
	membership := make([]int, len(links))
	visitedAt := make([]int, len(links))
	stacked := make([]bool, len(links))
	var stack []int
	next := 1
	var visit func(int) int
	visit = func(node int) int {
		visitedAt[node] = next
		next++
		lowest := visitedAt[node]
		stack = append(stack, node)
		stacked[node] = true
		for _, dep := range links[node] {
			if visitedAt[dep] == 0 {
				lowest = min(lowest, visit(dep))
			} else if stacked[dep] {
				lowest = min(lowest, visitedAt[dep])
			}
		}
		if lowest == visitedAt[node] {
			var group []int
			for {
				last := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				stacked[last] = false
				membership[last] = len(groups)
				group = append(group, last)
				if last == node {
					break
				}
			}
			groups = append(groups, group)
		}
		return lowest
	}
	for node := range links {
		if visitedAt[node] == 0 {
			visit(node)
		}
	}
	return groups, membership
}
