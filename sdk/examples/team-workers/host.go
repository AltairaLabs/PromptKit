package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
)

const (
	queueKey = "stocktake:jobs"
	stopKey  = "stocktake:stop"
	leaseFor = time.Second
	// listedFor is how long a job may be on the list before it is taken for lost.
	listedFor = 10 * leaseFor
)

// queue implements teamhost.Host with a Redis list, which every worker takes jobs from.
type queue struct{ store }

// queued is a job on the list. The team itself is stored once, by its ID.
type queued struct {
	Team   string   `json:"team"`
	Member team.Due `json:"member"`
}

// Start implements teamhost.Host. The team that was stored first stays.
func (q queue) Start(ctx context.Context, t *teamhost.Team, due []team.Due) error {
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if err := q.db.SetNX(ctx, prefixed("team", t.Request.Key), raw, 0).Err(); err != nil {
		return err
	}
	return q.Wake(ctx, t.Request.Key, due)
}

// Wake implements teamhost.Host.
func (q queue) Wake(ctx context.Context, id string, due []team.Due) error {
	jobs := make([]any, 0, len(due))
	for _, d := range due {
		if d.Member == "" {
			continue // it says that the run can go on, which the process that has it sees itself
		}
		raw, err := json.Marshal(queued{Team: id, Member: d})
		if err != nil {
			return err
		}
		jobs = append(jobs, raw)
	}
	if len(jobs) == 0 {
		return nil
	}
	if err := q.db.RPush(ctx, queueKey, jobs...).Err(); err != nil {
		return err
	}
	for _, d := range due {
		if err := q.db.Set(ctx, onList(id, d), 1, listedFor).Err(); err != nil {
			return err
		}
	}
	return nil
}

// onList is the key that says that a job is on the list. It runs out, so that a job that was lost
// is put there again. One that is there twice does no harm.
func onList(id string, d team.Due) string {
	return prefixed("listed", id+"/"+d.Member+"#"+strconv.Itoa(d.Number))
}

// Stop implements teamhost.Host: every worker listens, and the one that runs a member cancels it.
func (q queue) Stop(ctx context.Context, id string, members []team.Member) error {
	for _, m := range members {
		if err := q.db.Publish(ctx, stopKey, lease(id, m.ID, m.Number)).Err(); err != nil {
			return err
		}
	}
	return nil
}

// Ended implements teamhost.Host. The process that has the run looks at the board itself.
func (queue) Ended(context.Context, string) error { return nil }

// take waits for a job. It returns nil when there is none for a while.
func (q queue) take(ctx context.Context) (*teamhost.Job, error) {
	got, err := q.db.BLPop(ctx, leaseFor, queueKey).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var j queued
	if err := json.Unmarshal([]byte(got[1]), &j); err != nil {
		return nil, err
	}
	_ = q.db.Del(ctx, onList(j.Team, j.Member)).Err() // or it runs out
	raw, err := q.db.Get(ctx, prefixed("team", j.Team)).Bytes()
	if err != nil {
		return nil, err
	}
	job := &teamhost.Job{Team: &teamhost.Team{}, Member: j.Member}
	return job, json.Unmarshal(raw, job.Team)
}

// lease is the key that exists for as long as the process lives that runs a start of a member.
func lease(id, member string, number int) string {
	return prefixed("lease", id+"/"+member+"#"+strconv.Itoa(number))
}

// A lease is its holder's: it is renewed and given up only with the holder's own token.
var (
	renewIf = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('PEXPIRE', KEYS[1], ARGV[2])`)
	giveUpIf = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1])`)
)

// see finds the members whose process is gone, and those that are due and have no job on the
// list: a signal can be lost, and a job with the worker that took it. It returns how the team ended, or nil.
func (q queue) see(ctx context.Context, board team.Board, id string) (*team.End, error) {
	if end, err := board.Ended(ctx, id); end != nil || err != nil {
		return end, err
	}
	members, err := board.Members(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		if m.Status != team.MemberRunning {
			continue
		}
		alive, err := q.db.Exists(ctx, lease(id, m.ID, m.Number)).Result()
		if err != nil {
			return nil, err
		}
		if alive == 0 {
			if err := q.gone(ctx, board, id, m); err != nil {
				return nil, err
			}
		}
	}
	due, err := board.Due(ctx, id)
	if err != nil {
		return nil, err
	}
	var lost []team.Due
	for _, d := range due {
		listed, err := q.db.Exists(ctx, onList(id, d), lease(id, d.Member, d.Number+1)).Result()
		if err != nil {
			return nil, err
		}
		if listed == 0 {
			lost = append(lost, d)
		}
	}
	return nil, q.Wake(ctx, id, lost)
}

// gone tells the board that a start of a member runs no more, and puts the member on the list.
func (q queue) gone(ctx context.Context, board team.Board, id string, m team.Member) error {
	res, err := board.Apply(ctx, id, &team.Command{
		ID: fmt.Sprintf("gone-%s-%d", m.ID, m.Number), Kind: team.DoGone, Member: m.ID, Number: m.Number,
		Reason: "its process is gone",
	})
	if errors.Is(err, team.ErrEnded) {
		return nil
	}
	if err != nil {
		return err
	}
	return q.Wake(ctx, id, res.Wake)
}
