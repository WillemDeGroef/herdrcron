package daemon_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Issue #78: a run that blocks on a permission dialog sends a blocked
// notification that shows the dialog, so whoever reads it sees the command
// being asked about without opening herdr.
func TestBlockedNotificationShowsThePermissionDialog(t *testing.T) {
	l := newLifecycle(t, time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC), "timeout: 1h\n")
	dir := t.TempDir()
	script, out := filepath.Join(dir, "rec"), filepath.Join(dir, "calls")
	write(t, script, "#!/bin/sh\nprintf '%s<END>' \"$1\" >> "+out+"\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, l.p.ConfigFile(), "timezone: UTC\nnotify:\n  command: ["+script+"]\n  on: [blocked]\n")
	l.herdr.setOutput("│ Bash command        │\n│   rm -rf build      │\n│ Do you want to proceed? │\n\n\n")
	l.start()
	run := l.mustRunNow()
	l.herdr.set(run.HerdrPane, paneBlocked)
	var calls string
	l.advanceUntil("the blocked notification", pollStep, func() bool {
		data, _ := os.ReadFile(out)
		calls = string(data)
		return strings.Contains(calls, "<END>")
	})
	want := "herdrcron: job blocked (target local, run " + run.ID + ")\n\n" +
		"│ Bash command        │\n│   rm -rf build      │\n│ Do you want to proceed? │<END>"
	if calls != want {
		t.Errorf("notify calls = %q, want %q", calls, want)
	}
}
