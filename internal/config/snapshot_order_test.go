package config

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A prompt rewritten while the task is validated must not leave the
// pre-write verdict under the post-write hash. That pair matches the
// files, so the watcher skips the edit and the stale verdict stays.
// The prompt is read first, so the hash is older than the verdict and
// the next look sees a different version. The full reload goes through
// the same read.
func TestSnapshotPinsNoStaleVerdictUnderTheNewPrompt(t *testing.T) {
	dir := t.TempDir()
	const id = "pinned"
	taskPath := filepath.Join(dir, "tasks", id+".yaml")
	promptPath := filepath.Join(dir, "prompts", id+".md")
	if err := os.MkdirAll(filepath.Dir(taskPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(promptPath), 0o755); err != nil {
		t.Fatal(err)
	}
	task := []byte("id: pinned\ntarget: vps\nschedule: \"@daily\"\ntimeout: 2h\nagent:\n  command: claude\nprompt_file: prompts/pinned.md\n")
	if err := os.WriteFile(taskPath, task, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Timezone: "Local", Targets: map[string]Target{"vps": {Host: "vps"}}}

	orig := statFile
	t.Cleanup(func() { statFile = orig })
	var grown bool
	statFile = func(name string) (fs.FileInfo, error) {
		info, err := os.Stat(name)
		if err != nil || filepath.Clean(name) != filepath.Clean(promptPath) || grown {
			return info, err
		}
		grown = true
		// Return the size from before this write. Validation then decides
		// on the old prompt, while the file Version reads is the new one.
		if werr := os.WriteFile(name, bytes.Repeat([]byte("x"), MaxPromptBytes+1), 0o644); werr != nil {
			t.Errorf("grow prompt: %v", werr)
		}
		return info, nil
	}
	reset := func() {
		t.Helper()
		grown = false
		if err := os.WriteFile(promptPath, []byte("do the thing\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The grown file must not be stored as valid under its own hash.
	assert := func(e TaskEntry, v string) {
		t.Helper()
		info, err := os.Stat(promptPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() <= MaxPromptBytes {
			t.Fatal("validation did not stat the prompt, so the write never raced the check")
		}
		now, err := Version(taskPath, promptPath)
		if err != nil {
			t.Fatal(err)
		}
		if v == now && e.Err == nil {
			t.Fatal("valid verdict stored under the hash of the prompt written during validation")
		}
	}

	reset()
	e, v := SnapshotTask(dir, id, cfg)
	assert(e, v)

	reset()
	entries, versions, err := SnapshotTasks(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || len(versions) != 1 || entries[0].ID != id {
		t.Fatalf("snapshot = %+v, versions %d", entries, len(versions))
	}
	assert(entries[0], versions[0])
}
