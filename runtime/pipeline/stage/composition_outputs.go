package stage

import (
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// turnCollector gathers, during one execution of a composition, what its reply
// carries of its steps: the files they present, in the order their calls
// presented them (a tool step's call, and each call of a prompt or agent step's
// tool loop), and what their model calls cost. A failed attempt's messages do
// not all reach it, so what one spent before a retry can be missing.
// Steps of a parallel group add to it from their own goroutines.
type turnCollector struct {
	mu      sync.Mutex
	outputs []types.PresentedOutput
	costs   []*types.CostInfo
}

// add records outputs a step's call presented. A nil collector (an executor a
// host built without a composition stage) records nothing.
func (c *turnCollector) add(outputs []types.PresentedOutput) {
	if c == nil || len(outputs) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outputs = append(c.outputs, outputs...)
}

// take returns what was recorded and starts over, for the next execution. The
// cost is nil when no step called a model, and names a provider and model only
// when every call used the same.
func (c *turnCollector) take() ([]types.PresentedOutput, *types.CostInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	outputs, costs := c.outputs, c.costs
	c.outputs, c.costs = nil, nil
	if len(costs) == 0 {
		return outputs, nil
	}
	total := base.AggregateCost(costs...)
	for _, c := range costs {
		if c.ProviderName != total.ProviderName || c.Model != total.Model {
			// AggregateCost names the first call's; this total is no one model's.
			total.ProviderName, total.Model = "", ""
			break
		}
	}
	return outputs, &total
}

// addCost records what one model call of a step cost.
func (c *turnCollector) addCost(cost *types.CostInfo) {
	if c == nil || cost == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.costs = append(c.costs, cost)
}

// addFromMessages records the cost of each message, and the outputs each tool
// result presented, in order: the transcript of a prompt or agent step's tool
// loop.
func (c *turnCollector) addFromMessages(msgs []types.Message) {
	for i := range msgs {
		c.addCost(msgs[i].CostInfo)
		if tr := msgs[i].ToolResult; tr != nil {
			c.add(tr.Outputs)
		}
	}
}
