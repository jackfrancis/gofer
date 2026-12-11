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
//     killed (go test -timeout, ^C), when no cleanup of its own can run. The
//     supervisor has a process group of its own too, apart from the test
//     binary's, so a signal to that group (^C, a SIGTERM to the group) leaves it
//     to clean up;
//   - at most chromeParallel at a time, since dozens of Chromes at once are what
//     stall its shutdown. A test takes its slot (takeChromeSlot) before it builds
//     anything time-dependent for Chrome to show, so waiting for one never ages
//     what the test expects;
//   - within chromeTimeout, after which the group is killed.

import (
	"bytes"
	"context"
	"errors"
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
	go func() {
		io.Copy(io.Discard, os.Stdin) // returns once the test binary closes it or exits
		endChrome(cmd.Process)
		os.Exit(124)
	}()
	cmd.Wait()
	endLeftovers(cmd.Process.Pid) // whatever Chrome left behind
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

// chromeSlot is the right to run one Chrome now (runChrome takes one).
type chromeSlot struct{ held *bool }

// takeChromeSlot waits for a slot. Take it before building what Chrome will show:
// anything stamped with the time while waiting would be old by the time Chrome
// reads it.
func takeChromeSlot() chromeSlot {
	chromeSlots <- struct{}{}
	return chromeSlot{new(true)}
}

// release gives the slot back; it is safe to call more than once.
func (s chromeSlot) release() {
	if *s.held {
		*s.held = false
		<-chromeSlots
	}
}

// chromeStderrMax is how much of the end of Chrome's stderr runChrome keeps.
const chromeStderrMax = 4000

// runChrome runs Chrome (supervised) with args and returns what it wrote, and the
// end of its stderr. err is non-nil when it did not exit 0, or did not finish
// within chromeTimeout; out may still hold everything it wrote first.
func runChrome(slot chromeSlot, chrome string, args ...string) (out []byte, stderr string, err error) {
	if !*slot.held {
		return nil, "", errors.New("runChrome: no Chrome slot held")
	}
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
	ownGroup(cmd) // apart from the test binary's group, so a signal to it spares the supervisor
	var stdout bytes.Buffer
	errb := &tailBuffer{max: chromeStderrMax}
	cmd.Stdout, cmd.Stderr = &stdout, errb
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

// tailBuffer keeps the last max bytes written to it, so a Chrome that logs
// without end costs bounded memory.
type tailBuffer struct {
	max  int
	buf  []byte
	lost bool // whether anything before buf was dropped
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= b.max {
		b.lost = b.lost || len(b.buf) > 0 || len(p) > b.max
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return n, nil
	}
	if over := len(b.buf) + len(p) - b.max; over > 0 {
		b.lost = true
		b.buf = append(b.buf[:0], b.buf[over:]...)
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *tailBuffer) String() string {
	if b.lost {
		return "…" + string(b.buf)
	}
	return string(b.buf)
}

func TestTailBuffer(t *testing.T) {
	for _, tc := range []struct {
		writes []string
		want   string
	}{
		{nil, ""},
		{[]string{"ab", "c"}, "abc"},
		{[]string{"abcd"}, "abcd"},
		{[]string{"abcdef"}, "…cdef"},
		{[]string{"ab", "cd", "e"}, "…bcde"},
		{[]string{"ab", "cdef"}, "…cdef"},
		{[]string{"abc", "defghi", "j"}, "…ghij"},
	} {
		b := &tailBuffer{max: 4}
		for _, w := range tc.writes {
			if n, err := b.Write([]byte(w)); n != len(w) || err != nil {
				t.Fatalf("Write(%q) = %d, %v", w, n, err)
			}
		}
		if got := b.String(); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.writes, got, tc.want)
		}
	}
}
