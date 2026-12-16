package process

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// stubJobFailed replaces os.Exit for a failed job and records the exit code
func stubJobFailed(t *testing.T) *int {
	t.Helper()
	code := -1
	old := jobFailed
	jobFailed = func(c int) { code = c }
	t.Cleanup(func() { jobFailed = old })
	return &code
}

func TestJobCompletedIsNotRestarted(t *testing.T) {
	code := stubJobFailed(t)
	c := &Command{Name: "job", Entrypoint: "true", IsJob: true, s: newTestState()}
	if c.runOnce(context.Background()) {
		t.Fatal("a completed job must not be restarted")
	}
	if *code != -1 {
		t.Fatalf("a completed job must not stop the wrapper, exit code %v", *code)
	}
}

func TestJobFailureStopsWrapper(t *testing.T) {
	code := stubJobFailed(t)
	c := &Command{Name: "job", Entrypoint: "false", IsJob: true, s: newTestState()}
	if c.runOnce(context.Background()) {
		t.Fatal("a failed job must not be restarted")
	}
	if *code != 1 {
		t.Fatalf("a failed job must stop the wrapper with exit code 1, got %v", *code)
	}
}

// A job killed by the wrapper (failed probe, memory limit) is restarted
func TestKilledJobIsRestarted(t *testing.T) {
	code := stubJobFailed(t)
	s := newTestState()
	c := &Command{
		Name: "job", Entrypoint: "sleep", Args: []string{"300"}, IsJob: true,
		RestartBackoff: &RestartBackoff{InitialDelay: Duration{time.Millisecond}},
		s:              s,
	}
	done := make(chan bool)
	go func() { done <- c.runOnce(context.Background()) }()
	waitFor(t, "job started", func() bool { return s.GetPid("job") != 0 })
	s.SetKillState("job", true)
	c.terminateProcess(log.WithField("test", t.Name()), s.GetPid("job"))
	if !<-done {
		t.Fatal("a job killed by the wrapper must be restarted")
	}
	if *code != -1 {
		t.Fatalf("a killed job must not stop the wrapper, exit code %v", *code)
	}
}

func TestRestartPolicyNever(t *testing.T) {
	for _, policy := range []string{"never", "Never", "newer"} {
		c := &Command{Name: "once", Entrypoint: "false", RestartPolicy: policy, s: newTestState()}
		if c.runOnce(context.Background()) {
			t.Errorf("restartPolicy %q: the command must not be restarted", policy)
		}
	}
	c := &Command{
		Name: "always", Entrypoint: "false",
		RestartBackoff: &RestartBackoff{InitialDelay: Duration{time.Millisecond}},
		s:              newTestState(),
	}
	if !c.runOnce(context.Background()) {
		t.Error("default restart policy: the command must be restarted")
	}
}

