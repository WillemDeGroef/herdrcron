package runner_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WillemDeGroef/herdrcron/internal/config"
	"github.com/WillemDeGroef/herdrcron/internal/store"
)

// signalTask is deps with done_when: signal and on_done: close_tab.
func signalTask() config.Task {
	t := deps()
	t.DoneWhen = "signal"
	t.OnDone = "close_tab"
	return t
}

func markerPath(runID string) string { return "~/.cache/herdrcron/runs/" + runID + ".done" }

// The prompt file ends with the line that tells the agent how to signal.
func TestDoneWhenSignalAppendsTheTouchLineToThePrompt(t *testing.T) {
	e := newEnv(t)
	run := e.start(signalTask())
	got := string(e.herdr.Files()["~/.cache/herdrcron/runs/"+run.ID+".md"])
	want := prompt + "\n\nWhen you are completely finished, run `touch " + markerPath(run.ID) + "`.\n"
	if got != want {
		t.Errorf("prompt file = %q, want %q", got, want)
	}
}

// Other modes get the prompt as written.
func TestDoneWhenIdleAndExitLeaveThePromptAlone(t *testing.T) {
	for _, mode := range []string{"idle", "exit"} {
		e := newEnv(t)
		task := deps()
		task.DoneWhen = mode
		run := e.start(task)
		if got := string(e.herdr.Files()["~/.cache/herdrcron/runs/"+run.ID+".md"]); got != prompt {
			t.Errorf("%s: prompt file = %q, want the prompt", mode, got)
		}
	}
}

// An idle agent that has not signalled (waiting on a background subagent,
// say) keeps the run running; the marker ends it done at the next poll, the
// tab is closed and both run files are removed.
func TestDoneWhenSignalEndsOnTheMarker(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, idle, idle, doneS, idle, working, idle)
	run := e.start(signalTask())

	got := e.statuses(run.ID, 7)
	if slices.ContainsFunc(got, func(s string) bool { return s != store.StatusRunning }) {
		t.Fatalf("statuses = %v, want running until the agent signals", got)
	}
	e.herdr.touch(markerPath(run.ID))
	if got := e.poll(run.ID); got != store.StatusDone {
		t.Fatalf("status after the signal = %s, want done", got)
	}
	r := e.get(run.ID)
	if r.ExitReason != "" {
		t.Errorf("exit reason = %q, want none", r.ExitReason)
	}
	if e.herdr.tabOpen(r.HerdrTab) {
		t.Errorf("on_done close_tab left the tab open")
	}
	if files := e.herdr.Files(); len(files) != 0 {
		t.Errorf("run files left on the target: %v", files)
	}
}

// The marker counts while herdr still reports the agent working.
func TestDoneWhenSignalEndsWhileStillWorking(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	run := e.start(signalTask())
	if got := e.poll(run.ID); got != store.StatusRunning {
		t.Fatalf("status = %s, want running", got)
	}
	e.herdr.touch(markerPath(run.ID))
	if got := e.poll(run.ID); got != store.StatusDone {
		t.Fatalf("status after the signal = %s, want done", got)
	}
}

// The marker ends a blocked run done, also within an on_blocked: stop grace
// (#74): the grace does not stop a run that has signalled.
func TestDoneWhenSignalEndsABlockedRunInItsGrace(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(blocked)
	task := signalTask()
	task.OnBlocked = "stop"
	task.BlockedGrace.Duration = 15 * time.Minute
	run := e.start(task)
	if got := e.poll(run.ID); got != store.StatusBlocked {
		t.Fatalf("status = %s, want blocked", got)
	}
	e.clock.Advance(10 * time.Minute)
	e.herdr.touch(markerPath(run.ID))
	if got := e.poll(run.ID); got != store.StatusDone {
		t.Fatalf("status after the signal = %s, want done", got)
	}
	if r := e.get(run.ID); r.ExitReason != "" {
		t.Errorf("exit reason = %q, want none: a signalled run is done, not stopped", r.ExitReason)
	}
}

// The agent exiting without the marker still ends the run done, as with
// done_when: exit.
func TestDoneWhenSignalAgentExitIsDone(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, idle, shell)
	run := e.start(signalTask())
	got := e.statuses(run.ID, 3)
	if !slices.Equal(got, []string{"running", "running", "done"}) {
		t.Fatalf("statuses = %v, want running, running, done", got)
	}
}

// A marker check that fails keeps the run running; the next one counts.
func TestDoneWhenSignalCheckFailureKeepsRunning(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(idle)
	run := e.start(signalTask())
	e.herdr.touch(markerPath(run.ID))
	e.herdr.setFailExists(true)
	if got := e.statuses(run.ID, 3); slices.ContainsFunc(got, func(s string) bool { return s != store.StatusRunning }) {
		t.Fatalf("statuses = %v, want running while the check fails", got)
	}
	e.herdr.setFailExists(false)
	if got := e.poll(run.ID); got != store.StatusDone {
		t.Fatalf("status = %s, want done", got)
	}
}

