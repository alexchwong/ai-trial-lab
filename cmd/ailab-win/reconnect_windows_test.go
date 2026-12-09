package main

import (
	"errors"
	"testing"
)

func TestSameGenerationReconnectAfterChildExit(t *testing.T) {
	child := make(chan error, 1)
	child <- errors.New("the lab supervisor is already running for this user")
	if err := finishReadyLaunch(child); err != nil {
		t.Fatalf("readiness before observing the losing child exit: %v", err)
	}
	if err := finishReadyLaunch(nil); err != nil {
		t.Fatalf("readiness after observing the losing child exit: %v", err)
	}
}