// SIGTERM during a long back-off aborts the restart at once
func TestRestartBackoffInterruptedByShutdown(t *testing.T) {
	c := &Command{
		Name: "app", Entrypoint: "false",
		RestartBackoff: &RestartBackoff{InitialDelay: Duration{time.Hour}, MaxDelay: Duration{time.Hour}},
		s:              newTestState(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() { done <- c.runOnce(ctx) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case restart := <-done:
		if restart {
			t.Fatal("cancelled back-off must not restart the command")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("back-off is not interrupted by the context")
	}
}

func TestLogsDisabled(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	s := newTestState()
	s.SetShutdown() // don't restart
	off := false
	c := &Command{Name: "quiet", Entrypoint: "sh", Args: []string{"-c", "echo forwarded-line"}, Logs: &off, s: s}
	c.runOnce(context.Background())
	on := true
	c2 := &Command{Name: "loud", Entrypoint: "sh", Args: []string{"-c", "echo forwarded-line"}, Logs: &on, s: s}
	c2.runOnce(context.Background())
	var quiet, loud int
	for _, e := range hook.AllEntries() {
		if !strings.Contains(e.Message, "forwarded-line") {
			continue
		}
		switch e.Data["name"] {
		case "quiet":
			quiet++
		case "loud":
			loud++
		}
	}
	if quiet != 0 || loud != 1 {
		t.Fatalf("logs: false must drop the output, logs: true keep it (quiet %v, loud %v)", quiet, loud)
	}
}

func TestLogLevelsFilter(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	c := &Command{Name: "app", LogLevels: []string{"warning", "error"}}
	for _, line := range []string{
		`level=info msg="info line"`,
		`level=warning msg="warning line"`,
		`level=error msg="error line"`,
	} {
		c.logOutputLine(line, "", 1)
	}
	c.LogFormat = "auto"
	c.logOutputLine("plain INFO line", "auto", 1)
	c.logOutputLine("ERROR auto line", "auto", 1)
	c.logOutputLine("raw free line", "free", 1)

	var got []string
	for _, e := range hook.AllEntries() {
		got = append(got, e.Message)
	}
	want := []string{"warning line", "error line", "ERROR auto line"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("filtered lines %q, want %q", got, want)
	}
}

func TestDNSProbe(t *testing.T) {
	p := &DNSProbe{URL: "localhost"}
	if !p.Run("app") {
		t.Fatal("first run records the address list")
	}
	if !p.Run("app") {
		t.Fatal("unchanged address list must pass")
	}
	p.addressList = []net.IP{net.ParseIP("192.0.2.1")}
	if p.Run("app") {
		t.Fatal("changed address list must fail")
	}
	if p.Run("app") {
		t.Fatal("the probe keeps failing until the process is restarted")
	}
	p.reset()
	if !p.Run("app") {
		t.Fatal("after a restart the new address list is recorded")
	}
	if (&DNSProbe{URL: "nonexistent.invalid"}).Run("app") {
		t.Fatal("unresolvable name must fail")
	}
}

// The DNS probe is re-armed on every process start, so a changed address
// list restarts the process once instead of in a loop
func TestDNSProbeResetOnStart(t *testing.T) {
	s := newTestState()
	c := &Command{
		Name: "app",
		s:    s,
		Readiness: &Probe{
			Delay:            Duration{time.Millisecond},
			Period:           Duration{10 * time.Millisecond},
			FailureThreshold: 1000,
			DNS:              &DNSProbe{URL: "localhost", addressList: []net.IP{net.ParseIP("192.0.2.1")}},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.HealthChecker(ctx, cancel, 0, nil)
	waitFor(t, "ready", func() bool { return s.ProcessState()["app"] })
}

func TestProbeCloneCopiesDNS(t *testing.T) {
	orig := &Probe{DNS: &DNSProbe{URL: "localhost"}}
	cp := orig.clone()
	if cp.DNS == orig.DNS || cp.DNS.URL != "localhost" {
		t.Error("DNS probe must be copied")
	}
}

func TestReplicaCopiesNewFields(t *testing.T) {
	off := false
	c := &Command{
		Name: "app", Replicas: 2, IsJob: true, Logs: &off, LogLevels: []string{"error"},
		RestartPolicy: "never", RestartBackoff: &RestartBackoff{InitialDelay: Duration{time.Second}},
	}
	r := c.replica(1, newTestState())
	if !r.IsJob || r.Logs == nil || *r.Logs || len(r.LogLevels) != 1 || r.RestartPolicy != "never" ||
		r.RestartBackoff == nil || r.RestartBackoff.InitialDelay.Duration != time.Second {
		t.Fatalf("replica lost settings: %+v", r)
	}
}

func TestLogsEnabledDefault(t *testing.T) {
	if !(&Command{}).LogsEnabled() {
		t.Error("logs are enabled by default")
	}
}

// A job stopped by a graceful shutdown doesn't stop the wrapper with exit code 1
func TestJobStoppedOnShutdown(t *testing.T) {
	code := stubJobFailed(t)
	s := newTestState()
	c := &Command{Name: "job", Entrypoint: "sleep", Args: []string{"300"}, IsJob: true, s: s}
	done := make(chan bool)
	go func() { done <- c.runOnce(context.Background()) }()
	waitFor(t, "job started", func() bool { return s.GetPid("job") != 0 })
	s.SetShutdown()
	c.terminateProcess(log.WithField("test", t.Name()), s.GetPid("job"))
	if <-done {
		t.Fatal("a job stopped on shutdown must not be restarted")
	}
	if *code != -1 {
		t.Fatalf("a job stopped on shutdown must not stop the wrapper, exit code %v", *code)
	}
}

// A ready process resets the restart back-off to initialDelay
func TestReadinessResetsRestartBackoff(t *testing.T) {
	s := newTestState()
	c := &Command{
		Name: "app",
		s:    s,
		RestartBackoff: &RestartBackoff{
			InitialDelay: Duration{time.Second}, MaxDelay: Duration{time.Minute},
			SuccessThreshold: Duration{time.Hour},
		},
		Readiness: &Probe{
			Delay:            Duration{time.Millisecond},
			Period:           Duration{10 * time.Millisecond},
			FailureThreshold: 3,
			DNS:              &DNSProbe{URL: "localhost"},
		},
	}
	c.NextRestartDelay()
	c.NextRestartDelay()
	if n := c.FailureCount(); n != 2 {
		t.Fatalf("failure count %v, want 2", n)
	}
	c.ArmRestartBackoffReset()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.HealthChecker(ctx, cancel, 0, nil)
	waitFor(t, "back-off reset", func() bool { return c.FailureCount() == 0 })
	if d := c.NextRestartDelay(); d != time.Second {
		t.Fatalf("delay after reset %v, want initialDelay 1s", d)
	}
}

func TestDNSProbeTimeout(t *testing.T) {
	if (&DNSProbe{}).timeout() != DefaultDNSProbeTimeout {
		t.Error("default DNS lookup timeout")
	}
	if (&DNSProbe{Timeout: Duration{time.Second}}).timeout() != time.Second {
		t.Error("configured DNS lookup timeout")
	}
}

// A broker that accepts TCP but never answers the AMQP handshake fails the
// probe after operationsTimeout instead of hanging the health checker
func TestAMQPProbeHandshakeTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	p := &AMQPProbe{
		OperationsTimeout: Duration{300 * time.Millisecond},
		Envs: map[string]string{
			AMQPProbeDsnTemplateEnvName:  "amqp://%v:%v@" + ln.Addr().String(),
			AMQPProbeRabbitMqUserEnvName: "u",
			AMQPProbeRabbitMqPassEnvName: "p",
		},
	}
	done := make(chan bool)
	go func() { done <- p.Run("app") }()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("a silent broker must fail the probe")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the AMQP handshake is not bounded by operationsTimeout")
	}
}

// A job that completes during the readiness delay doesn't keep the pod not ready
func TestCompletedJobDoesNotBlockReadiness(t *testing.T) {
	stubJobFailed(t)
	s := newTestState()
	c := &Command{
		Name: "job", Entrypoint: "true", IsJob: true, s: s,
		Readiness: &Probe{Delay: Duration{time.Hour}, DNS: &DNSProbe{URL: "localhost"}},
	}
	if c.runOnce(context.Background()) {
		t.Fatal("a completed job must not be restarted")
	}
	if ready, ok := s.ProcessState()["job"]; !ok || !ready || !s.Readiness() {
		t.Fatalf("a completed job must count as ready: %v", s.ProcessState())
	}
}

// The readiness file is written for a config with only a completed job
func TestCompletedJobWritesReadinessFile(t *testing.T) {
	stubJobFailed(t)
	s := newTestState()
	s.ReadinessFile = filepath.Join(t.TempDir(), "started")
	c := &Command{Name: "job", Entrypoint: "true", IsJob: true, s: s}
	c.runOnce(context.Background())
	done := make(chan struct{})
	go func() { s.CreateReadinessFile(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the readiness file is not written after the job completed")
	}
}

// restartPolicy: never: the final readiness follows the exit code, even when
// the process exits during the readiness delay or after it became ready
func TestRestartPolicyNeverReadiness(t *testing.T) {
	for _, tc := range []struct {
		script string
		delay  time.Duration
		ready  bool
	}{
		{"exit 0", time.Hour, true},
		{"exit 1", time.Hour, false},
		{"sleep 0.3; exit 1", time.Millisecond, false},
		{"sleep 0.3; exit 0", time.Millisecond, true},
	} {
		s := newTestState()
		c := &Command{
			Name: "once", Entrypoint: "sh", Args: []string{"-c", tc.script}, RestartPolicy: "never", s: s,
			Readiness: &Probe{
				Delay: Duration{tc.delay}, Period: Duration{10 * time.Millisecond}, FailureThreshold: 1000,
				DNS: &DNSProbe{URL: "localhost"},
			},
		}
		c.runOnce(context.Background())
		if got := s.ProcessState()["once"]; got != tc.ready {
			t.Errorf("%q (delay %v): ready %v, want %v", tc.script, tc.delay, got, tc.ready)
		}
	}
}

// A restart waits for the health checker of the previous run: no probe of
// the old run is still in flight when the next run starts
func TestRestartWaitsForHealthChecker(t *testing.T) {
	var active atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		active.Add(1)
		defer active.Add(-1)
		time.Sleep(500 * time.Millisecond)
	}))
	defer srv.Close()
	c := &Command{
		Name: "app", Entrypoint: "sh", Args: []string{"-c", "sleep 0.2; exit 1"},
		RestartBackoff: &RestartBackoff{InitialDelay: Duration{time.Millisecond}},
		Readiness: &Probe{
			Delay:            Duration{time.Millisecond},
			Period:           Duration{10 * time.Millisecond},
			FailureThreshold: 1000,
			HTTP:             &HTTPProbe{URL: srv.URL},
		},
		s: newTestState(),
	}
	if !c.runOnce(context.Background()) {
		t.Fatal("a failed command must be restarted")
	}
	if n := active.Load(); n != 0 {
		t.Fatalf("%v probe(s) of the previous run still in flight at restart", n)
	}
}

// A job killed because the root context is cancelled (HANDLE_TERMINATION
// without the shutdown state) doesn't stop the wrapper with exit code 1
func TestJobStoppedOnContextCancel(t *testing.T) {
	code := stubJobFailed(t)
	s := newTestState()
	c := &Command{Name: "job", Entrypoint: "sleep", Args: []string{"300"}, IsJob: true, s: s}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() { done <- c.runOnce(ctx) }()
	waitFor(t, "job started", func() bool { return s.GetPid("job") != 0 })
	cancel()
	if <-done {
		t.Fatal("a job stopped by context cancel must not be restarted")
	}
	if *code != -1 {
		t.Fatalf("a job stopped by context cancel must not stop the wrapper, exit code %v", *code)
	}
}

// The DNS baseline is taken at the process start: an address change during
// the readiness delay fails the probe instead of becoming the baseline
func TestDNSBaselineTakenAtStart(t *testing.T) {
	var mu sync.Mutex
	addr := "192.0.2.1"
	lookups := 0
	old := lookupIP
	lookupIP = func(context.Context, string) ([]net.IP, error) {
		mu.Lock()
		defer mu.Unlock()
		lookups++
		return []net.IP{net.ParseIP(addr)}, nil
	}
	t.Cleanup(func() { lookupIP = old })

	s := newTestState()
	c := &Command{
		Name: "app", s: s,
		Readiness: &Probe{
			Delay: Duration{300 * time.Millisecond}, Period: Duration{10 * time.Millisecond},
			FailureThreshold: 1000, DNS: &DNSProbe{URL: "broker"},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	hcDone := make(chan struct{})
	go func() { defer close(hcDone); c.HealthChecker(ctx, cancel, 0, nil) }()
	// Stop the health checker before the cleanup restores lookupIP
	defer func() { cancel(); <-hcDone }()
	// Change the address once the baseline is taken, inside the delay
	waitFor(t, "baseline lookup", func() bool { mu.Lock(); defer mu.Unlock(); return lookups > 0 })
	mu.Lock()
	addr = "192.0.2.2"
	mu.Unlock()
	time.Sleep(500 * time.Millisecond)
	if s.ProcessState()["app"] {
		t.Fatal("an address change during the readiness delay must fail the DNS probe")
	}
}

// A graceful shutdown (shutdown state, ctx not cancelled yet) interrupts the
// restart back-off at once
func TestRestartBackoffInterruptedByGracefulShutdown(t *testing.T) {
	s := newTestState()
	c := &Command{
		Name: "app", Entrypoint: "false",
		RestartBackoff: &RestartBackoff{InitialDelay: Duration{time.Hour}, MaxDelay: Duration{time.Hour}},
		s:              s,
	}
	done := make(chan bool)
	go func() { done <- c.runOnce(context.Background()) }()
	time.Sleep(200 * time.Millisecond)
	s.SetShutdown()
	select {
	case restart := <-done:
		if restart {
			t.Fatal("a back-off interrupted by shutdown must not restart the command")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("back-off is not interrupted by a graceful shutdown")
	}
}

// A reconnect uses the current Envs, not the DSN of the first connection
func TestAMQPProbeReconnectUsesCurrentEnvs(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	envs := func(pass string) map[string]string {
		return map[string]string{
			AMQPProbeDsnTemplateEnvName:  "amqp://%v:%v@" + ln.Addr().String(),
			AMQPProbeRabbitMqUserEnvName: "u",
			AMQPProbeRabbitMqPassEnvName: pass,
		}
	}
	p := &AMQPProbe{OperationsTimeout: Duration{time.Second}, Envs: envs("old")}
	if p.Run("app") {
		t.Fatal("a broker that closes the connection must fail the probe")
	}
	p.Envs = envs("new")
	p.Run("app")
	if !strings.Contains(p.conn.dsn, ":new@") {
		t.Fatalf("the reconnect must use the current password, dsn %q", p.conn.dsn)
	}
}

// A completed job keeps its shared lock until shutdown, so another instance
// doesn't take the lock and run the job again
func TestCompletedJobKeepsSharedLock(t *testing.T) {
	stubJobFailed(t)
	var keepalives atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == DefaultSharedLockKeepAliveEndpoint {
			keepalives.Add(1)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("1"))
	}))
	defer srv.Close()
	old := SharedLockURL
	SharedLockURL = srv.URL
	t.Cleanup(func() { SharedLockURL = old })

	s := newTestState()
	c := &Command{
		Name: "migrate", Entrypoint: "true", IsJob: true, s: s,
		Readiness: &Probe{Period: Duration{20 * time.Millisecond}, KeepSharedLock: &LockProbe{}},
	}
	if c.runOnce(context.Background()) {
		t.Fatal("a completed job must not be restarted")
	}
	after := keepalives.Load()
	waitFor(t, "keepalives after the job completed", func() bool { return keepalives.Load() >= after+3 })
	s.SetShutdown()
	time.Sleep(100 * time.Millisecond)
	stopped := keepalives.Load()
	time.Sleep(200 * time.Millisecond)
	if n := keepalives.Load(); n != stopped {
		t.Fatalf("keepalives continue after shutdown: %v -> %v", stopped, n)
	}
}

// Debug lines allowed by logLevels are forwarded at the default wrapper log
// level, in logfmt and in logFormat: auto
func TestLogLevelsDebugForwarded(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	if log.GetLevel() >= log.DebugLevel {
		t.Skip("the wrapper log level must be info")
	}
	c := &Command{Name: "app", LogLevels: []string{"debug"}}
	c.logOutputLine(`level=debug msg="logfmt debug"`, "", 1)
	c.logOutputLine(`level=info msg="logfmt info"`, "", 1)
	c.logOutputLine("DEBUG auto debug", "auto", 1)
	c.logOutputLine("auto info", "auto", 1)

	var got []string
	for _, e := range hook.AllEntries() {
		got = append(got, e.Message)
	}
	want := []string{"logfmt debug", "DEBUG auto debug"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("forwarded %q, want %q", got, want)
	}
}

// Without a filter, debug lines keep the wrapper log level
func TestDebugLinesWithoutFilter(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	t.Setenv(LogLevelsEnv, "")
	c := &Command{Name: "app"}
	c.logOutputLine(`level=debug msg="logfmt debug"`, "", 1)
	c.logOutputLine("DEBUG auto debug", "auto", 1)
	var got []string
	for _, e := range hook.AllEntries() {
		got = append(got, e.Message)
	}
	if strings.Join(got, "|") != "DEBUG auto debug" {
		t.Fatalf("forwarded %q", got)
	}
}

func TestNeverFailedMarksWrapperFailed(t *testing.T) {
	code := stubJobFailed(t)
	s := newTestState()
	c := &Command{Name: "once", Entrypoint: "false", RestartPolicy: "never", s: s}
	if c.runOnce(context.Background()) {
		t.Fatal("restartPolicy: never must not restart the command")
	}
	if !s.Failed() || *code != -1 {
		t.Fatalf("a failed never-command must fail the wrapper at exit, not stop it (failed %v, exit %v)", s.Failed(), *code)
	}
}

func TestNeverCompletedDoesNotFailWrapper(t *testing.T) {
	s := newTestState()
	c := &Command{Name: "once", Entrypoint: "true", RestartPolicy: "never", s: s}
	c.runOnce(context.Background())
	if s.Failed() {
		t.Fatal("a completed never-command must not fail the wrapper")
	}
}

func TestNeverJobFailureStopsWrapper(t *testing.T) {
	code := stubJobFailed(t)
	c := &Command{Name: "job", Entrypoint: "false", IsJob: true, RestartPolicy: "never", s: newTestState()}
	c.runOnce(context.Background())
	if *code != 1 {
		t.Fatalf("a failed job with restartPolicy: never must stop the wrapper with exit code 1, got %v", *code)
	}
}

func TestJobStoppedOnShutdownFailsWrapper(t *testing.T) {
	for _, policy := range []string{"", "never"} {
		code := stubJobFailed(t)
		s := newTestState()
		ctx, cancel := context.WithCancel(context.Background())
		c := &Command{Name: "job", Entrypoint: "sleep", Args: []string{"30"}, IsJob: true, RestartPolicy: policy, s: s}
		time.AfterFunc(200*time.Millisecond, func() {
			s.SetShutdown()
			cancel()
		})
		var wg sync.WaitGroup
		wg.Add(1)
		c.Run(ctx, &wg)
		cancel()
		if !s.Failed() || *code != -1 {
			t.Fatalf("restartPolicy %q: a job stopped before it completed must fail the wrapper at exit (failed %v, exit %v)", policy, s.Failed(), *code)
		}
	}
}

// A job that waits for a retry of its start when the shutdown comes didn't complete
func TestJobStoppedWhileRetryingStartFailsWrapper(t *testing.T) {
	s := newTestState()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Command{Name: "job", Entrypoint: "/nonexistent/migrate", IsJob: true, s: s}
	time.AfterFunc(300*time.Millisecond, func() {
		s.SetShutdown()
		cancel()
	})
	var wg sync.WaitGroup
	wg.Add(1)
	c.Run(ctx, &wg)
	if !s.Failed() {
		t.Fatal("a job that never started must fail the wrapper at exit")
	}
}

// A restartPolicy: never command that never started didn't run
func TestNeverStoppedWhileRetryingStartFailsWrapper(t *testing.T) {
	s := newTestState()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Command{Name: "once", Entrypoint: "/nonexistent/once", RestartPolicy: "never", s: s}
	time.AfterFunc(300*time.Millisecond, func() {
		s.SetShutdown()
		cancel()
	})
	var wg sync.WaitGroup
	wg.Add(1)
	c.Run(ctx, &wg)
	if !s.Failed() {
		t.Fatal("a never command that never started must fail the wrapper at exit")
	}
}

func TestCompletedJobDoesNotFailWrapper(t *testing.T) {
	s := newTestState()
	for _, policy := range []string{"", "never"} {
		c := &Command{Name: "job-" + policy, Entrypoint: "true", IsJob: true, RestartPolicy: policy, s: s}
		var wg sync.WaitGroup
		wg.Add(1)
		c.Run(context.Background(), &wg)
	}
	if s.Failed() {
		t.Fatal("completed jobs must not fail the wrapper")
	}
}

func TestNeverFinished(t *testing.T) {
	for _, tc := range []struct {
		name      string
		job       bool
		r         runResult
		exit      int
		failed    bool
		completed bool
	}{
		{"job completed", true, runResult{code: 0}, -1, false, true},
		{"job failed", true, runResult{code: 3}, 1, false, false},
		{"job killed by the wrapper, exit 0", true, runResult{code: 0, killed: true}, 1, false, false},
		{"job stopped on shutdown", true, runResult{code: -1, stopped: true}, -1, false, false},
		{"job killed by the wrapper during a shutdown", true, runResult{code: -1, killed: true, stopped: true}, -1, false, false},
		{"job completed during a shutdown", true, runResult{code: 0, stopped: true}, -1, false, true},
		{"process completed", false, runResult{code: 0}, -1, false, true},
		{"process failed", false, runResult{code: 3}, -1, true, true},
		{"process killed by the wrapper, exit 0", false, runResult{code: 0, killed: true}, -1, true, true},
		{"process stopped on shutdown", false, runResult{code: -1, stopped: true}, -1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := stubJobFailed(t)
			s := newTestState()
			c := &Command{Name: "once", IsJob: tc.job, RestartPolicy: "never", s: s}
			c.neverFinished(tc.r, time.Second, log.WithFields(log.Fields{}))
			if *code != tc.exit || s.Failed() != tc.failed || c.completed != tc.completed {
				t.Fatalf("exit %v (want %v), failed %v (want %v), completed %v (want %v)",
					*code, tc.exit, s.Failed(), tc.failed, c.completed, tc.completed)
			}
		})
	}
}

