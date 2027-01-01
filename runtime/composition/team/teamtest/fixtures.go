package teamtest

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
)

// The spec's fixtures, verbatim: make conformance-fixtures writes them. Their format is
// conformance/README.md in promptpack-spec.
//
//go:embed testdata/teams
var fixtures embed.FS

const (
	fixtureDir = "testdata/teams"
	packFile   = "pack.yaml"
	refused    = "refused" // what an operation that has to be expects
)

// The operations of a script that are named more than once here.
const (
	opPost       = "post"
	opAdd        = "add"
	opRetire     = "retire"
	opLose       = "lose"
	opCall       = "call"
	opFinish     = "finish"
	opDecideGate = "decide_gate"
	opClaim      = "claim"
	opHost       = "host" // as the member of an operation
)

const (
	filledElsewhere = "prompts are filled by what runs a member"
	membersOnly     = "people do not post on this board"
	broke           = "it broke" // what a tool that fails says
)

// notTheBoards are the fixtures about what a board has no part in, with why.
var notTheBoards = map[string]string{
	"board-per-iteration":       "a foreach has a team for each of its items",
	"goal-does-not-fill-role":   filledElsewhere,
	"goal-fills-variables":      filledElsewhere,
	"goal-is-a-string":          filledElsewhere,
	"proposal-does-not-conform": "output_schema is checked before a proposal is made",
	"reject-team":               "it is for runtimes without teams",
	"retry-starts-empty":        "a retry of the step has a team of its own",
	"user-post":                 membersOnly,
}

// failsAs is how the team ends in the fixtures that expect a failure, which do not say.
var failsAs = map[string]team.EndKind{
	"gate-denied":          team.EndDenied,
	"gate-errors":          team.EndFailed,
	"lost-lead":            team.EndFailed,
	"stalled":              team.EndStalled,
	"unclosed-task-stalls": team.EndStalled,
}

type fixtureGate struct {
	Output map[string]any `yaml:"output"`
	Error  bool           `yaml:"error"`
	Denied bool           `yaml:"denied"`
	Held   bool           `yaml:"held"`
}

type fixturePost struct {
	Post        string `yaml:"post"`
	Author      string `yaml:"author"`
	Type        string `yaml:"type"`
	Withdrawn   bool   `yaml:"withdrawn"`
	WithdrawnBy string `yaml:"withdrawn_by"`
}

type wokenBy struct {
	Closed    string `yaml:"closed"`
	Outcome   string `yaml:"outcome"`
	Unclosed  string `yaml:"unclosed"`
	Holder    string `yaml:"holder"` // of the unclosed task, when it is not the member
	Withdrawn string `yaml:"withdrawn"`
	Message   string `yaml:"message"`
}

type operation struct {
	Member  string         `yaml:"member"`
	Do      string         `yaml:"do"`
	As      string         `yaml:"as"`
	Type    string         `yaml:"type"`
	Body    string         `yaml:"body"`
	Cites   []string       `yaml:"cites"`
	Expect  string         `yaml:"expect"`
	Sees    []fixturePost  `yaml:"sees"`
	Post    string         `yaml:"post"`
	Task    string         `yaml:"task"`
	Outcome string         `yaml:"outcome"`
	Role    string         `yaml:"role"`
	Target  string         `yaml:"target"`
	Tool    string         `yaml:"tool"`
	Call    string         `yaml:"call"`
	Result  any            `yaml:"result"`
	Error   bool           `yaml:"error"`
	Denied  bool           `yaml:"denied"`
	Held    bool           `yaml:"held"`
	Output  map[string]any `yaml:"output"`
	Gate    *fixtureGate   `yaml:"gate"`
	WokenBy *wokenBy       `yaml:"woken_by"`
}

type fixture struct {
	Description string         `yaml:"description"`
	Pack        string         `yaml:"pack"`
	Composition string         `yaml:"composition"`
	Input       map[string]any `yaml:"input"`
	Team        map[string]struct {
		Start     []string    `yaml:"start"`
		SizeLimit int         `yaml:"size_limit"`
		Script    []operation `yaml:"script"`
	} `yaml:"team"`
	Expect struct {
		Status     string                    `yaml:"status"`
		FailedStep string                    `yaml:"failed_step"`
		Started    []string                  `yaml:"started"`
		StepOutput map[string]map[string]any `yaml:"step_output"`
		GateCalls  map[string][]any          `yaml:"gate_calls"`
		// Attempts and Organizers are for what runs the step: they do not reach a board.
		Attempts   map[string][]string `yaml:"attempts"`
		Organizers map[string][]string `yaml:"organizers"`
	} `yaml:"expect"`
}

