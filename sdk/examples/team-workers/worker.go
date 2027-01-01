package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// worker runs members, several at once. It is a process of its own: it shares nothing with the
// others but Redis and the pack.
type worker struct {
	conv  *sdk.Conversation
	queue queue
	board team.Board

	mu      sync.Mutex
	running map[string]context.CancelFunc // by lease
}

// run takes jobs, as many as atOnce at a time, until stopping is closed. The members that run
// then finish the round they are in, and are due again.
func (w *worker) run(ctx context.Context, atOnce int, stopping <-chan struct{}) {
	w.running = map[string]context.CancelFunc{}
	stops := w.queue.db.Subscribe(ctx, stopKey)
	defer stops.Close()
	go func() {
		for msg := range stops.Channel() {
			w.mu.Lock()
			if cancel := w.running[msg.Payload]; cancel != nil {
				cancel()
			}
			w.mu.Unlock()
		}
	}()
	var members sync.WaitGroup
	for range atOnce {
		members.Go(func() {
			for ctx.Err() == nil {
				select {
				case <-stopping:
					return
				default:
				}
				job, err := w.queue.take(ctx)
				if err != nil {
					time.Sleep(leaseFor / 10) // Redis is away
					continue
				}
				if job != nil {
					job.HandBack = stopping
					w.do(ctx, job)
				}
			}
		})
	}
	members.Wait()
}

// do runs one job, and holds its lease while it runs.
func (w *worker) do(ctx context.Context, job *teamhost.Job) {
	id, m := job.Team.Request.Key, team.Member{ID: job.Member.Member, Number: job.Member.Number + 1}
	key := lease(id, m.ID, m.Number)
	token := types.NewMessageID()
	if first, err := w.queue.db.SetNX(ctx, key, token, leaseFor).Result(); err != nil || !first {
		return // the job came twice, or the host finds later that the member is still due
	}
	_, err := w.runLeased(ctx, job, key, token)
	ctx = context.WithoutCancel(ctx)
	// Before anything puts the member on the list again: the next one needs the lease.
	_ = giveUpIf.Run(ctx, w.queue.db, []string{key}, token).Err() // or it runs out
	switch {
	case err == nil:
	case errors.Is(err, teamhost.ErrHandedBack), errors.Is(err, teamhost.ErrPackChanged),
		errors.Is(err, teamhost.ErrOtherComposition): // it did not begin: another worker takes it
		_ = w.queue.Wake(ctx, id, []team.Due{job.Member}) // or the host finds it
	default:
		_ = w.queue.gone(ctx, w.board, id, m) // or the host finds it
	}
}

// runLeased runs a job until it is done, or the lease is lost: the member may run elsewhere then.
func (w *worker) runLeased(ctx context.Context, job *teamhost.Job, key, token string) (*stage.TeamMemberResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w.mu.Lock()
	w.running[key] = cancel
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.running, key)
		w.mu.Unlock()
	}()
	go func() {
		renewals := time.NewTicker(leaseFor / 4)
		defer renewals.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-renewals.C:
				held, err := renewIf.Run(ctx, w.queue.db, []string{key}, token, leaseFor.Milliseconds()).Int()
				if err == nil && held == 0 {
					cancel()
				}
			}
		}
	}()
	return w.conv.RunTeamMember(ctx, job)
}
