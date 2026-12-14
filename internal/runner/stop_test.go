package runner_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/WillemDeGroef/herdrcron/internal/config"
	"github.com/WillemDeGroef/herdrcron/internal/runner"
	"github.com/WillemDeGroef/herdrcron/internal/store"
)

// waitFor waits, in real time, until cond holds: the code under test runs
// in its own goroutine and blocks on the fake clock.
func (e *env) waitFor(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitClock waits until the code under test waits on the fake clock.
func (e *env) waitClock() {
	e.t.Helper()
	e.waitFor("a clock wait", func() bool { return e.clock.Waiters() > 0 })
}

// stopSteps names the stop calls in order: keys, waits are implied by the
// test driving the clock, then pane read and tab close.
func (e *env) stopSteps() []string {
	var out []string
	for _, c := range e.herdr.Calls() {
		if len(c) < 3 || c[0] != "herdr" {
			continue
		}
		switch cmd := c[1] + " " + c[2]; cmd {
		case "pane send-keys":
			k := "keys"
			for _, x := range c[4:] {
				k += " " + x
			}
			out = append(out, k)
		case "pane read":
			// The read for a blocked notification is not part of a stop;
			// the stop's output tail is 200 lines.
			if flag(c, "--lines") != blockedReadLines {
				out = append(out, cmd)
			}
		case "tab close":
			out = append(out, cmd)
		}
	}
	return out
}

// driveStop moves the fake clock through a stop's two waits: 2 s between
// the Ctrl-C pairs, then 10 s before the tab closes.
func (e *env) driveStop() {
	e.t.Helper()
	e.waitClock()
	e.clock.Advance(2 * time.Second)
	e.waitClock()
	e.clock.Advance(10 * time.Second)
}

// waitEnded waits until the run's row has ended_at and returns it.
func (e *env) waitEnded(id string) store.Run {
	e.t.Helper()
	var r store.Run
	e.waitFor("run "+id+" to end", func() bool {
		r = e.get(id)
		return !r.EndedAt.IsZero()
	})
	return r
}

type stopResult struct {
	run store.Run
	err error
}

// stopAsync calls Stop in a goroutine; Stop blocks on the fake clock.
func (e *env) stopAsync(id string) <-chan stopResult {
	ch := make(chan stopResult, 1)
	go func() {
		r, err := e.runner.Stop(e.ctx, id)
		ch <- stopResult{r, err}
	}()
	return ch
}

func TestUserStopSendsKeysWaitsReadsAndClosesTheTab(t *testing.T) {
	e := newEnv(t)
	e.herdr.output = "last words\n"
	e.herdr.script(working)
	run := e.start(deps())
	e.poll(run.ID)

	res := e.stopAsync(run.ID)
	e.waitClock()
	if got, want := e.stopSteps(), []string{"keys esc", "keys ctrl+c ctrl+c"}; !slices.Equal(got, want) {
		t.Fatalf("before the 2 s wait: %q, want %q", got, want)
	}
	e.clock.Advance(2 * time.Second)
	e.waitClock()
	if got, want := e.stopSteps(), []string{"keys esc", "keys ctrl+c ctrl+c", "keys ctrl+c ctrl+c"}; !slices.Equal(got, want) {
		t.Fatalf("before the 10 s wait: %q, want %q", got, want)
	}
	e.clock.Advance(10 * time.Second)
	r := <-res
	if r.err != nil {
		t.Fatalf("Stop: %v", r.err)
	}
	want := []string{"keys esc", "keys ctrl+c ctrl+c", "keys ctrl+c ctrl+c", "pane read", "tab close"}
	if got := e.stopSteps(); !slices.Equal(got, want) {
		t.Errorf("stop calls = %q, want %q", got, want)
	}
	for _, c := range e.herdr.Calls() {
		if len(c) > 3 && c[1] == "pane" && c[2] == "send-keys" && c[3] != run.HerdrPane {
			t.Errorf("keys sent to pane %s, want %s", c[3], run.HerdrPane)
		}
	}
	got := e.get(run.ID)
	if got.Status != store.StatusStopped || got.ExitReason != "stopped by user" || got.EndedAt.IsZero() || got.OutputTail != "last words\n" {
		t.Errorf("stored run = %+v, want stopped by user with ended_at and the output tail", got)
	}
	if r.run.ID != run.ID || r.run.Status != store.StatusStopped || r.run.EndedAt.IsZero() {
		t.Errorf("Stop returned %+v, want the ended run", r.run)
	}
	if e.herdr.tabOpen(run.HerdrTab) {
		t.Errorf("tab left open after a stop")
	}
	if len(e.herdr.Files()) != 0 {
		t.Errorf("prompt file left on the target")
	}
	if e.runner.Active(run.ID) {
		t.Errorf("stopped run is still tracked")
	}
}

func TestStopUnknownRunIsNotActive(t *testing.T) {
	e := newEnv(t)
	if _, err := e.runner.Stop(e.ctx, "nope"); !errors.Is(err, runner.ErrNotActive) {
		t.Errorf("Stop = %v, want ErrNotActive", err)
	}
}

// After Ctrl-C the agent exits to the shell, and closing the tab removes
// the pane: polls during the stop must not end the run as failed or lost.
func TestPollsDuringAStopLeaveTheRunToTheStop(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	run := e.start(deps())
	e.poll(run.ID)

	res := e.stopAsync(run.ID)
	e.waitClock()
	e.runner.PollTarget(e.ctx, "local")
	e.runner.PollTarget(e.ctx, "local")
	if got := e.get(run.ID); !got.EndedAt.IsZero() || got.Status != store.StatusRunning {
		t.Fatalf("after polls during the stop: %s, ended %v; want still running", got.Status, got.EndedAt)
	}
	if n := e.herdr.count("herdr", "pane", "process-info"); n != 0 {
		t.Errorf("%d process-info calls during a stop, want 0", n)
	}
	e.clock.Advance(2 * time.Second)
	e.waitClock()
	e.runner.PollTarget(e.ctx, "local")
	e.clock.Advance(10 * time.Second)
	if r := <-res; r.err != nil || r.run.Status != store.StatusStopped {
		t.Fatalf("Stop = %+v, %v; want stopped", r.run, r.err)
	}
	if got := e.get(run.ID); got.Status != store.StatusStopped {
		t.Errorf("status = %s, want stopped", got.Status)
	}
}

func TestTimeoutStopsTheRun(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	task := deps()
	task.Timeout.Duration = 2 * time.Hour
	run := e.start(task)
	e.poll(run.ID)

	e.clock.Advance(2*time.Hour - 30*time.Second)
	e.runner.PollTarget(e.ctx, "local")
	if e.clock.Waiters() != 0 || len(e.stopSteps()) != 0 {
		t.Fatalf("stop began before the timeout: %q", e.stopSteps())
	}
	e.clock.Advance(15 * time.Second)
	e.runner.PollTarget(e.ctx, "local")
	e.driveStop()
	got := e.waitEnded(run.ID)
	if got.Status != store.StatusTimeout || got.ExitReason != "timeout after 2h" {
		t.Errorf("run = %s %q, want timeout %q", got.Status, got.ExitReason, "timeout after 2h")
	}
	if e.herdr.tabOpen(run.HerdrTab) {
		t.Errorf("tab left open after a timeout")
	}
}

// The timeout counts while the target does not answer.
func TestTimeoutFiresWhenThePaneListFails(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	task := deps()
	task.Timeout.Duration = 90 * time.Minute
	run := e.start(task)
	e.herdr.mu.Lock()
	e.herdr.serverDown = true
	e.herdr.mu.Unlock()
	e.clock.Advance(91 * time.Minute)
	e.runner.PollTarget(e.ctx, "local")
	e.driveStop()
	got := e.waitEnded(run.ID)
	if got.Status != store.StatusTimeout || got.ExitReason != "timeout after 1h30m" {
		t.Errorf("run = %s %q, want timeout %q", got.Status, got.ExitReason, "timeout after 1h30m")
	}
}

func TestOnBlockedStopStopsOnTheFirstBlockedSample(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked)
	task := deps()
	task.OnBlocked = "stop"
	run := e.start(task)
	e.poll(run.ID)
	if len(e.stopSteps()) != 0 {
		t.Fatalf("stop began while working")
	}
	e.poll(run.ID)
	e.driveStop()
	got := e.waitEnded(run.ID)
	if got.Status != store.StatusStopped || got.ExitReason != "blocked (on_blocked: stop)" {
		t.Errorf("run = %s %q, want stopped %q", got.Status, got.ExitReason, "blocked (on_blocked: stop)")
	}
}