// The output still in the pipes when the command exits is logged before
// runOnce returns, so the wrapper doesn't exit without it
func TestOutputReadToTheEndBeforeReturn(t *testing.T) {
	// Lines are forwarded through the logger only in the default format
	t.Setenv("LOG_FORMAT", "")
	code := stubJobFailed(t)
	hook := logtest.NewGlobal()
	defer hook.Reset()
	const lines = 20000
	script := `i=0; while [ $i -lt 20000 ]; do echo "line-$i"; i=$((i+1)); done; echo LAST-LINE >&2; exit 3`
	c := &Command{Name: "job", Entrypoint: "sh", Args: []string{"-c", script}, IsJob: true, s: newTestState()}
	c.runOnce(context.Background())
	if *code != 1 {
		t.Fatalf("the job must fail, exit %v", *code)
	}
	var got int
	last := false
	for _, e := range hook.AllEntries() {
		if strings.HasPrefix(e.Message, "line-") {
			got++
		}
		if strings.TrimSpace(e.Message) == "LAST-LINE" {
			last = true
		}
	}
	if got != lines || !last {
		t.Fatalf("output lost before return: %v of %v lines, last line %v", got, lines, last)
	}
}

// A process outside the process group of the command that still holds the
// pipes doesn't block the command for longer than the drain timeout
func TestOutputWaitIsBounded(t *testing.T) {
	cmd := exec.Command("true")
	o, err := newCommandOutput(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer o.close()
	// The write ends stay open: the reads never get EOF
	o.forward(&Command{Name: "held"}, 1)
	start := time.Now()
	if o.wait(100 * time.Millisecond) {
		t.Fatal("wait must time out while the pipes are held open")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("wait is not bounded by its timeout")
	}
	o.close()
	if !o.wait(2 * time.Second) {
		t.Fatal("closing the pipes must stop the forwarding")
	}
}

func TestSetBeforeExit(t *testing.T) {
	old := beforeExit
	t.Cleanup(func() { beforeExit = old })
	called := false
	SetBeforeExit(func() { called = true })
	beforeExit()
	if !called {
		t.Fatal("SetBeforeExit must set the cleanup run before a failed job exits")
	}
}
