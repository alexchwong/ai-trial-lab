package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type quitTestTransport func(*http.Request) (*http.Response, error)

func (f quitTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPackagedQuitReportsAttentionWithoutLeakingStatusBody(t *testing.T) {
	client := &http.Client{Transport: quitTestTransport(func(req *http.Request) (*http.Response, error) {
		cookie, err := req.Cookie("owner")
		if req.Method != "GET" || req.URL.Path != "/shutdown/attempt" || err != nil || cookie.Value != "owner-session" {
			return nil, errors.New("wrong status request")
		}
		body := `{"state":"attention_required","result":{"reason":"sensitive","targets":[
{"name":"private container","observed":{"outcome":"stop_incomplete"}}]}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	attempt := packagedQuit{status: func(ctx context.Context) (quitObservation, error) {
		return observeQuit(ctx, client, "http://lab.localhost/shutdown/attempt", &http.Cookie{Name: "owner", Value: "owner-session"})
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := attempt.wait(ctx, make(chan error))
	if err == nil || !strings.Contains(err.Error(), "attention_required") || !strings.Contains(err.Error(), "stop_incomplete:1") ||
		strings.Contains(err.Error(), "private container") || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("unexpected Quit diagnostic: %v", err)
	}
}

func TestPackagedQuitRequiresLauncherExit(t *testing.T) {
	attempt := packagedQuit{status: func(context.Context) (quitObservation, error) {
		return quitObservation{State: "succeeded"}, nil
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 1250*time.Millisecond)
	defer cancel()
	err := attempt.wait(ctx, make(chan error))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "last shutdown state succeeded") {
		t.Fatalf("a stop receipt without launcher exit produced %v", err)
	}
	done := make(chan error, 1)
	done <- nil
	if err := attempt.wait(t.Context(), done); err != nil {
		t.Fatalf("clean launcher exit reported %v", err)
	}
}
