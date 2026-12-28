// Package config holds every knob firefighter has. Defaults are the researched policy; a preset
// shifts them for a kind of machine use; firefighter.toml overrides any single value. Agents change
// it with `firefighter config set <dotted.key> <value>` or the firefighter_config MCP tool.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/JoshWright22/firefighter/internal/harvest"
)

// Reserve is what the human keeps in one user state. Jobs never get it.
type Reserve struct {
	CPUs     int     `toml:"cpus"`      // logical CPUs kept free of jobs
	RAMPct   float64 `toml:"ram_pct"`   // share of RAM kept available
	VRAMGB   float64 `toml:"vram_gb"`   // VRAM kept free for non-job use
	PauseGPU bool    `toml:"pause_gpu"` // cooperative pause of running GPU jobs, no new GPU grants
}

type Config struct {
	Preset string `toml:"preset"` // balanced | gamer | throughput | fair

	Order struct {
		Policy         string  `toml:"policy"`           // las | stride | lottery | drf | fifo | srpt
		HalfLifeHours  float64 `toml:"half_life_hours"`  // decay of attained service (las, drf)
		MaxWaitMinutes float64 `toml:"max_wait_minutes"` // anything waiting this long goes next
		// Background: projects that are bots (an application loop, a scraper): their jobs wait behind
		// project work. Unattended recurring CPU-only projects are found by themselves; Foreground
		// names projects that never count as background.
		Background []string `toml:"background"`
		Foreground []string `toml:"foreground"`
	} `toml:"order"`

	Pricing struct {
		Policy         string  `toml:"policy"`           // priced | free
		MaxLeadMinutes float64 `toml:"max_lead_minutes"` // most queue lead a bid of 10 can buy
	} `toml:"pricing"`

	Budget struct {
		Policy       string             `toml:"policy"`        // karma | daily | none
		DailyMinutes float64            `toml:"daily_minutes"` // machine-minutes: all of the GPU (or of any one resource) for a minute
		BankDays     float64            `toml:"bank_days"`     // karma: unused allowance saved up to this many days
		Projects     map[string]float64 `toml:"projects"`      // per-project daily minutes
		Weights      map[string]float64 `toml:"weights"`       // per-project share weight (default 1)
	} `toml:"budget"`

	GPU struct {
		MaxJobs       int     `toml:"max_jobs"`        // GPU jobs at once on each card
		PackBelowUtil float64 `toml:"pack_below_util"` // a second GPU job joins only below this GPU %
		VRAMMargin    float64 `toml:"vram_margin"`     // learned peak VRAM is multiplied by this
		DefaultVRAMGB float64 `toml:"default_vram_gb"` // need assumed for a GPU job with no history
		DefaultRAMGB  float64 `toml:"default_ram_gb"`  // RAM need assumed for a GPU job with no --ram and no history
		// SuspendInGame: suspend a GPU job that doesn't pause itself while the human games. Off by
		// default (Josh 12/20: "it shouldn't be stopping what an agent is trying to do"): it keeps
		// running at idle GPU scheduling priority, so the game's work goes first.
		SuspendInGame bool `toml:"suspend_in_game"`
		// HoldInGame: in a game, hold GPU jobs (no new grants, running ones asked to pause) as
		// reserve.game.pause_gpu says. Off by default (Josh 12/20): they run at idle GPU priority.
		HoldInGame bool `toml:"hold_in_game"`
	} `toml:"gpu"`

	Reserve struct {
		Away              Reserve  `toml:"away"`
		Present           Reserve  `toml:"present"`
		Active            Reserve  `toml:"active"`
		Game              Reserve  `toml:"game"`
		AwaySeconds       float64  `toml:"away_seconds"`   // no input this long = away
		ActiveSeconds     float64  `toml:"active_seconds"` // input this recent = active
		ForeignGPUPct     float64  `toml:"foreign_gpu_pct"`
		CPUShrinkSeconds  float64  `toml:"cpu_shrink_seconds"`  // reserve gives back 1 CPU per this
		RAMShrinkSeconds  float64  `toml:"ram_shrink_seconds"`  // RAM reserve holds this long before shrinking
		VRAMShrinkSeconds float64  `toml:"vram_shrink_seconds"` // VRAM reserve holds this long
		GameCoolSeconds   float64  `toml:"game_cool_seconds"`   // game state holds this long after it ends
		ExclusiveApps     []string `toml:"exclusive_apps"`      // process names that count as a game
		IgnoreGPUApps     []string `toml:"ignore_gpu_apps"`     // compositors and harvesters: GPU use that isn't the human
		// NotGames: apps whose 3D-engine use in front is never a game in a window: terminals and code
		// editors render text on the GPU (45734113: Windows Terminal at 20% paused a CUDA job).
		NotGames     []string `toml:"not_games"`
		MaxCPUPct    float64  `toml:"max_cpu_pct"`    // the CPU reserve follows other programs' load up to this share of the CPUs; jobs keep the rest
		RAMMarginPct float64  `toml:"ram_margin_pct"` // a job starts only if this share of RAM stays free beyond the reserve and its need
		DiskFreeGB   float64  `toml:"disk_free_gb"`
		// MinFreeGB: free RAM kept for the human whatever the learned reserve says (at most 15% of
		// RAM): under it Windows starts paging and the desktop stalls (2026-11-20: 0.5 GB free froze it).
		MinFreeGB float64 `toml:"min_free_gb"`
		// CommitFreeGB: Windows commit headroom kept beyond a new job's need (0 = not checked).
		CommitFreeGB   float64 `toml:"commit_free_gb"`   // free space kept on each drive jobs use (at most a tenth of the drive)
		ReclaimVMCache bool    `toml:"reclaim_vm_cache"` // short of RAM: have the WSL2/Docker VM drop its file cache before any job is touched
		Learn          bool    `toml:"learn"`            // size each state's reserve from what the human is seen to use (the values above bound it)
		// Auto (Josh 11/22: "only reserving enough for basic use of my machine, browsing the web and
		// such"): outside a game the reserve covers light use only, from the human's measured working
		// set, between AutoMinGB and BasicGB of RAM, at most BasicVRAMGB of VRAM and BasicCPUs CPUs
		// (plus whatever the human is using right now); min_free_gb and ram_margin_pct then apply in
		// games only. When the human starts something heavy, the RAM ladder suspends jobs.
		Auto        bool    `toml:"auto"`
		AutoMinGB   float64 `toml:"auto_min_gb"`
		BasicGB     float64 `toml:"basic_gb"`
		BasicVRAMGB float64 `toml:"basic_vram_gb"`
		BasicCPUs   int     `toml:"basic_cpus"`
	} `toml:"reserve"`

	Ladder struct {
		PauseAckSeconds   float64 `toml:"pause_ack_seconds"` // cooperative pause ignored this long -> suspend
		SuspendMaxSeconds float64 `toml:"suspend_max_seconds"`
		PressureSeconds   float64 `toml:"pressure_seconds"` // RAM/VRAM under reserve this long -> checkpoint
		GraceSeconds      float64 `toml:"grace_seconds"`    // checkpoint request -> kill
		KillBelowRAMPct   float64 `toml:"kill_below_ram_pct"`
		MinRuntimeMinutes float64 `toml:"min_runtime_minutes"` // no job-vs-job preemption before this
		OverrunFactor     float64 `toml:"overrun_factor"`      // past lease x this -> spot band, double charge
		MaxLeaseMinutes   float64 `toml:"max_lease_minutes"`   // longest lease a job may declare (longer is cut to this)
	} `toml:"ladder"`

	Guard struct { // fallbacks for agents that skip firefighter, by accident or on purpose
		AutoAdopt    bool     `toml:"auto_adopt"`    // govern heavy processes agents started outside firefighter
		AgentParents []string `toml:"agent_parents"` // process names whose descendants count as agent work
		HeavyCPUs    float64  `toml:"heavy_cpus"`    // sustained CPU use that counts as heavy
		// StormProcesses: this many copies of one command line, started within minutes and
		// holding 2 GB together, are a process storm (a fork bomb, a hook calling itself): stopped
		// when RAM runs under the human's reserve or they reach 1000. 0 turns the guard off.
		StormProcesses int     `toml:"storm_processes"`
		HeavyRAMGB     float64 `toml:"heavy_ram_gb"`
		HeavySeconds   float64 `toml:"heavy_seconds"` // how long before it's adopted
		// AgentsCanConfigure lets the firefighter_config MCP tool change settings. Off: agents can
		// read the policy but only the human (CLI) changes it.
		AgentsCanConfigure bool `toml:"agents_can_configure"`
		// A caller counts as the human only when its process chain reaches one of HumanHosts (a
		// terminal or the desktop) without passing an agent CLI or one of AgentHosts (runtimes and
		// IDEs that host agents). Anything else is an unknown agent: its own session's work only.
		HumanHosts []string `toml:"human_hosts"`
		AgentHosts []string `toml:"agent_hosts"`
		// KeepAlive: shared build servers a job may start that must outlive it (they're reused by the
		// human's own builds), so they aren't killed with the job's leftover workers.
		KeepAlive []string `toml:"keep_alive"`
		// NewProjectMinutes: budget all never-seen projects share per day, so inventing project names
		// doesn't mint budget.
		NewProjectMinutes float64 `toml:"new_project_minutes"`
		// ShellLimits: minutes at which agents' shell tools stop a command. A job whose command was
		// stopped right at one goes on without it (Windows); empty turns that off.
		ShellLimits []float64 `toml:"shell_limits"`
	} `toml:"guard"`

	// Network: downloads and uploads (docker pull, pip/npm installs, dataset and model downloads)
	// take turns and give way to the human's own traffic and online games.
	Network struct {
		MaxJobs      int     `toml:"max_jobs"`       // network-heavy jobs at once
		HumanBusyPct float64 `toml:"human_busy_pct"` // new network jobs wait while the human uses more than this share of the link
		PauseInGame  bool    `toml:"pause_in_game"`  // pause network jobs while a game holds the machine (latency)
		AutoDetect   bool    `toml:"auto_detect"`    // treat known download/install commands as network jobs
	} `toml:"network"`

	// Update: a released guard replaces itself with newer releases (checksum, and signed build
	// provenance when the GitHub CLI is signed in), at a moment when no job is running.
	Update struct {
		Auto bool `toml:"auto"`
	} `toml:"update"`

	// Storage: disk space the human gives agents. Each project claims a space (a folder under Root)
	// and manages it itself: `firefighter storage`.
	Storage struct {
		Root     string             `toml:"root"`     // folder holding the spaces (default: <user home>/agent-storage)
		GB       float64            `toml:"gb"`       // total given to agents; 0 = none
		Projects map[string]float64 `toml:"projects"` // most one project may claim
	} `toml:"storage"`

	Harvester struct { // band 4: something that only runs when nothing else wants the GPU (Salad, BOINC, ...)
		Start       string  `toml:"start"`
		Stop        string  `toml:"stop"`
		IdleSeconds float64 `toml:"idle_seconds"`
		// Running: a command that exits 0 while the harvester's work runs. While firefighter has it
		// off, a harvester that started itself (its own auto-start) is stopped again.
		Running string `toml:"running"`
		// Processes: names whose GPU and CPU use is the harvester's own while it runs (vmmemWSL for a
		// WSL-based one): not outside work, and measured for its power bill.
		Processes []string       `toml:"processes"`
		Profit    harvest.Profit `toml:"profit"` // run only while it pays for its electricity
	} `toml:"harvester"`
}

