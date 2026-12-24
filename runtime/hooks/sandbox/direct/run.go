package direct

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
)

const (
	defaultExitGrace = time.Second
	// maxRunStderr is how much of a command's stderr Run keeps: its end.
	maxRunStderr = 64 << 10
)

// Run implements sandbox.Interactive with a local subprocess. It isolates the
// command from nothing: another backend uses it to talk to a command that does,
// such as docker.
//
// Request is a public interface param; pass-by-value keeps ownership clear.
func (s *Sandbox) Run(ctx context.Context, req sandbox.Request, talk sandbox.Talk) (sandbox.Response, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Ending killCtx stops the command. It also ends once the exchange is over
	// and the command has had time to exit, which is not a failure.
	killCtx, kill := context.WithCancel(runCtx)
	defer kill()

	cmd := exec.CommandContext(killCtx, req.Command, req.Args...) //#nosec G204 -- command from trusted config
	cmd.WaitDelay = grandchildWaitDelay
	if len(req.Env) > 0 {
		cmd.Env = buildEnv(req.Env)
	}
	stderr := &tail{limit: maxRunStderr}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return sandbox.Response{}, fmt.Errorf("sandbox %s: %w", s.name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return sandbox.Response{}, fmt.Errorf("sandbox %s: %w", s.name, err)
	}
	if err := cmd.Start(); err != nil {
		return sandbox.Response{}, fmt.Errorf("sandbox %s: %w", s.name, err)
	}
	// A child of the command may keep its stdout open after it is stopped, and
	// talk would wait on it.
	stopReads := context.AfterFunc(runCtx, func() { _ = stdout.Close() })
	defer stopReads()

	talkErr := talk(runCtx, stdin, stdout)
	_ = stdin.Close()
	grace := time.AfterFunc(s.exitGrace, kill)
	defer grace.Stop()
	exitErr := cmd.Wait()

	resp := sandbox.Response{Stderr: stderr.bytes}
	switch {
	case runCtx.Err() != nil:
		resp.Err = runCtx.Err()
	case talkErr != nil:
		// The command's own failure says why the exchange broke off.
		resp.Err = talkErr
		if exitErr != nil && killCtx.Err() == nil {
			resp.Err = fmt.Errorf("%w (%w)", talkErr, exitErr)
		}
	}
	return resp, nil
}

// tail is a writer that keeps the last limit bytes.
type tail struct {
	limit int
	bytes []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.bytes = append(t.bytes, p...)
	if over := len(t.bytes) - t.limit; over > 0 {
		t.bytes = append([]byte(nil), t.bytes[over:]...)
	}
	return len(p), nil
}

var (
	_ sandbox.Interactive = (*Sandbox)(nil)
	_ io.Writer           = (*tail)(nil)
)
