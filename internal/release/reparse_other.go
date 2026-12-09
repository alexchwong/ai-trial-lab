//go:build !windows

package release

import "io/fs"

func isReparsePoint(fs.FileInfo) bool { return false }
