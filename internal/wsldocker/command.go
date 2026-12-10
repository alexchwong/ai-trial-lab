// Package wsldocker shares the guest Docker invocation between the Windows
// launcher and the Linux supervisor on the existing-WSL route.
package wsldocker

import _ "embed"

const ExistingEnv = "ATL_WSL_EXISTING_DOCKER"

//go:embed docker_path.py
var invocation string

// Command returns an invocation that resolves Docker inside the guest, then
// replaces itself with Docker without involving a shell.
func Command(binary string, args []string) (string, []string) {
	return "/usr/bin/python3", append([]string{"-I", "-c", invocation, binary}, args...)
}
