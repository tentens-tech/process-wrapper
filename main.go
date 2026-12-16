package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"process-wrapper/pkg/config"
	"process-wrapper/pkg/metrics"
	"process-wrapper/pkg/phpscope"
	"process-wrapper/pkg/process"
	"process-wrapper/pkg/prommerge"
	"process-wrapper/pkg/signals"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	pyroscope "github.com/grafana/pyroscope-go"
	log "github.com/sirupsen/logrus"
)

const (
	ConfigEnv     = "CONFIG"
	ReadinessFile = "/tmp/started"
	PidFile       = "pid"

	deprecatedSuppressErrorsFlag = "prommerge-supress-errors" //nolint:misspell // legacy flag name
	WaitDeadlineSeconds          = 120
	GracefulShutdownSeconds      = 10
	DefaultSharedLockURL         = "http://localhost:8191"
)

var (
	version                  = "0.0.0"
	configPath               string
	skipCommands             string
	readinessFile            string
	pidFile                  string
	pyroscopeURL             string
	phpPyroscopeURL          string
	phpAppName               string
	phpRateHz                int
	sharedLockURL            string
	debug                    bool
	wait                     bool
	waitForSignal            bool
	printVersion             bool
	envoyDrain               bool
	promMergeEmptyOnFailure  bool
	promMergeAsync           bool
	promMergeSort            bool
	promMergeOmitMeta        bool
	promMergeSuppressErrors  bool
	waitDeadline             time.Duration
	gracefulShutdownDeadline time.Duration
)

func printEnv() {
	fmt.Fprintf(flag.CommandLine.Output(), "Usage of %s:\n", os.Args[0])
	flag.PrintDefaults() // Print default help
	envs := `
Environment Variables:
  CONFIG: process-wrapper configuration in JSON format
  POD_NAMESPACE: must be set in config to handle fast sidecar termination, and to enrich events by namespace label
  NODE_NAME: must be set in config to enrich events with a node label
  HANDLE_PREEMPTION: handle google cloud preemption events gracefully
  HEALTH_SOCKET: http server socket which handles /readiness, /liveness, /prommerge endpoints, (default ":8111")
  ENVOY_DRAIN_URL: make request to envoy admin url to [drain listener](https://www.envoyproxy.io/docs/envoy/latest/operations/admin#post--drain_listeners) connections, default is http://localhost:15000/drain_listeners?inboundonly
  METADATA_URL: google metadata url, default: gke-metadata-server on $NODE_NAME:9889, then http://metadata.google.internal/computeMetadata/v1/instance/preempted
  HANDLE_TERMINATION: enable status checking for other containers within the pod
  METRICS_JSON_EXTRA_LABELS: extra labels in JSON format, e.g {\"k8s_cluster\":\"test\"}
  METRICS_EXTRA_LABELS_FILE_PATH: extra pod labels mounted from kubernetes downwardAPI
  METRICS_EXTRA_LABELS_FILE_EXCLUDE: exclude some pod labels separated by comma, e.g. pod-template-hash,security.istio.io/tlsMode
  VMAGENT_PUSH_URL: vmagent import url for the preempted metric, e.g. http://vmagent:8429/api/v1/import/prometheus; not set: the metric isn't pushed
  LOG_FORMAT: LOG_FORMAT=free, disable logfmt format; LOG_FORMAT=auto, autodetect severity level
  LOG_LEVELS: comma-separated allow-list of log levels forwarded from child processes, e.g. LOG_LEVELS=warning,error (supports debug, info, warning/warn, error/err). Applies to logfmt and LOG_FORMAT=auto; per-command 'logLevels' overrides this env
  AMQP_PROBE_RABBITMQ_DSN_TEMPLATE: amqp probe dsn template, e.g. 'amqp://%%v:%%v@localhost:5672'
  AMQP_PROBE_RABBITMQ_USER: amqp probe user 'guest'
  AMQP_PROBE_RABBITMQ_PASS: amqp probe password, e.g. 'guest'

`
	fmt.Print(strings.ReplaceAll(envs, "%%", "%"))
}

