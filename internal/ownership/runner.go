package ownership

import (
	"context"
	"errors"
	"io"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// ClaimedRunner gives ordinary runtime and transfer effects a common claim
// recheck. Claim recovery uses its separately admitted underlying runner.
// Unrecognised commands require proof before execution.
type ClaimedRunner struct {
	Underlying engine.Runner
	Store      *store.Store
}

func (r ClaimedRunner) Run(ctx context.Context, input []byte, args ...string) ([]byte, []byte, error) {
	if err := r.authorize(ctx, args); err != nil {
		return nil, nil, err
	}
	return r.Underlying.Run(ctx, input, args...)
}

func (r ClaimedRunner) Stream(ctx context.Context, args ...string) (io.WriteCloser, io.ReadCloser, func() error, error) {
	if err := r.authorize(ctx, args); err != nil {
		return nil, nil, nil, err
	}
	underlying, ok := r.Underlying.(engine.Streamer)
	if !ok {
		return nil, nil, nil, errors.New("engine stream is unavailable")
	}
	return underlying.Stream(ctx, args...)
}

func (r ClaimedRunner) StreamOutput(ctx context.Context, args ...string) (io.ReadCloser, io.ReadCloser, func() error, error) {
	if err := r.authorize(ctx, args); err != nil {
		return nil, nil, nil, err
	}
	underlying, ok := r.Underlying.(engine.OutputStreamer)
	if !ok {
		return nil, nil, nil, errors.New("engine output stream is unavailable")
	}
	return underlying.StreamOutput(ctx, args...)
}

func (r ClaimedRunner) authorize(ctx context.Context, args []string) error {
	if readOnlyCommand(args) {
		return nil
	}
	if _, err := VerifyEstablished(ctx, engine.Engine{R: r.Underlying}, r.Store); err != nil {
		return errors.New("lab_engine_conflict: the lab claim could not be verified before an engine effect")
	}
	return nil
}

func readOnlyCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "info", "version", "inspect", "ps", "logs":
		return true
	}
	if len(args) < 2 {
		return false
	}
	switch args[0] {
	case "context":
		return args[1] == "inspect" || args[1] == "show" || args[1] == "ls"
	case "container", "network", "image", "volume":
		return args[1] == "inspect" || args[1] == "ls"
	case "system":
		return args[1] == "df"
	}
	return false
}
