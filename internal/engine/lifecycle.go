package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const StopObservationWindow = 30 * time.Second

var (
	ErrStopIncomplete = errors.New("stop_incomplete")
	ErrStopUnknown    = errors.New("stop_outcome_unknown")
	fullContainerID   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// StopResult records what was actually observed and which signal was requested.
type StopResult struct {
	Outcome  string `json:"outcome"`
	Signal   string `json:"signal,omitempty"`
	Fallback string `json:"fallback,omitempty"`
}

// StopAndObserve addresses a previously authorized full container ID. The
// caller is responsible for ownership proof and durable intent before calling.
func (e Engine) StopAndObserve(ctx context.Context, id string) (StopResult, error) {
	return e.stopAndObserve(ctx, id, StopObservationWindow)
}

func (e Engine) stopAndObserve(ctx context.Context, id string, grace time.Duration) (StopResult, error) {
	result := StopResult{Outcome: ErrStopUnknown.Error()}
	before, err := e.exactContainer(ctx, id)
	if err != nil {
		return result, fmt.Errorf("%w: %w", ErrStopUnknown, err)
	}
	if terminalContainer(before) {
		result.Outcome = "already_stopped"
		return result, nil
	}
	if !before.Running {
		return result, fmt.Errorf("%w: unexpected container state %q", ErrStopUnknown, before.State)
	}
	if err := e.canChangeOwned(ctx, "container", before.Name, before.ID); err != nil {
		return result, fmt.Errorf("%w: %v", ErrStopUnknown, err)
	}
	result.Signal, result.Fallback = gracefulSignal(before.StopSignal)
	signalCtx, cancelSignal := context.WithTimeout(ctx, StopObservationWindow)
	_, _, signalErr := e.R.Run(signalCtx, nil, "kill", "--signal", result.Signal, id)
	cancelSignal()
	if signalErr != nil {
		// A concurrent process exit may have won the race with the signal.
		observed, inspectErr := e.exactContainer(ctx, id)
		if inspectErr == nil && terminalContainer(observed) {
			result.Outcome = "stopped"
			return result, nil
		}
		return result, fmt.Errorf("%w: signal dispatch failed: %v", ErrStopUnknown, signalErr)
	}
	return e.observeStop(ctx, id, grace, result)
}

// ObserveStop gives an already signalled exact target another observation
// window. It does not change the container or dispatch another signal.
func (e Engine) ObserveStop(ctx context.Context, id string) (StopResult, error) {
	return e.observeStop(ctx, id, StopObservationWindow, StopResult{Outcome: ErrStopUnknown.Error()})
}

// ContainRuntime enforces an already-existing access revocation against an
// exact ID its caller has independently verified. It never removes objects.
func (e Engine) ContainRuntime(ctx context.Context, id string) (StopResult, error) {
	return e.sendForcedSignal(ctx, id)
}

// ForceStop dispatches the signal for an owner-confirmed exact target. The
// caller binds authority to the current preview and records intent first.
func (e Engine) ForceStop(ctx context.Context, id string) (StopResult, error) {
	result, err := e.sendForcedSignal(ctx, id)
	if err == nil && result.Outcome == "stopped" && result.Signal == "SIGKILL" {
		result.Outcome = "forced"
	}
	return result, err
}

func (e Engine) sendForcedSignal(ctx context.Context, id string) (StopResult, error) {
	result := StopResult{Outcome: ErrStopUnknown.Error()}
	before, err := e.exactContainer(ctx, id)
	if err != nil {
		return result, fmt.Errorf("%w: %v", ErrStopUnknown, err)
	}
	if terminalContainer(before) {
		result.Outcome = "already_stopped"
		return result, nil
	}
	if !before.Running {
		return result, fmt.Errorf("%w: unexpected container state %q", ErrStopUnknown, before.State)
	}
	if err := e.canChangeOwned(ctx, "container", before.Name, before.ID); err != nil {
		return result, fmt.Errorf("%w: %v", ErrStopUnknown, err)
	}
	result.Signal = "SIGKILL"
	dispatch, cancel := context.WithTimeout(ctx, 5*time.Second)
	_, _, err = e.R.Run(dispatch, nil, "kill", "--signal", result.Signal, id)
	cancel()
	if err != nil {
		now, observeErr := e.exactContainer(ctx, id)
		if observeErr == nil && terminalContainer(now) {
			result.Outcome = "stopped"
			return result, nil
		}
		return result, fmt.Errorf("%w: containment dispatch failed: %v", ErrStopUnknown, err)
	}
	return e.observeStop(ctx, id, StopObservationWindow, result)
}

func (e Engine) observeStop(ctx context.Context, id string, grace time.Duration, result StopResult) (StopResult, error) {
	wait, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		now, err := e.exactContainer(wait, id)
		if err != nil && wait.Err() == nil {
			return result, fmt.Errorf("%w: %v", ErrStopUnknown, err)
		}
		if now != nil && terminalContainer(now) {
			result.Outcome = "stopped"
			return result, nil
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return result, fmt.Errorf("%w: %v", ErrStopUnknown, ctx.Err())
			}
		case <-ticker.C:
		}
		if wait.Err() != nil {
			break
		}
	}

	// An observation started on the last tick can meet the grace deadline
	// before Docker responds. Observe once more with its own bounded context.
	final, cancelFinal := context.WithTimeout(ctx, 5*time.Second)
	defer cancelFinal()
	now, err := e.exactContainer(final, id)
	if err != nil {
		return result, fmt.Errorf("%w: %v", ErrStopUnknown, err)
	}
	if terminalContainer(now) {
		result.Outcome = "stopped"
		return result, nil
	}
	if !now.Running {
		return result, fmt.Errorf("%w: unexpected container state %q", ErrStopUnknown, now.State)
	}
	result.Outcome = ErrStopIncomplete.Error()
	return result, ErrStopIncomplete
}

