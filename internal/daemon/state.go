package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/JoshWright22/firefighter/internal/config"
	"github.com/JoshWright22/firefighter/internal/policy"
	"github.com/JoshWright22/firefighter/internal/usage"
)

// History is what firefighter learned about one command in one project: how its runtime compares to
// what agents declare, and its peak VRAM and RAM. Admission and ordering use it instead of trusting
// declarations.
type History struct {
	Ratios []float64 `json:"ratios"` // last 5 actual/declared runtimes
	// Finished: some run of it ended well, so its peaks are the command's and not just how far a
	// crash or a cancel let it get (finished()).
	Finished bool      `json:"finished,omitempty"`
	PeakVRAM float64   `json:"peak_vram_gb"`
	PeakRAM  float64   `json:"peak_ram_gb"`
	Runs     int       `json:"runs"`
	Last     time.Time `json:"last,omitempty"`    // last run, for pruning
	Name     string    `json:"name,omitempty"`    // the job's name at its last run, for `firefighter forecast`
	GPUJob   bool      `json:"gpu_job,omitempty"` // it ran as a GPU job
	// RAMMeasure: how its RAM peaks were measured. 2: shared pages once (sysinfo.Usage, 11/23);
	// before that each process's whole working set was added, and a memory-mapped dataset counted
	// once per worker. Older peaks never overrule a declaration.
	RAMMeasure int `json:"ram_measure,omitempty"`
	// VRAMOOM: a run of it failed with the GPU out of memory: a lower --vram is not believed.
	VRAMOOM bool `json:"vram_oom,omitempty"`
	// The run that reached the highest VRAM: what it declared and which exact command it was
	// (a hash), and when a run last took more than it declared (otherVariant).
	PeakDecl float64   `json:"peak_decl,omitempty"`
	PeakCmd  string    `json:"peak_cmd,omitempty"`
	VRAMOver time.Time `json:"vram_over,omitempty"`
	// One sample per finished run, older runs fading (usage.AddRun): peaks for what a job must not
	// run out of, means for what it can be throttled on.
	RAM  *usage.Hist `json:"ram,omitempty"`      // peak RAM, GB
	VRAM *usage.Hist `json:"vram,omitempty"`     // peak VRAM, GB
	CPU  *usage.Hist `json:"cpu,omitempty"`      // mean CPUs busy
	GPU  *usage.Hist `json:"gpu_util,omitempty"` // mean GPU utilization, %
	Disk *usage.Hist `json:"disk,omitempty"`     // GB written
	Net  *usage.Hist `json:"net,omitempty"`      // mean Mbps (network jobs)
	Mins *usage.Hist `json:"minutes,omitempty"`  // minutes worked
}

// HumanUse is what the human (and every program that isn't a firefighter job) has been seen to use
// in one user state: the basis of that state's learned reserve. Samples are taken every 5 s and
// fade with a 7-day half-life.
type HumanUse struct {
	CPU      *usage.Hist `json:"cpu"`       // CPUs busy
	RAMRise  *usage.Hist `json:"ram_rise"`  // GB their RAM use rose within 5 minutes
	VRAMRise *usage.Hist `json:"vram_rise"` // GB their VRAM use rose within 5 minutes
	Net      *usage.Hist `json:"net"`       // Mbps, while no network job runs
}

// Receipt is what an agent gets back when its job ends.
type Receipt struct {
	ID       string    `json:"id"`
	Project  string    `json:"project"`
	Name     string    `json:"name"`
	Exit     int       `json:"exit"`
	Outcome  string    `json:"outcome"` // ok | failed | evicted | cancelled | lost | ended | killed (adopted work)
	Minutes  float64   `json:"minutes"`
	Declared float64   `json:"declared_minutes"`
	Waited   float64   `json:"waited_minutes"`
	Charged  float64   `json:"charged"`
	PeakVRAM float64   `json:"peak_vram_gb"`
	PeakRAM  float64   `json:"peak_ram_gb"`
	Log      string    `json:"log,omitempty"`
	Ended    time.Time `json:"ended"`
	Requeue  bool      `json:"requeue"`
	Reason   string    `json:"reason,omitempty"` // why firefighter stopped it (evicted/killed jobs)
	// Failure: why a job that ended on its own failed, whether running it again can help, and what
	// to change (from its exit code and the tail of its output; OpenPAI's job exit spec).
	Failure *policy.Failure `json:"failure,omitempty"`
	// Held: times the guard suspended it to free RAM or disk for the human (it resumed each time
	// where it stopped), for HeldMinutes in all. FreedRAM: the RAM that gave back, or, for a job
	// stopped for RAM, what stopping it freed.
	Held        int     `json:"held,omitempty"`
	HeldMinutes float64 `json:"held_minutes,omitempty"`
	FreedRAM    float64 `json:"freed_ram_gb,omitempty"`
	Client      int     `json:"client,omitempty"`    // the client that ran it: only it may reuse the id
	ClientAt    int64   `json:"client_at,omitempty"` // its start time (a reused pid isn't the same client)
}

// OpenJob is a running job's client, kept so that after a daemon restart only jobs this guard
// really granted can re-register as running (anything else is adopted: spot band, 1.5x).
type OpenJob struct {
	Client    int       `json:"client"`
	ClientAt  int64     `json:"client_at"`
	Seen      time.Time `json:"seen"`
	WorkSec   float64   `json:"work_sec,omitempty"` // running: its working time so far (the network turn's cap counts it)
	NetDone   bool      `json:"net_done,omitempty"` // running: past its downloads (no network turn after a restart)
	Started   time.Time `json:"started,omitempty"`  // running: when it started (a rejoin keeps its lease and run time)
	PausedSec float64   `json:"paused_s,omitempty"` // running: time spent paused (not charged to its lease)
	Created   time.Time `json:"created,omitempty"`  // running: when it was queued (its receipt's wait)
}