func initFlags() {
	flag.Usage = printEnv
	flag.StringVar(&configPath, "config", "", "config file path")
	flag.StringVar(&skipCommands, "skip-commands", "", "comma-separated list of ignored commands")
	flag.StringVar(&readinessFile, "readiness-file", ReadinessFile, "readiness file path")
	flag.StringVar(&pidFile, "pid-file", PidFile, "pid file path, written when process-wrapper is not PID 1 (empty disables it)")
	flag.StringVar(&pyroscopeURL, "pyroscope-url", "", "pyroscope profiler address, e.g. http://localhost:4040")
	flag.StringVar(&phpPyroscopeURL, "php-pyroscope-url", "", "pyroscope URL for PHP profiling via phpscope/phpspy; empty disables it")
	flag.StringVar(&phpAppName, "php-app-name", "", "pyroscope application name for PHP profiling (default: $POD_NAMESPACE.$HOSTNAME)")
	flag.IntVar(&phpRateHz, "php-rate-hz", 400, "phpspy sampling rate in Hz")
	flag.StringVar(&sharedLockURL, "shared-lock-url", DefaultSharedLockURL, "shared-lock server url, e.g. http://localhost:8191")
	flag.BoolVar(&debug, "debug", false, "enable debug")
	flag.BoolVar(&wait, "wait", false, "wait readiness")
	flag.BoolVar(&waitForSignal, "wait-for-signal", false, "keep running after all commands have finished, until a signal (default: exit)")
	flag.BoolVar(&printVersion, "version", false, "prints version")
	flag.BoolVar(&envoyDrain, "envoy-drain", false, "drain envoy listeners in case of preemption")
	flag.BoolVar(&promMergeEmptyOnFailure, "prommerge-empty-on-failure", false, "return empty metric list if one of the targets failed")
	flag.BoolVar(&promMergeAsync, "prommerge-async", true, "collect all prometheus targets concurrently")
	flag.BoolVar(&promMergeSort, "prommerge-sort", true, "sort merged series by labels")
	flag.BoolVar(&promMergeOmitMeta, "prommerge-omit-meta", false, "omit HELP strings from merged metrics")
	flag.BoolVar(&promMergeSuppressErrors, "prommerge-suppress-errors", false, "do not log prometheus target errors")
	// Misspelled legacy name, kept for backward compatibility
	flag.BoolVar(&promMergeSuppressErrors, deprecatedSuppressErrorsFlag, false, "deprecated, use -prommerge-suppress-errors") //nolint:misspell // legacy flag name
	flag.DurationVar(&waitDeadline, "wait-deadline", time.Second*WaitDeadlineSeconds, "wait deadline duration")
	flag.DurationVar(&gracefulShutdownDeadline, "graceful-shutdown-deadline", time.Second*GracefulShutdownSeconds, "time between SIGTERM/SIGQUIT and SIGKILL")
	flag.Parse()

	if debug {
		log.SetLevel(log.DebugLevel)
	}
	flag.Visit(func(f *flag.Flag) {
		if f.Name == deprecatedSuppressErrorsFlag {
			log.Warnf("Flag -%v is deprecated, use -prommerge-suppress-errors", deprecatedSuppressErrorsFlag)
		}
	})
}

