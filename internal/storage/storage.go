// Package storage measures disk use (spec §8): bounded, cancellable scans
// that do not follow symlinks, deduplicated by filesystem identity, with
// logical and allocated sizes reported separately.
package storage

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ScanResult is one folder's measurement.
type ScanResult struct {
	Path           string `json:"path"`
	LogicalBytes   int64  `json:"logical_bytes"`
	AllocatedBytes int64  `json:"allocated_bytes"`
	Files          int64  `json:"files"`
	HardlinkDupes  int64  `json:"hardlink_duplicates"`
	Truncated      bool   `json:"truncated"`
	Cancelled      bool   `json:"cancelled"`
	MeasuredAt     string `json:"measured_at"`
	Errors         int64  `json:"errors"`
}

// Limits bound a scan.
type Limits struct {
	MaxFiles int64
	MaxTime  time.Duration
	Exclude  []string // e.g. an engine's backing disk
}

type ident struct{ dev, ino uint64 }

// Scan walks root once. Files already counted elsewhere (seen) are
// skipped so totals across folders are deduplicated.
func Scan(ctx context.Context, root string, lim Limits, seen map[ident]bool) ScanResult {
	res := ScanResult{Path: root}
	if seen == nil {
		seen = map[ident]bool{}
	}
	deadline := time.Time{}
	if lim.MaxTime > 0 {
		deadline = time.Now().Add(lim.MaxTime)
	}
	stop := errors.New("stop")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			res.Errors++
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		select {
		case <-ctx.Done():
			res.Cancelled = true
			return stop
		default:
		}
		for _, ex := range lim.Exclude {
			if p == ex {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if d.Type()&fs.ModeSymlink != 0 || !(d.Type().IsRegular() || d.IsDir()) {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			res.Errors++
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			id := ident{uint64(st.Dev), uint64(st.Ino)}
			if seen[id] {
				res.HardlinkDupes++
				return nil
			}
			seen[id] = true
			res.AllocatedBytes += int64(st.Blocks) * 512
		}
		res.LogicalBytes += info.Size()
		res.Files++
		if (lim.MaxFiles > 0 && res.Files >= lim.MaxFiles) || (!deadline.IsZero() && time.Now().After(deadline)) {
			res.Truncated = true
			return stop
		}
		return nil
	})
	if err != nil && !errors.Is(err, stop) {
		res.Errors++
	}
	res.MeasuredAt = time.Now().UTC().Format(time.RFC3339)
	return res
}

// NewSeen returns a dedup set shared across scans.
func NewSeen() map[ident]bool { return map[ident]bool{} }

// Capacity reports guest and host free space separately (WSL note in §8).
type Capacity struct {
	GuestFreeBytes  int64  `json:"guest_free_bytes"`
	GuestTotalBytes int64  `json:"guest_total_bytes"`
	HostFreeBytes   int64  `json:"host_free_bytes,omitempty"`
	HostNote        string `json:"host_note,omitempty"`
}

// MeasureCapacity measures dataDir and, inside WSL, the Windows drive.
func MeasureCapacity(dataDir string, wsl bool) Capacity {
	c := Capacity{}
	var st syscall.Statfs_t
	if syscall.Statfs(dataDir, &st) == nil {
		c.GuestFreeBytes = int64(st.Bavail) * int64(st.Bsize)
		c.GuestTotalBytes = int64(st.Blocks) * int64(st.Bsize)
	}
	if wsl {
		if syscall.Statfs("/mnt/c", &st) == nil {
			c.HostFreeBytes = int64(st.Bavail) * int64(st.Bsize)
		}
		c.HostNote = "Deleting files inside the lab frees space in its Linux disk first; Windows free space may not grow until the virtual disk is compacted. The lab does not compact it automatically."
	}
	return c
}

// Exists reports whether a path exists without following a final symlink.
func Exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
