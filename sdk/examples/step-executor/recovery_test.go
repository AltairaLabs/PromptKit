package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
)

// Environment of the test binary when it plays the program.
const (
	asProgram = "STEP_EXECUTOR_PROGRAM"
	dieAfter  = "STEP_EXECUTOR_DIE_AFTER" // the journal write to die after
)

// TestMain runs the program itself in the processes the tests start.
func TestMain(m *testing.M) {
	if os.Getenv(asProgram) == "" {
		os.Exit(m.Run())
	}
	if last, _ := strconv.Atoi(os.Getenv(dieAfter)); last > 0 {
		var writes atomic.Int64
		afterWrite = func() {
			if writes.Add(1) == int64(last) {
				self, _ := os.FindProcess(os.Getpid())
				_ = self.Kill()
				select {}
			}
		}
	}
	main()
}

// program runs the example's commands in one state directory.
type program struct {
	t   *testing.T
	dir string
}

func (p program) command(env string, args ...string) (*exec.Cmd, *bytes.Buffer) {
	var out bytes.Buffer
	cmd := exec.Command(os.Args[0], append([]string{"-mock", "-dir", p.dir}, args...)...)
	cmd.Env = append(os.Environ(), asProgram+"=1", env)
	cmd.Stdout, cmd.Stderr = &out, &out
	return cmd, &out
}

func (p program) run(args ...string) (string, error) {
	cmd, out := p.command("", args...)
	err := cmd.Run()
	return out.String(), err
}

// worker starts a worker, and returns what kills it.
func (p program) worker(args ...string) (kill func()) {
	cmd, _ := p.command("", append(args, "worker", "w1")...)
	require.NoError(p.t, cmd.Start())
	kill = func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	p.t.Cleanup(kill)
	return kill
}

func (p program) journal() *Journal { return &Journal{dir: filepath.Join(p.dir, "journal")} }

func (p program) status(key string) string {
	result, err := p.journal().Result(key)
	require.NoError(p.t, err)
	if result == nil {
		return ""
	}
	return string(result.Status)
}

func (p program) deployments() []string {
	log, _ := os.ReadFile(filepath.Join(p.dir, "deployments.log"))
	return strings.FieldsFunc(string(log), func(r rune) bool { return r == '\n' })
}

// The demo ends as it says, whatever it kills on the way.
func TestDemo(t *testing.T) {
	out, err := program{t, t.TempDir()}.run("demo")
	require.NoError(t, err, out)
	assert.Contains(t, out, "host: release-1 has ended: deployed 2.4.0, approved by sam")
	assert.Contains(t, out, `step "deploy": step attempt was interrupted`)
	assert.True(t, strings.HasSuffix(out, "release-1/deploy#1 2.4.0\nrelease-2/deploy#1 2.4.0\n"), out)
}

// A review whose worker is killed is done again as a second attempt, and the others
// once.
func TestWorkerKilled(t *testing.T) {
	p := program{t, t.TempDir()}
	kill := p.worker("-pause", "1m")
	host, _ := p.command("", "run", "r")
	require.NoError(t, host.Start())
	var taken string
	require.Eventually(t, func() bool {
		open, err := p.journal().OnWorkers()
		require.NoError(t, err)
		for key, worker := range open {
			if worker == "w1" {
				taken = key
			}
		}
		return taken != ""
	}, 30*time.Second, 5*time.Millisecond)
	kill()
	p.worker()
	require.NoError(t, host.Wait(), "the host carries on")

	assert.Equal(t, "interrupted", p.status(taken))
	for _, service := range []string{"checkout", "search", "billing"} {
		first, second := "r/reviews["+service+"]#1", "r/reviews["+service+"]#2"
		if first == taken {
			assert.Equal(t, "complete", p.status(second), service)
			continue
		}
		assert.Equal(t, "complete", p.status(first), service)
		assert.Empty(t, p.status(second), service)
	}
}

