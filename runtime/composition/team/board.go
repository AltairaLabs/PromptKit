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
	// Read returns posts to by. One that is not in the team, or not any more, gets
	// ErrNotMember, and one that was started again since ErrStale.
	Read(ctx context.Context, id string, by Reader, q *Query) ([]Post, error)
	// Due is what the host has to see to now, whether or not it was told before.
	Due(ctx context.Context, id string) ([]Due, error)
	// Held are the calls that wait for a decision.
	Held(ctx context.Context, id string) ([]HeldCall, error)
	// Members are all that were ever in the team, in the order they joined it.
	Members(ctx context.Context, id string) ([]Member, error)
	// Ended is how the team ended, or nil.
	Ended(ctx context.Context, id string) (*End, error)
}

// Watcher is a Board that tells what runs a team's members of every command that was done,
// whoever gave it: the host, or an instance of its own. Without it, a runner learns of what
// others do when a member of its own next does something.
type Watcher interface {
	// Watch has seen called after each command to the team id, until stop is called. seen
	// may use the board. It may be called more than once for a command, and from several
	// goroutines.
	Watch(id string, seen func(cmd *Command, res *Result)) (stop func())
}

// Reader is who reads a board: a member, in its start Number, or the host, which decides who
// else may see it.
type Reader struct {
	Member string `json:"member,omitempty"`
	Number int    `json:"number,omitempty"`
	Host   bool   `json:"host,omitempty"`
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
// Boards of several instances can share a journal. When another has written first, a board
// reads the whole team again and checks its command against that. This is for a few
// instances: with many that write to one team at once, run a State where the writes are
// ordered.
//
// It is a Watcher of the commands given to this value, and not of those another instance
// writes to the journal.
func NewBoard(j Journal) Board {
	return &board{journal: j, teams: map[string]*held{}, watchers: map[string][]*watcher{}}
}

// IsNewBoard reports whether b is one that NewBoard returned, or nil, for one in memory. Such a
// board takes the size of its teams from what runs them (Config.MaxMembers). A host's own can have
// a limit of its own.
func IsNewBoard(b Board) bool {
	_, ok := b.(*board)
	return ok || b == nil
}

type board struct {
	journal Journal
	mu      sync.Mutex
	teams   map[string]*held

	watchers map[string][]*watcher // by team
}

type watcher struct {
	seen func(*Command, *Result)
}

// Watch implements Watcher.
func (b *board) Watch(id string, seen func(*Command, *Result)) (stop func()) {
	w := &watcher{seen: seen}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.watchers[id] = append(b.watchers[id], w)
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		left := slices.DeleteFunc(slices.Clone(b.watchers[id]), func(other *watcher) bool { return other == w })
		if b.watchers[id] = left; len(left) == 0 {
			delete(b.watchers, id)
		}
	}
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

// forget drops a team there is nothing of, or nothing more to do with.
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
	res, err := b.apply(ctx, id, cmd)
	if err == nil {
		b.mu.Lock()
		watchers := b.watchers[id]
		b.mu.Unlock()
		for _, w := range watchers {
			w.seen(cmd, res)
		}
	}
	return res, err
}

func (b *board) apply(ctx context.Context, id string, cmd *Command) (*Result, error) {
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
			if s.resumed {
				b.forget(id, t)
			}
			return res, nil
		}
		t.state = nil // it is ahead of the journal
		if !errors.Is(err, ErrMoved) {
			return nil, fmt.Errorf("team: writing the journal: %w", err)
		}
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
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
func (b *board) Read(ctx context.Context, id string, by Reader, q *Query) (posts []Post, err error) {
	var denied error
	err = b.look(ctx, id, func(s *State) {
		if !by.Host {
			denied = s.CanRead(by.Member, by.Number)
		}
		if denied == nil {
			posts = s.Posts(q)
		}
	})
	return posts, errors.Join(err, denied)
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

// Members implements Board.
func (b *board) Members(ctx context.Context, id string) (members []Member, err error) {
	err = b.look(ctx, id, func(s *State) { members = s.Members() })
	return members, err
}

// Ended implements Board.
func (b *board) Ended(ctx context.Context, id string) (end *End, err error) {
	err = b.look(ctx, id, func(s *State) { end = s.Ended() })
	return end, err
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
