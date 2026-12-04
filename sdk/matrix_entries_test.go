package sdk

import (
	"context"

	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// mxEntry is a way of running a model round. drive opens a conversation
// configured by the cell's feature, takes it to the point where the entry
// point can be called, runs the feature's late setup on the conversation it
// will drive, then calls the entry point so that the feature's calls are the
// model's on the round under test.
type mxEntry struct {
	name  string
	drive func(c *mxCell) *mxObs
}

var (
	mxLocateCall  = types.MessageToolCall{ID: "mx-loc", Name: "locate", Args: []byte(`{}`)}
	mxReviewCall  = types.MessageToolCall{ID: "mx-rev", Name: "review", Args: []byte(`{}`)}
	mxApproveCall = types.MessageToolCall{ID: "mx-apr", Name: "approve", Args: []byte(`{}`)}
)

// mxHoldOnClientTool sends a turn whose first round calls the client tool
// locate, and answers it. The resumed round is the round under test.
func mxHoldOnClientTool(c *mxCell) (*Conversation, *mxProvider) {
	conv, p := c.openUnary(c.script([]types.MessageToolCall{mxLocateCall}))
	desc, err := conv.ToolRegistry().GetTool("locate")
	require.NoError(c.t, err)
	desc.Mode = "client"
	ctx := context.Background()
	resp, err := conv.Send(ctx, "ada")
	require.NoError(c.t, err)
	require.True(c.t, resp.HasPendingClientTools(), "the turn is held on locate")
	c.late(conv)
	require.NoError(c.t, conv.SendToolResult(ctx, mxLocateCall.ID, "Paris"))
	return conv, p
}

// mxHoldOnHost sends a turn whose first round calls review, which the host's
// AsyncCallExecutor holds, and answers it.
func mxHoldOnHost(c *mxCell) (*Conversation, *mxProvider) {
	conv, p := c.openUnary(c.script([]types.MessageToolCall{mxReviewCall}))
	c.env.host.register(c.t, conv.ToolRegistry(), "review")
	ctx := context.Background()
	resp, err := conv.Send(ctx, "ada")
	require.NoError(c.t, err)
	require.Len(c.t, resp.ClientTools(), 1, "the turn is held on review")
	c.late(conv)
	require.NoError(c.t, conv.SendToolResult(ctx, mxReviewCall.ID, map[string]any{"approved": true}))
	return conv, p
}

func mxSendText(c *mxCell, conv *Conversation, p *mxProvider, target int) *mxObs {
	resp, err := conv.Send(context.Background(), "ada", c.sendOpts()...)
	if c.failed(err) {
		return c.errObs(p.recorded(), target, conv)
	}
	return c.respObs(c.unaryObs(p, target, conv, resp.Text()), resp)
}

// mxSendOptEntries are the entry points whose call takes send options: a
// feature with sendOpts does not apply to the others.
var mxSendOptEntries = map[string]bool{
	"Send": true, "Send, second turn": true, "Stream": true, "StreamWithCallback": true,
	"Fork then Send": true, "PackTemplate.Open then Send": true, "workflow Send": true,
	"workflow round after a mid-turn transition": true, "workflow Send after a host Transition": true,
	"workflow composition step": true, "OpenComposition then Send": true,
	"workflow composition, second step": true, "workflow Send, second turn in the work state": true,
	"ResumeWorkflow then Send": true,
}

// mxEntries are the turn entry points. A new one gets a row here, and the
// matrix guard (matrix_guard_test.go) fails until it does.
var mxEntries = []mxEntry{
	{"Send", func(c *mxCell) *mxObs {
		conv, p := c.openUnary(c.script())
		c.late(conv)
		return mxSendText(c, conv, p, 0)
	}},
	{"Send, second turn", func(c *mxCell) *mxObs {
		conv, p := c.openUnary(c.script(nil))
		_, err := conv.Send(context.Background(), "hello")
		require.NoError(c.t, err)
		c.late(conv)
		return mxSendText(c, conv, p, 1)
	}},
	{"Stream", func(c *mxCell) *mxObs {
		conv, p := c.openUnary(c.script())
		c.late(conv)
		text, err := c.streamText(conv.Stream(context.Background(), "ada", c.sendOpts()...))
		if c.failed(err) {
			return c.errObs(p.recorded(), 0, conv)
		}
		return c.unaryObs(p, 0, conv, text)
	}},
	{"StreamWithCallback", func(c *mxCell) *mxObs {
		conv, p := c.openUnary(c.script())
		c.late(conv)
		resp, err := conv.StreamWithCallback(context.Background(), "ada", c.sendOpts()...)
		if c.failed(err) {
			return c.errObs(p.recorded(), 0, conv)
		}
		return c.unaryObs(p, 0, conv, resp.Text())
	}},
	{"Resume after a client tool", func(c *mxCell) *mxObs {
		conv, p := mxHoldOnClientTool(c)
		resp, err := conv.Resume(context.Background())
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, conv)
		}
		return c.unaryObs(p, 1, conv, resp.Text())
	}},
	{"ResumeStream after a client tool", func(c *mxCell) *mxObs {
		conv, p := mxHoldOnClientTool(c)
		text, err := c.streamText(conv.ResumeStream(context.Background()))
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, conv)
		}
		return c.unaryObs(p, 1, conv, text)
	}},
	{"Resume after an AsyncCallExecutor hold", func(c *mxCell) *mxObs {
		conv, p := mxHoldOnHost(c)
		resp, err := conv.Resume(context.Background())
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, conv)
		}
		return c.unaryObs(p, 1, conv, resp.Text())
	}},
	{"ResumeStream after an AsyncCallExecutor hold", func(c *mxCell) *mxObs {
		conv, p := mxHoldOnHost(c)
		text, err := c.streamText(conv.ResumeStream(context.Background()))
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, conv)
		}
		return c.unaryObs(p, 1, conv, text)
	}},
	{"Resume reopened from the state store", func(c *mxCell) *mxObs {
		first, p := c.openUnary(c.script([]types.MessageToolCall{mxReviewCall}))
		c.env.host.register(c.t, first.ToolRegistry(), "review")
		ctx := context.Background()
		resp, err := first.Send(ctx, "ada")
		require.NoError(c.t, err)
		require.Len(c.t, resp.ClientTools(), 1, "the turn is held on review")
		require.NoError(c.t, first.Close())

		conv, err := Resume(c.env.convID, c.packPath(mxChatPack), "chat", c.options(p)...)
		require.NoError(c.t, err)
		c.t.Cleanup(func() { _ = conv.Close() })
		c.env.host.register(c.t, conv.ToolRegistry(), "review")
		c.late(conv)
		require.NoError(c.t, conv.SendToolResult(ctx, mxReviewCall.ID, map[string]any{"approved": true}))
		resp, err = conv.Resume(ctx)
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, conv)
		}
		return c.unaryObs(p, 1, conv, resp.Text())
	}},
	{"Continue after an approval hold", func(c *mxCell) *mxObs {
		conv, p := c.openUnary(c.script([]types.MessageToolCall{mxApproveCall}))
		conv.OnToolAsync("approve",
			func(map[string]any) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: "requires_approval"}
			},
			func(map[string]any) (any, error) { return "approved", nil })
		ctx := context.Background()
		resp, err := conv.Send(ctx, "ada")
		require.NoError(c.t, err)
		require.Len(c.t, resp.PendingTools(), 1, "the turn is held on approve")
		c.late(conv)
		_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
		require.NoError(c.t, err)
		resp, err = conv.Continue(ctx)
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, conv)
		}
		return c.unaryObs(p, 1, conv, resp.Text())
	}},
	{"Fork then Send", func(c *mxCell) *mxObs {
		parent, p := c.openUnary(c.script())
		fork, err := parent.Fork()
		require.NoError(c.t, err)
		c.t.Cleanup(func() { _ = fork.Close() })
		c.late(fork)
		return mxSendText(c, fork, p, 0)
	}},
	{"PackTemplate.Open then Send", func(c *mxCell) *mxObs {
		tmpl, err := LoadTemplate(c.packPath(mxChatPack), WithSkipSchemaValidation())
		require.NoError(c.t, err)
		p := newMxProvider(c.script()...)
		conv, err := tmpl.Open("chat", c.options(p, WithConversationID(c.env.convID))...)
		require.NoError(c.t, err)
		c.t.Cleanup(func() { _ = conv.Close() })
		c.late(conv)
		return mxSendText(c, conv, p, 0)
	}},
	{"workflow Send", func(c *mxCell) *mxObs {
		wc, p := c.openWorkflow(mxWorkflowPack, c.script())
		c.late(wc.ActiveConversation())
		resp, err := wc.Send(context.Background(), "ada", c.sendOpts()...)
		if c.failed(err) {
			return c.errObs(p.recorded(), 0, wc.ActiveConversation())
		}
		return c.unaryObs(p, 0, wc.ActiveConversation(), resp.Text())
	}},
	{"workflow round after a mid-turn transition", func(c *mxCell) *mxObs {
		wc, p := c.openWorkflow(mxWorkflowPack, c.script([]types.MessageToolCall{transitionCall("mx-t1", "Work")}))
		c.late(wc.ActiveConversation())
		resp, err := wc.Send(context.Background(), "ada", c.sendOpts()...)
		if c.failed(err) {
			return c.errObs(p.recorded(), 1, wc.ActiveConversation())
		}
		require.Equal(c.t, "work", wc.CurrentState())
		return c.unaryObs(p, 1, wc.ActiveConversation(), resp.Text())
	}},
	{"workflow Send after a host Transition", func(c *mxCell) *mxObs {
		wc, p := c.openWorkflow(mxWorkflowPack, c.script())
		_, err := wc.Transition("Work")
		require.NoError(c.t, err)
		c.late(wc.ActiveConversation())
		resp, err := wc.Send(context.Background(), "ada", c.sendOpts()...)
		if c.failed(err) {
			return c.errObs(p.recorded(), 0, wc.ActiveConversation())
		}
		return c.unaryObs(p, 0, wc.ActiveConversation(), resp.Text())
	}},
	{"workflow composition step", func(c *mxCell) *mxObs {
		wc, p := c.openWorkflow(mxCompositionPack, c.script())
		c.late(wc.ActiveConversation())
		resp, err := wc.Send(context.Background(), "ada", c.sendOpts()...)
		if c.failed(err) {
			return c.errObs(p.recorded(), 0, wc.ActiveConversation())
		}
		return c.unaryObs(p, 0, wc.ActiveConversation(), resp.Text())
	}},
	{"duplex SendText, first input", func(c *mxCell) *mxObs {
		conv, sess, _ := c.openDuplex(c.script()...)
		c.late(conv)
		c.sendFailed(conv.SendText(context.Background(), "ada"))
		return c.duplexObs(sess, 0, conv)
	}},
	{"duplex SendText, second input", func(c *mxCell) *mxObs {
		conv, sess, _ := c.openDuplex(c.script(nil)...)
		require.NoError(c.t, conv.SendText(context.Background(), "hello"))
		require.Eventually(c.t, func() bool { return len(sess.recorded()) == 1 }, mxWait, mxTick)
		c.late(conv)
		c.sendFailed(conv.SendText(context.Background(), "ada"))
		return c.duplexObs(sess, 1, conv)
	}},
	{"duplex TriggerStart", func(c *mxCell) *mxObs {
		conv, sess, _ := c.openDuplex(c.script()...)
		c.late(conv)
		c.sendFailed(conv.TriggerStart(context.Background(), "begin"))
		return c.duplexObs(sess, 0, conv)
	}},
	{"ContinueDuplex after an AsyncCallExecutor hold", func(c *mxCell) *mxObs {
		conv, sess, held := c.openDuplex(c.script([]types.MessageToolCall{mxReviewCall})...)
		c.env.host.register(c.t, conv.ToolRegistry(), "review")
		ctx := context.Background()
		require.NoError(c.t, conv.SendText(ctx, "ada"))
		mxAwaitHeld(c.t, held, mxReviewCall.ID)
		c.late(conv)
		require.NoError(c.t, conv.SendToolResult(ctx, mxReviewCall.ID, map[string]any{"approved": true}))
		c.sendFailed(conv.ContinueDuplex(ctx))
		return c.duplexObs(sess, 1, conv)
	}},
}
