package daemon

// A job that comes back keeps the time it waited. An agent's shell stops a command at its time limit
// (2 minutes, 30, 120), and the `firefighter run` waiting in line dies with it: its job left the
// line, the agent submitted it again, and it started from the back. In the week to 12/27, 107 jobs
// came back within 30 minutes this way: they had waited 2,296 minutes and waited 2,377 more, and 14
// of them had already passed order.max_wait_minutes, so were next among their bid when they left.

import (
	"time"

	"github.com/JoshWright22/firefighter/internal/policy"
)

const (
	comebackWithin = 30 * time.Minute // how long a place is remembered after its client stopped
	comebackLeast  = time.Minute      // a shorter wait isn't worth remembering
)

// leftLine is a wait whose client stopped before the job started.
type leftLine struct {
	waited time.Duration
	at     time.Time
}

// comebackKey: the same project, name and command.
func comebackKey(t *policy.Ticket) string { return histKey(t) + "|" + t.Name }

// noteLeft remembers how long j had waited, when it is its client that stopped (not a cancel someone
// asked for: that job isn't wanted any more). The human's own jobs aren't an agent's to pick up.
func (d *Daemon) noteLeft(j *job, now time.Time) {
	for key, left := range d.left {
		if now.Sub(left.at) > comebackWithin {
			delete(d.left, key)
		}
	}
	waited := now.Sub(j.Created)
	if j.State != "waiting" || j.human || waited < comebackLeast {
		return
	}
	if d.left == nil {
		d.left = map[string]leftLine{}
	}
	key := comebackKey(j.Ticket)
	if d.left[key].waited < waited {
		d.left[key] = leftLine{waited, now}
	}
}

// comeBack gives a new ticket the wait its earlier self lost, once. The time between the two doesn't
// count, so leaving the line never beats staying in it.
func (d *Daemon) comeBack(t *policy.Ticket, now time.Time) {
	key := comebackKey(t)
	left, ok := d.left[key]
	if !ok {
		return
	}
	delete(d.left, key)
	if now.Sub(left.at) > comebackWithin {
		return
	}
	t.Created = now.Add(-left.waited)
	logf("%s: back in line with the %.0f min it had waited before its client stopped", t.Name, left.waited.Minutes())
}
