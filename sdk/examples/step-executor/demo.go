package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// demoPause is long enough for the demo to kill a process in the middle of a step.
const demoPause = "2s"

// demo plays an operator whose processes are killed at bad moments. Each command is a
// process of its own, killed with no chance to clean up.
func demo(ctx context.Context, model string, useMock bool) error {
	dir, err := os.MkdirTemp("", "step-executor-")
	if err != nil {
		return err
	}
	d := &demoRun{ctx: ctx, dir: dir, flags: []string{"-dir", dir, "-model", model, fmt.Sprintf("-mock=%v", useMock)}}
	fmt.Println("Everything is kept in", dir)

	say("A worker and the host are killed while the worker reviews a change")
	worker, host := d.start("-pause", demoPause, "worker", "w1"), d.start("run", "release-1")
	d.until("the worker has a step", func() bool { return d.exists("journal/attempts/*/claim.json") })
	d.kill("the worker", worker)
	d.kill("the host", host)

	say("Both start again: that review gets a second attempt, and the rest carries on")
	worker = d.start("worker", "w1")
	d.finish("run", "release-1")

	say("No host is running while it waits. An approval comes in, and it is deployed")
	d.finish("approve", "release-1", "sam")

	say("A second release: the host is killed while it deploys")
	d.finish("run", "release-2")
	host = d.start("-pause", demoPause, "approve", "release-2", "kim")
	d.until("it deploys", func() bool { return d.deployments() == 2 })
	d.kill("the host", host)

	say("The deployment may have worked or not, and must not be repeated: the run fails")
	d.mustFail("run", "release-2")
	d.kill("the worker", worker)

	say("Each version was deployed once (deployments.log)")
	log, err := os.ReadFile(filepath.Join(dir, "deployments.log"))
	fmt.Print(string(log))
	return errors.Join(d.err, err)
}

func say(what string) { fmt.Printf("\n== %s\n", what) }

// demoRun starts the demo's processes. After the first error it does nothing more.
type demoRun struct {
	ctx   context.Context
	dir   string
	flags []string
	err   error
}

func (d *demoRun) start(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(d.ctx, os.Args[0], append(append([]string{}, d.flags...), args...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if d.err == nil {
		d.err = cmd.Start()
	}
	return cmd
}

func (d *demoRun) finish(args ...string) {
	if cmd := d.start(args...); d.err == nil {
		d.err = cmd.Wait()
	}
}

func (d *demoRun) mustFail(args ...string) {
	if cmd := d.start(args...); d.err == nil && cmd.Wait() == nil {
		d.err = fmt.Errorf("%v succeeded", args)
	}
}

// kill ends a process at once (SIGKILL).
func (d *demoRun) kill(what string, cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	d.err = errors.Join(d.err, cmd.Process.Kill())
	_ = cmd.Wait() // it reports the kill
	fmt.Println("killed:", what)
}

func (d *demoRun) until(what string, done func() bool) {
	const patience = time.Minute
	for deadline := time.Now().Add(patience); d.err == nil && !done(); sleep(d.ctx, pollInterval) {
		if d.ctx.Err() != nil || time.Now().After(deadline) {
			d.err = fmt.Errorf("gave up waiting until %s", what)
		}
	}
}

func (d *demoRun) exists(pattern string) bool {
	found, _ := filepath.Glob(filepath.Join(d.dir, filepath.FromSlash(pattern)))
	return len(found) > 0
}

func (d *demoRun) deployments() int {
	log, _ := os.ReadFile(filepath.Join(d.dir, "deployments.log"))
	return bytes.Count(log, []byte("\n"))
}
