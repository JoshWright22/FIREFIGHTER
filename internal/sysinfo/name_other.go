//go:build !windows

package sysinfo

import "github.com/shirou/gopsutil/v4/process"

// nameOf is a process's program name.
func nameOf(p *process.Process) (string, error) { return p.Name() }
