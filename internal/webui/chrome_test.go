package webui

// Headless Chrome for the browser tests (swap_browser_test.go).
//
// Chrome is not a well-behaved child. Under load its shutdown can stall until its
// teardown watchdog ends it with exit status 2, after it has written the page, and
// it can leave a copy of itself behind, reparented to init, still holding the
// stdout it inherited, so a plain exec.Cmd waits on that pipe long past any
// timeout and the copy outlives the test. So every Chrome runs:
//
//   - in a process group of its own, started by a supervisor (this test binary
//     re-run under chromeSuperviseEnv, see TestMain), which kills the whole group
//     once Chrome exits, and also as soon as its stdin closes: the test binary
//     holds the other end, so the group dies with the test binary even when it is
//     killed (go test -timeout, ^C), when no cleanup of its own can run;
//   - at most chromeParallel at a time, since dozens of Chromes at once are what
//     stall its shutdown;
//   - within chromeTimeout, after which the group is killed.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// chromeSuperviseEnv, set, makes the test binary a Chrome supervisor: its
// arguments are Chrome's path and arguments.
const chromeSuperviseEnv = "GOFER_CHROME_SUPERVISE"

// chromeTimeout bounds one Chrome run.
const chromeTimeout = 90 * time.Second

func TestMain(m *testing.M) {
	if os.Getenv(chromeSuperviseEnv) != "" {
		os.Exit(superviseChrome(os.Args[1], os.Args[2:]))
	}
	os.Exit(m.Run())
}

// superviseChrome runs Chrome in its own process group, killing the group when
// Chrome exits or this process's stdin closes, and exits as Chrome did.
func superviseChrome(chrome string, args []string) int {
	// ^C reaches the whole foreground process group: this process outlives it, to
	// clean up once the test binary is gone.
	signal.Ignore(os.Interrupt, syscall.SIGHUP)
	cmd := exec.Command(chrome, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, chromeSuperviseEnv+"=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	ownGroup(cmd)
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "start chrome:", err)
		return 127
	}
	group := cmd.Process.Pid
	go func() {
		io.Copy(io.Discard, os.Stdin) // returns once the test binary closes it or exits
		killGroup(group)
		os.Exit(124)
	}()
	cmd.Wait()
	killGroup(group) // whatever Chrome left behind
	if code := cmd.ProcessState.ExitCode(); code >= 0 {
		return code
	}
	return 125 // ended by a signal
}

// chromeParallel is how many Chromes may run at once: GOFER_CHROME_PARALLEL, or a
// third of the CPUs (at least 2).
func chromeParallel() int {
	if n, err := strconv.Atoi(os.Getenv("GOFER_CHROME_PARALLEL")); err == nil && n > 0 {
		return n
	}
	return max(2, runtime.NumCPU()/3)
}

var chromeSlots = make(chan struct{}, chromeParallel())

// runChrome runs Chrome (supervised) with args and returns what it wrote. err is
// non-nil when it did not exit 0, or did not finish within chromeTimeout; out may
// still hold everything it wrote first.
func runChrome(chrome string, args ...string) (out []byte, stderr string, err error) {
	chromeSlots <- struct{}{}
	defer func() { <-chromeSlots }()

	r, w, err := os.Pipe()
	if err != nil {
		return nil, "", err
	}
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), chromeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{chrome}, args...)...)
	cmd.Env = append(os.Environ(), chromeSuperviseEnv+"=1")
	cmd.Stdin = r
	var stdout, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &errb
	// On timeout the supervisor kills the group when its stdin closes; it is killed
	// itself only if it has not exited by WaitDelay.
	cmd.Cancel = w.Close
	cmd.WaitDelay = 10 * time.Second
	err = cmd.Start()
	r.Close()
	if err != nil {
		return nil, "", err
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		err = fmt.Errorf("no exit within %v: %w", chromeTimeout, err)
	}
	return stdout.Bytes(), errb.String(), err
}

// tail is the end of s, at most n bytes.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
