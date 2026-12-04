package sdk

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A client tool deferred to the caller on a duplex turn holds the turn; the
// caller's SendToolResult and ContinueDuplex carry the answer to the model.
// On a unary turn the same hold is what the "Resume after a client tool"
// entries drive.
const mxDeferUnary = "a unary turn's deferred client tool is answered by Resume: the Resume entries drive that hold"

var _ = mxRegister(&mxFeature{
	name: "DeferClientTool answered on a duplex turn",
	notApplicable: map[string]string{
		"kind:unary": mxDeferUnary, "kind:resumed": mxDeferUnary, "kind:workflow": mxDeferUnary,
		"kind:composition": mxDeferUnary, "kind:remote": mxDeferUnary,
	},
	pack: func(p mxPack) { mxToolsDefine(p, "mxt_loc") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		conv.DeferClientTool("mxt_loc")
		if conv.mode != DuplexMode {
			return
		}
		rec := mxToolsRec(env)
		go func() {
			ctx := context.Background()
			deadline := time.Now().Add(mxWait)
			for time.Now().Before(deadline) {
				for _, m := range conv.Messages(ctx) {
					for _, tc := range m.ToolCalls {
						if tc.ID == "mxt-loc" {
							err := conv.SendToolResult(ctx, "mxt-loc", map[string]any{"lat": 2.5})
							if err == nil {
								err = conv.ContinueDuplex(ctx)
							}
							rec.mu.Lock()
							rec.heldErr = err
							rec.mu.Unlock()
							return
						}
					}
				}
				time.Sleep(mxTick)
			}
		}()
	},
	calls: []types.MessageToolCall{mxToolsCall("mxt-loc", "mxt_loc", 1)},
	check: func(t *testing.T, obs *mxObs) {
		rec := mxToolsRec(obs.env)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		assert.NoError(t, rec.heldErr)
		assert.JSONEq(t, `{"lat":2.5}`, obs.results["mxt-loc"])
	},
})
