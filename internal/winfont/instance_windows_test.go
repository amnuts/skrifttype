//go:build windows

package winfont_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/amnuts/skrifttype/internal/winfont"
)

// TestAcquireFontLock_WaitsForOtherProcess runs a child process that
// holds the lock and checks this one waits for it.
func TestAcquireFontLock_WaitsForOtherProcess(t *testing.T) {
	// Not t.TempDir: this process keeps the lock (and the file) open
	// until it exits, so the directory cannot be removed by the test.
	dir, err := os.MkdirTemp("", "skrifttype-lock-")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fonts.lock")
	if p := os.Getenv("SKRIFT_LOCK_HOLD"); p != "" {
		if err := winfont.AcquireFontLock(context.Background(), p); err != nil {
			os.Exit(2)
		}
		time.Sleep(1500 * time.Millisecond)
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAcquireFontLock_WaitsForOtherProcess$")
	cmd.Env = append(os.Environ(), "SKRIFT_LOCK_HOLD="+path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	time.Sleep(700 * time.Millisecond) // let the child take the lock

	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := winfont.AcquireFontLock(short, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("while held: err = %v, want DeadlineExceeded", err)
	}
	start := time.Now()
	if err := winfont.AcquireFontLock(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Error("acquired without waiting for the other process")
	}
}
