package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// MockOutputPresenter is implemented by an executor that presents a mock
// tool's declared outputs (ToolDescriptor.MockOutputs) for a call made in
// origin. MockStaticExecutor and MockScriptedExecutor present an ID output as
// it is and fail a File output (ErrMockOutputStorageRequired); the executors
// runtime/tools/mockmedia's Install registers store a File output in media
// storage and present the reference it returns. A RepositoryToolExecutor
// presents the tool's mock outputs through its base executor when the base
// implements it.
type MockOutputPresenter interface {
	PresentMockOutputs(ctx context.Context, descriptor *ToolDescriptor, origin CallOrigin) ([]types.PresentedOutput, error)
}

// validateMockOutputs checks that every output descriptor declares sets
// exactly one of ID and File.
func validateMockOutputs(descriptor *ToolDescriptor) error {
	for i := range descriptor.MockOutputs {
		o := &descriptor.MockOutputs[i]
		if hasID, hasFile := strings.TrimSpace(o.ID) != "", strings.TrimSpace(o.File) != ""; hasID == hasFile {
			return fmt.Errorf("mock_outputs[%d]: %w", i, ErrMockOutputSource)
		}
	}
	return nil
}

// presentMockOutputIDs returns the outputs a mock run of descriptor presents
// when it can store no file: each ID output as it is, in order. A File output
// fails with ErrMockOutputStorageRequired. nil when the tool declares none.
func presentMockOutputIDs(descriptor *ToolDescriptor) ([]types.PresentedOutput, error) {
	if len(descriptor.MockOutputs) == 0 {
		return nil, nil
	}
	out := make([]types.PresentedOutput, len(descriptor.MockOutputs))
	for i := range descriptor.MockOutputs {
		o := &descriptor.MockOutputs[i]
		if strings.TrimSpace(o.File) != "" {
			return nil, fmt.Errorf("mock_outputs[%d] (file %s): %w", i, o.File, ErrMockOutputStorageRequired)
		}
		out[i] = types.PresentedOutput{ID: o.ID, Filename: o.Filename, MIMEType: o.MIMEType, SizeBytes: o.SizeBytes}
	}
	return out, nil
}