func TestOnBlockedNotifyKeepsTheRun(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked, blocked)
	run := e.start(deps()) // on_blocked: notify
	if got := e.statuses(run.ID, 3); !slices.Equal(got, []string{"running", "blocked", "blocked"}) {
		t.Fatalf("statuses = %v, want running, blocked, blocked", got)
	}
	if steps := e.stopSteps(); len(steps) != 0 || e.clock.Waiters() != 0 {
		t.Errorf("on_blocked: notify began a stop: %q", steps)
	}
}

func TestOnEndIsCalledOncePerEndedRun(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, idle, idle)       // done
	e.herdr.script(working, vanished)         // lost
	e.herdr.script(working, working, working) // stopped
	done, lost, stopped := e.start(deps()), e.start(deps()), e.start(deps())
	e.herdr.mu.Lock()
	e.herdr.failRun = true
	e.herdr.mu.Unlock()
	failed := e.start(deps())
	e.statuses(done.ID, 3)
	res := e.stopAsync(stopped.ID)
	e.driveStop()
	if r := <-res; r.err != nil {
		t.Fatal(r.err)
	}

	want := map[string]string{
		failed.ID: store.StatusFailed, lost.ID: store.StatusLost,
		done.ID: store.StatusDone, stopped.ID: store.StatusStopped,
	}
	got := e.endedRuns()
	if len(got) != len(want) {
		t.Fatalf("OnEnd called %d times, want %d: %+v", len(got), len(want), got)
	}
	for _, r := range got {
		if want[r.ID] != r.Status || r.EndedAt.IsZero() {
			t.Errorf("OnEnd(%s) status %s ended %v, want %s with ended_at", r.ID, r.Status, r.EndedAt, want[r.ID])
		}
		delete(want, r.ID)
	}
}

