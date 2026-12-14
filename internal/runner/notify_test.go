package runner_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func (e *env) events() []string {
	var out []string
	for _, n := range e.notifications() {
		out = append(out, n.event)
	}
	return out
}

func TestBlockedNotifiesOncePerChangeToBlocked(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked, blocked, blocked, working, blocked, blocked)
	run := e.start(deps())
	e.statuses(run.ID, 4)
	if got := e.events(); !slices.Equal(got, []string{"blocked"}) {
		t.Fatalf("after one change to blocked and two more blocked polls: events = %q, want one blocked", got)
	}
	e.statuses(run.ID, 3)
	if got := e.events(); !slices.Equal(got, []string{"blocked", "blocked"}) {
		t.Fatalf("after a second change to blocked: events = %q, want two blocked", got)
	}
	want := "herdrcron: deps blocked (target local, run " + run.ID + ")"
	if got := e.notifications()[0].message; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

func TestRecoveredBlockedRunDoesNotNotifyAgain(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked, blocked)
	run := e.start(deps())
	e.statuses(run.ID, 2)
	e.restart(deps())
	e.poll(run.ID)
	if got := e.events(); !slices.Equal(got, []string{"blocked"}) {
		t.Errorf("events = %q, want the one blocked from before the restart", got)
	}
}

func TestOnBlockedStopNotifiesBlockedButNotTheStop(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked)
	task := deps()
	task.OnBlocked = "stop"
	run := e.start(task)
	e.statuses(run.ID, 2)
	e.driveStop()
	e.waitEnded(run.ID)
	if got := e.events(); !slices.Equal(got, []string{"blocked"}) {
		t.Errorf("events = %q, want only blocked", got)
	}
}

func TestEndsThatNotify(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, vanished)         // lost
	e.herdr.script(working, idle, idle)       // done: no notification
	e.herdr.script(working, working, working) // stopped: no notification
	lost, done, stopped := e.start(deps()), e.start(deps()), e.start(deps())
	e.statuses(lost.ID, 3)
	res := e.stopAsync(stopped.ID)
	e.driveStop()
	<-res
	for _, id := range []string{lost.ID, done.ID, stopped.ID} {
		e.waitEnded(id)
	}
	want := []notification{{"lost", "herdrcron: deps lost: pane gone (target local, run " + lost.ID + ")"}}
	if got := e.notifications(); !slices.Equal(got, want) {
		t.Errorf("notifications = %q, want %q", got, want)
	}
}

func TestFailedRunNotifies(t *testing.T) {
	e := newEnv(t)
	e.herdr.preflight = "agent command claude not found on PATH"
	run := e.start(deps())
	got := e.notifications()
	if len(got) != 1 || got[0].event != "failed" {
		t.Fatalf("notifications = %q, want one failed", got)
	}
	r := e.get(run.ID)
	if want := "herdrcron: deps failed: " + r.ExitReason + " (target local, run " + run.ID + ")"; got[0].message != want {
		t.Errorf("message = %q, want %q", got[0].message, want)
	}
}

func TestTimeoutNotifies(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	task := deps()
	task.Timeout.Duration = time.Hour
	run := e.start(task)
	e.clock.Advance(time.Hour)
	e.runner.PollTarget(e.ctx, "local")
	e.driveStop()
	e.waitEnded(run.ID)
	if got := e.events(); !slices.Equal(got, []string{"timeout"}) {
		t.Errorf("events = %q, want timeout", got)
	}
}

// blockedReadLines is the --lines of the pane read for a blocked
// notification (the runner's blockedReadLines).
const blockedReadLines = "100"

const permissionDialog = "● Bash(rm -rf build)\n" +
	"╭──────────────────────────────╮\n" +
	"│ Bash command                 │\n" +
	"│   rm -rf build               │\n" +
	"│ Do you want to proceed?      │\n" +
	"│ ❯ 1. Yes                     │\n" +
	"│   2. No                      │\n" +
	"╰──────────────────────────────╯\n\n\n"

func TestBlockedNotificationShowsTheLastLinesOfThePane(t *testing.T) {
	e := newEnv(t)
	e.herdr.output = permissionDialog
	e.herdr.script(working, blocked)
	run := e.start(deps())
	e.statuses(run.ID, 2)
	notes := e.notifications()
	if len(notes) != 1 || notes[0].event != "blocked" {
		t.Fatalf("notifications = %q, want one blocked", notes)
	}
	want := "herdrcron: deps blocked (target local, run " + run.ID + ")\n\n" +
		"● Bash(rm -rf build)\n" +
		"╭──────────────────────────────╮\n" +
		"│ Bash command │\n" +
		"│ rm -rf build │\n" +
		"│ Do you want to proceed? │\n" +
		"│ ❯ 1. Yes │\n" +
		"│ 2. No │\n" +
		"╰──────────────────────────────╯"
	if notes[0].message != want {
		t.Errorf("message =\n%s\nwant\n%s", notes[0].message, want)
	}
	if c := e.lastCall("herdr", "pane", "read"); !slices.Equal(c, []string{"herdr", "pane", "read", run.HerdrPane, "--source", "recent-unwrapped", "--lines", blockedReadLines}) {
		t.Errorf("pane read = %q, want the last 100 unwrapped lines", c)
	}
}

func TestBlockedNotificationIsSentWhenThePaneCannotBeRead(t *testing.T) {
	e := newEnv(t)
	e.herdr.output = permissionDialog
	e.herdr.failRead = true
	e.herdr.script(working, blocked)
	run := e.start(deps())
	e.statuses(run.ID, 2)
	notes := e.notifications()
	if len(notes) != 1 || notes[0].event != "blocked" {
		t.Fatalf("notifications = %q, want one blocked", notes)
	}
	if want := "herdrcron: deps blocked (target local, run " + run.ID + ")"; notes[0].message != want {
		t.Errorf("message = %q, want %q", notes[0].message, want)
	}
	if !strings.Contains(string(e.log.Bytes()), "cannot read the blocked pane") {
		t.Errorf("log = %s, want a warning about the pane read", e.log.Bytes())
	}
}

// Stopping the daemon (cancelling the poll context) cancels an in-flight
// blocked pane read at once instead of waiting for blockedReadTimeout, logs
// no warning, and still sends the plain blocked notification.
func TestBlockedReadCancelsQuietlyWhenPollContextIsCancelled(t *testing.T) {
	e := newEnv(t)
	e.herdr.output = permissionDialog
	e.herdr.script(working, blocked)
	run := e.start(deps())
	e.poll(run.ID)

	entered, release := e.herdr.holdRead()
	t.Cleanup(func() { close(release) })

	pollCtx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() {
		e.runner.PollTarget(pollCtx, "local")
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("pane read did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PollTarget did not cancel the blocked pane read")
	}
	if got := e.get(run.ID).Status; got != "blocked" {
		t.Errorf("status = %q, want blocked", got)
	}
	notes := e.notifications()
	if len(notes) != 1 || notes[0].event != "blocked" {
		t.Fatalf("notifications = %q, want one blocked", notes)
	}
	if want := "herdrcron: deps blocked (target local, run " + run.ID + ")"; notes[0].message != want {
		t.Errorf("message = %q, want %q", notes[0].message, want)
	}
	if strings.Contains(string(e.log.Bytes()), "cannot read the blocked pane") {
		t.Errorf("log = %s, want no warning when cancelled", e.log.Bytes())
	}
}
