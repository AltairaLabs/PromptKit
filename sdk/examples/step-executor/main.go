// Package main shows how to run the steps of a composition your own way.
//
// PromptKit runs a composition's steps in its own process unless the host gives it a
// step executor (sdk.WithStepExecutor). The one in executor.go sends some steps to
// worker processes, runs the rest in place, and journals every outcome, so that a run
// survives the end of any process (durable: true, RFC 0019).
//
// Run with:
//
//	go run . demo          # kills its own processes at bad moments, and recovers
//	go run . -mock demo    # the same without an API key
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

const (
	packPath     = "release.pack.json"
	reviewer     = "reviewer" // the prompt whose steps go to the workers
	pollInterval = 100 * time.Millisecond
	fileMode     = 0o600
)

const usage = `usage: step-executor [flags] <command>

  demo                    run it all, killing processes along the way
  worker <name>           do the steps handed to the workers, until stopped
  run <id>                start a release, or go on with it
  approve <id> <person>   approve a release that waits for it, and go on with it

flags:
`

func main() {
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
	}
	dir := flag.String("dir", "state", "directory that everything is kept in")
	input := flag.String("input", "release.json", "the release to run")
	model := flag.String("model", "", "model to use; its API key comes from the environment")
	useMock := flag.Bool("mock", false, "answer with canned text instead of a model")
	pause := flag.Duration("pause", 0, "extra time to take over a review or a deployment")
	flag.Parse()
	logger.SetLevel(slog.LevelWarn) // the example says what it does itself

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var options []sdk.Option
	if *model != "" {
		options = append(options, sdk.WithModel(*model))
	}
	if *useMock {
		options = append(options, sdk.WithProvider(mock.NewProviderWithRepository(
			"mock", "mock", false, mock.NewInMemoryMockRepository("Low risk."))))
	}
	journal := &Journal{dir: filepath.Join(*dir, "journal")}
	host := &Host{Dir: *dir, PackPath: packPath, Journal: journal, Options: options, Pause: *pause}

	var err error
	switch args := flag.Args(); {
	case len(args) == 1 && args[0] == "demo":
		err = demo(ctx, *model, *useMock)
	case len(args) == 2 && args[0] == "worker":
		var pack *sdk.PackTemplate
		if pack, err = sdk.LoadTemplate(packPath); err == nil {
			w := &Worker{Name: args[1], Journal: journal, Pack: pack, Options: options, Pause: *pause}
			err = w.Run(ctx)
		}
	case len(args) == 2 && args[0] == "run":
		var release []byte
		if release, err = os.ReadFile(*input); err == nil {
			err = host.Run(ctx, args[1], string(release))
		}
	case len(args) == 3 && args[0] == "approve":
		err = host.Approve(ctx, args[1], args[2])
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// sleep waits for d, or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
