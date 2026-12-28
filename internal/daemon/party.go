package daemon

// Who a job runs for, when turns are shared out. A project is named after its folder, and agents
// give their helpers scratch copies to work in: on 12/27 one repo's jobs came from eight folders
// (game, fps, friend, ui3, ...), so eight projects, and each could claim the turn of "a project with
// nothing on stage" (fairTurn) while the others ran: 37 job-minutes of such claims in a day, 20 of
// them with the other repo's job waiting beside them. For turns, a job from a scratch folder counts
// as its agent's repo. Budgets, learned history and storage stay with the project.

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/JoshWright22/firefighter/internal/policy"
	"github.com/JoshWright22/firefighter/internal/sysinfo"
)

// party is who j takes turns as.
func (j *job) party() string {
	if j.home != "" {
		return j.home
	}
	return j.Project
}

// homeOf is the repo the agent session works in, for a job it runs from a scratch folder. "" (the
// job goes by its project) for a job in a repo of its own, or an agent that isn't in one.
func homeOf(owner int, cwd string) string {
	if owner <= 1 || !scratch(cwd) {
		return ""
	}
	dir := sysinfo.Cwd(owner)
	if dir == "" || scratch(dir) {
		return ""
	}
	return cleanText(policy.RepoOf(dir), 100)
}

// scratch: a folder outside every git repo, or anywhere under the temp folder (a copy of a repo made
// there is still a helper's).
func scratch(dir string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}
	return under(os.TempDir(), dir) || policy.RepoOf(dir) == ""
}

func under(root, dir string) bool {
	rel, err := filepath.Rel(root, dir) // on Windows this ignores case
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
