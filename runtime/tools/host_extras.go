package tools

import "github.com/AltairaLabs/PromptKit/runtime/v2/types"

// HostExtras is [types.HostExtras]: the top-level fields from a tool
// invocation's args that fell outside the executor's typed schema. It is
// defined in types so that packages below tools, such as events, can carry
// it.
type HostExtras = types.HostExtras
