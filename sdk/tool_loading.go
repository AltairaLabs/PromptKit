package sdk

import (
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

// ToolLoadingMode is how a conversation's tools array followed a change to
// what the model may call.
//
// Deprecated: WithToolLoading is ignored; see it.
type ToolLoadingMode string

const (
	// ToolLoadingRebuild sent each provider call the tools the model may
	// call on it.
	//
	// Deprecated: WithToolLoading is ignored; see it.
	ToolLoadingRebuild ToolLoadingMode = "rebuild"
	// ToolLoadingStable sent every provider call of the conversation the
	// same tools array, and narrowed what the model may call on each call
	// without changing it.
	//
	// Deprecated: WithToolLoading is ignored; see it.
	ToolLoadingStable ToolLoadingMode = "stable"
)

// ToolLoading configured how the conversation built the tools array it sent
// the provider (WithToolLoading).
//
// Deprecated: WithToolLoading is ignored; see it.
type ToolLoading struct {
	// Mode is the mode; empty is ToolLoadingRebuild.
	Mode ToolLoadingMode
}

// WithToolLoading accepted how the conversation built the tools array it
// sends the provider. It is ignored, and logs a warning when Mode is set: the
// tools array is the conversation's toolset, which holds the state's tools,
// with skill tools appended as skills activate, and what the model may call is
// narrowed beside it on every call, as ToolLoadingStable did. An
// unknown mode is still an error.
//
// Deprecated: the tools array is always the conversation's toolset; remove
// the option.
func WithToolLoading(loading ToolLoading) Option {
	return func(_ *config) error {
		switch loading.Mode {
		case "":
			return nil
		case ToolLoadingRebuild, ToolLoadingStable:
			warnToolLoadingIgnored(string(loading.Mode))
			return nil
		}
		return fmt.Errorf("tool loading mode %q: want %q or %q", loading.Mode, ToolLoadingRebuild, ToolLoadingStable)
	}
}

// warnToolLoadingIgnored logs that a tool loading mode is set and ignored.
func warnToolLoadingIgnored(mode string) {
	logger.Warn("tool_loading mode is deprecated and ignored: the tools array is the conversation's toolset, "+
		"and what the model may call is narrowed beside it", "mode", mode)
}
