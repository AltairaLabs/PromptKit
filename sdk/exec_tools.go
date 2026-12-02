package sdk

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

const serverRuntime = "server"

// execExecutors returns the executors the conversation's exec bindings
// (RuntimeConfig spec.tools.<name>.exec) run on: the exec executor, and the
// server executor when a binding's runtime is "server". The catalog applies
// the bindings to its definitions (toolset.Sources.ExecBindings), so no
// registry descriptor is changed (#2956). The server executor is kept on the
// conversation, which stops its processes when it closes.
func (c *Conversation) execExecutors() []tools.Executor {
	if len(c.config.execToolConfigs) == 0 {
		return nil
	}
	var hasExec, hasServer bool
	for _, cfg := range c.config.execToolConfigs {
		if cfg.Runtime == serverRuntime {
			hasServer = true
		} else {
			hasExec = true
		}
	}
	var out []tools.Executor
	if hasExec {
		out = append(out, &tools.ExecExecutor{})
	}
	if hasServer {
		se := &tools.ServerExecutor{}
		c.serverExecutor = se
		out = append(out, se)
	}
	return out
}