func TestActiveRunsIncludesRunsBeingStopped(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, working)
	e.herdr.script(working, working)
	a, b := e.start(deps()), e.start(deps())
	ids := func(runs []store.Run) []string {
		var out []string
		for _, r := range runs {
			out = append(out, r.ID)
		}
		slices.Sort(out)
		return out
	}
	want := []string{a.ID, b.ID}
	slices.Sort(want)
	if got := ids(e.runner.ActiveRuns()); !slices.Equal(got, want) {
		t.Fatalf("ActiveRuns = %v, want %v", got, want)
	}
	res := e.stopAsync(a.ID)
	e.waitClock()
	if got := e.runner.ActiveRuns(); len(got) != 2 {
		t.Errorf("ActiveRuns during a stop = %d runs, want 2", len(got))
	}
	e.clock.Advance(2 * time.Second)
	e.waitClock()
	e.clock.Advance(10 * time.Second)
	<-res
	if got := e.runner.ActiveRuns(); len(got) != 1 || got[0].ID != b.ID || got[0].Status != store.StatusRunning {
		t.Errorf("ActiveRuns after the stop = %+v, want only %s", got, b.ID)
	}
}

func TestSecondStopWaitsForTheFirst(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	run := e.start(deps())
	first := e.stopAsync(run.ID)
	e.waitClock()
	second := e.stopAsync(run.ID)
	e.clock.Advance(2 * time.Second)
	e.waitClock()
	e.clock.Advance(10 * time.Second)
	for _, ch := range []<-chan stopResult{first, second} {
		if r := <-ch; r.err != nil || r.run.Status != store.StatusStopped {
			t.Errorf("Stop = %+v, %v; want the stopped run", r.run, r.err)
		}
	}
	if n := e.herdr.count("herdr", "pane", "send-keys"); n != 3 {
		t.Errorf("%d send-keys calls, want 3 (one stop)", n)
	}
	if n := len(e.endedRuns()); n != 1 {
		t.Errorf("OnEnd called %d times, want 1", n)
	}
}

