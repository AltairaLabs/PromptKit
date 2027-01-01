package teamtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// RunConversations checks the store that newStore returns, an empty one for each check.
func RunConversations(t *testing.T, newStore func(t *testing.T) teamhost.Conversations) {
	t.Helper()
	for _, wrong := range checkConversations(t.Context(), func() teamhost.Conversations { return newStore(t) }) {
		t.Error(wrong)
	}
}

// checkConversations returns what is wrong with a store.
func checkConversations(ctx context.Context, newStore func() teamhost.Conversations) []string {
	var wrong []string
	for _, check := range conversationChecks {
		s := &stored{ctx: ctx, Conversations: newStore()}
		check.run(s)
		for _, w := range s.wrong {
			wrong = append(wrong, check.name+": "+w)
		}
	}
	return wrong
}

// stored is a store that is checked.
type stored struct {
	teamhost.Conversations
	ctx   context.Context //nolint:containedctx // of one check
	wrong []string
}

func (s *stored) save(m team.Member, c *teamhost.Conversation) {
	if err := s.Save(s.ctx, teamID, m, c); err != nil {
		s.wrong = append(s.wrong, fmt.Sprintf("Save as %s, start %d: %v", m.ID, m.Number, err))
	}
}

func (s *stored) holds(id string, m team.Member, want *teamhost.Conversation) {
	got, err := s.Load(s.ctx, id, m)
	if err != nil {
		s.wrong = append(s.wrong, fmt.Sprintf("Load as %s, start %d: %v", m.ID, m.Number, err))
		return
	}
	if !reflect.DeepEqual(got, want) {
		s.wrong = append(s.wrong, fmt.Sprintf("Load as %s, start %d: got %+v, want %+v", m.ID, m.Number, got, want))
	}
}

func (s *stored) refuses(m team.Member) {
	_, loadErr := s.Load(s.ctx, teamID, m)
	for what, err := range map[string]error{"Save": s.Save(s.ctx, teamID, m, said("Late.")), "Load": loadErr} {
		if !errors.Is(err, team.ErrStale) {
			s.wrong = append(s.wrong, fmt.Sprintf("%s by a start that was replaced: got %v, want team.ErrStale", what, err))
		}
	}
	slices.Sort(s.wrong)
}

func said(text string) *teamhost.Conversation {
	return &teamhost.Conversation{
		Transcript: []types.Message{{Role: "user", Content: "Find the fault."}, {Role: "assistant", Content: text}},
		Unanswered: []string{"m2"},
		Reply:      &teamhost.Reply{Text: text, Messages: []string{"m1"}},
		Said:       "Is it the disk?",
		Unfinished: true,
		Proposed:   json.RawMessage(`{"answer":"disk"}`),
		Results: []team.Event{{
			Kind: team.EventDecided, Call: &team.Call{ID: workerID + "/call-1", Tool: someTool, Status: team.CallReturned},
			Output: json.RawMessage(`{"lines":3}`),
		}},
	}
}

func start(number int) team.Member { return team.Member{ID: workerID, Number: number} }

var conversationChecks = []struct {
	name string
	run  func(s *stored)
}{
	{"a member goes on with what its last start saved", func(s *stored) {
		s.holds(teamID, start(1), nil)
		s.save(start(1), said("Half."))
		s.save(start(1), said("All."))
		s.holds(teamID, start(1), said("All."))
		s.holds(teamID, start(1+1), said("All."))
	}},
	{"each member of each team has its own", func(s *stored) {
		s.save(start(1), said("Mine."))
		s.holds(teamID, team.Member{ID: secondID, Number: 1}, nil)
		s.holds(teamID+"2", start(1), nil)
		s.holds(teamID, start(1), said("Mine."))
	}},
	{"a start that was replaced can do nothing", func(s *stored) {
		s.save(start(1), said("Before."))
		s.holds(teamID, start(1+1), said("Before.")) // from here on the first is stale
		s.refuses(start(1))
		s.holds(teamID, start(1+1), said("Before."))
	}},
	{"a member that had nothing stored is replaced too", func(s *stored) {
		s.holds(teamID, start(1+1), nil)
		s.refuses(start(1))
	}},
	{"the end of the team comes after every start", func(s *stored) {
		s.save(start(1), said("Mine."))
		for range 2 { // of any number of processes
			s.holds(teamID, start(teamhost.AfterTheEnd), said("Mine."))
			s.save(start(teamhost.AfterTheEnd), said("Mine."))
		}
		s.refuses(start(1))
	}},
}
