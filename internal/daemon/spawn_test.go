package daemon

import "testing"

func TestSpawnArgs(t *testing.T) {
	ok := [][]string{{"--minutes", "5", "--", "py", "x.py"}, {"--", "cmd"}}
	for _, a := range ok {
		if err := spawnArgs(a); err != nil {
			t.Errorf("%v: %v", a, err)
		}
	}
	bad := [][]string{{"--minutes", "5"}, {"--minutes", "5", "--"}, {"--log", "C:/x", "--", "cmd"},
		{"--id=0a1b2c3d", "--", "cmd"}, {"-detach", "--", "cmd"}}
	for _, a := range bad {
		if spawnArgs(a) == nil {
			t.Errorf("%v must be refused", a)
		}
	}
	// A job's own flags after -- are its business.
	if err := spawnArgs([]string{"--", "tool", "--log", "x", "--id", "y"}); err != nil {
		t.Errorf("flags after -- belong to the command: %v", err)
	}
}