// The touch line's argument bytes are the budget validation reserves.
func TestSignalLineOverheadMatchesThePromptBudget(t *testing.T) {
	e := newEnv(t)
	run := e.start(signalTask())
	got := e.herdr.Files()["~/.cache/herdrcron/runs/"+run.ID+".md"]
	if !strings.HasSuffix(string(got), ".\n") {
		t.Fatalf("prompt file = %q, want the touch line to end with a newline", got)
	}
	// Command substitution drops that trailing newline.
	overhead := len(got) - len(prompt) - 1
	if overhead != config.SignalPromptOverhead {
		t.Fatalf("touch line adds %d argument bytes, SignalPromptOverhead = %d", overhead, config.SignalPromptOverhead)
	}
}

// A prompt that fits the limit on its own is refused once the touch line
// would push the argument over it.
func TestDoneWhenSignalRefusesAPromptPastTheArgumentLimit(t *testing.T) {
	e := newEnv(t)
	body := strings.Repeat("a", config.MaxPromptBytes-config.SignalPromptOverhead+1)
	if err := os.WriteFile(filepath.Join(e.configDir, "prompts", "deps.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	run, err := e.runner.Start(e.ctx, signalTask(), store.TriggerManual, time.Time{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if run.Status != store.StatusFailed || !strings.Contains(run.ExitReason, "done_when: signal") {
		t.Fatalf("run = %s %q, want failed because the signal line puts the prompt over the limit", run.Status, run.ExitReason)
	}
}

// One run's marker check waiting out its timeout does not keep another
// run on the same target from ending, and does not hold the lock Stop
// needs.
func TestSlowMarkerCheckDoesNotStallAnotherRunOrStop(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	e.herdr.script(working)
	slow := e.start(signalTask())
	other := signalTask()
	other.ID = "other"
	fast := e.start(other)
	e.herdr.touch(markerPath(fast.ID))

	entered, release := e.herdr.holdExists(markerPath(slow.ID))
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	pollDone := make(chan struct{})
	go func() {
		e.runner.PollTarget(e.ctx, "local")
		close(pollDone)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("marker check did not start")
	}

	deadline := time.Now().Add(2 * time.Second)
	for e.get(fast.ID).Status != store.StatusDone {
		if time.Now().After(deadline) {
			t.Fatalf("status of the run that signalled = %s, want done while the other check is still waiting", e.get(fast.ID).Status)
		}
		time.Sleep(time.Millisecond)
	}
	if got := e.get(slow.ID).Status; got != store.StatusRunning {
		t.Fatalf("status of the run whose check is waiting = %s, want running", got)
	}

	stopped := make(chan error, 1)
	go func() {
		_, err := e.runner.Stop(e.ctx, slow.ID)
		stopped <- err
	}()
	e.driveStop()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop waited for the marker check")
	}
	if got := e.get(slow.ID).Status; got != store.StatusStopped {
		t.Fatalf("status after Stop = %s, want stopped", got)
	}

	unlock()
	select {
	case <-pollDone:
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not return after the marker check was released")
	}
}

// When PaneList fails (here because the herdr server is gone), pollTarget
// cancels in-flight marker probes and waits for them to exit before
// returning, instead of leaving them running against the target.
func TestFailedPaneListCancelsInFlightMarkerProbes(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working)
	run := e.start(signalTask())

	entered, release := e.herdr.holdExists(markerPath(run.ID))
	t.Cleanup(func() { close(release) })

	e.herdr.mu.Lock()
	e.herdr.serverDown = true
	e.herdr.mu.Unlock()

	pollDone := make(chan struct{})
	go func() {
		e.runner.PollTarget(e.ctx, "local")
		close(pollDone)
	}()
	select {
	case <-pollDone:
	case <-time.After(5 * time.Second):
		t.Fatal("PollTarget did not cancel and finish the held marker probe")
	}
	select {
	case <-entered:
	default:
		t.Fatal("PollTarget returned before the marker probe exited")
	}
	if got := e.get(run.ID).Status; got != store.StatusLost {
		t.Fatalf("status = %s, want lost", got)
	}
}

// An idle agent that never signals runs into the timeout, and the stop
// removes the run files too.
func TestDoneWhenSignalIdleAgentTimesOut(t *testing.T) {
	e := newEnv(t)
	e.herdr.script(working, idle)
	task := signalTask()
	task.Timeout.Duration = time.Hour
	run := e.start(task)
	e.statuses(run.ID, 3)
	e.clock.Advance(time.Hour)
	e.runner.PollTarget(e.ctx, "local")
	e.driveStop()
	got := e.waitEnded(run.ID)
	if got.Status != store.StatusTimeout {
		t.Errorf("status = %s, want timeout", got.Status)
	}
	if files := e.herdr.Files(); len(files) != 0 {
		t.Errorf("run files left on the target: %v", files)
	}
}