// A daemon that shuts down mid-stop leaves the run open for Recover, and
// Run does not return before the stop has given up.
func TestShutdownDuringAStopLeavesTheRunOpen(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	run := e.start(deps())
	ctx, cancel := context.WithCancel(e.ctx)
	ran := make(chan struct{})
	go func() {
		e.runner.Run(ctx)
		close(ran)
	}()
	res := e.stopAsync(run.ID)
	e.waitFor("the first ctrl+c", func() bool { return e.herdr.count("herdr", "pane", "send-keys") == 2 })
	cancel()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if r := <-res; r.err == nil {
		t.Errorf("Stop = %+v, want an error for the interrupted stop", r.run)
	}
	if got := e.get(run.ID); !got.EndedAt.IsZero() || got.Status != store.StatusRunning {
		t.Errorf("run = %s ended %v, want still open", got.Status, got.EndedAt)
	}
	if n := e.herdr.count("herdr", "tab", "close"); n != 0 {
		t.Errorf("tab closed by an interrupted stop")
	}
	if _, err := e.runner.Stop(e.ctx, run.ID); err == nil {
		t.Errorf("Stop after Run returned succeeded")
	}
}

// A stop that lands after the herdr server restored the pane id must not
// send keys to the new shell or close its tab.
func TestUserStopOfAReplacedPaneEndsLost(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	run := e.start(deps())
	e.poll(run.ID)
	e.herdr.restartServer()

	got, err := e.runner.Stop(e.ctx, run.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got.Status != store.StatusLost || got.ExitReason != "pane replaced: herdr server restarted" || got.EndedAt.IsZero() {
		t.Errorf("Stop = %s %q ended %v, want lost", got.Status, got.ExitReason, got.EndedAt)
	}
	if steps := e.stopSteps(); len(steps) != 0 {
		t.Errorf("stop touched the restored pane: %q", steps)
	}
	if !e.herdr.tabOpen(run.HerdrTab) {
		t.Errorf("restored tab was closed")
	}
	notes := e.notifications()
	if len(notes) != 1 || notes[0].event != config.EventLost {
		t.Errorf("notifications = %+v, want one lost", notes)
	}
}

// A timeout decided before the pane list must not stop the shell a
// restarted server restored under the run's pane id.
func TestTimeoutOfAReplacedPaneEndsLost(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, working)
	task := deps()
	task.Timeout.Duration = 2 * time.Hour
	run := e.start(task)
	e.poll(run.ID)
	e.herdr.restartServer()

	e.clock.Advance(2 * time.Hour)
	e.runner.PollTarget(e.ctx, "local")
	got := e.waitEnded(run.ID)
	if got.Status != store.StatusLost || got.ExitReason != "pane replaced: herdr server restarted" {
		t.Errorf("run = %s %q, want lost %q", got.Status, got.ExitReason, "pane replaced: herdr server restarted")
	}
	if e.clock.Waiters() != 0 {
		t.Errorf("timeout waited to send keys")
	}
	if steps := e.stopSteps(); len(steps) != 0 {
		t.Errorf("stop touched the restored pane: %q", steps)
	}
	if !e.herdr.tabOpen(run.HerdrTab) {
		t.Errorf("restored tab was closed")
	}
	notes := e.notifications()
	if len(notes) != 1 || notes[0].event != config.EventLost {
		t.Errorf("notifications = %+v, want one lost", notes)
	}
}

// A run stored before herdr_terminal existed cannot be told from a
// restored pane, so a user stop still stops it.
func TestUserStopWithoutATerminalIDStillStops(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, working)
	run := e.start(deps())
	e.poll(run.ID)
	old := e.get(run.ID)
	old.HerdrTerminal = ""
	if err := e.store.UpdateRun(e.ctx, old); err != nil {
		t.Fatal(err)
	}
	e.restart(deps())
	if !e.runner.Active(run.ID) {
		t.Fatal("recovered run is not tracked")
	}

	res := e.stopAsync(run.ID)
	e.driveStop()
	r := <-res
	if r.err != nil || r.run.Status != store.StatusStopped || r.run.ExitReason != "stopped by user" {
		t.Fatalf("Stop = %s %q, %v; want stopped by user", r.run.Status, r.run.ExitReason, r.err)
	}
	if e.herdr.tabOpen(run.HerdrTab) {
		t.Errorf("tab left open")
	}
}