// A host that dies after any write to its journal is started again with the same
// command. The run ends as an undisturbed one does and deploys once, or fails for a
// deployment that was cut off, and never deploys twice.
func TestHostKilledAtEveryWrite(t *testing.T) {
	outcomes := map[string]int{}
	for n := 1; ; n++ {
		p := program{t, t.TempDir()}
		p.worker()
		dying := dieAfter + "=" + strconv.Itoa(n)
		died := 0
		for _, args := range [][]string{{"run", "r"}, {"approve", "r", "sam"}} {
			cmd, out := p.command(dying, args...)
			if err := cmd.Run(); err == nil {
				continue
			}
			require.Equal(t, -1, cmd.ProcessState.ExitCode(), "killed, not failed: %s", out)
			died++
			if again, err := p.run("run", "r"); err != nil {
				require.Contains(t, again, `step "deploy": step attempt was interrupted`, "write %d", n)
				outcomes["cut off"]++
			}
		}
		if died == 0 {
			break // the runs write less than n times
		}
		switch p.status("r/deploy#1") {
		case "complete":
			assert.Equal(t, []string{"r/deploy#1 2.4.0"}, p.deployments(), "write %d", n)
			outcomes["deployed"]++
		case "interrupted":
			assert.LessOrEqual(t, len(p.deployments()), 1, "write %d", n)
		default:
			t.Errorf("write %d: the run did not end", n)
		}
		assert.Empty(t, p.status("r/deploy#2"), "write %d", n)
	}
	assert.Equal(t, 1, outcomes["cut off"], "only a death during the deployment fails the run")
	assert.GreaterOrEqual(t, outcomes["deployed"], 5)
}

// Nobody approves in time: the next run command escalates, and an approval after that
// is refused.
func TestApprovalTooLate(t *testing.T) {
	p := program{t, t.TempDir()}
	p.worker()
	// The clock started four days ago, and the step has three.
	_, err := p.journal().Clock("r", "approval", time.Now().Add(-4*24*time.Hour))
	require.NoError(t, err)

	out, err := p.run("run", "r")
	require.NoError(t, err, out)
	if !strings.Contains(out, "has ended") { // it paused at the deadline
		out, err = p.run("run", "r")
		require.NoError(t, err, out)
	}
	assert.Contains(t, out, "host: r has ended: Nobody approved 2.4.0 in time")
	again, err := p.run("run", "r")
	require.NoError(t, err, again)
	assert.Equal(t, "host: r has ended: Nobody approved 2.4.0 in time\n", again, "a run that has ended stays as it is")
	out, err = p.run("approve", "r", "sam")
	require.Error(t, err, out)
	assert.Empty(t, p.deployments())
}

// Two workers never get the same attempt, and an attempt ends once.
func TestJournal_FirstWins(t *testing.T) {
	j := &Journal{dir: t.TempDir()}
	const key = "r/reviews[a/b]#1"
	wins := make(chan string, 8)
	for i := range cap(wins) {
		go func() {
			name := fmt.Sprintf("w%d", i)
			won, err := j.Claim(key, name)
			if err != nil || !won {
				name = ""
			}
			wins <- name
		}()
	}
	var winners []string
	for range cap(wins) {
		if name := <-wins; name != "" {
			winners = append(winners, name)
		}
	}
	assert.Len(t, winners, 1)

	first := &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"one"`)}
	_, err := j.Record(key, first)
	require.NoError(t, err)
	kept, err := j.Record(key, &steps.Result{Status: steps.StatusInterrupted})
	require.NoError(t, err)
	assert.Equal(t, steps.StatusComplete, kept.Status)
	assert.JSONEq(t, `"one"`, string(kept.Output))
}

// After a step's deadline nothing is started. What ended before it still counts.
func TestExecutor_AfterTheDeadline(t *testing.T) {
	e := &Executor{Journal: &Journal{dir: t.TempDir()}, OnWorker: func(*steps.Request) bool { return false }}
	req := &steps.Request{Key: "r/build#1", Step: &composition.Step{ID: "build", Kind: "tool"},
		Deadline: time.Now().Add(-time.Second)}
	started := 0
	work := func(context.Context) (*steps.Result, error) {
		started++
		return &steps.Result{Status: steps.StatusComplete}, nil
	}
	got, err := e.ExecuteStep(t.Context(), req, work)
	require.NoError(t, err)
	assert.Equal(t, steps.StatusPending, got.Status)
	assert.Zero(t, started)

	_, err = e.Journal.Record(req.Key, &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"built"`)})
	require.NoError(t, err)
	got, err = e.ExecuteStep(t.Context(), req, work)
	require.NoError(t, err)
	assert.Equal(t, steps.StatusComplete, got.Status)
	assert.JSONEq(t, `"built"`, string(got.Output))
	assert.Zero(t, started)
}