func Pyroscope() {
	// These 2 lines are only required if you're using mutex or block profiling
	// Read the explanation below for how to set these rates:
	runtime.SetMutexProfileFraction(5)
	runtime.SetBlockProfileRate(5)

	_, err := pyroscope.Start(pyroscope.Config{
		ApplicationName: "process-wrapper",

		// replace this with the address of pyroscope server
		ServerAddress: pyroscopeURL,

		// you can disable logging by setting this to nil
		Logger: pyroscope.StandardLogger,

		// optionally, if authentication is enabled, specify the API key:
		// AuthToken:    os.Getenv("PYROSCOPE_AUTH_TOKEN"),

		// you can provide static tags via a map:
		Tags: map[string]string{"hostname": os.Getenv("HOSTNAME")},

		ProfileTypes: []pyroscope.ProfileType{
			// these profile types are enabled by default:
			pyroscope.ProfileCPU,
			pyroscope.ProfileAllocObjects,
			pyroscope.ProfileAllocSpace,
			pyroscope.ProfileInuseObjects,
			pyroscope.ProfileInuseSpace,

			// these profile types are optional:
			pyroscope.ProfileGoroutines,
			pyroscope.ProfileMutexCount,
			pyroscope.ProfileMutexDuration,
			pyroscope.ProfileBlockCount,
			pyroscope.ProfileBlockDuration,
		},
	})
	if err != nil {
		log.Errorf("Failed to start pyroscope profiler, %v", err)
	}
}

func main() {
	initFlags()
	if wait {
		log.Printf("Wait all process readiness")
		err := WaitReadiness()
		if err != nil {
			log.Errorf("Wait readiness failure, %v", err)
			os.Exit(1)
		}
		return
	}
	if printVersion {
		fmt.Println(version)
		os.Exit(0)
	}
	if pyroscopeURL != "" {
		Pyroscope()
	}
	if code := StartProcessWrapper(); code != 0 {
		os.Exit(code)
	}
}

func WaitReadiness() error {
	log.Printf("Wait deadline: %v", waitDeadline)
	t := time.NewTimer(waitDeadline)
	for {
		select {
		case <-t.C:
			return fmt.Errorf("wait deadline is exceeded")
		default:
			_, err := os.Stat(readinessFile)
			if err == nil {
				return nil
			}
			time.Sleep(time.Millisecond * 500)
		}
	}
}

// StartProcessWrapper runs the commands of the config and returns the exit
// code of the wrapper
func StartProcessWrapper() int {
	// The cleanup runs once: on return or before a failed job exits
	cleanups := &cleanup{}
	defer cleanups.run()
	process.SetBeforeExit(cleanups.run)

	pid := os.Getpid()
	if pid != 1 {
		log.WithFields(log.Fields{"name": "main", "pid": pid}).Warnf("Main process pid is not 1, signal notifier may work unproperly")
		if pidFile != "" {
			if err := os.WriteFile(pidFile, []byte(strconv.Itoa(pid)), 0o600); err != nil {
				log.Warnf("Failed to create pid file %v, %v", pidFile, err)
			} else {
				cleanups.add(func() { removePidFile(pidFile) })
			}
		}
	}
	state := process.NewState(readinessFile, envoyDrain)
	ctx, cancel := context.WithCancel(context.Background())
	n := signals.NewNotifier(cancel, gracefulShutdownDeadline, state)
	go n.Notify()
	// NewPodStatus starts the pod status controller itself
	_ = process.NewPodStatus(cancel)

	phpCfg := phpscope.Config{
		PyroscopeURL: phpPyroscopeURL,
		AppName:      phpAppName,
		RateHz:       phpRateHz,
	}
	// phpscope has its own context: it is stopped (with phpspy) and waited for
	// before the wrapper exits, also on a graceful shutdown that ends before
	// ctx is cancelled
	phpCtx, phpCancel := context.WithCancel(ctx)
	phpDone := make(chan struct{})
	if phpCfg.Enabled() {
		go func() {
			defer close(phpDone)
			phpscope.Run(phpCtx, phpCfg)
		}()
	} else {
		close(phpDone)
	}
	cleanups.add(func() { stopAndWait("phpscope", phpCancel, phpDone, 5*time.Second) })

	var cfg config.Config
	if configPath != "" {
		cfg = config.File{Path: configPath}
	} else {
		cfg = config.JSONEnv{Env: ConfigEnv}
	}

	commands := cfg.Load()
	PrintConfigJSON(config.ToJSON(commands))
	metrics.PrometheusHandler(state.Mux())

	merger := prommerge.New(prommerge.Options{
		EmptyOnFailure: promMergeEmptyOnFailure,
		Async:          promMergeAsync,
		Sort:           promMergeSort,
		OmitMeta:       promMergeOmitMeta,
		SuppressErrors: promMergeSuppressErrors,
		HTTPClient: &http.Client{
			Timeout: time.Second * 30, // Set a total timeout for the request
			Transport: &http.Transport{
				MaxIdleConns:        500,
				IdleConnTimeout:     30 * time.Second,
				DisableCompression:  true,
				MaxIdleConnsPerHost: 200,
			},
		},
	})
	go state.PromMergeHandler(config.PromTargets(commands), merger)

	return runCommands(ctx, commands, splitList(skipCommands), state, waitForSignal)
}

