//go:build !windows

package sysinfo

// AgentProg is a process an agent CLI started (or the CLI itself), outside any job.
type AgentProg struct {
	Root        int
	RootCreated int64
	PID         int
	GB          float64
}

// AgentPrograms is measured on Windows only for now.
func AgentPrograms([]string) []AgentProg { return nil }