// A command repeated after the run has ended says the same, and does nothing.
func TestRepeatedAfterTheEnd(t *testing.T) {
	p := program{t, t.TempDir()}
	p.worker()
	out, err := p.run("run", "r")
	require.NoError(t, err, out)
	for _, args := range [][]string{{"approve", "r", "sam"}, {"approve", "r", "sam"}, {"run", "r"}} {
		out, err := p.run(args...)
		require.NoError(t, err, out)
		assert.Contains(t, out, "host: r has ended: deployed 2.4.0, approved by sam", args)
	}
	assert.Equal(t, []string{"r/deploy#1 2.4.0"}, p.deployments())
}

// The reviews of one release are not used for another.
func TestAnotherInputNeedsAnotherRun(t *testing.T) {
	p := program{t, t.TempDir()}
	p.worker()
	out, err := p.run("run", "r")
	require.NoError(t, err, out)
	other := filepath.Join(p.dir, "other.json")
	require.NoError(t, os.WriteFile(other, []byte(`{"version": "2.5.0", "changes": []}`), 0o600))

	out, err = p.run("-input", other, "run", "r")
	require.Error(t, err)
	assert.Equal(t, "error: r was started with another input: give this one an ID of its own\n", out)
	out, err = p.run("-input", other, "run", "r2")
	require.NoError(t, err, out)
}

// A worker with no model takes no work: a failure it recorded would stay.
func TestWorkerWithoutAModel(t *testing.T) {
	for _, key := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		t.Setenv(key, "")
	}
	p := program{t, t.TempDir()}
	const key = "r/reviews[a]#1"
	_, err := p.journal().Begin(&Attempt{OnWorker: true, Request: &steps.Request{
		Key: key, Input: json.RawMessage(`"a"`), Step: &composition.Step{Kind: "prompt", PromptTask: reviewer}}})
	require.NoError(t, err)
	cmd, out := p.command("", "-mock=false", "worker", "w1")
	require.Error(t, cmd.Run())
	assert.Contains(t, out.String(), "error: ")
	open, err := p.journal().OnWorkers()
	require.NoError(t, err)
	assert.Equal(t, map[string]string{key: ""}, open)
}

// An attempt begun in the host is not waited for on the workers, though its steps go
// there now.
func TestExecutor_PlacementChanges(t *testing.T) {
	e := &Executor{Journal: &Journal{dir: t.TempDir()}, OnWorker: func(*steps.Request) bool { return false }}
	req := &steps.Request{Key: "r/notes#1", Step: &composition.Step{ID: "notes", Kind: "prompt"}}
	_, err := e.ExecuteStep(t.Context(), req, func(context.Context) (*steps.Result, error) {
		return nil, context.Canceled // the host stops
	})
	require.ErrorIs(t, err, context.Canceled)

	e.OnWorker = func(*steps.Request) bool { return true }
	got, err := e.ExecuteStep(t.Context(), req, nil)
	require.NoError(t, err)
	assert.Equal(t, steps.StatusInterrupted, got.Status)
	req.Key = "r/notes#2"
	got, err = e.ExecuteStep(t.Context(), req, nil)
	require.NoError(t, err)
	assert.Equal(t, steps.StatusPending, got.Status)
}

// Every key has a folder of its own that any file system takes.
func TestJournal_Folders(t *testing.T) {
	names := map[string]string{}
	for _, key := range []string{"r/a[API]#1", "r/a[api]#1", "r/a[a/b]#1", "r/a[a_b]#1", "r/a[" + strings.Repeat("\u691c", 300) + "]#1"} {
		name := strings.ToLower(folder(key))
		assert.LessOrEqual(t, len(name), 100)
		assert.Regexp(t, `^[a-z0-9_-]+$`, name)
		assert.Empty(t, names[name], "%s has the folder of another", key)
		names[name] = key
	}
}