type saved struct {
	Accounts map[string]*policy.Account `json:"accounts"`
	History  map[string]*History        `json:"history,omitempty"`  // written entry by entry (write)
	Receipts map[string]*Receipt        `json:"receipts,omitempty"` // written entry by entry (write)
	Plans    []*Plan                    `json:"plans"`
	// Frozen: processes the daemon suspended (pid -> start time), so a daemon that dies mid-game
	// can thaw them on its next start even when no client re-registers them (adopted work).
	Frozen map[int]int64 `json:"frozen,omitempty"`
	// Open: running jobs by id, so their clients can re-register them after a restart.
	Open map[string]OpenJob `json:"open,omitempty"`
	// Queued: waiting jobs by id, so a job its client re-registers after a restart keeps its age
	// and so its place in line (Seen is when it was queued).
	Queued map[string]OpenJob `json:"queued,omitempty"`
	// Spawns: the runners the guard started, until their jobs end (respawnLost).
	Spawns map[string]*Spawn `json:"spawns,omitempty"`
	// Newcomers: the budget never-seen projects draw from, refilled daily (guard.new_project_minutes).
	Newcomers   float64 `json:"newcomers"`
	NetLinkMbps float64 `json:"net_link_mbps,omitempty"` // the network link's learned size, kept across restarts
	// Human: the human's use per user state (away, present, active, game), for the learned reserve.
	Human       map[string]*HumanUse `json:"human,omitempty"`
	NewcomersAt time.Time            `json:"newcomers_at"`
	// Occupancy is how taken the GPU usually is, per hour of the week (0-1), for quotes.
	Occupancy  []float64 `json:"occupancy"`
	OccSamples []float64 `json:"occupancy_hours"` // hours of observation behind each slot
	// Projects: how each project submits work, to tell bots (background) from project work.
	Projects map[string]*ProjectSeen `json:"projects,omitempty"`
	// Util: per resource, the minutes it sat idle while a job of its kind waited (status).
	Util map[string]*UtilLog `json:"util,omitempty"`
}

func statePath() string { return filepath.Join(config.Home(), "state.json") }

func load() saved {
	s := saved{Accounts: map[string]*policy.Account{}, History: map[string]*History{}, Receipts: map[string]*Receipt{}}
	if b, err := os.ReadFile(statePath()); err == nil {
		if err := json.Unmarshal(b, &s); err != nil {
			// Keep the damaged file for a look and start clean, instead of running on half of it.
			bad := statePath() + ".bad-" + time.Now().Format("20060102-150405")
			logf("state.json is damaged (%v); moved to %s, starting with empty accounts and history", err, bad)
			_ = os.Rename(statePath(), bad)
			s = salvage(b) // the processes the dead guard froze must still be thawed
		}
	}
	if s.Accounts == nil {
		s.Accounts = map[string]*policy.Account{}
	}
	if s.History == nil {
		s.History = map[string]*History{}
	}
	if s.Receipts == nil {
		s.Receipts = map[string]*Receipt{}
	}
	return s
}

// write streams the state to disk: history and receipts, nearly all of it, go one entry at a time.
// Built whole and indented, a 5.7 MB state took several copies of itself in memory every 10 s, the
// guard's largest use (Josh 12/28: "manage agent's usage of memory without taking up a bunch
// ourselves"). They go last, so a file cut short still holds what salvage needs.
func (s saved) write() error {
	small := s
	small.History, small.Receipts = nil, nil
	head, err := json.Marshal(small)
	if err != nil {
		return err
	}
	tmp := statePath() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<16)
	_, _ = w.Write(head[:len(head)-1]) // a bufio.Writer keeps its first error: Flush returns it
	if err = writeMap(w, "history", s.History); err == nil {
		err = writeMap(w, "receipts", s.Receipts)
	}
	_, _ = w.WriteString("}\n")
	if ferr := w.Flush(); err == nil {
		err = ferr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err // the last good state.json stays
	}
	return os.Rename(tmp, statePath())
}

// writeMap writes `,"name":{...}`, an entry at a time.
func writeMap[V any](w *bufio.Writer, name string, m map[string]V) error {
	_, _ = w.WriteString(",\n\"" + name + "\":{")
	sep := "\n"
	enc := json.NewEncoder(w) // straight into w (json.Marshal returns a copy); it ends each value with a newline
	for k, v := range m {
		_, _ = w.WriteString(sep)
		if err := enc.Encode(k); err != nil {
			return err
		}
		_ = w.WriteByte(':')
		if err := enc.Encode(v); err != nil {
			return err
		}
		sep = ","
	}
	_, _ = w.WriteString("}")
	return nil
}

// saveState writes state.json now and says so when it can't (a full disk would otherwise lose
// accounts and receipts without a word).
func (d *Daemon) saveState() {
	if err := d.st.write(); err != nil {
		logf("couldn't save state.json: %v", err)
	}
}

// salvage reads the top-level entries of a damaged state.json up to the damage, and keeps only the
// processes the guard froze and the jobs open then: losing those would leave a game-time freeze in
// place for good (review round 6). Accounts and history start over.
func salvage(b []byte) saved {
	var s saved
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return s
	}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			break
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			break
		}
		switch k {
		case "frozen":
			_ = json.Unmarshal(raw, &s.Frozen)
		case "open":
			_ = json.Unmarshal(raw, &s.Open)
		}
	}
	return s
}
