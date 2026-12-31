package team

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Board is what the members of a team share: its posts, tasks and members. A host plugs in
// its own, or uses NewBoard. It has to follow the rules of this package, for which it can
// run a State where it stores the team; package teamtest checks that it does.
//
// It is used from many goroutines, and by many instances of a host at once. id names the
// team: one execution of one team step.
type Board interface {
	// Create makes the team, and does nothing when there is one already.
	Create(ctx context.Context, id string, cfg *Config) error
	// Apply does one command, after all those done before it. An error other than those of
	// this package means that the board cannot tell whether it was done: send the command
	// again as it is.
	Apply(ctx context.Context, id string, cmd *Command) (*Result, error)
	// Read returns posts to a member, or with an empty member to the host, which decides
	// who else may see them. A member that is not in the team, or not any more, gets
	// ErrNotMember.
	Read(ctx context.Context, id, member string, q *Query) ([]Post, error)
	// Due is what the host has to see to now, whether or not it was told before.
	Due(ctx context.Context, id string) ([]Due, error)
	// Held are the calls that wait for a decision.
	Held(ctx context.Context, id string) ([]HeldCall, error)
	// Ended is how the team ended, or nil.
	Ended(ctx context.Context, id string) (*End, error)
	// History is all that happened after a position, in order.
	History(ctx context.Context, id string, after int) ([]Entry, error)
}

// ErrMoved is returned by a Journal that has entries the caller does not know of.
var ErrMoved = errors.New("team: the journal has moved on")

// Journal stores the entries of teams, for NewBoard.
type Journal interface {
	// Load returns the entries of a team after a position, in order. There are none for a
	// team that was not created.
	Load(ctx context.Context, id string, after int) ([]Entry, error)
	// Append stores batch, all of it or nothing, if the last entry of the team is the one
	// at after, and returns ErrMoved if it is not.
	Append(ctx context.Context, id string, after int, batch []Entry) error
}

// NewBoard returns a Board that runs the rules in this process and stores its teams in j.
// Boards of several instances can share a journal. Each checks its command again when
// another has written first, which is wasteful with many instances writing to one team at
// once: a host of that size runs a State where it orders the writes.
func NewBoard(j Journal) Board { return &board{journal: j, teams: map[string]*held{}} }

type board struct {
	journal Journal
	mu      sync.Mutex
	teams   map[string]*held
}

// held is what a board remembers of a team, up to an entry it has read.
type held struct {
	mu    sync.Mutex
	state *State // nil when it has to be read again
}

func (b *board) team(id string) *held {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.teams[id]
	if t == nil {
		t = &held{}
		b.teams[id] = t
	}
	return t
}

// current is the team as the journal has it. t is locked.
func (b *board) current(ctx context.Context, id string, t *held) (*State, error) {
	after := 0
	if t.state != nil {
		after = t.state.Position()
	}
	entries, err := b.journal.Load(ctx, id, after)
	if err != nil {
		return nil, fmt.Errorf("team: reading the journal: %w", err)
	}
	if t.state == nil {
		t.state, err = Replay(entries)
	} else {
		err = t.state.Advance(entries...)
	}
	if err != nil {
		t.state = nil
		b.forget(id, t)
		return nil, err
	}
	return t.state, nil
}

// forget drops a team there is nothing of.
func (b *board) forget(id string, t *held) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.teams[id] == t {
		delete(b.teams, id)
	}
}

// Create implements Board.
func (b *board) Create(ctx context.Context, id string, cfg *Config) error {
	entries, err := New(cfg, time.Now())
	if err != nil {
		return err
	}
	if err := b.journal.Append(ctx, id, 0, entries); err != nil && !errors.Is(err, ErrMoved) {
		return fmt.Errorf("team: writing the journal: %w", err)
	}
	return nil
}

// Apply implements Board.
func (b *board) Apply(ctx context.Context, id string, cmd *Command) (*Result, error) {
	t := b.team(id)
	t.mu.Lock()
	defer t.mu.Unlock()
	for {
		s, err := b.current(ctx, id, t)
		if err != nil {
			return nil, err
		}
		before := s.Position()
		entries, res, err := s.Apply(cmd)
		if err != nil || len(entries) == 0 {
			return res, err
		}
		if err = b.journal.Append(ctx, id, before, entries); err == nil {
			return res, nil
		}
		t.state = nil // it is ahead of the journal
		if !errors.Is(err, ErrMoved) {
			return nil, fmt.Errorf("team: writing the journal: %w", err)
		}
	}
}

// look gives fn the team as it is now.
func (b *board) look(ctx context.Context, id string, fn func(*State)) error {
	t := b.team(id)
	t.mu.Lock()
	defer t.mu.Unlock()
	s, err := b.current(ctx, id, t)
	if err == nil {
		fn(s)
	}
	return err
}

// Read implements Board.
func (b *board) Read(ctx context.Context, id, member string, q *Query) (posts []Post, err error) {
	allowed := false
	err = b.look(ctx, id, func(s *State) {
		if allowed = member == "" || s.CanRead(member); allowed {
			posts = s.Posts(q)
		}
	})
	if err == nil && !allowed {
		err = ErrNotMember
	}
	return posts, err
}

// Due implements Board.
func (b *board) Due(ctx context.Context, id string) (due []Due, err error) {
	err = b.look(ctx, id, func(s *State) { due = s.Due() })
	return due, err
}

// Held implements Board.
func (b *board) Held(ctx context.Context, id string) (calls []HeldCall, err error) {
	err = b.look(ctx, id, func(s *State) { calls = s.Held() })
	return calls, err
}

// Ended implements Board.
func (b *board) Ended(ctx context.Context, id string) (end *End, err error) {
	err = b.look(ctx, id, func(s *State) { end = s.Ended() })
	return end, err
}

// History implements Board.
func (b *board) History(ctx context.Context, id string, after int) ([]Entry, error) {
	entries, err := b.journal.Load(ctx, id, after)
	if err != nil {
		return nil, fmt.Errorf("team: reading the journal: %w", err)
	}
	if after == 0 && len(entries) == 0 {
		return nil, ErrNoTeam
	}
	return entries, nil
}

// NewMemoryJournal returns a Journal that keeps its teams in this process.
func NewMemoryJournal() Journal { return &memoryJournal{teams: map[string][]Entry{}} }

type memoryJournal struct {
	mu    sync.RWMutex
	teams map[string][]Entry
}

// Load implements Journal.
func (j *memoryJournal) Load(_ context.Context, id string, after int) ([]Entry, error) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	entries := j.teams[id]
	return slices.Clone(entries[min(max(after, 0), len(entries)):]), nil
}

// Append implements Journal.
func (j *memoryJournal) Append(_ context.Context, id string, after int, batch []Entry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.teams[id]) != after {
		return ErrMoved
	}
	j.teams[id] = append(j.teams[id], batch...)
	return nil
}
