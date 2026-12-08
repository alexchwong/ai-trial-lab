package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

type lifecycleRunner struct {
	id, inspectedID, configured string
	running, exitOnSignal       bool
	failInspectionAfterSignal   bool
	signalled                   bool
	removed                     bool
	signals                     []string
	mutations                   []string
}

func (r *lifecycleRunner) Run(_ context.Context, _ []byte, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "container":
		if r.removed {
			return nil, nil, errors.New("No such container")
		}
		if r.signalled && r.failInspectionAfterSignal {
			return nil, nil, errors.New("daemon unavailable")
		}
		state := "exited"
		if r.running {
			state = "running"
		}
		id := r.id
		if r.inspectedID != "" {
			id = r.inspectedID
		}
		return []byte(fmt.Sprintf(`[{"Id":%q,"Config":{"StopSignal":%q},"State":{"Status":%q,"Running":%t}}]`, id, r.configured, state, r.running)), nil, nil
	case "kill":
		r.mutations = append(r.mutations, args[0])
		r.signals = append(r.signals, args[2])
		r.signalled = true
		if r.exitOnSignal {
			r.running = false
		}
		if args[1] != "--signal" || args[3] != r.id || len(args) != 4 {
			return nil, nil, errors.New("unexpected signal target")
		}
		return nil, nil, nil
	case "rm":
		r.mutations = append(r.mutations, args[0])
		if r.running || len(args) != 2 || args[1] != r.id {
			return nil, nil, errors.New("unexpected removal")
		}
		r.removed = true
		return nil, nil, nil
	default:
		r.mutations = append(r.mutations, args[0])
		return nil, nil, fmt.Errorf("unexpected command %s", args[0])
	}
}

func TestStopAndObserveDispatchesOneGracefulSignal(t *testing.T) {
	for _, tc := range []struct {
		configured, signal string
		fallback           bool
	}{
		{"", "SIGTERM", false},
		{"sigusr1", "SIGUSR1", false},
		{"12", "SIGUSR2", false},
		{"SIGKILL", "SIGTERM", true},
		{"19", "SIGTERM", true},
		{"invalid", "SIGTERM", true},
	} {
		t.Run(tc.configured, func(t *testing.T) {
			r := &lifecycleRunner{id: strings.Repeat("a", 64), configured: tc.configured, running: true, exitOnSignal: true}
			e := Engine{R: r}
			got, err := e.StopAndObserve(context.Background(), r.id)
			if err != nil || got.Outcome != "stopped" || got.Signal != tc.signal || (got.Fallback != "") != tc.fallback ||
				!slices.Equal(r.signals, []string{tc.signal}) {
				t.Fatalf("stop %+v, signals %v, error %v", got, r.signals, err)
			}
			if err := e.RemoveStopped(context.Background(), r.id); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(r.mutations, []string{"kill", "rm"}) {
				t.Fatalf("unexpected mutations: %v", r.mutations)
			}
		})
	}
}

func TestStopAndObservePreservesUnconfirmedTargets(t *testing.T) {
	for _, tc := range []struct {
		name, observed  string
		inspectionFails bool
		want            error
		signals         int
	}{
		{name: "unresponsive", want: ErrStopIncomplete, signals: 1},
		{name: "inspection failed after signal", inspectionFails: true, want: ErrStopUnknown, signals: 1},
		{name: "different identity", observed: strings.Repeat("b", 64), want: ErrStopUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &lifecycleRunner{id: strings.Repeat("a", 64), inspectedID: tc.observed, running: true, failInspectionAfterSignal: tc.inspectionFails}
			e := Engine{R: r}
			got, err := e.stopAndObserve(context.Background(), r.id, 5*time.Millisecond)
			if !errors.Is(err, tc.want) || got.Outcome != tc.want.Error() || len(r.signals) != tc.signals {
				t.Fatalf("stop %+v, signals %v, error %v", got, r.signals, err)
			}
			if err := e.RemoveStopped(context.Background(), r.id); err == nil || len(r.mutations) != tc.signals {
				t.Fatalf("unconfirmed target was not preserved: mutations %v, error %v", r.mutations, err)
			}
		})
	}
}

func TestObserveStopDoesNotSendAnotherSignal(t *testing.T) {
	r := &lifecycleRunner{id: strings.Repeat("a", 64), running: true}
	e := Engine{R: r}
	if _, err := e.stopAndObserve(t.Context(), r.id, time.Millisecond); !errors.Is(err, ErrStopIncomplete) {
		t.Fatalf("expected an unresponsive target, got %v", err)
	}
	r.running = false
	result, err := e.ObserveStop(t.Context(), r.id)
	if err != nil || result.Outcome != "stopped" || !slices.Equal(r.signals, []string{"SIGTERM"}) {
		t.Fatalf("Wait outcome %+v, signals %v, error %v", result, r.signals, err)
	}
}

func TestContainRuntimeRequiresExactIDAndOnlySendsSignal(t *testing.T) {
	r := &lifecycleRunner{id: strings.Repeat("a", 64), running: true, exitOnSignal: true}
	e := Engine{R: r}
	if _, err := e.ContainRuntime(t.Context(), "runtime"); !errors.Is(err, ErrStopUnknown) || len(r.mutations) != 0 {
		t.Fatalf("name was accepted: mutations %v, error %v", r.mutations, err)
	}
	result, err := e.ContainRuntime(t.Context(), r.id)
	if err != nil || result.Outcome != "stopped" || !slices.Equal(r.signals, []string{"SIGKILL"}) ||
		!slices.Equal(r.mutations, []string{"kill"}) {
		t.Fatalf("containment outcome %+v, mutations %v, error %v", result, r.mutations, err)
	}
}