// With blocked_grace, a blocked run is stopped once it has stayed blocked
// for the grace, with a reason that names the block.
func TestBlockedGraceStopsTheRunWhenTheGraceRunsOut(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked)
	task := deps()
	task.OnBlocked = "stop"
	task.BlockedGrace.Duration = 15 * time.Minute
	run := e.start(task)
	if got := e.statuses(run.ID, 2); !slices.Equal(got, []string{"running", "blocked"}) {
		t.Fatalf("statuses = %v, want running, blocked", got)
	}
	e.clock.Advance(14*time.Minute + 30*time.Second)
	if e.poll(run.ID) != store.StatusBlocked || len(e.stopSteps()) != 0 {
		t.Fatalf("stop began %v into the block, before the 15m grace: %q", 14*time.Minute+45*time.Second, e.stopSteps())
	}
	e.poll(run.ID) // 15m blocked
	e.driveStop()
	got := e.waitEnded(run.ID)
	if got.Status != store.StatusStopped || got.ExitReason != "blocked for 15m (on_blocked: stop)" {
		t.Errorf("run = %s %q, want stopped %q", got.Status, got.ExitReason, "blocked for 15m (on_blocked: stop)")
	}
	// The blocked notification went out on entry, during the grace. The
	// stop itself does not notify.
	if ev := e.events(); !slices.Equal(ev, []string{"blocked"}) {
		t.Errorf("events = %q, want only blocked", ev)
	}
}

// The grace clock starts again each time the run enters blocked.
func TestBlockedGraceResetsWhenTheRunLeavesBlocked(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(blocked, working, blocked)
	task := deps()
	task.OnBlocked = "stop"
	task.BlockedGrace.Duration = 15 * time.Minute
	run := e.start(task)
	e.poll(run.ID) // blocked
	e.clock.Advance(10 * time.Minute)
	if e.poll(run.ID) != store.StatusRunning {
		t.Fatalf("run did not go back to running")
	}
	e.poll(run.ID) // blocked again: the clock starts here
	e.clock.Advance(10 * time.Minute)
	if got := e.poll(run.ID); got != store.StatusBlocked || len(e.stopSteps()) != 0 {
		t.Fatalf("run = %s, stop steps %q: the grace did not reset", got, e.stopSteps())
	}
}

// An idle sample ends the block: a run answered just before the grace runs
// out is not stopped on the idle poll that follows.
func TestBlockedGraceDoesNotStopARunThatWentIdle(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked, idle)
	task := deps()
	task.OnBlocked = "stop"
	task.BlockedGrace.Duration = 15 * time.Minute
	run := e.start(task)
	e.poll(run.ID) // running
	e.poll(run.ID) // blocked
	e.clock.Advance(15 * time.Minute)
	e.poll(run.ID) // idle, first of two
	if steps := e.stopSteps(); len(steps) != 0 {
		t.Fatalf("stop began on an idle sample: %q", steps)
	}
	if got := e.poll(run.ID); got != store.StatusDone {
		t.Errorf("run = %s, want done", got)
	}
}

