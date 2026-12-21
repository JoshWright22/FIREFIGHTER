package sysinfo

import "testing"

// 12/21 06:19: the lock screen held game mode for 12 minutes while the human was away.
func TestLockScreenIsNotAGame(t *testing.T) {
	for _, n := range []string{"LockApp.exe", "logonui.exe", "explorer.exe"} {
		if !shellScreen(n) {
			t.Errorf("%s is Windows' own screen, not a game", n)
		}
	}
	for _, n := range []string{"tf_win64.exe", "overwatch.exe", ""} {
		if shellScreen(n) {
			t.Errorf("%q must still count", n)
		}
	}
}
