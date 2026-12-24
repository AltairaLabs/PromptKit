//go:build !windows

package direct

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
)

func shell(script string, timeout time.Duration) sandbox.Request {
	return sandbox.Request{Command: "sh", Args: []string{"-c", script}, Timeout: timeout}
}

func readAll(_ context.Context, _ io.Writer, stdout io.Reader) error {
	_, err := io.ReadAll(stdout)
	return err
}

func TestRun_Exchange(t *testing.T) {
	var got []string
	resp, err := New("").Run(t.Context(),
		shell(`echo ready; while read line; do echo "got $line"; done; echo warned >&2`, 10*time.Second),
		func(_ context.Context, stdin io.Writer, stdout io.Reader) error {
			lines := bufio.NewScanner(stdout)
			for _, say := range []string{"a", "b"} {
				lines.Scan()
				got = append(got, lines.Text())
				fmt.Fprintln(stdin, say)
			}
			lines.Scan()
			got = append(got, lines.Text())
			return nil
		})
	require.NoError(t, err)
	require.NoError(t, resp.Err)
	assert.Equal(t, []string{"ready", "got a", "got b"}, got)
	assert.Equal(t, "warned\n", string(resp.Stderr))
}

// Whatever ends a run, its command does not outlive it, and talk is not left
// waiting.
func TestRun_LeavesNothingRunning(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	broken := errors.New("broken")
	for name, tc := range map[string]struct {
		ctx     context.Context
		timeout time.Duration
		talk    sandbox.Talk
		want    error
	}{
		"timeout": {t.Context(), 500 * time.Millisecond, readAll, context.DeadlineExceeded},
		"canceled": {canceled, time.Minute, func(ctx context.Context, stdin io.Writer, stdout io.Reader) error {
			cancel()
			return readAll(ctx, stdin, stdout)
		}, context.Canceled},
		"talk fails":    {t.Context(), time.Minute, func(context.Context, io.Writer, io.Reader) error { return broken }, broken},
		"talk finishes": {t.Context(), time.Minute, func(context.Context, io.Writer, io.Reader) error { return nil }, nil},
	} {
		start, pid := time.Now(), ""
		// It ignores the end of its stdin, and a polite request to stop.
		sb := New("")
		sb.exitGrace = 20 * time.Millisecond
		resp, err := sb.Run(tc.ctx, shell(`trap "" TERM; echo $$; while :; do sleep 0.05; done`, tc.timeout),
			func(ctx context.Context, stdin io.Writer, stdout io.Reader) error {
				lines := bufio.NewReader(stdout)
				pid, _ = lines.ReadString('\n')
				return tc.talk(ctx, stdin, lines)
			})
		require.NoError(t, err, name)
		require.ErrorIs(t, resp.Err, tc.want, name)
		assert.Less(t, time.Since(start), 10*time.Second, name)
		id, err := strconv.Atoi(strings.TrimSpace(pid))
		require.NoError(t, err, name)
		assert.ErrorIs(t, syscall.Kill(id, 0), syscall.ESRCH, "%s: the command is gone", name)
	}
}

// What a command started ends with the run too: a child that holds its pipes and
// neither reads nor writes, and one left behind by a command that finished.
func TestRun_ChildrenEndWithTheRun(t *testing.T) {
	for name, tc := range map[string]struct {
		script string
		talk   sandbox.Talk
		want   error
	}{
		"holds stdout": {`sleep 30 & echo $!; wait`, readAll, context.DeadlineExceeded},
		"holds stdin": {`exec 3<&0; sleep 30 <&3 2>/dev/null & echo $!; wait`, func(_ context.Context, stdin io.Writer, _ io.Reader) error {
			_, err := stdin.Write(make([]byte, 1<<20))
			return err
		}, context.DeadlineExceeded},
		"left behind": {`sleep 30 >/dev/null 2>&1 & echo $!`, readAll, nil},
	} {
		start, pid := time.Now(), ""
		resp, err := New("").Run(t.Context(), shell(tc.script, 300*time.Millisecond), func(ctx context.Context, stdin io.Writer, stdout io.Reader) error {
			lines := bufio.NewReader(stdout)
			pid, _ = lines.ReadString('\n')
			return tc.talk(ctx, stdin, lines)
		})
		require.NoError(t, err, name)
		require.ErrorIs(t, resp.Err, tc.want, name)
		assert.Less(t, time.Since(start), 10*time.Second, name)
		id, err := strconv.Atoi(strings.TrimSpace(pid))
		require.NoError(t, err, name)
		assert.Eventually(t, func() bool { return syscall.Kill(id, 0) == syscall.ESRCH }, 5*time.Second, time.Millisecond, "%s: the child is gone", name)
	}
}

