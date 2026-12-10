package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// The Windows harness observes the admitted Stop all attempt through the
// authenticated session while also requiring the launcher to exit cleanly.
type packagedQuit struct {
	status func(context.Context) (quitObservation, error)
}

type quitObservation struct {
	State  string `json:"state"`
	Result struct {
		Reason  string `json:"reason"`
		Targets []struct {
			Observed struct {
				Outcome string `json:"outcome"`
			} `json:"observed"`
		} `json:"targets"`
	} `json:"result"`
}

func (q packagedQuit) wait(ctx context.Context, done <-chan error) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	last := "accepted"
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return fmt.Errorf("launcher remained after authenticated Quit (last shutdown state %s): %w", last, ctx.Err())
		case <-ticker.C:
		}
		if q.status == nil {
			continue
		}
		observation, err := q.status(ctx)
		if err != nil {
			// Successful shutdown closes the management listener as it drains
			// the launcher. Keep waiting for the exact launch process.
			continue
		}
		switch observation.State {
		case "running", "succeeded":
			last = observation.State
		case "attention_required", "interrupted", "cancelled":
			outcomes := make(map[string]int)
			for _, target := range observation.Result.Targets {
				switch value := target.Observed.Outcome; value {
				case "stopped", "already_stopped", "stopped_externally", "forced",
					"stop_incomplete", "stop_outcome_unknown", "not_yet_stopped":
					outcomes[value]++
				default:
					outcomes["unrecognized"]++
				}
			}
			reason := ""
			switch observation.Result.Reason {
			case "The complete shutdown inventory could not be verified.",
				"The shutdown attempt could not be verified. Observe the recorded targets before continuing.",
				"the selected engine and ownership claim could not be verified",
				"the complete container inventory could not be observed",
				"the complete container inventory could not be parsed",
				"the engine contains an ATL-pattern container without a recorded shutdown target",
				"a planned container could not be verified as stopped":
				reason = " " + observation.Result.Reason
			}
			return fmt.Errorf("authenticated Quit reported %s (target outcomes %v)%s", observation.State, outcomes, reason)
		}
	}
}

func observeQuit(ctx context.Context, client *http.Client, statusURL string, cookie *http.Cookie) (quitObservation, error) {
	var state quitObservation
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probe, http.MethodGet, statusURL, nil)
	if err != nil {
		return state, err
	}
	req.AddCookie(cookie)
	resp, err := client.Do(req)
	if err != nil {
		return state, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return state, errors.New("shutdown attempt status was unavailable")
	}
	err = json.NewDecoder(resp.Body).Decode(&state)
	return state, err
}