// The grace clock is stored with the run. A run blocked for 10m of a 15m
// grace and recovered by a restarted daemon is stopped 5m after the restart,
// not 15m.
func TestBlockedGraceSurvivesADaemonRestart(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked)
	task := deps()
	task.OnBlocked = "stop"
	task.BlockedGrace.Duration = 15 * time.Minute
	run := e.start(task)
	if got := e.statuses(run.ID, 2); !slices.Equal(got, []string{"running", "blocked"}) {
		t.Fatalf("statuses = %v, want running, blocked", got)
	}
	enteredBlocked := e.clock.Now()
	if got := e.get(run.ID).BlockedSince; !got.Equal(enteredBlocked) {
		t.Fatalf("stored BlockedSince = %v, want %v", got, enteredBlocked)
	}
	e.clock.Advance(10 * time.Minute)
	e.restart(task)
	if got := e.get(run.ID); got.Status != store.StatusBlocked || len(e.stopSteps()) != 0 {
		t.Fatalf("recovered run = %s, stop steps %q: want blocked and no stop yet", got.Status, e.stopSteps())
	}
	if got := e.get(run.ID).BlockedSince; !got.Equal(enteredBlocked) {
		t.Fatalf("BlockedSince after restart = %v, want the stored %v", got, enteredBlocked)
	}

	e.clock.Advance(4*time.Minute + 30*time.Second)
	if e.poll(run.ID) != store.StatusBlocked || len(e.stopSteps()) != 0 {
		t.Fatalf("stop began before the grace ran out: %q", e.stopSteps())
	}
	e.poll(run.ID) // 15m since the run entered blocked, 5m after the restart
	e.driveStop()
	got := e.waitEnded(run.ID)
	if got.Status != store.StatusStopped || got.ExitReason != "blocked for 15m (on_blocked: stop)" {
		t.Errorf("run = %s %q, want stopped %q", got.Status, got.ExitReason, "blocked for 15m (on_blocked: stop)")
	}
	if !got.BlockedSince.IsZero() {
		t.Errorf("stored BlockedSince after end = %v, want zero", got.BlockedSince)
	}
}

// Time the daemon was down counts toward the grace: if the remaining grace
// ran out before the daemon came back, recovery stops the run at once.
func TestBlockedGraceStopsOnRecoveryWhenDowntimeExceedsGrace(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked)
	task := deps()
	task.OnBlocked = "stop"
	task.BlockedGrace.Duration = 15 * time.Minute
	run := e.start(task)
	if got := e.statuses(run.ID, 2); !slices.Equal(got, []string{"running", "blocked"}) {
		t.Fatalf("statuses = %v, want running, blocked", got)
	}
	e.clock.Advance(15 * time.Minute)
	e.restart(task)
	e.driveStop()
	got := e.waitEnded(run.ID)
	if got.Status != store.StatusStopped || got.ExitReason != "blocked for 15m (on_blocked: stop)" {
		t.Errorf("run = %s %q, want stopped %q", got.Status, got.ExitReason, "blocked for 15m (on_blocked: stop)")
	}
	if !got.BlockedSince.IsZero() {
		t.Errorf("stored BlockedSince after end = %v, want zero", got.BlockedSince)
	}
}

// Entering blocked from a non-blocked status always starts a fresh clock,
// even if the row carried a stale BlockedSince (for example after a
// rollback to a pre-v4 binary that answered the block without clearing the
// column, followed by an upgrade back to v4 while the run was running).
func TestEnteringBlockedOverwritesStaleBlockedSince(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked)
	task := deps()
	task.OnBlocked = "stop"
	task.BlockedGrace.Duration = 15 * time.Minute
	run := e.start(task)
	if got := e.poll(run.ID); got != store.StatusRunning {
		t.Fatalf("status = %s, want running", got)
	}
	stale := e.clock.Now().Add(-30 * time.Minute)
	stored := e.get(run.ID)
	stored.BlockedSince = stale
	if err := e.store.UpdateRun(e.ctx, stored); err != nil {
		t.Fatal(err)
	}

	e.restart(task)
	restartedAt := e.clock.Now()
	if got := e.get(run.ID); got.Status != store.StatusBlocked || len(e.stopSteps()) != 0 {
		t.Fatalf("recovered run = %s, stop steps %q: stale BlockedSince must not stop immediately", got.Status, e.stopSteps())
	}
	if got := e.get(run.ID).BlockedSince; !got.Equal(restartedAt) {
		t.Fatalf("stored BlockedSince = %v, want fresh clock %v", got, restartedAt)
	}
}

