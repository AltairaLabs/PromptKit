// Package main runs a team (RFC 0022) whose members work on many processes.
//
// A lead gives each of its counters a shop to count. The members run on worker processes, which
// share a Redis and the pack and nothing else. The step that is the team holds no process while
// they work. To show what that is worth, the example kills a worker every so often, and has
// another one shut down in good order. No shop is missed and none is counted into the result
// twice.
//
// Run with:
//
//	go run .                                      # 12 shops on 3 workers
//	go run . -shops 300 -workers 8 -kill 2s       # a large team
//
//	go run . -shops 20 -model claude-haiku-5-5    # a real model, for some cents
//
// Without -model the model is scripted, and costs nothing. Redis runs in this process, unless -redis names one.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// config is what the flags say. Each worker process is started with the same ones.
type config struct {
	Shops   int
	Workers int           // processes
	AtOnce  int           // members in each
	Takes   time.Duration // a call of the model
	Kill    time.Duration // between two workers that are killed, 0 for never
	Kills   int           // after which it stops that, 0 for no limit
	Redis   string        // its address
	Worker  bool          // this process is one
	Model   string        // a real one, or empty for the script
	MaxCost float64       // USD, for the whole team
}

func flags(args []string) (*config, error) {
	c := &config{}
	set := flag.NewFlagSet("team-workers", flag.ContinueOnError)
	set.IntVar(&c.Shops, "shops", 12, "how many shops to count, with a member for each")
	set.IntVar(&c.Workers, "workers", 3, "worker processes")
	set.IntVar(&c.AtOnce, "at-once", 4, "members that run at once in each worker")
	set.DurationVar(&c.Takes, "takes", 150*time.Millisecond, "time that a call of the scripted model takes")
	set.DurationVar(&c.Kill, "kill", 300*time.Millisecond, "kill a worker this often, 0 for never")
	set.StringVar(&c.Redis, "redis", "", "address of a Redis; empty runs one in this process")
	set.StringVar(&c.Model, "model", "", "a real model; its API key comes from the environment. Empty is the script")
	set.Float64Var(&c.MaxCost, "max-cost", 0.25, "USD that the whole team may cost")
	set.BoolVar(&c.Worker, "worker", false, "run as a worker (the example starts these itself)")
	return c, set.Parse(args)
}

func (c *config) args() []string {
	return []string{"-worker", "-redis", c.Redis, "-shops", fmt.Sprint(c.Shops),
		"-at-once", fmt.Sprint(c.AtOnce), "-takes", c.Takes.String(),
		"-model", c.Model, "-max-cost", fmt.Sprint(c.MaxCost)}
}

