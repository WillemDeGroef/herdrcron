package runner_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/WillemDeGroef/herdrcron/internal/config"
	"github.com/WillemDeGroef/herdrcron/internal/herdr"
	"github.com/WillemDeGroef/herdrcron/internal/store"
)

// exitTask is deps with done_when: exit and on_done: close_tab.
func exitTask() config.Task {
	t := deps()
	t.DoneWhen = "exit"
	t.OnDone = "close_tab"
	return t
}

// With done_when: exit an idle agent (waiting on subagents or a wakeup) keeps
// the run running; the run ends done once the agent has exited and the shell
// is back in the foreground, and only then is the tab closed.
func TestDoneWhenExitWaitsForTheAgentToExit(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, idle, idle, doneS, idle, working, idle, shell)
	run := e.start(exitTask())

	got := e.statuses(run.ID, 7)
	if slices.ContainsFunc(got, func(s string) bool { return s != store.StatusRunning }) {
		t.Fatalf("statuses = %v, want running while the agent is alive", got)
	}
	if !e.herdr.tabOpen(run.HerdrTab) {
		t.Fatalf("tab closed while the agent is alive")
	}
	if got := e.poll(run.ID); got != store.StatusDone {
		t.Fatalf("status after the agent exited = %s, want done", got)
	}
	r := e.get(run.ID)
	if r.ExitReason != "" || r.EndedAt.IsZero() {
		t.Errorf("ended run = %q ended %v, want done with no reason", r.ExitReason, r.EndedAt)
	}
	if e.herdr.tabOpen(r.HerdrTab) {
		t.Errorf("on_done close_tab left the tab open after the agent exited")
	}
}

// herdr can still report the agent idle for a sample after its process
// exited; the shell in the foreground ends the run all the same.
func TestDoneWhenExitEndsWhenShellIsBackWhileHerdrStillSaysIdle(t *testing.T) {
	e := newEnv(t)
	staleIdle := idle
	staleIdle.atPrompt = true
	e.herdr.script(working, idle, staleIdle)
	run := e.start(exitTask())
	got := e.statuses(run.ID, 3)
	if !slices.Equal(got, []string{"running", "running", "done"}) {
		t.Fatalf("statuses = %v, want running, running, done", got)
	}
}

// An idle agent that never exits runs into the timeout.
func TestDoneWhenExitIdleAgentTimesOut(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, idle)
	task := exitTask()
	task.Timeout.Duration = time.Hour
	run := e.start(task)
	e.statuses(run.ID, 3)

	e.clock.Advance(time.Hour)
	e.runner.PollTarget(e.ctx, "local")
	e.driveStop()
	got := e.waitEnded(run.ID)
	if got.Status != store.StatusTimeout {
		t.Errorf("run = %s %q, want timeout", got.Status, got.ExitReason)
	}
}

// done_when: idle (and an unset done_when) keeps the 2-poll debounce.
func TestDoneWhenIdleEndsOnTwoIdlePolls(t *testing.T) {
	for _, v := range []string{"idle", ""} {
		e := newEnv(t)
		e.herdr.script(working, idle, idle)
		task := deps()
		task.DoneWhen = v
		run := e.start(task)
		got := e.statuses(run.ID, 3)
		if !slices.Equal(got, []string{"running", "running", "done"}) {
			t.Errorf("done_when %q: statuses = %v, want running, running, done", v, got)
		}
	}
}

// In exit mode, a process-info error or missing/zero pid fields must keep
// the run running instead of ending it prematurely.
func TestDoneWhenExitStaysRunningWhenProcessInfoErrorsOrLacksPIDs(t *testing.T) {
	e := newEnv(t)
	pid, zero := uint32(100), uint32(0)
	errIdle := idle
	errIdle.processInfoErr = errors.New("process-info unavailable")
	noShellPID := idle
	noShellPID.processInfo = &herdr.PaneProcessInfo{ForegroundProcessGroupID: &pid}
	noFG := idle
	noFG.processInfo = &herdr.PaneProcessInfo{ShellPID: &pid}
	zeroPIDs := doneS
	zeroPIDs.processInfo = &herdr.PaneProcessInfo{ShellPID: &zero, ForegroundProcessGroupID: &zero}

	e.herdr.script(working, errIdle, noShellPID, noFG, zeroPIDs, shell)
	run := e.start(exitTask())

	got := e.statuses(run.ID, 5)
	if slices.ContainsFunc(got, func(s string) bool { return s != store.StatusRunning }) {
		t.Fatalf("statuses = %v, want running while process-info fails or lacks valid pids", got)
	}
	if !e.herdr.tabOpen(run.HerdrTab) {
		t.Fatalf("tab closed while process-info was unavailable")
	}
	if got := e.poll(run.ID); got != store.StatusDone {
		t.Fatalf("status after shell returned = %s, want done", got)
	}
}

// In exit mode, done/unknown with a live agent stay running, a blocked run
// returns to running when the agent goes idle/done, and a stale done with
// the shell back in the foreground ends done.
func TestDoneWhenExitHandlesDoneUnknownAndBlockedTransitions(t *testing.T) {
	e := newEnv(t)
	unknownAgent := sample{status: herdr.AgentStatusUnknown, agent: "claude"}
	staleDone := doneS
	staleDone.atPrompt = true
	e.herdr.script(working, blocked, idle, doneS, unknownAgent, working, doneS, staleDone)
	run := e.start(exitTask())

	got := e.statuses(run.ID, 8)
	want := []string{"running", "blocked", "running", "running", "running", "running", "running", "done"}
	if !slices.Equal(got, want) {
		t.Fatalf("statuses = %v, want %v", got, want)
	}
}