func Defaults() Config {
	var c Config
	c.Preset = "balanced"
	c.Order.Policy = "las"
	c.Order.HalfLifeHours = 12
	c.Order.MaxWaitMinutes = 45
	c.Pricing.Policy = "priced"
	c.Pricing.MaxLeadMinutes = 30
	c.Budget.Policy = "karma"
	c.Budget.DailyMinutes = 240
	c.Budget.BankDays = 2
	c.Budget.Projects = map[string]float64{}
	c.Budget.Weights = map[string]float64{}
	c.GPU.MaxJobs = 2
	c.GPU.PackBelowUtil = 70
	c.GPU.VRAMMargin = 1.2
	c.GPU.DefaultVRAMGB = 4
	c.GPU.DefaultRAMGB = 3
	c.Reserve.Away = Reserve{CPUs: 2, RAMPct: 5, VRAMGB: 1}
	c.Reserve.Present = Reserve{CPUs: 4, RAMPct: 8, VRAMGB: 1.5}
	c.Reserve.Active = Reserve{CPUs: 6, RAMPct: 10, VRAMGB: 2}
	c.Reserve.Game = Reserve{CPUs: 8, RAMPct: 15, VRAMGB: 4, PauseGPU: true}
	c.Reserve.AwaySeconds = 180
	c.Reserve.ActiveSeconds = 10
	c.Reserve.ForeignGPUPct = 20
	c.Reserve.CPUShrinkSeconds = 15
	c.Reserve.RAMShrinkSeconds = 60
	c.Reserve.VRAMShrinkSeconds = 120
	c.Reserve.GameCoolSeconds = 30
	c.Reserve.MaxCPUPct = 75
	c.Reserve.RAMMarginPct = 5
	c.Reserve.DiskFreeGB = 10
	c.Reserve.MinFreeGB = 4
	c.Reserve.Auto = true
	c.Reserve.AutoMinGB = 1.5
	c.Reserve.BasicGB = 3
	c.Reserve.BasicVRAMGB = 1
	c.Reserve.BasicCPUs = 4
	c.Reserve.CommitFreeGB = 3
	c.Reserve.ReclaimVMCache = true
	c.Reserve.Learn = true
	c.Reserve.ExclusiveApps = []string{"gamescope"} // Steam's game compositor on Linux
	c.Reserve.NotGames = []string{"windowsterminal.exe", "openconsole.exe", "conhost.exe", "wezterm-gui.exe", "alacritty.exe",
		"kitty", "alacritty", "wezterm-gui", "code.exe", "code", "cursor.exe", "cursor"}
	c.Reserve.IgnoreGPUApps = []string{"dwm.exe", "csrss.exe", "explorer.exe", "windowserver", "xorg", "gnome-shell", "kwin_wayland", "kwin_x11", "firefighter.exe", "firefighter"}
	c.Ladder.PauseAckSeconds = 10
	c.Ladder.SuspendMaxSeconds = 60
	c.Ladder.PressureSeconds = 20
	c.Ladder.GraceSeconds = 60
	c.Ladder.KillBelowRAMPct = 3
	c.Ladder.MinRuntimeMinutes = 10
	c.Ladder.OverrunFactor = 1.25
	c.Ladder.MaxLeaseMinutes = 24 * 60
	c.Storage.Projects = map[string]float64{}
	c.Harvester.IdleSeconds = 180
	c.Update.Auto = true
	c.Network.MaxJobs = 1
	c.Network.HumanBusyPct = 50
	c.Network.PauseInGame = true
	c.Network.AutoDetect = true
	c.Guard.AutoAdopt = true
	// Agent CLIs only: IDEs (Cursor, Windsurf, VS Code) also host the human's own terminals.
	c.Guard.AgentParents = []string{"claude", "codex", "gemini", "aider", "goose", "opencode", "cline", "grok", "kimi",
		"kiro-cli", "devin", "copilot", "amp", "qwen", "crush", "droid", "agy", "muse-bin", "fx", "pi", "cursor-agent"}
	c.Guard.HeavyCPUs = 2
	c.Guard.StormProcesses = 200
	c.Guard.HeavyRAMGB = 4
	c.Guard.HeavySeconds = 60
	c.Guard.KeepAlive = []string{"vbcscompiler", "msbuild", "sccache", "adb", "gradle", "kotlin-daemon", "bazel", "buildkitd", "dotnet-build-server", "ccache"}
	c.Guard.NewProjectMinutes = 120
	c.Guard.ShellLimits = []float64{30, 60, 90, 120}
	// Terminal windows only: a chain must pass through one. Not the desktop shell (explorer.exe
	// x.bat would pass) and not tmux/screen (an agent can start a detached one silently): a human in
	// those uses --force for other projects' jobs.
	c.Guard.HumanHosts = []string{"windowsterminal", "openconsole", "wezterm-gui", "alacritty", "kitty", "ghostty",
		"terminal", "iterm2", "gnome-terminal-server", "konsole", "xterm", "xfce4-terminal", "tilix", "foot", "terminator",
		"sshd", "login", "kgx", "ptyxis", "ptyxis-agent", "mate-terminal", "lxterminal", "qterminal", "warp", "tabby",
		"hyper", "rio", "contour", "terminology", "cool-retro-term"}
	c.Guard.AgentHosts = []string{"node", "bun", "deno", "code", "code - insiders", "cursor", "windsurf", "devin", "electron",
		"t3 code (beta)", "t3 code", "antigravity", "zed", "idea64", "pycharm64", "webstorm64", "rider64", "goland64", "clion64",
		"kiro", "codium", "vscodium", "trae", "void", "positron", "fleet",
		// script runtimes agents run in (aider, Open Interpreter, gptme, OpenHands, Amazon Q, ...)
		"python", "pythonw", "py", "pyw", "uv", "uvx", "pipx", "ruby", "java", "javaw", "dotnet", "perl", "php"}
	return c
}

