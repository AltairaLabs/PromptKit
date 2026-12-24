package programs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability/capabilitytest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox/direct"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// box stands in for a sandbox that isolates: these programs are the tests' own.
type box struct{ *direct.Sandbox }

func newBox() box { return box{direct.New("box")} }

// caller answers a program's calls: "echo" with its arguments, "text" with plain
// text, and "broken" with an error.
type caller struct {
	mu     sync.Mutex
	called []string
	atOnce int
	most   int
}

func (c *caller) call(_ context.Context, name string, args json.RawMessage) tools.CalledToolResult {
	c.mu.Lock()
	c.called = append(c.called, name+string(args))
	c.atOnce++
	c.most = max(c.most, c.atOnce)
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.atOnce--; c.mu.Unlock() }()
	text := func(s string) tools.CalledToolResult {
		return tools.CalledToolResult{MessageToolResult: types.NewTextToolResult("i", name, s)}
	}
	value := text(string(args))
	value.JSON = true
	switch name {
	case "slow":
		time.Sleep(20 * time.Millisecond)
	case "stuck":
		time.Sleep(700 * time.Millisecond) // whatever its context says
	case "huge":
		value.MessageToolResult = types.NewTextToolResult("i", name, strings.Repeat("9", 5000))
	case "zip":
		return text("90210")
	case "file":
		return text(`{"TODO": 1}`)
	case "no":
		value.MessageToolResult = types.NewTextToolResult("i", name, "false")
	case "empty":
		return text(`""`)
	case "image":
		return tools.CalledToolResult{MessageToolResult: types.MessageToolResult{Parts: []types.ContentPart{{Type: types.ContentTypeImage}}}}
	case "text":
		return text("it's text")
	case "broken":
		return tools.CalledToolResult{MessageToolResult: tools.ErrorResult("i", name, errors.New("it broke"))}
	}
	return value
}

func runProgram(t *testing.T, cfg Config, code string) (string, *caller, error) {
	t.Helper()
	if cfg.Sandbox == nil {
		cfg.Sandbox = newBox()
	}
	if cfg.Tools == nil {
		cfg.Tools = []string{"echo", "text", "broken", "slow", "mcp__crm__*", "zip", "empty", "image", "se*", "file", "no", "stuck", "huge"}
	}
	c, err := New(cfg)
	require.NoError(t, err)
	execs, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	require.Len(t, execs, 1)
	args, _ := json.Marshal(map[string]string{"code": code})
	calls := &caller{}
	raw, parts, err := execs[0].(tools.CallExecutor).ExecuteCall(t.Context(), c.tool, tools.ToolCall{Name: ToolName, Args: args, CallTool: calls.call})
	assert.Empty(t, parts)
	return string(raw), calls, err
}

