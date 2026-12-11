package target

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// A stuck os.Stat (e.g. a hung network mount) must not leak another
// goroutine on every poll of the same path; once it unblocks, a later
// call runs a fresh stat.
func TestLocalFileExistsDeduplicatesAStuckStat(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	l := &Local{
		statFn: func(string) (os.FileInfo, error) {
			if calls.Add(1) == 1 {
				entered <- struct{}{}
				<-release
			}
			return nil, nil
		},
	}

	ctx1, cancel1 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel1()
	if ok, err := l.FileExists(ctx1, "/stuck/marker"); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first call = %v, %v; want false, DeadlineExceeded", ok, err)
	}
	<-entered

	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if ok, err := l.FileExists(ctx2, "/stuck/marker"); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second call = %v, %v; want false, DeadlineExceeded", ok, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("stat calls while stuck = %d, want 1", got)
	}

	close(release)
	// Wait for the in-flight stat to finish and clear its slot, then verify
	// a later call runs a fresh stat and succeeds.
	deadline := time.Now().Add(2 * time.Second)
	for {
		l.statMu.Lock()
		busy := len(l.inFlight) > 0
		l.statMu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("in-flight entry was not cleared after stat returned")
		}
		time.Sleep(time.Millisecond)
	}

	ok, err := l.FileExists(context.Background(), "/stuck/marker")
	if err != nil || !ok {
		t.Fatalf("call after recovery = %v, %v; want true, nil", ok, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("stat calls after recovery = %d, want 2", got)
	}
}