// Presets are applied on top of the defaults, before the user's own overrides.
var Presets = map[string]func(*Config){
	"balanced": func(*Config) {},
	"gamer": func(c *Config) { // the PC is mostly for play: bigger reserves, one GPU job, nothing during games
		c.GPU.MaxJobs = 1
		c.Reserve.Present = Reserve{CPUs: 6, RAMPct: 12, VRAMGB: 3}
		c.Reserve.Active = Reserve{CPUs: 8, RAMPct: 15, VRAMGB: 4}
		c.Reserve.Game = Reserve{CPUs: 10, RAMPct: 25, VRAMGB: 8, PauseGPU: true}
	},
	"throughput": func(c *Config) { // a build box: small reserves, pack the GPU
		c.GPU.MaxJobs = 3
		c.GPU.PackBelowUtil = 85
		c.Reserve.Present = Reserve{CPUs: 2, RAMPct: 5, VRAMGB: 1}
		c.Reserve.Active = Reserve{CPUs: 3, RAMPct: 6, VRAMGB: 1}
	},
	"fair": func(c *Config) { // shared lab machine: strict multi-resource fairness, no paid urgency
		c.Order.Policy = "drf"
		c.Pricing.Policy = "free"
		c.Budget.Policy = "daily"
	},
}

// AgentKey: settings an agent may change when guard.agents_can_configure is on. Never guard.*
// (the human's protections), harvester.* (shell commands the daemon runs), budget.*, reserve.*,
// preset (a preset sets reserves) or order.max_wait_minutes (overdue jobs start while the human is
// at the keyboard).
func AgentKey(k string) bool {
	k = strings.ToLower(strings.TrimSpace(k))
	if k == "order.max_wait_minutes" {
		return false
	}
	return strings.HasPrefix(k, "order.") || strings.HasPrefix(k, "pricing.") || strings.HasPrefix(k, "gpu.")
}

