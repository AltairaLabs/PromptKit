package sdk

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Every session feature works through every way of running a model round.
//
// A feature (mxFeatures, one per file matrix_feature_*_test.go) says how to
// configure it and what the caller observes on the round it applies to. An
// entry point (mxEntries) says how to run that round. The matrix runs every
// pair. A feature that cannot apply to an entry point says so, with why, in
// its notApplicable; nothing is skipped silently.
//
// matrix_guard_test.go keeps the matrix complete: every exported option and
// every exported Conversation method is classified as a feature, an entry
// point, or neither with a reason.

const (
	mxWait = 5 * time.Second
	mxTick = 5 * time.Millisecond
)

// mxFeatures are the session features, gathered from the feature files.
var mxFeatures []*mxFeature

func mxRegister(f *mxFeature) bool {
	mxFeatures = append(mxFeatures, f)
	return true
}

func TestFeatureEntryMatrix(t *testing.T) {
	require.NotEmpty(t, mxFeatures)
	entries := map[string]bool{}
	for _, e := range mxEntries {
		entries[e.name] = true
	}
	for name := range mxSendOptEntries {
		require.True(t, entries[name], "mxSendOptEntries lists unknown entry point %q", name)
	}
	kinds := map[string]bool{}
	for _, e := range mxEntries {
		require.NotEmpty(t, mxEntryKinds[e.name], "entry point %q has no kinds in mxEntryKinds", e.name)
		for _, k := range mxEntryKinds[e.name] {
			kinds[k] = true
		}
	}
	for name := range mxEntryKinds {
		require.True(t, entries[name], "mxEntryKinds lists unknown entry point %q", name)
	}
	for _, f := range mxFeatures {
		for name := range f.notApplicable {
			if kind, ok := strings.CutPrefix(name, "kind:"); ok {
				require.True(t, kinds[kind], "feature %q lists unknown entry kind %q", f.name, kind)
				continue
			}
			require.True(t, entries[name], "feature %q lists unknown entry point %q", f.name, name)
		}
	}
	for _, f := range mxFeatures {
		t.Run(f.name, func(t *testing.T) {
			for _, e := range mxEntries {
				t.Run(e.name, func(t *testing.T) {
					if f.sendOpts != nil && !mxSendOptEntries[e.name] {
						t.Skip("the entry point's call takes no send options")
					}
					if why, ok := f.notApplicableTo(e.name); ok {
						require.NotEmpty(t, why, "a not-applicable cell says why")
						t.Skip(why)
					}
					c := newMxCell(t, f)
					c.env.entry = e.name
					f.check(t, e.drive(c))
				})
			}
		})
	}
}

// mxEntryKinds groups the entry points, so a feature can say it does not
// apply to a kind ("kind:composition") with one reason. Kinds:
//
//   - unary: a text conversation's round;
//   - resumed: a round that carries on a held turn (no new input);
//   - workflow: a round of a workflow conversation;
//   - composition: an agent step of a composition;
//   - realtime: a round of a realtime (duplex) provider session;
//   - realtime-later: a realtime round after the session's first input;
//   - vad: a voice turn of a VAD pipeline;
//   - vad-later: a VAD voice turn after the session's first;
//   - ingestion: a turn of a custom ingestion graph (OpenDuplex WithIngestion);
//   - remote: a round driven through a protocol adapter (A2A).
var mxEntryKinds = map[string][]string{
	"Send":                                   {"unary"},
	"Send, second turn":                      {"unary"},
	"Stream":                                 {"unary"},
	"StreamWithCallback":                     {"unary"},
	"StreamRaw":                              {"unary"},
	"Resume after a client tool":             {"unary", "resumed"},
	"ResumeStream after a client tool":       {"unary", "resumed"},
	"Resume after an AsyncCallExecutor hold": {"unary", "resumed"},
	"ResumeStream after an AsyncCallExecutor hold":   {"unary", "resumed"},
	"Resume reopened from the state store":           {"unary", "resumed"},
	"Continue after an approval hold":                {"unary", "resumed"},
	"Fork then Send":                                 {"unary"},
	"PackTemplate.Open then Send":                    {"unary"},
	"A2A message/send":                               {"unary", "remote"},
	"A2A message/stream":                             {"unary", "remote"},
	"MultiAgentSession.Send, entry round":            {"unary"},
	"MultiAgentSession.Send, member round":           {"unary", "member"},
	"MultiAgentSession.Send, shared member round":    {"unary", "member"},
	"workflow Send":                                  {"unary", "workflow"},
	"workflow round after a mid-turn transition":     {"unary", "workflow"},
	"workflow Send after a host Transition":          {"unary", "workflow"},
	"workflow Send, second turn in the work state":   {"unary", "workflow"},
	"ResumeWorkflow then Send":                       {"unary", "workflow"},
	"workflow Resume after a client tool":            {"unary", "workflow", "resumed"},
	"workflow Continue after an approval hold":       {"unary", "workflow", "resumed"},
	"workflow composition step":                      {"workflow", "composition"},
	"workflow composition, second step":              {"workflow", "composition"},
	"OpenComposition then Send":                      {"composition"},
	"duplex SendText, first input":                   {"realtime"},
	"duplex SendText, second input":                  {"realtime", "realtime-later"},
	"duplex TriggerStart":                            {"realtime"},
	"ContinueDuplex after an AsyncCallExecutor hold": {"realtime", "realtime-later", "resumed"},
	"duplex SendChunk audio":                         {"realtime"},
	"PackTemplate.OpenDuplex then SendText":          {"realtime"},
	"duplex Fork then SendText":                      {"realtime"},
	"ResumeDuplex then SendText":                     {"realtime"},
	"OpenVoice Start, audio turn":                    {"realtime"},
	"VAD voice turn":                                 {"vad"},
	"VAD voice turn, second utterance":               {"vad", "vad-later"},
}

