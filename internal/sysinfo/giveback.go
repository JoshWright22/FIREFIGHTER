package sysinfo

import (
	"runtime/debug"
	"time"
)

// IdleAfter: a helper (an agent's MCP server, a client waiting on a job) idle this long gives its
// memory back.
const IdleAfter = 10 * time.Second

// GiveBack returns this process's idle memory: the Go heap's free pages, then its working set. What
// it still needs comes back when it is next used.
func GiveBack() {
	debug.FreeOSMemory()
	TrimSelf()
}
