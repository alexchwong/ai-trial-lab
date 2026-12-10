package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// A start without a finish identifies the phase still in progress when CI stops.
func wslPhase(phase string, cycle int) func() {
	started := time.Now()
	emit := func(event string) {
		now := time.Now()
		fmt.Printf("ATL_WSL_TIMING {\"event\":%q,\"phase\":%q,\"cycle\":%d,\"elapsed_ms\":%d,\"utc\":%q}\n",
			event, phase, cycle, now.Sub(started).Milliseconds(), now.UTC().Format(time.RFC3339Nano))
	}
	emit("start")
	return func() { emit("finish") }
}

// Stream fixture progress while the guest is working. The route wrapper relays
// timing records and redacts the transcript before it is published.
func streamWSLFixture(fixture, action string, args ...string) (string, error) {
	cmd := exec.Command("wsl.exe", append([]string{"-d", labDistro, "--cd", "~", "--exec",
		"/usr/bin/python3", "-I", fixture, action, generationExecutable()}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	var output bytes.Buffer
	stream := io.MultiWriter(os.Stdout, &output)
	cmd.Stdout, cmd.Stderr = stream, stream
	err := cmd.Run()
	return output.String(), err
}