// notApplicableTo reports why f does not apply to the entry point, by name or
// by one of its kinds.
func (f *mxFeature) notApplicableTo(entry string) (string, bool) {
	if why, ok := f.notApplicable[entry]; ok {
		return why, true
	}
	for _, k := range mxEntryKinds[entry] {
		if why, ok := f.notApplicable["kind:"+k]; ok {
			return why, true
		}
	}
	return "", false
}

// mxCall is a call the model makes on the round under test.
func mxCall(id, name, args string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: name, Args: []byte(args)}
}

// A host tool registered on the conversation's registry after Open is offered
// on the round, and its call runs on the host's executor with the model's
// arguments (#3013).
var _ = mxRegister(&mxFeature{
	name: "host tool registered after Open",
	pack: func(p mxPack) { p.addTools("lookup") },
	late: func(t *testing.T, env *mxEnv, conv *Conversation) {
		env.host.register(t, conv.ToolRegistry(), "lookup")
	},
	calls: []types.MessageToolCall{mxCall("mx-lk", "lookup", `{"who":"ada"}`)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "lookup", "lookup is offered on the round")
		assert.Equal(t, []mxRan{{Name: "lookup", Args: `{"who":"ada"}`}}, obs.env.host.runs(),
			"the host's executor runs the model's call")
		assert.JSONEq(t, `{"host":"lookup"}`, obs.results["mx-lk"], "the model gets the host's answer")
	},
})

// An OnTool handler registered after Open runs the model's call to a pack
// tool, and the model gets its answer.
var _ = mxRegister(&mxFeature{
	name: "OnTool handler registered after Open",
	pack: func(p mxPack) {
		p.defineTool("weather", map[string]any{"description": "Weather",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}})
		p.addTools("weather")
	},
	late: func(t *testing.T, env *mxEnv, conv *Conversation) {
		conv.OnTool("weather", func(args map[string]any) (any, error) {
			return map[string]any{"city": args["city"], "sky": "clear"}, nil
		})
	},
	calls: []types.MessageToolCall{mxCall("mx-w", "weather", `{"city":"Oslo"}`)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "weather", "weather is offered on the round")
		assert.JSONEq(t, `{"city":"Oslo","sky":"clear"}`, obs.results["mx-w"], "the model gets the handler's answer")
	},
})

// A variable changed after Open is rendered into the system prompt of the
// round. A realtime session renders once, at its first input (#1962).
var _ = mxRegister(&mxFeature{
	name: "SetVar after Open",
	pack: func(p mxPack) { p.setSystem("You help {{who}}.") },
	opts: func(*testing.T, *mxEnv) []Option { return []Option{WithVariables(map[string]string{"who": "Bob"})} },
	late: func(t *testing.T, env *mxEnv, conv *Conversation) { conv.SetVar("who", "Ada") },
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).system, "You help Ada.", "the round's system prompt renders the variable")
	},
	notApplicable: map[string]string{
		"kind:realtime-later": "a duplex conversation renders its system prompt once, at its first input " +
			"(Conversation.SetVar doc, sdk/conversation.go)",
		"kind:vad-later": "a duplex conversation (a VAD voice session is opened with OpenDuplex) renders its " +
			"system prompt once, at its first input (Conversation.SetVar doc, sdk/conversation.go)",
	},
})
