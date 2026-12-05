//go:build !windows

// Command ailab-win is the Windows launcher; on other platforms use ailab.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "ailab-win is the Windows launcher; on macOS and Linux run ailab")
	os.Exit(2)
}