type fixturePack struct {
	Compositions map[string]struct {
		Steps []struct {
			ID       string   `yaml:"id"`
			Roles    []string `yaml:"roles"`
			Start    []string `yaml:"start"`
			Organize string   `yaml:"organize"`
			Gate     any      `yaml:"gate"`
		} `yaml:"steps"`
	} `yaml:"compositions"`
}

func runFixtures(t *testing.T, newBoard func(t *testing.T) team.Board) {
	var pack fixturePack
	if err := yaml.Unmarshal(fixtureFile(t, packFile), &pack); err != nil {
		t.Fatal(err)
	}
	files, err := fixtures.ReadDir(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		name, isFixture := strings.CutSuffix(file.Name(), ".yaml")
		if !isFixture || file.Name() == packFile {
			continue
		}
		t.Run(name, func(t *testing.T) {
			if why := notTheBoards[name]; why != "" {
				t.Skip(why)
			}
			var fx fixture
			dec := yaml.NewDecoder(bytes.NewReader(fixtureFile(t, file.Name())))
			dec.KnownFields(true) // a field this does not know is a rule it does not check
			if err := dec.Decode(&fx); err != nil {
				t.Fatal(err)
			}
			runFixture(t, newBoard(t), &pack, &fx)
		})
	}
}

func fixtureFile(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := fixtures.ReadFile(path.Join(fixtureDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// told is an event a member was given, and after which operation.
type told struct {
	event team.Event
	after int
}

// scripted is a fixture as it is played.
type scripted struct {
	*play
	op     int               // the operation being carried out
	ids    map[string]string // by label: of members, posts, tasks and calls
	calls  map[string]bool   // the labels of calls
	sent   map[string]string // the texts of messages, by label
	to     map[string]string // the members they are for, by text
	runs   map[string]bool   // by member ID
	told   map[string][]told // by member ID, since its last operation
	tasks  map[string]string // by member ID: the task it was added with
	gates  []any             // the proposals whose gate ran
	output json.RawMessage   // the last proposal

	reminded map[string]bool // who was told that a task is not closed, with the task and who holds it
	over     bool            // the script is: nobody is to be reminded again
}

func runFixture(t *testing.T, b team.Board, pack *fixturePack, fx *fixture) {
	const step = "solve"
	script := fx.Team[step]
	declared := pack.Compositions[fx.Composition].Steps[0]
	cfg := &team.Config{
		Goal: json.RawMessage(`"Find the fault."`), Start: declared.Start, Organize: declared.Organize,
		Gated: declared.Gate != nil, MaxMembers: script.SizeLimit,
	}
	for _, role := range declared.Roles {
		cfg.Roles = append(cfg.Roles, team.Role{Name: role})
	}
	s := &scripted{
		play: newPlay(t, b, cfg), ids: map[string]string{}, calls: map[string]bool{},
		sent: map[string]string{}, to: map[string]string{}, runs: map[string]bool{},
		told: map[string][]told{}, tasks: map[string]string{}, reminded: map[string]bool{}, op: -1,
	}
	for i, due := range s.due() {
		s.ids[script.Start[i]] = due.Member
	}
	s.startDue()
	for i := range script.Script {
		s.op = i
		s.carryOut(&script.Script[i])
		s.startDue()
	}
	s.pauseAll()
	s.checkEnd(fx, step)
}

// checkEnd checks what the team came to.
func (s *scripted) checkEnd(fx *fixture, step string) {
	t, end := s.t, s.ended()
	t.Helper()
	switch {
	case end == nil:
		t.Fatal("the team has not ended")
	case fx.Expect.Status == "failed":
		want := failsAs[strings.TrimPrefix(t.Name()[strings.LastIndex(t.Name(), "/"):], "/")]
		same(t, "how it ended", end.Kind, want)
	case fx.Expect.Status == "succeeded":
		same(t, "how it ended", end.Kind, team.EndAccepted)
		same(t, "output", decoded(t, end.Output), any(fx.Expect.StepOutput[step]))
	}
	if want, ok := fx.Expect.GateCalls[step]; ok {
		same(t, "gate calls", len(s.gates), len(want))
		for i := range min(len(want), len(s.gates)) {
			same(t, "gate call", s.gates[i], want[i])
		}
	}
}

func decoded(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("output %s: %v", raw, err)
	}
	return v
}

func encoded(v any) json.RawMessage {
	raw, _ := json.Marshal(v) // from YAML that decoded into it
	return raw
}

// startDue starts every member that has something to do.
func (s *scripted) startDue() {
	s.t.Helper()
	for _, due := range s.due() {
		if due.Member != "" {
			s.tell(due.Member, s.start(due.Member))
			s.runs[due.Member] = true
		}
	}
}

func (s *scripted) tell(member string, res *team.Result) {
	for _, e := range res.Delivery.Events { //nolint:gocritic // a copy of an event is cheap here
		if e.Kind == team.EventMessage && s.to[string(e.Message)] != member {
			s.t.Fatalf("%s was given the message %s, which is not for it", member, e.Message)
		}
		if e.Kind == team.EventUnclosed {
			key := member + " " + e.Post + " " + e.Holder
			if s.over && s.reminded[key] {
				s.t.Fatalf("%s was told again that %s is not closed", member, e.Post)
			}
			s.reminded[key] = true
		}
		e.ID = "" // which the script does not give
		s.told[member] = append(s.told[member], told{event: e, after: s.op})
	}
}

// pause has a member wait. One that is told something as it does goes on.
func (s *scripted) pause(member string) {
	s.t.Helper()
	res := s.do(team.Command{Kind: team.DoPause, Member: member})
	if res.Delivery == nil {
		s.runs[member] = false
		return
	}
	s.tell(member, res)
}

// pauseAll has the members that still run pause, until the team has ended.
func (s *scripted) pauseAll() {
	s.t.Helper()
	s.over = true
	const rounds = 50
	for n := 0; s.ended() == nil; n++ {
		if n == rounds {
			s.t.Fatal("the members are told something for ever")
		}
		s.startDue()
		paused := false
		for member, runs := range s.runs {
			if runs && s.ended() == nil {
				s.pause(member)
				paused = true
			}
		}
		if !paused && s.ended() == nil {
			s.t.Fatal("nobody runs, and the team has not ended")
		}
	}
}

// carryOut is one operation of the script.
func (s *scripted) carryOut(op *operation) {
	s.t.Helper()
	if s.ended() != nil {
		s.t.Fatalf("operation %d, %s by %q: the team has ended", s.op+1, op.Do, op.Member)
	}
	member := s.ids[op.Member]
	refusable := op.Expect == refused
	if member != "" && op.Do != opLose && (!refusable || op.WokenBy != nil) {
		s.takeTurn(op, member)
	}
	cmd := s.command(op, member)
	if cmd == nil {
		return
	}
	res, err := s.try(*cmd)
	if refusable {
		// A member that left may also be told that its start is over.
		if err != nil && !errors.Is(err, team.ErrStale) || err == nil && res.Refused == "" {
			s.t.Fatalf("operation %d, %s by %q: got %+v and %v, want a refusal", s.op+1, op.Do, op.Member, res, err)
		}
		return
	}
	if err != nil || res.Refused != "" {
		s.t.Fatalf("operation %d, %s by %q: %v %+v", s.op+1, op.Do, op.Member, err, res)
	}
	s.after(op, member, res)
}

// takeTurn checks that a member that is to act has been woken, and by what.
func (s *scripted) takeTurn(op *operation, member string) {
	s.t.Helper()
	if !s.runs[member] {
		s.t.Fatalf("operation %d, %s by %q: nothing woke it", s.op+1, op.Do, op.Member)
	}
	s.checkWoken(op, member)
	s.told[member] = nil
}

// command is the command an operation is, or nil for one that was carried out.
func (s *scripted) command(op *operation, member string) *team.Command {
	s.t.Helper()
	cmd := &team.Command{Member: member}
	switch op.Do {
	case opPost:
		cmd.Kind = team.DoPost
		cmd.Post = &team.NewPost{Type: team.PostType(op.Type), Body: op.Body, Cites: s.cites(op.Cites)}
	case "withdraw":
		cmd.Kind, cmd.Target = team.DoWithdraw, s.ids[op.Post]
		if op.Member == opHost {
			cmd.Kind = team.DoHostWithdraw
		}
	case "message":
		s.sent[op.As], s.to[string(encoded(op.Body))] = op.Body, s.ids[op.Target]
		cmd.Kind, cmd.Member, cmd.Message = team.DoMessage, s.ids[op.Target], encoded(op.Body)
	case opClaim:
		cmd.Kind, cmd.Target = team.DoClaim, s.ids[op.Task]
	case "close":
		cmd.Kind, cmd.Target, cmd.Outcome = team.DoClose, s.tasks[member], team.TaskStatus(op.Outcome)
		if op.Task != "" {
			cmd.Target = s.ids[op.Task]
		}
	case opAdd:
		cmd.Kind, cmd.Role = team.DoAdd, op.Role
		if op.Task != "" {
			cmd.Tasks = []string{op.Task}
		}
	case opRetire:
		cmd.Kind, cmd.Target = team.DoRetire, s.ids[op.Target]
	case opLose:
		cmd.Kind, cmd.Lost = team.DoGone, true
	case opCall:
		status := team.CallStarted
		if op.Denied {
			status = team.CallDenied
		} else if op.Held {
			status = team.CallHeld
		}
		cmd.Kind, cmd.Calls = team.DoCalls, []team.Call{{Tool: op.Tool, Status: status}}
	case opFinish:
		cmd.Kind, cmd.Output = team.DoFinish, encoded(op.Output)
	case "decide":
		cmd.Kind, cmd.Target, cmd.Decision = team.DoDecide, s.ids[op.Call], decision(op.Denied, op.Result, op.Error)
	case opDecideGate:
		cmd.Kind, cmd.Decision = team.DoDecide, decision(op.Gate.Denied, op.Gate.Output, op.Gate.Error)
	case "wait", "reply":
		s.pause(member)
		return nil
	case "read":
		s.checkRead(op, member)
		return nil
	default:
		s.t.Fatalf("operation %d: %q is not one this can carry out", s.op+1, op.Do)
	}
	return cmd
}

func decision(denied bool, output any, failed bool) *team.Decision {
	d := &team.Decision{Denied: denied}
	if failed {
		output = map[string]any{"error": broke}
	}
	if !denied {
		d.Output = encoded(output)
	}
	return d
}

// after is what follows from an operation that was accepted.
func (s *scripted) after(op *operation, member string, res *team.Result) {
	s.t.Helper()
	switch op.Do {
	case opPost:
		s.ids[op.As] = res.Post
	case opAdd:
		s.added(op, res.Members[0])
	case opRetire:
		s.runs[s.ids[op.Target]] = false
	case opLose:
		s.runs[member] = false
	case opCall:
		s.ids[op.As], s.calls[op.As] = res.Calls[0], true
		if op.Held {
			s.pause(member)
		} else if !op.Denied {
			s.do(team.Command{Kind: team.DoCalls, Member: member, Calls: []team.Call{
				{ID: res.Calls[0], Status: team.CallReturned},
			}})
		}
	case opFinish:
		s.output = encoded(op.Output)
		if res.Gate {
			s.gate(op.Gate, member)
		}
	case opDecideGate:
		if !op.Gate.Denied {
			s.gateDecided(op.Gate)
		}
	}
}

// added starts a member that joined the team, and notes the task it was given.
func (s *scripted) added(op *operation, member string) {
	s.t.Helper()
	s.ids[op.As], s.runs[member] = member, true
	tasks := s.start(member).Delivery.Tasks
	if op.Task == "" {
		return
	}
	if len(tasks) != 1 {
		s.t.Fatalf("%s was added with a task, and holds %v", op.As, tasks)
	}
	s.tasks[member] = tasks[0]
}

// gateDecided has the member whose gate was held go on with it.
func (s *scripted) gateDecided(g *fixtureGate) {
	s.t.Helper()
	due := s.due()
	if len(due) != 1 {
		s.t.Fatalf("the gate was decided, and %+v are due", due)
	}
	s.startDue()
	s.gate(g, due[0].Member)
}

// gate plays the gate tool, and what runs it.
func (s *scripted) gate(g *fixtureGate, member string) {
	s.t.Helper()
	cmd := team.Command{Kind: team.DoGate, Member: member}
	switch {
	case g.Held:
		cmd.Gate = team.GateHeld
	case g.Denied:
		cmd.Gate, cmd.Reason = team.GateDenied, "denied"
	case g.Error:
		cmd.Gate, cmd.Reason = team.GateError, broke
	case g.Output["correct"] == true: // the pass of every gate in pack.yaml
		cmd.Gate = team.GatePassed
	default:
		cmd.Gate, cmd.Output = team.GateFailed, encoded(g.Output)
	}
	if !g.Held && !g.Denied {
		s.gates = append(s.gates, decoded(s.t, s.output))
	}
	s.do(cmd)
	if g.Held {
		s.pause(member)
	}
}

// cites are citations of labels. One nobody has defined stands for an ID there is not.
func (s *scripted) cites(labels []string) []team.Cite {
	var cites []team.Cite
	for _, label := range labels {
		kind, id := team.CiteCall, "no-such-call"
		if known := s.ids[label]; known != "" {
			id = known
			if !s.calls[label] {
				kind = team.CitePost
			}
		}
		cites = append(cites, team.Cite{Kind: kind, ID: id})
	}
	return cites
}

func (s *scripted) checkRead(op *operation, member string) {
	s.t.Helper()
	by := team.Reader{Member: member, Number: s.number[member]}
	posts, err := s.board.Read(s.t.Context(), s.id, by, &team.Query{})
	if op.Expect == refused {
		if !errors.Is(err, team.ErrNotMember) {
			s.t.Fatalf("operation %d: a read by %q: got %v, want ErrNotMember", s.op+1, op.Member, err)
		}
		return
	}
	if err != nil {
		s.t.Fatalf("operation %d: a read by %q: %v", s.op+1, op.Member, err)
	}
	seen := s.visible(posts)
	if len(seen)+len(op.Sees) > 0 && !reflect.DeepEqual(seen, op.Sees) {
		s.t.Errorf("operation %d: %q sees %+v, want %+v", s.op+1, op.Member, seen, op.Sees)
	}
}

// label is the script's name for an ID.
func (s *scripted) label(id string) string {
	for name, known := range s.ids {
		if known == id {
			return name
		}
	}
	return id
}

// visible is what a fixture says of posts: all but notices, by label.
func (s *scripted) visible(posts []team.Post) []fixturePost {
	var seen []fixturePost
	for i := range posts {
		p := &posts[i]
		if p.Type == team.Notice {
			continue
		}
		got := fixturePost{Post: s.label(p.ID), Author: s.label(p.Author.ID), Type: string(p.Type), Withdrawn: p.Withdrawn}
		if p.WithdrawnBy != nil && p.WithdrawnBy.Kind == team.ByHost {
			got.WithdrawnBy = "host"
		}
		seen = append(seen, got)
	}
	return seen
}

// checkWoken checks that a member was told what the operation says woke it.
func (s *scripted) checkWoken(op *operation, member string) {
	s.t.Helper()
	w := op.WokenBy
	if w == nil {
		return
	}
	want, justNow := team.Event{}, false
	switch {
	case w.Closed != "":
		id := s.ids[w.Closed]
		if added := s.tasks[id]; added != "" {
			id = added
		}
		want = team.Event{Kind: team.EventClosed, Post: id, Outcome: team.TaskStatus(w.Outcome)}
	case w.Unclosed != "":
		want, justNow = team.Event{
			Kind: team.EventUnclosed, Post: s.ids[w.Unclosed], Holder: s.ids[w.Holder],
		}, true
	case w.Message != "":
		want = team.Event{Kind: team.EventMessage, Message: encoded(s.sent[w.Message])}
	case w.Withdrawn != "":
		want = team.Event{Kind: team.EventWithdrawn, Post: s.ids[w.Withdrawn]}
	}
	if !slices.ContainsFunc(s.told[member], func(e told) bool {
		return reflect.DeepEqual(e.event, want) && (!justNow || e.after == s.op-1)
	}) {
		s.t.Errorf("operation %d: %q was told %+v, want %+v", s.op+1, op.Member, s.told[member], want)
	}
}