var OrderPolicies = []string{"las", "stride", "lottery", "drf", "fifo", "srpt"}

// Home is the state folder: FIREFIGHTER_HOME, else the per-user local data folder.
func Home() string {
	if h := os.Getenv("FIREFIGHTER_HOME"); h != "" {
		return h
	}
	return DefaultHome()
}

// IsDefaultHome says whether Home is the real, per-user one (not a test's or a sandbox's).
// It compares folders, not strings: a relative path, a \\?\ prefix, a link or a changed LOCALAPPDATA
// all name the real folder too, and the test-only overrides must stay off there (review round 6).
func IsDefaultHome() bool {
	h := Home()
	for _, d := range append([]string{DefaultHome()}, osDefaultHomes()...) {
		if d != "" && sameDir(h, d) {
			return true
		}
	}
	return false
}

func sameDir(a, b string) bool {
	if aa, err := filepath.Abs(a); err == nil {
		a = aa
	}
	if bb, err := filepath.Abs(b); err == nil {
		b = bb
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b || (runtime.GOOS == "windows" || runtime.GOOS == "darwin") && strings.EqualFold(a, b) {
		return true
	}
	sa, err1 := os.Stat(a)
	sb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(sa, sb)
}

// DefaultHome is where firefighter keeps its state when FIREFIGHTER_HOME isn't set.
func DefaultHome() string {
	switch runtime.GOOS {
	case "windows":
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, "firefighter")
		}
	case "darwin":
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, "Library", "Application Support", "firefighter")
		}
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "firefighter")
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".local", "state", "firefighter")
}