// RemoveStopped refuses live and unobservable containers. Docker also rejects
// a non-forced removal if a concurrent actor starts the container after inspect.
func (e Engine) RemoveStopped(ctx context.Context, id string) error {
	c, err := e.exactContainer(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !terminalContainer(c) {
		return fmt.Errorf("%w: container %s is %s", ErrStopIncomplete, id, c.State)
	}
	if err := e.canChangeOwned(ctx, "container", c.Name, c.ID); err != nil {
		return err
	}
	if _, _, err := e.R.Run(ctx, nil, "rm", id); err != nil {
		return err
	}
	_, err = e.exactContainer(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return e.observedRemoved(ctx, "container", c.Name, c.ID)
	}
	if err != nil {
		return fmt.Errorf("observe container removal: %w", err)
	}
	return errors.New("container removal was not observed")
}

func (e Engine) exactContainer(ctx context.Context, id string) (*Container, error) {
	if !fullContainerID.MatchString(id) {
		return nil, errors.New("a full container ID is required")
	}
	c, err := e.ContainerState(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.ID != id {
		return nil, errors.New("container identity differs from the requested ID")
	}
	return c, nil
}

func terminalContainer(c *Container) bool {
	return !c.Running && (c.State == "created" || c.State == "exited" || c.State == "dead")
}

// Linux signal numbering is fixed for ATL's supported amd64 and arm64 engines.
// Non-terminating job-control signals and unknown signal spellings fall back.
var gracefulSignals = []string{
	1: "HUP", 2: "INT", 3: "QUIT", 4: "ILL", 5: "TRAP", 6: "ABRT", 7: "BUS", 8: "FPE",
	10: "USR1", 11: "SEGV", 12: "USR2", 13: "PIPE", 14: "ALRM", 15: "TERM",
	16: "STKFLT", 24: "XCPU", 25: "XFSZ", 26: "VTALRM", 27: "PROF", 29: "IO", 30: "PWR", 31: "SYS",
}

func gracefulSignal(raw string) (signal, fallback string) {
	configured := strings.TrimSpace(strings.ToUpper(raw))
	if configured == "" {
		return "SIGTERM", ""
	}
	name := strings.TrimPrefix(configured, "SIG")
	if n, err := strconv.Atoi(configured); err == nil {
		if n > 0 && n < len(gracefulSignals) && gracefulSignals[n] != "" {
			return "SIG" + gracefulSignals[n], ""
		}
		if n >= 34 && n <= 64 {
			return strconv.Itoa(n), ""
		}
	}
	for _, allowed := range gracefulSignals {
		if allowed != "" && name == allowed {
			return "SIG" + name, ""
		}
	}
	return "SIGTERM", "configured stop signal is unknown or unsafe for graceful termination"
}