// An exchange that was over in time is not a timeout because the command took
// longer to exit.
func TestRun_TimeoutWhileExiting(t *testing.T) {
	resp, err := New("").Run(t.Context(), shell(`echo done; read x; sleep 0.4`, 200*time.Millisecond),
		func(_ context.Context, _ io.Writer, stdout io.Reader) error {
			_, err := bufio.NewReader(stdout).ReadString('\n')
			return err
		})
	require.NoError(t, err)
	assert.Equal(t, sandbox.Response{}, resp, "no error")
}

// A command that fails is reported even when talk saw nothing wrong.
func TestRun_FailureTalkDidNotSee(t *testing.T) {
	resp, err := New("").Run(t.Context(), shell(`echo no such image >&2; exit 125`, time.Minute), readAll)
	require.NoError(t, err)
	var exit *exec.ExitError
	require.ErrorAs(t, resp.Err, &exit)
	assert.Equal(t, 125, exit.ExitCode())
	assert.Equal(t, "no such image\n", string(resp.Stderr))
}

// When the command dies in the middle, its exit status is part of the error, and
// the end of its stderr is kept.
func TestRun_CommandFails(t *testing.T) {
	lost := errors.New("lost it")
	resp, err := New("").Run(t.Context(), shell(`i=0; while [ $i -lt 3000 ]; do echo "a line of about forty characters $i" >&2; i=$((i+1)); done; echo last >&2; exit 7`, time.Minute),
		func(_ context.Context, _ io.Writer, stdout io.Reader) error {
			_, _ = io.ReadAll(stdout)
			return lost
		})
	require.NoError(t, err)
	require.ErrorIs(t, resp.Err, lost)
	var exit *exec.ExitError
	require.ErrorAs(t, resp.Err, &exit)
	assert.Equal(t, 7, exit.ExitCode())
	assert.Len(t, resp.Stderr, maxRunStderr)
	assert.True(t, strings.HasSuffix(string(resp.Stderr), "2999\nlast\n"))
}

func TestRun_CannotStart(t *testing.T) {
	_, err := New("box").Run(t.Context(), sandbox.Request{Command: "/no/such/command"}, func(context.Context, io.Writer, io.Reader) error {
		t.Error("talked to nothing")
		return nil
	})
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.ErrorContains(t, err, "sandbox box")
}

// Without a timeout of its own a run has the default one, and it gets the
// request's environment on top of the host's.
func TestRun_DefaultTimeoutAndEnv(t *testing.T) {
	var got string
	var left time.Duration
	req := shell(`echo "$GREETING $HOME"`, 0)
	req.Env = []string{"GREETING=hello"}
	resp, err := New("").Run(t.Context(), req, func(ctx context.Context, _ io.Writer, stdout io.Reader) error {
		deadline, _ := ctx.Deadline()
		left = time.Until(deadline)
		raw, err := io.ReadAll(stdout)
		got = string(raw)
		return err
	})
	require.NoError(t, err)
	require.NoError(t, resp.Err)
	assert.Equal(t, "hello "+os.Getenv("HOME")+"\n", got)
	assert.InDelta(t, defaultTimeout.Seconds(), left.Seconds(), 2)
}

// A command that was only stopped because talk gave up is not to blame.
func TestRun_StoppedCommandIsNotTheReason(t *testing.T) {
	sb := New("")
	sb.exitGrace = 20 * time.Millisecond
	broken := errors.New("broken")
	resp, err := sb.Run(t.Context(), shell(`while :; do sleep 0.05; done`, time.Minute),
		func(context.Context, io.Writer, io.Reader) error { return broken })
	require.NoError(t, err)
	assert.Equal(t, broken, resp.Err)
}
