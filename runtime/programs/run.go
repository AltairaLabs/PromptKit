package programs

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	// maxLine is the longest line a program may send: a call's arguments, or its
	// output.
	maxLine = 16 << 20
	// maxParallelCalls is how many of a program's calls run at once.
	maxParallelCalls = 10
)

// result is what the model is given back.
type result struct {
	Output    string `json:"output"`
	Truncated bool   `json:"truncated,omitempty"`
	Error     string `json:"error,omitempty"`
}

// message is a line from the runner: see runner.py.
type message struct {
	Ready  bool            `json:"ready"`
	ID     int64           `json:"id"`
	Call   string          `json:"call"`
	Args   json.RawMessage `json:"args"`
	Done   bool            `json:"done"`
	Output string          `json:"output"`
	Error  string          `json:"error"`
}

// reply answers a call.
type reply struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// ExecuteCall implements tools.CallExecutor. What the program does wrong is part of
// the result, for the model to correct; the error is for a sandbox that did not run
// it.
func (e *executor) ExecuteCall(
	ctx context.Context, _ *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	if call.CallTool == nil {
		return nil, nil, errNeedsCall
	}
	var args struct{ Code string }
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return nil, nil, fmt.Errorf("programs: %w", err)
	}
	r := &run{Capability: e.Capability, code: args.Code, callTool: call.CallTool}
	resp, err := e.sandbox.Run(ctx, sandbox.Request{
		Command: "python3", Args: []string{"-u", "-W", "ignore::DeprecationWarning", "-c", runner}, Timeout: e.cfg.Timeout,
	}, r.talk)
	if err != nil {
		return nil, nil, e.notStarted(err)
	}
	if resp.Err != nil { // after a program that is done, stopping the sandbox is what failed
		logger.Warn("a program's sandbox reported a failure", "sandbox", e.sandbox.Name(),
			"started", r.ready, "finished", r.done, "error", resp.Err, "stderr", string(resp.Stderr))
	}
	switch {
	case ctx.Err() != nil:
		return nil, nil, ctx.Err()
	case r.done:
	case !r.ready:
		return nil, nil, e.notStarted(resp.Err)
	case errors.Is(resp.Err, context.DeadlineExceeded):
		r.result.Error += fmt.Sprintf("the program was stopped: it ran for more than %s", e.cfg.Timeout)
	default: // killed for its memory, for one
		r.result.Error += fmt.Sprintf("the program ended before it finished: %v", resp.Err)
	}
	r.result.Output = r.output.String()
	raw, err := json.Marshal(r.result)
	return raw, nil, err
}

// notStarted is the error for a sandbox that did not get as far as the program.
func (e *executor) notStarted(cause error) error {
	return fmt.Errorf("programs: sandbox %s did not start the program: %w", e.sandbox.Name(), cause)
}

// run is one program.
type run struct {
	*Capability
	code     string
	callTool tools.ToolCaller

	ready, done bool
	result      result
	output      strings.Builder
	printed     int // characters in output
}

// errEnded is a runner that went away before the program was done.
var errEnded = errors.New("no result")

// talk is the sandbox.Talk of the program. It does not wait for the calls still
// running when the program ends: the sandbox is stopped first, and the tool loop waits
// for them (tools.ToolCaller).
func (r *run) talk(ctx context.Context, stdin io.Writer, stdout io.Reader) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	replies := &lineWriter{w: stdin}
	if err := replies.write(map[string]any{"code": r.code, "tools": r.cfg.Tools}); err != nil {
		return err
	}
	slots := make(chan struct{}, maxParallelCalls)
	made := 0
	lines := bufio.NewScanner(stdout)
	lines.Buffer(nil, maxLine)
	for lines.Scan() {
		var m message
		if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
			return fmt.Errorf("a line that is not the runner's: %w", err)
		}
		switch {
		case m.Done:
			r.done = true
			return nil
		case m.ID == 0:
			r.ready = r.ready || m.Ready
			r.print(m.Output)
			r.result.Error += m.Error
			continue
		}
		made++
		if refusal := r.refuse(m.Call, made); refusal != "" {
			_ = replies.write(reply{ID: m.ID, Error: refusal}) // a program that is gone reads no reply
			continue
		}
		go func() { // the loop goes on reading what the program prints
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				_ = replies.write(answer(m.ID, r.callTool(ctx, m.Call, m.Args)))
			case <-ctx.Done():
			}
		}()
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return errEnded
}

// refuse says why the program's made-th call, to name, is not made, or "".
func (r *run) refuse(name string, made int) string {
	switch {
	case !r.mayCall(name):
		return fmt.Sprintf("a program may not call %s", name)
	case made > r.cfg.MaxCalls:
		return fmt.Sprintf("a program may make no more than %d calls", r.cfg.MaxCalls)
	}
	return ""
}

// print adds to the output, up to maxOutput characters.
func (r *run) print(text string) {
	n := utf8.RuneCountInString(text)
	if left := maxOutput - r.printed; n > left {
		text, n, r.result.Truncated = string([]rune(text)[:left]), left, true
	}
	r.output.WriteString(text)
	r.printed += n
}

// answer is the reply to the call id that got res: the value of a tool that returned
// one, and otherwise its text.
func answer(id int64, res tools.CalledToolResult) reply {
	switch {
	case res.Error != "":
		return reply{ID: id, Error: res.Error}
	case res.HasMedia():
		return reply{ID: id, Error: "the tool ran, and returned media, which a program cannot read"}
	}
	text := res.GetTextContent()
	switch {
	case res.JSON && json.Valid([]byte(text)): // a hook may have rewritten it
		return reply{ID: id, Result: json.RawMessage(text)}
	case text == `""`: // how an empty result is written
		text = ""
	}
	quoted, _ := json.Marshal(text) // a string always marshals
	return reply{ID: id, Result: quoted}
}

// lineWriter writes values as lines of JSON, one at a time.
type lineWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lineWriter) write(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err = l.w.Write(append(raw, '\n'))
	return err
}
