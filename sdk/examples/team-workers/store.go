package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// store keeps in Redis what the processes share: the boards' journals, the members'
// conversations and what it all cost. Package teamtest checks each of them (store_test.go).
type store struct{ db *redis.Client }

// prefixed is the key of something of a team.
func prefixed(what, id string) string { return "stocktake:" + what + ":" + id }

// Load implements team.Journal.
func (s store) Load(ctx context.Context, id string, after int) ([]team.Entry, error) {
	raw, err := s.db.LRange(ctx, prefixed("journal", id), int64(after), -1).Result()
	if err != nil {
		return nil, err
	}
	entries := make([]team.Entry, len(raw))
	for i := range raw {
		if err := json.Unmarshal([]byte(raw[i]), &entries[i]); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// An append is all or nothing, and only if nobody wrote since: the journal's length is the
// position of its last entry.
var appendIf = redis.NewScript(`
if redis.call('LLEN', KEYS[1]) ~= tonumber(ARGV[1]) then return 0 end
for i = 2, #ARGV do redis.call('RPUSH', KEYS[1], ARGV[i]) end
return 1`)

// Append implements team.Journal.
func (s store) Append(ctx context.Context, id string, after int, batch []team.Entry) error {
	args := []any{after}
	for i := range batch {
		raw, err := json.Marshal(&batch[i])
		if err != nil {
			return err
		}
		args = append(args, raw)
	}
	done, err := appendIf.Run(ctx, s.db, []string{prefixed("journal", id)}, args...).Int()
	if err == nil && done == 0 {
		err = team.ErrMoved
	}
	return err
}

// conversations implements teamhost.Conversations.
type conversations struct{ store }

// A start that a later one has replaced gets no answer: the number kept is the latest's.
var (
	loadIf = redis.NewScript(`
if tonumber(redis.call('HGET', KEYS[1], 'number') or 0) > tonumber(ARGV[1]) then return redis.error_reply('STALE') end
redis.call('HSET', KEYS[1], 'number', ARGV[1])
return redis.call('HGET', KEYS[1], 'conversation') or ''`)
	saveIf = redis.NewScript(`
if tonumber(redis.call('HGET', KEYS[1], 'number') or 0) > tonumber(ARGV[1]) then return redis.error_reply('STALE') end
redis.call('HSET', KEYS[1], 'number', ARGV[1], 'conversation', ARGV[2])
return ''`)
)

func stale(err error) error {
	if err != nil && redis.HasErrorPrefix(err, "STALE") {
		return team.ErrStale
	}
	return err
}

// Load implements teamhost.Conversations.
func (c conversations) Load(ctx context.Context, id string, m team.Member) (*teamhost.Conversation, error) {
	raw, err := loadIf.Run(ctx, c.db, []string{prefixed("conversation", id+"/"+m.ID)}, m.Number).Text()
	if err != nil || raw == "" {
		return nil, stale(err)
	}
	var kept teamhost.Conversation
	return &kept, json.Unmarshal([]byte(raw), &kept)
}

// Save implements teamhost.Conversations.
func (c conversations) Save(ctx context.Context, id string, m team.Member, conv *teamhost.Conversation) error {
	raw, err := json.Marshal(conv)
	if err != nil {
		return err
	}
	return stale(saveIf.Run(ctx, c.db, []string{prefixed("conversation", id+"/"+m.ID)}, m.Number, raw).Err())
}

// ledger implements teamhost.Ledger. It keeps the dollars, and not the tokens.
type ledger struct{ store }

const chargeTime = 5 * time.Second

var charge = redis.NewScript(`
local usd = tonumber(ARGV[3])
if usd > 0 and redis.call('SADD', KEYS[1], ARGV[1]) == 1 then
  redis.call('HINCRBYFLOAT', KEYS[2], ARGV[2], usd)
  redis.call('HINCRBYFLOAT', KEYS[2], '', usd)
end
return redis.call('HGET', KEYS[2], '') or '0'`)

// Charge implements teamhost.Ledger. Its ctx does not end with the member, so it has a time
// limit of its own.
func (l ledger) Charge(ctx context.Context, c *teamhost.Charge) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, chargeTime)
	defer cancel()
	usd := 0.0
	if c.Cost != nil {
		usd = c.Cost.TotalCost
	}
	return charge.Run(ctx, l.db, []string{prefixed("charged", c.Run), prefixed("cost", c.Run)}, c.Key, c.Team, usd).Float64()
}

// Total implements teamhost.Ledger.
func (l ledger) Total(ctx context.Context, run, id string) (*types.CostInfo, error) {
	usd, err := l.db.HGet(ctx, prefixed("cost", run), id).Float64()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return &types.CostInfo{TotalCost: usd}, err
}
