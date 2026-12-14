package notify_test

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/WillemDeGroef/herdrcron/internal/config"
	"github.com/WillemDeGroef/herdrcron/internal/notify"
	"github.com/WillemDeGroef/herdrcron/internal/store"
)

// recorder writes a script that appends its arguments, one per line and
// a blank line after each call, to a file, and returns both paths.
func recorder(t *testing.T) (script, out string) {
	t.Helper()
	dir := t.TempDir()
	script, out = filepath.Join(dir, "rec"), filepath.Join(dir, "calls")
	body := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >> " + out + "; done\necho >> " + out + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, out
}

// calls returns the recorded calls, each as its argv lines.
func calls(t *testing.T, out string) [][]string {
	t.Helper()
	data, err := os.ReadFile(out)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var res [][]string
	for _, c := range strings.Split(strings.TrimSuffix(string(data), "\n\n"), "\n\n") {
		if c != "" {
			res = append(res, strings.Split(c, "\n"))
		}
	}
	return res
}

func newLog() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewJSONHandler(&buf, nil)), &buf
}

func TestCommandGetsMessageAppendedWithoutAShell(t *testing.T) {
	script, out := recorder(t)
	log, _ := newLog()
	n := notify.New(config.Notify{Command: []string{script, "publish", "herd rcron"}, On: config.NotifyEvents}, log)
	msg := `deps: "blocked" $(touch /nonexistent) ; echo hi`
	n.Notify(config.EventBlocked, msg, log)
	n.Wait()
	got := calls(t, out)
	want := []string{"publish", "herd rcron", msg}
	if len(got) != 1 || strings.Join(got[0], "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %q, want one call with argv %q", got, want)
	}
}

func TestOnlyListedEventsNotify(t *testing.T) {
	script, out := recorder(t)
	log, _ := newLog()
	n := notify.New(config.Notify{Command: []string{script}, On: []string{config.EventLost}}, log)
	n.Notify(config.EventBlocked, "blocked", log)
	n.Notify(config.EventFailed, "failed", log)
	n.Notify(config.EventLost, "lost", log)
	n.Wait()
	got := calls(t, out)
	if len(got) != 1 || got[0][0] != "lost" {
		t.Fatalf("calls = %q, want only the lost one", got)
	}
}

func TestNoCommandNotifiesNothing(t *testing.T) {
	log, buf := newLog()
	n := notify.New(config.Notify{On: config.NotifyEvents}, log)
	n.Notify(config.EventFailed, "failed", log)
	n.Wait()
	if strings.Contains(buf.String(), "notify") {
		t.Errorf("log = %s, want nothing without a command", buf)
	}
}

func TestFailingCommandIsLogged(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fail")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho no route >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	log, buf := newLog()
	n := notify.New(config.Notify{Command: []string{script}, On: config.NotifyEvents}, log)
	n.Notify(config.EventFailed, "failed", log.With("run_id", "R1"))
	n.Wait()
	s := buf.String()
	for _, want := range []string{`"level":"WARN"`, `"run_id":"R1"`, `"event":"failed"`, "no route", "exit status 3"} {
		if !strings.Contains(s, want) {
			t.Errorf("log = %s, want it to contain %s", s, want)
		}
	}
}

func TestMissingCommandIsLogged(t *testing.T) {
	log, buf := newLog()
	n := notify.New(config.Notify{Command: []string{filepath.Join(t.TempDir(), "nope")}, On: config.NotifyEvents}, log)
	n.Notify(config.EventLost, "lost", log)
	n.Wait()
	if !strings.Contains(buf.String(), `"level":"WARN"`) {
		t.Errorf("log = %s, want a warning", buf)
	}
}

func TestHangingCommandIsKilledAfterTheTimeout(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "hang")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	log, buf := newLog()
	n := notify.New(config.Notify{Command: []string{script}, On: config.NotifyEvents}, log)
	n.Timeout = 100 * time.Millisecond
	start := time.Now()
	n.Notify(config.EventLost, "lost", log)
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Errorf("Notify blocked for %s, want it to return at once", d)
	}
	n.Wait()
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Wait took %s, want the command killed after the timeout", d)
	}
	if !strings.Contains(buf.String(), `"level":"WARN"`) {
		t.Errorf("log = %s, want a warning", buf)
	}
}

func TestRunMessage(t *testing.T) {
	r := store.Run{ID: "01JRUN", TaskID: "deps", Target: "local", Status: store.StatusFailed, ExitReason: "agent exited"}
	if got, want := notify.RunMessage(r), "herdrcron: deps failed: agent exited (target local, run 01JRUN)"; got != want {
		t.Errorf("RunMessage = %q, want %q", got, want)
	}
	r.Status, r.ExitReason = store.StatusBlocked, ""
	if got, want := notify.RunMessage(r), "herdrcron: deps blocked (target local, run 01JRUN)"; got != want {
		t.Errorf("RunMessage = %q, want %q", got, want)
	}
	r.ExitReason = "stale reason must not appear in blocked notification"
	if got, want := notify.RunMessage(r), "herdrcron: deps blocked (target local, run 01JRUN)"; got != want {
		t.Errorf("RunMessage blocked with exit_reason = %q, want %q (no exit_reason)", got, want)
	}
}

