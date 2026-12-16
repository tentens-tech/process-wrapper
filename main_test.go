package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"process-wrapper/pkg/process"
)

// TestMain serves the health endpoints of the test states on free ports.
// The endpoint goroutine reads HEALTH_SOCKET after NewState returns and
// outlives the test, so it is set for the whole run: with t.Setenv a late
// read gets the default :8111 and a second listener there exits the binary
func TestMain(m *testing.M) {
	if err := os.Setenv("HEALTH_SOCKET", "127.0.0.1:0"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// newTestState returns a wrapper state with its health endpoint on a free
// port and its readiness file in a temporary directory
func newTestState(t *testing.T) *process.State {
	t.Helper()
	dir, err := os.MkdirTemp("", "pw-main-test")
	if err != nil {
		t.Fatal(err)
	}
	// The readiness file goroutine outlives the test: don't fail on its file
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return process.NewState(filepath.Join(dir, "started"), false)
}

// runAsync runs runCommands in the background and returns its exit code channel
func runAsync(ctx context.Context, commands []process.Command, skip []string, state *process.State, keepRunning bool) <-chan int {
	done := make(chan int, 1)
	go func() { done <- runCommands(ctx, commands, skip, state, keepRunning) }()
	return done
}

func waitCode(t *testing.T, done <-chan int, timeout time.Duration) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(timeout):
		t.Fatalf("runCommands didn't return in %v", timeout)
		return -1
	}
}

// waitReady waits until the command is ready, e.g. a job has completed
func waitReady(t *testing.T, state *process.State, name string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !state.ProcessState()[name] {
		if time.Now().After(deadline) {
			t.Fatalf("%v is not ready in 10s", name)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func testContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx, cancel
}

func TestRunCommandsNoCommands(t *testing.T) {
	ctx, _ := testContext(t)
	if code := runCommands(ctx, nil, nil, newTestState(t), false); code != 1 {
		t.Fatalf("an empty config must exit with code 1, got %v", code)
	}
}

func TestRunCommandsExitsWhenJobsComplete(t *testing.T) {
	ctx, _ := testContext(t)
	commands := []process.Command{{Name: "migrate", Entrypoint: "true", IsJob: true}}
	if code := waitCode(t, runAsync(ctx, commands, nil, newTestState(t), false), 10*time.Second); code != 0 {
		t.Fatalf("completed jobs must exit with code 0, got %v", code)
	}
}

func TestRunCommandsNoNamedCommands(t *testing.T) {
	ctx, _ := testContext(t)
	commands := []process.Command{{Entrypoint: "false", IsJob: true}}
	if code := runCommands(ctx, commands, nil, newTestState(t), false); code != 1 {
		t.Fatalf("a config without named commands must exit with code 1, got %v", code)
	}
}

func TestSplitList(t *testing.T) {
	for in, want := range map[string]int{"": 0, ",": 0, "a": 1, "a, b,": 2} {
		if got := splitList(in); len(got) != want {
			t.Errorf("splitList(%q) = %q, want %v items", in, got, want)
		}
	}
}

func TestRunCommandsEveryCommandSkipped(t *testing.T) {
	ctx, _ := testContext(t)
	commands := []process.Command{{Name: "app", Entrypoint: "sleep", Args: []string{"30"}}}
	if code := waitCode(t, runAsync(ctx, commands, []string{"app"}, newTestState(t), false), 5*time.Second); code != 0 {
		t.Fatalf("nothing to run must exit with code 0, got %v", code)
	}
}

func TestRunCommandsOnceFailed(t *testing.T) {
	ctx, _ := testContext(t)
	commands := []process.Command{{Name: "once", Entrypoint: "false", RestartPolicy: "never"}}
	if code := waitCode(t, runAsync(ctx, commands, nil, newTestState(t), false), 10*time.Second); code != 1 {
		t.Fatalf("a failed never-command must exit with code 1, got %v", code)
	}
}

func TestRunCommandsWaitForSignal(t *testing.T) {
	ctx, cancel := testContext(t)
	state := newTestState(t)
	commands := []process.Command{{Name: "migrate", Entrypoint: "true", IsJob: true}}
	done := runAsync(ctx, commands, nil, state, true)
	waitReady(t, state, "migrate")
	select {
	case code := <-done:
		t.Fatalf("-wait-for-signal must keep running after the jobs, returned %v", code)
	case <-time.After(1500 * time.Millisecond):
	}
	cancel()
	if code := waitCode(t, done, 5*time.Second); code != 0 {
		t.Fatalf("a signal after completed jobs must exit with code 0, got %v", code)
	}
}

func TestRunCommandsWaitForSignalStopsOnShutdown(t *testing.T) {
	ctx, _ := testContext(t)
	state := newTestState(t)
	commands := []process.Command{{Name: "migrate", Entrypoint: "true", IsJob: true}}
	done := runAsync(ctx, commands, nil, state, true)
	waitReady(t, state, "migrate")
	state.SetShutdown()
	if code := waitCode(t, done, 5*time.Second); code != 0 {
		t.Fatalf("a graceful shutdown after completed jobs must exit with code 0, got %v", code)
	}
}

func TestRemovePidFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pid")
	if err := os.WriteFile(path, []byte("42"), 0o600); err != nil {
		t.Fatal(err)
	}
	removePidFile(path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pid file must be removed, %v", err)
	}
	// A missing file is not an error
	removePidFile(path)
}

func TestCleanupRunsOnceInReverseOrder(t *testing.T) {
	var order []int
	c := &cleanup{}
	c.add(func() { order = append(order, 1) })
	c.add(func() { order = append(order, 2) })
	c.run()
	c.run()
	if len(order) != 2 || order[0] != 2 || order[1] != 1 {
		t.Fatalf("cleanup must run once in reverse order, got %v", order)
	}
}

func TestStopAndWait(t *testing.T) {
	done := make(chan struct{})
	cancelled := false
	stopAndWait("stopped", func() { cancelled = true; close(done) }, done, time.Second)
	if !cancelled {
		t.Fatal("the routine must be cancelled")
	}
	start := time.Now()
	stopAndWait("stuck", func() {}, make(chan struct{}), 100*time.Millisecond)
	if time.Since(start) > time.Second {
		t.Fatal("the wait must be bounded by its timeout")
	}
}
