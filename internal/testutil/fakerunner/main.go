// Command fakerunner is a stand-in for the official Runner.Listener used by
// lifecycle tests. Behavior is selected with FAKE_RUNNER_MODE:
//
//	gate         print Listening, wait for ../start, print Running, wait for ../done, exit 0
//	job          print listen/run markers, run FAKE_RUNNER_DELAY, exit 0
//	ok           print a line, optionally sleep FAKE_RUNNER_DELAY, exit 0
//	fail         exit 3
//	hang         run until killed
//	ignore-term  ignore SIGTERM/SIGINT and run until killed
//	children     spawn a child (same process group) that outlives the parent's
//	             main loop; child PID is written to FAKE_RUNNER_PIDFILE
//	env          dump the environment, then exit 0
//	crash        exit immediately with 1 before printing
package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "child" {
		sleepForever() // block forever; killed by the parent's process tree teardown
	}

	mode := os.Getenv("FAKE_RUNNER_MODE")

	switch mode {
	case "crash":
		os.Exit(1)
	case "fail":
		fmt.Println("fakerunner: failing")
		os.Exit(3)
	case "env":
		for _, kv := range os.Environ() {
			fmt.Println(kv)
		}

		return
	case "ignore-term":
		signal.Ignore(os.Interrupt, sigterm())
		fmt.Println("fakerunner: ready")

		sleepForever()
	case "hang":
		fmt.Println("fakerunner: ready")
		fmt.Println("2026-01-01 00:00:00Z: Listening for Jobs")

		sleepForever()
	case "children":
		child := exec.Command(os.Args[0], "child")
		if err := child.Start(); err != nil {
			fmt.Println("spawn failed:", err)
			os.Exit(2)
		}

		if p := os.Getenv("FAKE_RUNNER_PIDFILE"); p != "" {
			_ = os.WriteFile(p, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}

		fmt.Println("fakerunner: ready")

		sleepForever()
	case "gate":
		// Deterministic ephemeral runner: the test controls progress by creating
		// files next to the runner directory: "start" begins a job, "done" ends it.
		cwd, _ := os.Getwd()
		base := filepath.Dir(cwd)

		fmt.Println("2026-01-01 00:00:00Z: Listening for Jobs")
		waitFile(filepath.Join(base, "start"))
		fmt.Println("2026-01-01 00:00:01Z: Running job: build")
		waitFile(filepath.Join(base, "done"))
		fmt.Println("2026-01-01 00:00:09Z: Job build completed with result: Succeeded")
	case "job":
		// Emulates an ephemeral runner: connect, run one job, exit 0.
		fmt.Println("2026-01-01 00:00:00Z: Listening for Jobs")
		sleepFor("FAKE_RUNNER_JOB_START")
		fmt.Println("2026-01-01 00:00:01Z: Running job: build")
		sleepFor("FAKE_RUNNER_DELAY")
		fmt.Println("2026-01-01 00:00:09Z: Job build completed with result: Succeeded")
	default:
		fmt.Println("fakerunner: ready")

		sleepFor("FAKE_RUNNER_DELAY")
	}
}

func waitFile(path string) {
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func sleepFor(env string) {
	if d := os.Getenv(env); d != "" {
		if dur, err := time.ParseDuration(d); err == nil {
			time.Sleep(dur)
		}
	}
}

// sleepForever blocks without tripping Go's all-goroutines-asleep detector,
// which would otherwise exit the process with status 2.
func sleepForever() {
	for {
		time.Sleep(time.Hour)
	}
}