func TestBlockedMessageShowsTheLastLinesOfThePane(t *testing.T) {
	r := store.Run{ID: "01JRUN", TaskID: "deps", Target: "local", Status: store.StatusBlocked}
	pane := "old output\n" +
		"╭──────────────────────────────╮   \n" +
		"│ Bash command                 │\n" +
		"│   rm -rf build               │\n" +
		"│ Do you want to proceed?      │\n" +
		"│ ❯ 1. Yes                     │\n" +
		"│   2. No                      │\n" +
		"╰──────────────────────────────╯\n" +
		"   \n\n\n"
	want := "herdrcron: deps blocked (target local, run 01JRUN)\n\n" +
		"old output\n" +
		"╭──────────────────────────────╮\n" +
		"│ Bash command │\n" +
		"│ rm -rf build │\n" +
		"│ Do you want to proceed? │\n" +
		"│ ❯ 1. Yes │\n" +
		"│ 2. No │\n" +
		"╰──────────────────────────────╯"
	if got := notify.BlockedMessage(r, pane); got != want {
		t.Errorf("BlockedMessage =\n%s\nwant\n%s", got, want)
	}
}

// A dialog in a wide terminal pads every row with spaces; the command row
// must still fit.
func TestBlockedMessageKeepsTheCommandOfAWideDialog(t *testing.T) {
	r := store.Run{ID: "01JRUN", TaskID: "deps", Target: "local", Status: store.StatusBlocked}
	row := func(s string) string { return "│ " + s + strings.Repeat(" ", 200-len(s)) + "│\n" }
	pane := "╭" + strings.Repeat("─", 200) + "╮\n" + row("Bash command") + row("  rm -rf build") +
		row("Do you want to proceed?") + row("❯ 1. Yes") + row("  2. No") + "╰" + strings.Repeat("─", 200) + "╯\n"
	got := notify.BlockedMessage(r, pane)
	if !strings.Contains(got, "rm -rf build") {
		t.Errorf("BlockedMessage = %q, want the command row", got)
	}
	if len(got) > 1000 {
		t.Errorf("message is %d bytes, want at most 1000", len(got))
	}
}

func TestBlockedMessageWithoutPaneTextIsTheRunMessage(t *testing.T) {
	r := store.Run{ID: "01JRUN", TaskID: "deps", Target: "local", Status: store.StatusBlocked}
	for _, pane := range []string{"", "  \n\n \t\n"} {
		if got, want := notify.BlockedMessage(r, pane), "herdrcron: deps blocked (target local, run 01JRUN)"; got != want {
			t.Errorf("BlockedMessage(%q) = %q, want %q", pane, got, want)
		}
	}
}

func TestBlockedMessageKeepsAtMostTheLast20Lines(t *testing.T) {
	r := store.Run{ID: "01JRUN", TaskID: "deps", Target: "local", Status: store.StatusBlocked}
	var lines []string
	for i := 1; i <= 30; i++ {
		lines = append(lines, "line "+strconv.Itoa(i))
	}
	got := notify.BlockedMessage(r, strings.Join(lines, "\n")+"\n")
	want := "herdrcron: deps blocked (target local, run 01JRUN)\n\n" + strings.Join(lines[10:], "\n")
	if got != want {
		t.Errorf("BlockedMessage =\n%s\nwant\n%s", got, want)
	}
}

func TestBlockedMessageCapsTheMessageAt1000Bytes(t *testing.T) {
	r := store.Run{ID: "01JRUN", TaskID: "deps", Target: "local", Status: store.StatusBlocked}
	long := strings.Repeat("é", 400) // 800 bytes
	pane := long + "\n" + long + "\nDo you want to proceed?\n"
	got := notify.BlockedMessage(r, pane)
	if len(got) > 1000 {
		t.Errorf("message is %d bytes, want at most 1000", len(got))
	}
	excerpt := strings.TrimPrefix(got, "herdrcron: deps blocked (target local, run 01JRUN)\n\n")
	if !utf8.ValidString(excerpt) {
		t.Errorf("excerpt is not valid UTF-8: %q", excerpt)
	}
	// The second long line and the question fit whole. The first long line
	// does not, and keeps its beginning rather than disappearing.
	rest := long + "\nDo you want to proceed?"
	if !strings.HasSuffix(excerpt, rest) || !strings.HasPrefix(excerpt, "é") || !strings.Contains(excerpt, "…\n"+rest) {
		t.Errorf("excerpt = %q, want the start of the first line, then %q", excerpt, rest)
	}
}