func main() {
	logger.SetLevel(slog.LevelError) // the example says what happens itself
	c, err := flags(os.Args[1:])
	if err == nil && c.Worker {
		err = work(context.Background(), c)
	} else if err == nil {
		_, err = stocktake(context.Background(), os.Stdout, c)
	}
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// open opens the composition as every process does.
func (c *config) open() (*sdk.Conversation, store, team.Board, error) {
	s := store{redis.NewClient(&redis.Options{Addr: c.Redis})}
	board := team.NewBoard(s)
	model := sdk.WithProvider(newScripted(c.Shops, c.Takes))
	if c.Model != "" {
		model = sdk.WithModel(c.Model)
	}
	conv, err := sdk.OpenComposition("stocktake.pack.json", "stocktake", model,
		sdk.WithLimits(limits.Limits{TeamMembers: c.Shops + 1}),
		sdk.WithToolPolicy(&pipeline.ToolPolicy{MaxCostUSD: c.MaxCost}), // for the whole team
		sdk.WithTeam(board, sdk.WithTeamConversations(conversations{s}),
			sdk.WithTeamHost(queue{s}), sdk.WithTeamLedger(ledger{s})))
	if err != nil {
		return nil, s, nil, err
	}
	conv.OnTool("count_stock", func(args map[string]any) (any, error) {
		shop, _ := args["shop"].(float64)
		return map[string]int{"stock": stockOf(int(shop))}, s.db.Incr(context.Background(), countsKey).Err()
	})
	return conv, s, board, nil
}

// countsKey is how often count_stock ran, in the latest run.
const countsKey = "stocktake:counts"

func stockOf(shop int) int { return 100 + shop }

// work is a worker process, until it is asked to stop.
func work(ctx context.Context, c *config) error {
	conv, s, board, err := c.open()
	if err != nil {
		return err
	}
	defer conv.Close()
	asked, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	(&worker{conv: conv, queue: queue{s}, board: board}).run(ctx, c.AtOnce, asked.Done())
	return nil
}

// result is what a run came to.
type result struct {
	Shops   int           // in the output
	Facts   int           // on the board: one for each shop
	Counts  int           // of count_stock: one that was cut off is made again
	Killed  int           // workers
	Entries int           // in the team's journal
	Cost    float64       // USD
	Took    time.Duration // from the first worker to the end of the team
}

// stocktake has the team run, and sees to its workers.
func stocktake(ctx context.Context, out io.Writer, c *config) (*result, error) {
	if c.Redis == "" {
		server, err := miniredis.Run()
		if err != nil {
			return nil, err
		}
		defer server.Close()
		c.Redis = server.Addr()
		go func() { // its keys run out only as it is told that time passes
			for tick := time.Tick(leaseFor / 10); ctx.Err() == nil; <-tick {
				server.FastForward(leaseFor / 10)
			}
		}()
	}
	conv, s, board, err := c.open()
	if err != nil {
		return nil, err
	}
	defer conv.Close()
	input, _ := json.Marshal(map[string]int{"shops": c.Shops}) // of a number
	resp, err := conv.Send(ctx, string(input))
	if err != nil {
		return nil, err
	}
	if len(resp.PendingSteps()) != 1 {
		return nil, errors.New("the team does not wait")
	}
	id := resp.PendingSteps()[0].Key
	if err := s.db.Del(ctx, countsKey).Err(); err != nil { // of a run before
		return nil, err
	}
	fmt.Fprintf(out, "The team waits for its workers. %d of them start.\n", c.Workers)

	res := &result{}
	start := time.Now()
	if err := c.supervise(ctx, out, s, board, id, res); err != nil {
		return nil, err
	}
	res.Took = time.Since(start).Round(time.Millisecond)
	if resp, err = conv.Resume(ctx); err != nil {
		return nil, err
	}
	return res, res.read(ctx, out, resp, s, board, id)
}

// supervise keeps the workers going until the team has ended.
func (c *config) supervise(ctx context.Context, out io.Writer, s store, board team.Board, id string, res *result) error {
	workers := make([]*exec.Cmd, c.Workers)
	defer func() {
		for _, w := range workers {
			if w != nil {
				_ = w.Process.Kill()
				_ = w.Wait()
			}
		}
	}()
	for i := range workers {
		var err error
		if workers[i], err = c.startWorker(ctx); err != nil {
			return err
		}
	}
	looks, kills := time.NewTicker(leaseFor/4), make(<-chan time.Time)
	defer looks.Stop()
	if c.Kill > 0 {
		kills = time.Tick(c.Kill)
	}
	for turn := 0; ; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-looks.C:
			end, err := queue{s}.see(ctx, board, id)
			if err != nil || end != nil {
				return err
			}
		case <-kills:
			if c.Kills > 0 && turn == c.Kills {
				kills = nil
				continue
			}
			w := &workers[turn%c.Workers]
			if turn++; turn%2 == 1 {
				fmt.Fprintf(out, "Worker %d is killed. Its members are due again once their leases run out.\n", (*w).Process.Pid)
				_ = (*w).Process.Kill()
				res.Killed++
			} else {
				fmt.Fprintf(out, "Worker %d is asked to stop. It hands its members back.\n", (*w).Process.Pid)
				_ = (*w).Process.Signal(syscall.SIGTERM)
			}
			_ = (*w).Wait()
			*w = nil
			var err error
			if *w, err = c.startWorker(ctx); err != nil {
				return err
			}
		}
	}
}

// startWorker starts this program once more, as a worker.
func (c *config) startWorker(ctx context.Context) (*exec.Cmd, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, self, c.args()...)
	cmd.Env = append(os.Environ(), "TEAM_WORKERS_CHILD=1")
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

// standing is how many facts there are but for those that were withdrawn: a model corrects itself.
// Each counter has one shop, so one with two facts that stand has gone wrong.
func standing(posts []team.Post) (int, error) {
	by := map[string]bool{}
	for i := range posts {
		who := posts[i].Author.ID
		switch {
		case posts[i].Withdrawn:
			continue
		case by[who]:
			return 0, fmt.Errorf("%s has two facts on the board", who)
		}
		by[who] = true
	}
	return len(by), nil
}

// read completes the result with what the run and the board have.
func (r *result) read(ctx context.Context, out io.Writer, resp *sdk.Response, s store, board team.Board, id string) error {
	var output struct{ Shops int }
	if err := json.Unmarshal(resp.CompositionOutput(), &output); err != nil {
		return err
	}
	posts, err := board.Read(ctx, id, team.Reader{Host: true}, &team.Query{Types: []team.PostType{team.Fact}})
	if err != nil {
		return err
	}
	facts, err := standing(posts)
	if err != nil {
		return err
	}
	entries, err := s.Load(ctx, id, 0)
	if err != nil {
		return err
	}
	r.Shops, r.Facts, r.Entries, r.Cost = output.Shops, facts, len(entries), resp.Cost()
	if r.Counts, err = s.db.Get(ctx, countsKey).Int(); err != nil {
		return err
	}
	fmt.Fprintf(out, "\n%d shops were counted in %s, with %d facts on the board.\n", r.Shops, r.Took, r.Facts)
	fmt.Fprintf(out, "%d workers were killed. count_stock ran %d times.\n", r.Killed, r.Counts)
	fmt.Fprintf(out, "The team's journal has %d entries, %.0f a second. The run cost $%.4f.\n",
		r.Entries, float64(r.Entries)/r.Took.Seconds(), r.Cost)
	return nil
}
