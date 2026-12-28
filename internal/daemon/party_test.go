package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/JoshWright22/firefighter/internal/policy"
)

// 12/27: AtOMoC's helpers ran from eight scratch folders, so each looked like a project with nothing
// on stage and could take a turn from UNOMi while the others ran.
func TestScratchFoldersOfOneRepoShareItsTurn(t *testing.T) {
	d := testDaemon(t)
	now := time.Now()
	run := d.addRunning("fights", 4, now.Add(-20*time.Minute))
	run.Project = "electron-shell"
	helper := d.addWaiting("ui pictures", 2, 30, 20*time.Minute)
	helper.Project = "ui3"
	if !d.fairTurn(helper, now) {
		t.Fatal("a folder of its own is a project of its own")
	}
	helper.home = "electron-shell"
	if d.fairTurn(helper, now) {
		t.Fatal("its repo has a job on stage: no turn to claim")
	}
	other := d.addWaiting("unomi pipeline", 5, 30, 20*time.Minute)
	other.Project = "unomi"
	if !d.fairTurn(other, now) {
		t.Fatal("another repo with nothing on stage has its turn")
	}
	// And a helper on stage counts for its repo's next job.
	run.Project, run.home = "fps", "electron-shell"
	next := d.addWaiting("tests", 2, 30, 20*time.Minute)
	next.Project = "electron-shell"
	if d.fairTurn(next, now) {
		t.Fatal("a helper of this repo is on stage")
	}
}

func TestHomeOfAScratchJobIsItsAgentsRepo(t *testing.T) {
	wd, _ := os.Getwd()
	repo := policy.RepoOf(wd)
	if repo == "" || scratch(wd) {
		t.Skip("the tests don't run from a git checkout")
	}
	me := os.Getpid() // stands in for the agent: it works in this repo
	dir := filepath.Join(t.TempDir(), "ui3")
	if err := os.MkdirAll(filepath.Join(dir, "clone", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ what, cwd, want string }{
		{"a scratch folder", dir, repo},
		{"a copy of a repo in the temp folder", filepath.Join(dir, "clone"), repo},
		{"a repo of its own", wd, ""},
		{"no folder", "", ""},
	} {
		if got := homeOf(me, c.cwd); got != c.want {
			t.Errorf("%s: home %q, want %q", c.what, got, c.want)
		}
	}
	if got := homeOf(0, dir); got != "" {
		t.Errorf("no agent known: home %q, want none", got)
	}
}