func TestProgram(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg    Config
		code   string
		want   string
		called []string
	}{
		"calls tools and prints": {
			code: "total = 0\nfor i in range(3):\n    total += echo(n=i)['n']\nprint('total', total)",
			want: `{"output":"total 3\n"}`, called: []string{`echo{"n":0}`, `echo{"n":1}`, `echo{"n":2}`},
		},
		"in a function, by prefix and by name": {
			code: "def f():\n    return mcp__crm__find(q='a'), call_tool('mcp__crm__find', q='b')\nprint(f())",
			want: `{"output":"({'q': 'a'}, {'q': 'b'})\n"}`, called: []string{`mcp__crm__find{"q":"a"}`, `mcp__crm__find{"q":"b"}`},
		},
		"a result that is not JSON": {code: "print(text())", want: `{"output":"it's text\n"}`, called: []string{"text{}"}},
		"handles a tool's error": {
			code: "try:\n    broken()\nexcept ToolError as e:\n    print('failed:', e)", want: `{"output":"failed: it broke\n"}`, called: []string{"broken{}"},
		},
		"fails": {
			code:   "print('before')\nbroken()",
			want:   `{"output":"before\n","error":"Traceback (most recent call last):\n  File \"program.py\", line 2, in \u003cmodule\u003e\n`,
			called: []string{"broken{}"},
		},
		"does not parse": {code: "print(", want: `{"output":"","error":"`},
		"unknown name":   {code: "echos()", want: `{"output":"","error":"Traceback (most recent call last):\n  File \"program.py\", line 1, in \u003cmodule\u003e\nNameError: name 'echos' is not defined`},
		"a tool it may not call": {
			code: "for name in ('refund', 'memory__recall', 'program__run'):\n    try:\n        call_tool(name)\n    except ToolError as e:\n        print(e)",
			cfg:  Config{Tools: []string{"echo"}},
			want: `{"output":"a program may not call refund\na program may not call memory__recall\na program may not call program__run\n"}`,
		},
		"too many calls": {
			cfg:  Config{MaxCalls: 2},
			code: "for i in range(3):\n    try:\n        echo(n=i)\n    except ToolError as e:\n        print(i, e)",
			want: `{"output":"2 a program may make no more than 2 calls\n"}`, called: []string{`echo{"n":0}`, `echo{"n":1}`},
		},
		"starts a process": {
			code: "import subprocess\nprint('a')\nsubprocess.run('cat; echo b; echo c >&2', shell=True)\nprint(echo(n=1)['n'])",
			want: `{"output":"a\nb\nc\n1\n"}`, called: []string{`echo{"n":1}`},
		},
		"prints to stderr, and fails in a thread": {
			code: "import sys, threading\nthreading.excepthook = lambda e: print(e.exc_value, file=sys.stderr)\nt = threading.Thread(target=broken)\nt.start()\nt.join()",
			want: `{"output":"it broke\n"}`, called: []string{"broken{}"},
		},
		"an argument JSON does not have": {
			code: "try:\n    echo(n=float('nan'))\nexcept ValueError:\n    print(echo(n=1)['n'])", want: `{"output":"1\n"}`, called: []string{`echo{"n":1}`},
		},
		"text and values": {
			code: "print(repr(zip()), repr(empty()), 'TODO' in file(), repr(no()))",
			want: `{"output":"'90210' '' True False\n"}`, called: []string{"zip{}", "empty{}", "file{}", "no{}"},
		},
		"waits for its threads": {
			code: "import threading\nfrom concurrent.futures import ThreadPoolExecutor\n" +
				"threading.Thread(target=lambda: print(slow(n=1)['n'])).start()\nThreadPoolExecutor(1).submit(lambda: print(slow(n=1)['n']))",
			want: `{"output":"1\n1\n"}`, called: []string{`slow{"n":1}`, `slow{"n":1}`},
		},
		"in a class": {code: "class C:\n    n = echo(n=1)['n']\nprint(C.n)", want: `{"output":"1\n"}`, called: []string{`echo{"n":1}`}},
		"a name that is none": {
			code: "for name in (None, '', 5):\n    try:\n        call_tool(name)\n    except TypeError as e:\n        print(e)",
			want: `{"output":"the name of a tool is a string, not None\nthe name of a tool is a string, not ''\nthe name of a tool is a string, not 5\n"}`,
		},
		"a copy of the program ends": {
			code:   "import os\npid = os.fork()\nif pid:\n    os.wait()\n    print('parent', echo(n=1)['n'])\nelse:\n    print('child')\n    1/0",
			want:   `{"output":"child\nTraceback (most recent call last):\n  File \"program.py\", line 8, in \u003cmodule\u003e\nZeroDivisionError: division by zero\nparent 1\n"}`,
			called: []string{`echo{"n":1}`},
		},
		"a result Python cannot read": {
			code: "try:\n    huge()\nexcept ToolError as e:\n    print(str(e)[:44])\nprint(echo(n=1)['n'])",
			want: `{"output":"the tool ran, and its result cannot be read:\n1\n"}`, called: []string{"huge{}", `echo{"n":1}`},
		},
		"fails while a thread runs": {
			cfg:  Config{Timeout: 700 * time.Millisecond},
			code: "import threading\nthreading.Thread(target=threading.Event().wait).start()\nraise KeyError('x')",
			want: `{"output":"","error":"Traceback (most recent call last):\n  File \"program.py\", line 3, in \u003cmodule\u003e\nKeyError: 'x'\nthe program was stopped: it ran for more than 700ms"}`,
		},
		"from another process": {
			code: "import os\nif os.fork() == 0:\n    try:\n        echo(n=1)\n    except ToolError as e:\n        print(e)\n    os._exit(0)\nos.wait()\nprint(echo(n=2)['n'])",
			want: `{"output":"tools can be called from the program and its threads, not from another process\n2\n"}`, called: []string{`echo{"n":2}`},
		},
		"media": {
			code: "try:\n    image()\nexcept ToolError as e:\n    print(e)", want: `{"output":"the tool ran, and returned media, which a program cannot read\n"}`, called: []string{"image{}"},
		},
		"a prefix leaves Python's own names alone": {code: "print(set([1]), search(q=1))", want: `{"output":"{1} {'q': 1}\n"}`, called: []string{`search{"q":1}`}},
		"exits":                  {code: "import sys\nprint('a')\nsys.exit()", want: `{"output":"a\n"}`},
		"exits with a failure":   {code: "import sys\nsys.exit('no')", want: `{"output":"","error":"SystemExit: no"}`},
		"leaves a daemon behind": {code: "import threading, time\nthreading.Thread(target=time.sleep, args=(60,), daemon=True).start()\nprint('a')", want: `{"output":"a\n"}`},
		"dies":                   {code: "import os\nos._exit(3)", want: `{"output":"","error":"the program ended before it finished: no result (exit status 3)"}`},
		"never ends":             {cfg: Config{Timeout: 700 * time.Millisecond}, code: "print('a')\nwhile True: pass", want: `{"output":"a\n","error":"the program was stopped: it ran for more than 700ms"}`},
	} {
		got, calls, err := runProgram(t, tc.cfg, tc.code)
		require.NoError(t, err, name)
		if strings.HasSuffix(tc.want, "}") {
			assert.Equal(t, tc.want, got, name)
		} else {
			assert.Equal(t, tc.want, got[:min(len(got), len(tc.want))], "%s: %s", name, got)
		}
		assert.Equal(t, tc.called, calls.called, name)
	}
}

