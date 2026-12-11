package runner_test

import (
	"slices"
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