// A run recovered as blocked without a stored time (stored before schema
// version 4) starts its clock at its first sample after the restart, and
// storing that time sends no second blocked notification.
func TestBlockedGraceOfARunWithoutAStoredTimeStartsAtTheFirstSample(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked)
	task := deps()
	task.OnBlocked = "stop"
	task.BlockedGrace.Duration = 15 * time.Minute
	run := e.start(task)
	if got := e.statuses(run.ID, 2); !slices.Equal(got, []string{"running", "blocked"}) {
		t.Fatalf("statuses = %v, want running, blocked", got)
	}
	stored := e.get(run.ID)
	stored.BlockedSince = time.Time{}
	if err := e.store.UpdateRun(e.ctx, stored); err != nil {
		t.Fatal(err)
	}
	countBlocked := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()
		n := 0
		for _, note := range e.notes {
			if note.event == config.EventBlocked {
				n++
			}
		}
		return n
	}
	before := countBlocked()
	e.clock.Advance(15 * time.Minute)
	e.restart(task)
	restartedAt := e.clock.Now()
	if got := e.get(run.ID); got.Status != store.StatusBlocked || len(e.stopSteps()) != 0 {
		t.Fatalf("recovered run = %s, stop steps %q: the clock should start again", got.Status, e.stopSteps())
	}
	if got := e.get(run.ID).BlockedSince; !got.Equal(restartedAt) {
		t.Fatalf("stored BlockedSince = %v, want the first sample after the restart %v", got, restartedAt)
	}
	if got := countBlocked(); got != before {
		t.Errorf("blocked notifications = %d after the restart, want %d", got, before)
	}

	e.clock.Advance(14*time.Minute + 30*time.Second)
	if e.poll(run.ID) != store.StatusBlocked || len(e.stopSteps()) != 0 {
		t.Fatalf("stop began before a full grace after the restart: %q", e.stopSteps())
	}
	e.poll(run.ID) // 15m from the sample after the restart
	e.driveStop()
	if got := e.waitEnded(run.ID); got.Status != store.StatusStopped {
		t.Errorf("run = %s, want stopped", got.Status)
	}
}

// A run that leaves blocked clears the stored time, so a later block and a
// restart count from the new block.
func TestLeavingBlockedClearsTheStoredBlockedSince(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, blocked, working)
	task := deps()
	task.OnBlocked = "stop"
	task.BlockedGrace.Duration = 15 * time.Minute
	run := e.start(task)
	if got := e.statuses(run.ID, 2); !slices.Equal(got, []string{"running", "blocked"}) {
		t.Fatalf("statuses = %v, want running, blocked", got)
	}
	if e.get(run.ID).BlockedSince.IsZero() {
		t.Fatal("stored BlockedSince is zero while blocked")
	}
	if got := e.poll(run.ID); got != store.StatusRunning {
		t.Fatalf("status = %s, want running", got)
	}
	if got := e.get(run.ID).BlockedSince; !got.IsZero() {
		t.Errorf("stored BlockedSince after leaving blocked = %v, want zero", got)
	}
}

// A single non-blocked sample that does not take the run out of blocked
// (one un-debounced idle poll or a brief no-agent blip) must not reset the
// grace clock.
func TestBlockedGraceDoesNotResetOnTransientNonBlockedSample(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flicker sample
	}{
		{name: "single idle poll", flicker: idle},
		{name: "brief no-agent blip", flicker: starting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.herdr.script(working, blocked, tc.flicker, blocked)
			task := deps()
			task.OnBlocked = "stop"
			task.BlockedGrace.Duration = 15 * time.Minute
			run := e.start(task)
			if got := e.statuses(run.ID, 2); !slices.Equal(got, []string{"running", "blocked"}) {
				t.Fatalf("statuses = %v, want running, blocked", got)
			}
			e.clock.Advance(10 * time.Minute)
			if got := e.poll(run.ID); got != store.StatusBlocked || len(e.stopSteps()) != 0 {
				t.Fatalf("on flicker: status = %s, stop steps = %q", got, e.stopSteps())
			}
			e.clock.Advance(5 * time.Minute)
			e.poll(run.ID) // 15m since the initial blocked sample
			e.driveStop()
			got := e.waitEnded(run.ID)
			if got.Status != store.StatusStopped || got.ExitReason != "blocked for 15m (on_blocked: stop)" {
				t.Errorf("run = %s %q, want stopped %q", got.Status, got.ExitReason, "blocked for 15m (on_blocked: stop)")
			}
		})
	}
}
