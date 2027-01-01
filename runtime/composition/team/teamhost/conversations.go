// Package teamhost has what a host plugs in to run the members of a team (RFC 0022) beside
// its board.
package teamhost

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Conversations keeps the conversation of each member of a team, so that a member can go on
// where it was after the process that ran it has ended. The board holds what the team
// shares: this is the member's own.
//
// id names the team, as on its board, and m the member and the number of its start. A start
// that a later one has replaced can change nothing: both methods return team.ErrStale to it.
//
// Losing a conversation loses no post and no task. The member then begins a new one, with
// the goal, its tasks and what it posted. A host may drop one that has grown too long.
// Package teamtest checks an implementation (RunConversations).
//
// They are needed until the board has the team's team.DoResumed, or the host gives the run up:
// until then what a member said may still have to be handed over.
type Conversations interface {
	// Load returns the conversation of a member that starts as m.Number, and nil when there
	// is none. From then on an earlier start is refused. Once the team has ended, m.Number
	// is AfterTheEnd.
	Load(ctx context.Context, id string, m team.Member) (*Conversation, error)
	// Save replaces the conversation.
	Save(ctx context.Context, id string, m team.Member, c *Conversation) error
}

// AfterTheEnd is later than every start: it is the number under which the conversations of a
// team that has ended are read. It fits 32 bits.
const AfterTheEnd = math.MaxInt32

// Conversation is a member's own. It can be stored as JSON.
type Conversation struct {
	// Transcript is what the member's model is sent, from its first start on.
	Transcript []types.Message `json:"transcript,omitempty"`
	// Unanswered are the IDs of the messages of people it was given and has not replied to.
	Unanswered []string `json:"unanswered,omitempty"`
	// Unfinished is a member that was handed back between two calls of its model (Job.HandBack):
	// its next start goes on from there, whether or not it has news.
	Unfinished bool `json:"unfinished,omitempty"`
	// Reply is what it said and nobody is known to have been handed: the next start hands it
	// over first.
	Reply *Reply `json:"reply,omitempty"`
	// Said is what it said as it proposed an output whose gate has not passed yet. It is a
	// Reply once it has.
	Said string `json:"said,omitempty"`
	// Proposed is that output.
	Proposed json.RawMessage `json:"proposed,omitempty"`
	// Results are what came of calls of its own that a person approved, and that it is still
	// to be told.
	Results []team.Event `json:"results,omitempty"`
}

// Reply is what a member said, and the IDs of the messages that answers.
type Reply struct {
	Text     string   `json:"text,omitempty"`
	Messages []string `json:"messages,omitempty"`
}

// NewMemoryConversations returns Conversations that are kept in this process.
func NewMemoryConversations() Conversations {
	return &memoryConversations{members: map[[2]string]*kept{}}
}

type memoryConversations struct {
	mu      sync.Mutex
	members map[[2]string]*kept // by team and member
}

// kept is a conversation as JSON, so that nobody shares its messages.
type kept struct {
	number int
	raw    []byte
}

// at is what is kept of m, for one that is not stale. s is locked.
func (s *memoryConversations) at(id string, m team.Member) (*kept, error) {
	key := [2]string{id, m.ID}
	k := s.members[key]
	if k == nil {
		k = &kept{}
		s.members[key] = k
	}
	if m.Number < k.number {
		return nil, team.ErrStale
	}
	k.number = m.Number
	return k, nil
}

// Load implements Conversations.
func (s *memoryConversations) Load(_ context.Context, id string, m team.Member) (*Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, err := s.at(id, m)
	if err != nil || k.raw == nil {
		return nil, err
	}
	var c Conversation
	if err := json.Unmarshal(k.raw, &c); err != nil {
		return nil, fmt.Errorf("teamhost: reading a conversation: %w", err)
	}
	return &c, nil
}

// Save implements Conversations.
func (s *memoryConversations) Save(_ context.Context, id string, m team.Member, c *Conversation) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("teamhost: storing a conversation: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k, err := s.at(id, m)
	if err == nil {
		k.raw = raw
	}
	return err
}