// recent-unwrapped joins a wrapped command into one line above the question.
// That line must not be dropped whole when only the question fits.
func TestBlockedMessageKeepsTheStartOfALongCommandAboveTheQuestion(t *testing.T) {
	r := store.Run{ID: "01JRUN", TaskID: "deps", Target: "local", Status: store.StatusBlocked}
	cmd := "rm -rf " + strings.Repeat("x", 900)
	pane := "│ Bash command │\n│ " + cmd + " │\n│ Do you want to proceed? │\n│ ❯ 1. Yes │\n│ 2. No │\n"
	got := notify.BlockedMessage(r, pane)
	if len(got) > 1000 {
		t.Errorf("message is %d bytes, want at most 1000", len(got))
	}
	if !utf8.ValidString(got) {
		t.Errorf("message is not valid UTF-8: %q", got)
	}
	if !strings.Contains(got, "rm -rf ") || !strings.Contains(got, "Do you want to proceed?") {
		t.Errorf("BlockedMessage = %q, want the command and the question", got)
	}
}

func TestBlockedMessageDoesNotPanicWhenTheHeaderFillsTheCap(t *testing.T) {
	r := store.Run{ID: "01JRUN", TaskID: strings.Repeat("a", 900), Target: strings.Repeat("b", 200), Status: store.StatusBlocked}
	got := notify.BlockedMessage(r, "│ rm -rf build │\n│ Do you want to proceed? │\n")
	if !utf8.ValidString(got) || !strings.Contains(got, "blocked") {
		t.Errorf("BlockedMessage = %q, want a valid blocked message", got)
	}
}

func TestBlockedMessageCutsASingleOverlongLineFromItsStart(t *testing.T) {
	r := store.Run{ID: "01JRUN", TaskID: "deps", Target: "local", Status: store.StatusBlocked}
	line := strings.Repeat("é", 600) + "the end" // 1207 bytes
	got := notify.BlockedMessage(r, line)
	if len(got) > 1000 || !utf8.ValidString(got) {
		t.Errorf("message is %d bytes (valid UTF-8 %v), want at most 1000 valid", len(got), utf8.ValidString(got))
	}
	excerpt := strings.TrimPrefix(got, "herdrcron: deps blocked (target local, run 01JRUN)\n\n")
	if !strings.HasPrefix(excerpt, "…") || !strings.HasSuffix(excerpt, "the end") {
		t.Errorf("excerpt = %q, want … then the end of the line", excerpt)
	}
}

// When only a few bytes remain in the cap, a single overlong line still
// keeps its end (not its start), and multi-byte borders never yield a bare
// ellipsis with no text from the line.
func TestBlockedMessageTinyBudgetKeepsValidContent(t *testing.T) {
	// Make a header whose length leaves 3 bytes for the excerpt (<= len("…")).
	base := store.Run{ID: "01JRUN", TaskID: "", Target: "local", Status: store.StatusBlocked}
	pad := 1000 - len(notify.RunMessage(base)) - len("\n\n") - 3
	r := base
	r.TaskID = strings.Repeat("a", pad)

	// Single overlong line: must keep its end ("xyz"), not its start ("abc").
	got := notify.BlockedMessage(r, "abcdefxyz")
	if len(got) > 1000 || !utf8.ValidString(got) {
		t.Fatalf("message is %d bytes (valid UTF-8 %v)", len(got), utf8.ValidString(got))
	}
	want := notify.RunMessage(r) + "\n\nxyz"
	if got != want {
		t.Errorf("BlockedMessage (3-byte tail budget) = %q, want %q", got, want)
	}

	// 4-byte budget on a line ending in a 3-byte rune: must keep "6│", not bare "…".
	r4 := base
	r4.TaskID = strings.Repeat("a", pad-1)
	got4 := notify.BlockedMessage(r4, "123456│")
	if want4 := notify.RunMessage(r4) + "\n\n6│"; got4 != want4 {
		t.Errorf("BlockedMessage (4-byte tail budget) = %q, want %q", got4, want4)
	}

	// 4-byte remaining budget for the line above the question, starting with
	// a 3-byte border "│": must not emit a bare "…" line.
	rHead := store.Run{ID: "01JRUN", TaskID: "deps", Target: "local", Status: store.StatusBlocked}
	avail := 1000 - len(notify.RunMessage(rHead)) - len("\n\n")
	// Leave exactly 4 bytes plus "\n" above the bottom line.
	bottom := strings.Repeat("z", avail-5)
	gotHead := notify.BlockedMessage(rHead, "│ rm -rf build │\n"+bottom)
	if len(gotHead) > 1000 || !utf8.ValidString(gotHead) {
		t.Fatalf("message is %d bytes (valid UTF-8 %v)", len(gotHead), utf8.ValidString(gotHead))
	}
	excerpt := strings.TrimPrefix(gotHead, notify.RunMessage(rHead)+"\n\n")
	if strings.HasPrefix(excerpt, "…\n") {
		t.Errorf("excerpt = %q, must not emit a bare ellipsis line", excerpt)
	}
	if wantHead := "│ \n" + bottom; excerpt != wantHead {
		t.Errorf("excerpt = %q, want %q", excerpt, wantHead)
	}
}