func Path() string { return filepath.Join(Home(), "firefighter.toml") }

// Load reads defaults, then the preset named in the file, then the file itself.
func Load() (Config, error) {
	raw := map[string]any{}
	b, err := os.ReadFile(Path())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Unreadable is not "no file": say so (the guard keeps its last good config on an error).
		return Defaults(), fmt.Errorf("%s: %w", Path(), err)
	}
	if _, err := toml.Decode(string(b), &raw); err != nil {
		return Defaults(), fmt.Errorf("%s: %w", Path(), err)
	}
	return build(raw)
}

func build(raw map[string]any) (Config, error) {
	c := Defaults()
	if p, ok := raw["preset"].(string); ok {
		apply, ok := Presets[p]
		if !ok {
			return c, fmt.Errorf("unknown preset %q (have %s)", p, strings.Join(keys(Presets), ", "))
		}
		apply(&c)
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(raw); err != nil {
		return c, err
	}
	if _, err := toml.Decode(buf.String(), &c); err != nil {
		return c, err
	}
	return c, c.Validate()
}

// finite reports the first NaN or infinite number in the config: every limit compares with it,
// and NaN makes every comparison false (storage.gb = nan made claims unlimited; review 11/20).
func finite(v reflect.Value, path string) error {
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		if f := v.Float(); math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("%s must be a finite number", path)
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			if !t.Field(i).IsExported() {
				continue
			}
			name := t.Field(i).Tag.Get("toml")
			if name == "" {
				name = strings.ToLower(t.Field(i).Name)
			}
			p := name
			if path != "" {
				p = path + "." + name
			}
			if err := finite(v.Field(i), p); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array: // time-of-use price periods and the like
		for i := 0; i < v.Len(); i++ {
			if err := finite(v.Index(i), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			if err := finite(v.MapIndex(k), path+"."+fmt.Sprint(k.Interface())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c Config) Validate() error {
	if err := finite(reflect.ValueOf(c), ""); err != nil {
		return err
	}
	for name, gb := range c.Storage.Projects {
		if gb < 0 {
			return fmt.Errorf("storage.projects.%s can't be negative", name)
		}
	}
	for _, m := range c.Guard.ShellLimits {
		if m <= 0 {
			return fmt.Errorf("guard.shell_limits are minutes above 0 (use [] to turn it off)")
		}
	}
	if !contains(OrderPolicies, c.Order.Policy) {
		return fmt.Errorf("order.policy %q: use one of %s", c.Order.Policy, strings.Join(OrderPolicies, ", "))
	}
	if !contains([]string{"priced", "free"}, c.Pricing.Policy) {
		return fmt.Errorf("pricing.policy %q: use priced or free", c.Pricing.Policy)
	}
	if !contains([]string{"karma", "daily", "none"}, c.Budget.Policy) {
		return fmt.Errorf("budget.policy %q: use karma, daily or none", c.Budget.Policy)
	}
	if c.Order.MaxWaitMinutes < 5 {
		// Overdue jobs skip the order and start even while the human is at the keyboard (human.go),
		// so a tiny max_wait would let an agent setting turn every job into one that ignores them.
		return fmt.Errorf("order.max_wait_minutes must be at least 5")
	}
	if c.GPU.MaxJobs < 1 {
		return fmt.Errorf("gpu.max_jobs must be at least 1")
	}
	if c.GPU.DefaultRAMGB < 0 {
		return fmt.Errorf("gpu.default_ram_gb can't be negative")
	}
	if c.GPU.DefaultVRAMGB < 0 {
		return fmt.Errorf("gpu.default_vram_gb can't be negative (it would make every VRAM check pass)")
	}
	if c.GPU.VRAMMargin < 1 || c.GPU.VRAMMargin > 4 {
		return fmt.Errorf("gpu.vram_margin must be 1-4 (it multiplies a command's learned peak VRAM)")
	}
	if c.GPU.PackBelowUtil < 0 || c.GPU.PackBelowUtil > 100 {
		return fmt.Errorf("gpu.pack_below_util must be 0-100")
	}
	if c.Reserve.MaxCPUPct < 0 || c.Reserve.MaxCPUPct > 100 {
		return fmt.Errorf("reserve.max_cpu_pct must be 0-100")
	}
	if c.Reserve.AutoMinGB < 0.5 || c.Reserve.BasicGB < c.Reserve.AutoMinGB || c.Reserve.BasicVRAMGB < 0 || c.Reserve.BasicCPUs < 1 {
		return fmt.Errorf("reserve.auto_min_gb must be at least 0.5 and reserve.basic_gb at least that; reserve.basic_vram_gb 0 or more, reserve.basic_cpus 1 or more")
	}
	if c.Guard.StormProcesses != 0 && c.Guard.StormProcesses < 50 {
		return fmt.Errorf("guard.storm_processes must be 0 (off) or at least 50")
	}
	if c.Reserve.RAMMarginPct < 0 || c.Reserve.RAMMarginPct > 50 {
		return fmt.Errorf("reserve.ram_margin_pct must be 0-50")
	}
	if c.Storage.GB < 0 {
		return fmt.Errorf("storage.gb can't be negative (0 gives agents no storage)")
	}
	if c.Storage.Root != "" && !filepath.IsAbs(c.Storage.Root) {
		return fmt.Errorf("storage.root %q must be an absolute folder (a relative one would differ for every agent)", c.Storage.Root)
	}
	if c.Reserve.DiskFreeGB < 0 {
		return fmt.Errorf("reserve.disk_free_gb can't be negative (0 turns the disk reserve off)")
	}
	return nil
}

// Set changes one dotted key in firefighter.toml ("order.policy", "budget.projects.myrepo",
// "reserve.game.cpus"), checks the result, and writes the file. Values parse as bool, number,
// a [list] or a string.
func Set(key, value string) error {
	raw := map[string]any{}
	if b, err := os.ReadFile(Path()); err == nil {
		if _, err := toml.Decode(string(b), &raw); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err // unreadable is not empty: writing now would drop every other setting
	}
	parts := strings.Split(key, ".")
	node := raw
	for _, p := range parts[:len(parts)-1] {
		next, ok := node[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			node[p] = next
		}
		node = next
	}
	node[parts[len(parts)-1]] = parse(value)
	if _, err := build(raw); err != nil {
		return err
	}
	if err := os.MkdirAll(Home(), 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("# firefighter settings. Every key: `firefighter config show`. Change one: `firefighter config set <key> <value>`.\n")
	if err := toml.NewEncoder(&buf).Encode(raw); err != nil {
		return err
	}
	return writeAtomic(Path(), buf.Bytes())
}

// Unset removes a key so its default (or preset value) applies again.
func Unset(key string) error {
	raw := map[string]any{}
	b, err := os.ReadFile(Path())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := toml.Decode(string(b), &raw); err != nil {
		return err
	}
	parts := strings.Split(key, ".")
	node := raw
	for _, p := range parts[:len(parts)-1] {
		next, ok := node[p].(map[string]any)
		if !ok {
			return nil
		}
		node = next
	}
	delete(node, parts[len(parts)-1])
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(raw); err != nil {
		return err
	}
	return writeAtomic(Path(), buf.Bytes())
}

// writeAtomic replaces path with b through a temp file and a rename: the guard, reloading the
// config every second, never reads a half-written file (review 11/20: it then ran on defaults).
func writeAtomic(path string, b []byte) error {
	t, err := os.CreateTemp(filepath.Dir(path), "firefighter-*.toml.tmp")
	if err != nil {
		return err
	}
	_, werr := t.Write(b)
	if cerr := t.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(t.Name(), 0o600)
	}
	if werr != nil {
		os.Remove(t.Name())
		return werr
	}
	return os.Rename(t.Name(), path)
}

// Show renders the effective config as TOML.
func (c Config) Show() string {
	var buf bytes.Buffer
	_ = toml.NewEncoder(&buf).Encode(c)
	return buf.String()
}

func parse(v string) any {
	if v == "true" || v == "false" {
		return v == "true"
	}
	if i, err := strconv.ParseInt(v, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	if strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]") {
		var out []any
		for _, s := range strings.Split(strings.Trim(v, "[]"), ",") {
			if s = strings.Trim(strings.TrimSpace(s), `"'`); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return v
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// StorageRoot is the folder holding agents' spaces.
func (c Config) StorageRoot() string {
	if c.Storage.Root != "" {
		return c.Storage.Root
	}
	h, err := os.UserHomeDir()
	if err != nil || !IsDefaultHome() { // a test's or sandbox's firefighter keeps its spaces in its own home
		return filepath.Join(Home(), "agent-storage")
	}
	return filepath.Join(h, "agent-storage")
}

// ReserveFor returns the reserve for a user state name.
func (c Config) ReserveFor(state string) Reserve {
	switch state {
	case "away":
		return c.Reserve.Away
	case "active":
		return c.Reserve.Active
	case "game":
		return c.Reserve.Game
	}
	return c.Reserve.Present
}

func (c Config) Weight(project string) float64 {
	if w, ok := c.Budget.Weights[project]; ok && w > 0 {
		return w
	}
	return 1
}

func (c Config) Allowance(project string) float64 {
	if m, ok := c.Budget.Projects[project]; ok {
		return m
	}
	return c.Budget.DailyMinutes
}

// Listed says whether a project is named in order.background (bg) or order.foreground (fg).
func (c Config) Listed(project string) (bg, fg bool) {
	for _, p := range c.Order.Foreground {
		if strings.EqualFold(p, project) {
			return false, true
		}
	}
	for _, p := range c.Order.Background {
		if strings.EqualFold(p, project) {
			return true, false
		}
	}
	return false, false
}
