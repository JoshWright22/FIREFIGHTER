// Package client talks to the daemon, starting it first if it isn't running.
package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"

	"net/url"
	"strconv"
	"strings"

	"github.com/JoshWright22/firefighter/internal/config"
	"github.com/JoshWright22/firefighter/internal/daemon"
	"github.com/JoshWright22/firefighter/internal/policy"
	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

type Client struct {
	ep      daemon.Endpoint
	http    *http.Client
	version string
}

func read() (daemon.Endpoint, error) {
	var ep daemon.Endpoint
	b, err := os.ReadFile(daemon.EndpointPath())
	if err != nil {
		return ep, err
	}
	return ep, json.Unmarshal(b, &ep)
}

// Connect finds the daemon, starting it in the background when it's down.
func Connect() (*Client, error) {
	c := &Client{http: &http.Client{Timeout: 90 * time.Second}}
	if ep, err := read(); err == nil {
		c.ep = ep
		if c.ping() == nil {
			if !newer(Version, c.version) {
				return c, nil // same or newer daemon: an old client never replaces a newer daemon
			}
			_ = c.Shutdown() // an older daemon from before an upgrade
			for i := 0; i < 50 && c.ping() == nil; i++ {
				time.Sleep(100 * time.Millisecond) // until it has let go of its lock
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	if err := StartDaemon(); err != nil {
		return nil, err
	}
	for i := 0; i < 50; i++ {
		time.Sleep(200 * time.Millisecond)
		if ep, err := read(); err == nil {
			c.ep = ep
			if c.ping() == nil {
				return c, nil
			}
		}
	}
	return nil, fmt.Errorf("the firefighter daemon didn't start; see %s", daemon.EndpointPath())
}

// StartDaemon launches `firefighter daemon` detached from this process and its console.
func StartDaemon() error {
	if sysinfo.Packaged() {
		// Inside a packaged app (Claude Desktop) the state folder would be a private copy: a guard
		// started here would run beside the real one without either seeing the other.
		return fmt.Errorf("firefighter's guard isn't running, and it can't be started from inside this app: install firefighter (https://github.com/JoshWright22/FIREFIGHTER) or run `firefighter status` in a terminal once")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return StartDaemonAt(exe)
}

// StartDaemonAt launches the guard from the program at exe (after an update, the path the new
// version was put at: the running program's own path may name a file that is gone).
func StartDaemonAt(exe string, env ...string) error {
	var err error
	for _, breakaway := range []bool{true, false} {
		cmd := exec.Command(exe, "daemon")
		if len(env) > 0 {
			cmd.Env = append(os.Environ(), env...)
		}
		sysinfo.Detach(cmd, breakaway)
		closeDoor := sysinfo.AllowBreakaway()
		err = cmd.Start()
		closeDoor()
		if err == nil {
			if runtime.GOOS == "windows" && sysinfo.InJob(cmd.Process.Pid) {
				// It couldn't leave this process's Job Object: it would die (with every runner it
				// starts) when that job's owner closes it, such as an agent's shell or a finished job.
				// Stop it before it takes the guard's lock, and start the guard outside, through WMI.
				_ = cmd.Process.Kill()
				_, _ = cmd.Process.Wait()
				if werr := StartDaemonOutside(exe, env); werr == nil {
					return nil
				}
				// WMI refused: the guard in the job is better than none.
				cmd = exec.Command(exe, "daemon")
				if len(env) > 0 {
					cmd.Env = append(os.Environ(), env...)
				}
				sysinfo.Detach(cmd, false)
				if err = cmd.Start(); err != nil {
					return err
				}
			}
			_ = cmd.Process.Release()
			return nil
		}
	}
	return err
}

// StartDaemonOutside starts `exe daemon` through WMI, outside every Job Object. WMI gives it the
// user's default environment, so this one goes along in a file only the user can read, which the
// guard reads and deletes at once (--env-file).
func StartDaemonOutside(exe string, extra []string) error {
	f, err := os.CreateTemp(config.Home(), "guard-env-*.json")
	if err != nil {
		return err
	}
	b, _ := json.Marshal(append(append(os.Environ(), extra...), "FIREFIGHTER_OUTSIDE=1"))
	_, werr := f.Write(b)
	f.Close()
	if werr != nil {
		os.Remove(f.Name())
		return werr
	}
	dir, _ := os.Getwd()
	if err := sysinfo.StartOutsideJobs(`"`+exe+`" daemon --env-file "`+f.Name()+`"`, dir); err != nil {
		os.Remove(f.Name())
		return err
	}
	return nil
}

// Version is this binary's version; a daemon of another version is restarted on connect, so an
// upgrade never leaves a new CLI talking to an old daemon.
var Version = "dev"

func (c *Client) ping() error {
	var out struct {
		Version string `json:"version"`
	}
	if err := c.do("GET", "/v1/ping", nil, &out); err != nil {
		return err
	}
	c.version = out.Version
	return nil
}

// Shutdown asks the daemon to save and exit.
func (c *Client) Shutdown() error { return c.do("POST", "/v1/shutdown", nil, nil) }

func (c *Client) do(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", c.ep.Port, path), r)
	if err != nil {
		return err
	}
	req.Header.Set("X-Firefighter-Token", c.ep.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnreachable, err) // the guard is restarting, or gone
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == 404 {
		return ErrNotFound
	}
	if resp.StatusCode == http.StatusLocked && path == "/v1/tickets" { // 423: held by another live client (not 409, a refusal)
		return fmt.Errorf("%w: %s", ErrTaken, bytes.TrimSpace(data))
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(data))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

var ErrNotFound = fmt.Errorf("not found")

// ErrUnreachable: the guard didn't answer at all (restarting for an update or a new build, or
// stopped). Not the job's end: Rejoin.
var ErrUnreachable = errors.New("the firefighter guard isn't answering")

// Rejoin reconnects after the guard stopped answering (starting it again if no one has) and waits
// for the job to be known again: a guard that restarts gets its jobs back as their clients
// re-register within seconds. UnomiBackend 11/23: `firefighter wait` exited with "connection
// refused" during a restart, and a script took that as the job's end.
func Rejoin(id string, within time.Duration) (*Client, daemon.View, error) {
	end := time.Now().Add(within)
	var lastErr error = ErrUnreachable
	for time.Now().Before(end) {
		c, err := Connect()
		if err != nil {
			lastErr = err
			time.Sleep(2 * time.Second)
			continue
		}
		v, err := c.Get(id, "", 0)
		if err == nil {
			return c, v, nil
		}
		lastErr = err
		time.Sleep(time.Second) // not re-registered yet (404), or answering again only just now
	}
	return nil, daemon.View{}, fmt.Errorf("the guard restarted and job %s didn't come back within %s: %w", id, within.Round(time.Second), lastErr)
}

// ErrTaken: the job id is already queued by another live client (a raced --request-id submit).
var ErrTaken = fmt.Errorf("taken")

// Host has the guard run a job that this process follows (daemon/outlive.go).
func (c *Client) Host(req daemon.SpawnRequest) (h daemon.Hosted, err error) {
	err = c.do("POST", "/v1/host", req, &h)
	return h, err
}

func (c *Client) Create(req daemon.Request) (daemon.View, error) {
	var v daemon.View
	return v, c.do("POST", "/v1/tickets", req, &v)
}

// Get long-polls up to wait seconds for the ticket to leave state.
func (c *Client) Get(id, state string, wait int) (daemon.View, error) {
	var v daemon.View
	return v, c.do("GET", fmt.Sprintf("/v1/tickets/%s?state=%s&wait=%d", id, state, wait), nil, &v)
}

func (c *Client) Act(id, verb string, a daemon.Act) (daemon.View, error) {
	var v daemon.View
	return v, c.do("POST", "/v1/tickets/"+id+"/"+verb, a, &v)
}

func (c *Client) Status() (daemon.Status, error) {
	var s daemon.Status
	return s, c.do("GET", "/v1/status", nil, &s)
}

// Quote asks the market maker what a job would cost and when it would start at each bid.
func (c *Client) Quote(gpu, urgent bool, minutes, vram, ram float64, project, cmd string) (policy.Quote, error) {
	var q policy.Quote
	return q, c.do("GET", fmt.Sprintf("/v1/quote?gpu=%t&urgent=%t&minutes=%g&vram=%g&ram=%g&project=%s&cmd=%s", gpu, urgent, minutes, vram, ram, url.QueryEscape(project), cmd), nil, &q)
}

func (c *Client) Plan(p daemon.Plan) (daemon.Plan, error) {
	var out daemon.Plan
	return out, c.do("POST", "/v1/plans", p, &out)
}

func (c *Client) Unplan(id string) error {
	return c.do("DELETE", "/v1/plans/"+url.PathEscape(id), nil, nil)
}

// Connect0 finds a running daemon without starting one.
func Connect0() (*Client, error) {
	ep, err := read()
	if err != nil {
		return nil, err
	}
	c := &Client{ep: ep, http: &http.Client{Timeout: 3 * time.Second}}
	if err := c.ping(); err != nil {
		return nil, err
	}
	return c, nil
}

// GetSoon is Get for a job that may not have registered yet (a detached run starting up): it
// retries "not found" for a few seconds while the job's log file exists.
func (c *Client) GetSoon(id string) (daemon.View, error) {
	end := time.Now().Add(15 * time.Second)
	for {
		v, err := c.Get(id, "", 0)
		if err != ErrNotFound || time.Now().After(end) {
			return v, err
		}
		if _, serr := os.Stat(LogPath(id)); serr != nil {
			return v, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// newer reports whether version a is newer than b ("v1.2.3"; "dev" is never newer or older).
func newer(a, b string) bool {
	if a == "dev" || b == "dev" || a == "" || b == "" {
		return false
	}
	pa, pb := parts(a), parts(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func parts(v string) [3]int {
	var out [3]int
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	for i, p := range strings.SplitN(v, ".", 3) {
		out[i], _ = strconv.Atoi(p)
	}
	return out
}

// ViewURL is the address of the guard's local view page (read-only, its own key).
func (c *Client) ViewURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/view?k=%s", c.ep.Port, daemon.ViewKey(c.ep.Token))
}