// Calls from threads run together, ten at most.
func TestProgram_CallsFromThreads(t *testing.T) {
	got, calls, err := runProgram(t, Config{}, `
from concurrent.futures import ThreadPoolExecutor
with ThreadPoolExecutor(30) as pool:
    print(sum(r['n'] for r in pool.map(lambda i: slow(n=i), range(60))))`)
	require.NoError(t, err)
	assert.Equal(t, `{"output":"1770\n"}`, got)
	assert.Len(t, calls.called, 60)
	assert.Greater(t, calls.most, 1)
	assert.LessOrEqual(t, calls.most, maxParallelCalls)
}

// Lines printed by several threads at once stay whole.
func TestProgram_PrintsFromThreads(t *testing.T) {
	got, _, err := runProgram(t, Config{}, `
import sys
from concurrent.futures import ThreadPoolExecutor
with ThreadPoolExecutor(8) as pool:
    list(pool.map(lambda i: print("line", "of", "text", file=sys.stderr if i % 2 else None, flush=True), range(400)))`)
	require.NoError(t, err)
	assert.Equal(t, `{"output":"`+strings.Repeat(`line of text\n`, 400)+`"}`, got)
}

func TestProgram_LongOutput(t *testing.T) {
	want := fmt.Sprintf(`{"output":%q,"truncated":true}`, strings.Repeat("é", maxOutput))
	for _, code := range []string{`print("é" * 60000)`, `for _ in range(600): print("é" * 100, end="")`} {
		got, _, err := runProgram(t, Config{}, code)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

// What the program printed is kept when it is stopped, however many of its calls are
// waiting, and a tool that does not stop does not keep the sandbox running.
func TestProgram_StoppedWithCallsRunning(t *testing.T) {
	stopped := make(chan time.Time, 1)
	start := time.Now()
	got, _, err := runProgram(t, Config{Sandbox: timedBox{newBox(), stopped}, Timeout: 400 * time.Millisecond}, `
import threading
for i in range(30):
    threading.Thread(target=stuck).start()
print("started")`)
	require.NoError(t, err)
	assert.Equal(t, `{"output":"started\n","error":"the program was stopped: it ran for more than 400ms"}`, got)
	assert.Less(t, (<-stopped).Sub(start), 650*time.Millisecond, "before the tools were done")
}

// timedBox reports when a run ended.
type timedBox struct {
	box
	ended chan time.Time
}

func (b timedBox) Run(ctx context.Context, req sandbox.Request, talk sandbox.Talk) (sandbox.Response, error) {
	defer func() { b.ended <- time.Now() }()
	return b.box.Run(ctx, req, talk)
}

// failingBox does not get as far as the program.
type failingBox struct{ box }

func (b failingBox) Run(ctx context.Context, req sandbox.Request, talk sandbox.Talk) (sandbox.Response, error) {
	req.Command, req.Args = "sh", []string{"-c", "echo no such image >&2; exit 125"}
	return b.box.Run(ctx, req, talk)
}

func TestProgram_SandboxDoesNotStart(t *testing.T) {
	_, _, err := runProgram(t, Config{Sandbox: failingBox{newBox()}}, "print(1)")
	require.ErrorContains(t, err, "sandbox box did not start the program")
	assert.ErrorContains(t, err, "exit status 125")
}

// slowBox takes longer to start than a program may run.
type slowBox struct{ box }

func (b slowBox) Run(ctx context.Context, req sandbox.Request, talk sandbox.Talk) (sandbox.Response, error) {
	req.Command, req.Args = "sleep", []string{"60"}
	return b.box.Run(ctx, req, talk)
}

// That is the sandbox's fault, and not the program's.
func TestProgram_SandboxIsSlowToStart(t *testing.T) {
	_, _, err := runProgram(t, Config{Sandbox: slowBox{newBox()}, Timeout: 50 * time.Millisecond}, "print(1)")
	require.ErrorContains(t, err, "sandbox box did not start the program")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestProgram_NeedsAConversation(t *testing.T) {
	c, err := New(Config{Sandbox: newBox(), Tools: []string{"echo"}})
	require.NoError(t, err)
	e := &executor{c}
	_, _, err = e.ExecuteCall(t.Context(), c.tool, tools.ToolCall{Args: json.RawMessage(`{"code":""}`)})
	require.ErrorIs(t, err, errNeedsCall)
	_, err = e.Execute(t.Context(), c.tool, nil)
	require.ErrorIs(t, err, errNeedsCall)
}

// oneWay is a sandbox without sandbox.Interactive.
type oneWay struct{ sandbox.Sandbox }

func (oneWay) Name() string { return "one-way" }

func TestNew_Refuses(t *testing.T) {
	ok := []string{"echo"}
	for want, cfg := range map[string]Config{
		"a sandbox is required":                      {Tools: ok},
		`"direct" runs commands on this host`:        {Tools: ok, Sandbox: direct.New("")},
		"does not implement sandbox.Interactive":     {Tools: ok, Sandbox: oneWay{}},
		"name the tools a program may call":          {Sandbox: newBox()},
		`"memory__recall" cannot be called`:          {Sandbox: newBox(), Tools: []string{"echo", "memory__recall"}},
		`"program__run" cannot be called`:            {Sandbox: newBox(), Tools: []string{"program__run"}},
		`"*" cannot be called`:                       {Sandbox: newBox(), Tools: []string{"*"}},
		`"" cannot be called`:                        {Sandbox: newBox(), Tools: []string{""}},
		"the timeout and the number of calls cannot": {Sandbox: newBox(), Tools: ok, Timeout: -1},
		"number of calls cannot be negative":         {Sandbox: newBox(), Tools: ok, MaxCalls: -1},
	} {
		_, err := New(cfg)
		require.ErrorContains(t, err, want)
	}
}

func TestCapability_Offer(t *testing.T) {
	c, err := New(Config{Sandbox: newBox(), Tools: []string{"echo", "mcp__crm__*"}, Timeout: time.Second})
	require.NoError(t, err)
	capabilitytest.Contract(t, c, []capability.SessionView{{}}, []capability.StepView{{StepTools: []string{ToolName}}})

	offered := c.Offer(capability.SessionView{})
	require.Len(t, offered, 1)
	assert.Contains(t, offered[0].Description, "It can call: echo, mcp__crm__*.")
	assert.Equal(t, 31_000, offered[0].TimeoutMs, "the program's second, and time to stop it")
	assert.Empty(t, c.OfferInStep(capability.StepView{StepTools: []string{"echo"}}))
	assert.True(t, tools.IsImplicitTool(ToolName), "offered whatever the prompt's tools are")
	assert.True(t, tools.IsSystemTool(ToolName))
	assert.False(t, tools.IsSystemTool("program__enroll"), "an application's own")
}
