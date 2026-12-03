package stage

import (
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// presentedCollector gathers the files a composition's steps present during
// one execution, in the order the steps' calls presented them: a tool step's
// call, and each call of a prompt or agent step's tool loop. Steps of a
// parallel group add to it from their own goroutines.
type presentedCollector struct {
	mu      sync.Mutex
	outputs []types.PresentedOutput
}

// add records outputs a step's call presented. A nil collector (an executor a
// host built without a composition stage) records nothing.
func (c *presentedCollector) add(outputs []types.PresentedOutput) {
	if c == nil || len(outputs) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outputs = append(c.outputs, outputs...)
}

// take returns what was recorded and starts over, for the next execution.
func (c *presentedCollector) take() []types.PresentedOutput {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.outputs
	c.outputs = nil
	return out
}

// addFromMessages records the outputs each tool result among msgs presented,
// in order: the transcript of a prompt or agent step's tool loop.
func (c *presentedCollector) addFromMessages(msgs []types.Message) {
	for i := range msgs {
		if tr := msgs[i].ToolResult; tr != nil {
			c.add(tr.Outputs)
		}
	}
}