// runCommands runs the commands until all of them have finished and returns
// the exit code of the wrapper: 1 when there are no commands or a command
// which runs once (a job, restartPolicy: never) failed or was stopped before
// it completed. By default it returns once nothing is left to run, so the
// container of a Kubernetes Job completes. keepRunning (-wait-for-signal)
// waits for a signal instead, for a pod whose container must not exit
func runCommands(ctx context.Context, commands []process.Command, skip []string, state *process.State, keepRunning bool) int {
	if len(commands) == 0 {
		log.Errorf("No commands in the config")
		return 1
	}
	named := 0
	for _, c := range commands {
		if c.Name != "" {
			named++
		}
	}
	// A command without a name is skipped (before, only while -skip-commands
	// was empty: its empty item matched the empty name)
	if named == 0 {
		log.Errorf("No commands with a name in the config")
		return 1
	}
	var wg sync.WaitGroup
	// Add before NewSchedule starts: it calls wg.Done when it has scheduled the commands
	wg.Add(1)
	go process.NewSchedule(ctx, commands, skip, sharedLockURL, state, &wg)
	wg.Wait()
	log.Printf("All commands are completed")
	if keepRunning {
		waitForShutdown(ctx, state)
	}
	if state.Failed() {
		log.Errorf("A command that runs once failed or was stopped before it completed")
		return 1
	}
	return 0
}

// cleanup runs the functions added to it once, in reverse order
type cleanup struct {
	mu    sync.Mutex
	funcs []func()
	once  sync.Once
}

func (c *cleanup) add(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.funcs = append(c.funcs, f)
}

func (c *cleanup) run() {
	c.once.Do(func() {
		c.mu.Lock()
		funcs := c.funcs
		c.mu.Unlock()
		for i := len(funcs) - 1; i >= 0; i-- {
			funcs[i]()
		}
	})
}

// stopAndWait cancels a routine and waits for it to stop, at most timeout
func stopAndWait(name string, cancel context.CancelFunc, done <-chan struct{}, timeout time.Duration) {
	cancel()
	select {
	case <-done:
	case <-time.After(timeout):
		log.Warnf("%v didn't stop in %v", name, timeout)
	}
}

// splitList splits a comma-separated list, without empty items
func splitList(s string) []string {
	var items []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func removePidFile(path string) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Warnf("Failed to remove pid file %v, %v", path, err)
	}
}

// waitForShutdown keeps the wrapper running after its commands have finished
// (completed jobs, restartPolicy: never) until a signal arrives: in a pod of
// a Deployment, exiting would make the kubelet restart the container and run
// the jobs again
func waitForShutdown(ctx context.Context, state *process.State) {
	if ctx.Err() != nil || state.IsShutdown() {
		return
	}
	log.Printf("Nothing left to run, waiting for a signal")
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil && !state.IsShutdown() {
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func PrintConfigJSON(data []byte, err error) {
	if err != nil {
		log.Errorf("Failed to print CONFIG JSON, %v", err)
		return
	}
	log.Debugf("CONFIG='%v'", string(data))
}
