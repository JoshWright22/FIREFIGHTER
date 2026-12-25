//go:build !windows

package sysinfo

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// CanTrim: only Windows can move a suspended process's memory out of RAM from outside (see Trim).
// Elsewhere a stopped process keeps its RAM unless the kernel happens to swap it.
const CanTrim = false

func Trim(int) error { return errors.ErrUnsupported }

// Linux and macOS count their own file cache as available memory already, and there is no local
// VM whose cache hides from the host the way WSL2's does.
func vmHost() float64                       { return 0 }
func vmGuest() (name, info string, ok bool) { return "", "", false }
func vmReclaim(string) error                { return errors.ErrUnsupported }

// VMCPUSeconds and WSLJob: no WSL outside Windows.
func VMCPUSeconds() float64               { return 0 }
func WSLJob(string, WSLAction, int) error { return errors.ErrUnsupported }

// volume is the mount point a path is on: the highest folder still on the same device.
func volume(abs string) string {
	dev := func(p string) (uint64, bool) {
		fi, err := os.Stat(p)
		if err != nil {
			return 0, false
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, false
		}
		return uint64(st.Dev), true // Dev is int32 on macOS
	}
	p := abs
	for {
		if _, err := os.Stat(p); err == nil {
			break
		}
		if filepath.Dir(p) == p {
			return p
		}
		p = filepath.Dir(p) // a folder that doesn't exist yet: its nearest real parent
	}
	want, ok := dev(p)
	for ok {
		up := filepath.Dir(p)
		if d, ok2 := dev(up); up == p || !ok2 || d != want {
			break
		}
		p = up
	}
	return p
}

// PageReads: Windows only (elsewhere the RAM floor and the kernel's own pressure handle paging).
func PageReads() (uint64, bool) { return 0, false }

// Squeeze, Unsqueeze and ForegroundHung: Windows only (elsewhere the kernel's memory pressure and
// a suspend cover it).
func Squeeze(int, float64) (uint64, error) { return 0, errors.ErrUnsupported }
func Unsqueeze(int) error                  { return errors.ErrUnsupported }
func ForegroundHung() bool                 { return false }

// InJob and StartOutsideJobs: Job Objects are Windows'.
func InJob(int) bool                        { return false }
func StartOutsideJobs(string, string) error { return errors.ErrUnsupported }

// PrivateGB: Windows' commit; elsewhere 0 (the RAM rules cover it).
func PrivateGB([]int) float64 { return 0 }

// TrimSelf: the kernel reclaims an idle process's pages by itself here.
func TrimSelf() {}
