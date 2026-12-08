// Test-only delayed-flush process for the guarded Docker lifecycle suite.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	seen := make(chan os.Signal, 1)
	signal.Notify(seen, syscall.SIGTERM, syscall.SIGUSR1)
	fmt.Println("writer-ready")
	if len(os.Args) == 2 && os.Args[1] == "ignore" {
		for sig := range seen {
			fmt.Println("writer-ignored:", sig)
		}
		return
	}
	sig := <-seen
	time.Sleep(150 * time.Millisecond)
	f, err := os.OpenFile("/data/flush.txt", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = fmt.Fprintln(f, sig)
	}
	if err == nil {
		err = f.Sync()
	}
	if f != nil {
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
