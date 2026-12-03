// Package mockmedia gives a tool registry's mock tools media storage: a mock
// output that names a file (tools.MockOutput.File) is read on each run,
// stored in a storage.MediaStorageService and presented as the reference the
// storage returns.
//
// It lives apart from runtime/tools so that tools does not import storage.
// Install it on the registry a host runs tools on; sdk.WithMediaStorage
// installs it on each conversation's registry.
package mockmedia

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Install replaces reg's mock executors (tools.MockStaticExecutor and
// tools.MockScriptedExecutor) with ones that store each file output in store,
// under the run, session and conversation the call is made in
// (tools.ToolCall.Origin), and present the reference store returns, with the
// stored byte count, the entry's filename or the file's base name, and the
// entry's MIME type, else the extension's type, else the sniffed content
// type. A file is read as mock_result_file is: a relative path resolves
// against the working directory. They run and present everything else as the
// executors they replace do.
//
// It registers them with reg.RegisterExecutor, so on a registry made with
// Child they are the child's own and the parent keeps its executors. A
// registry derived from reg (Child, Fork, Detached, DetachedCopy) takes them.
// A nil store installs the plain mock executors, which fail a file output
// (tools.ErrMockOutputStorageRequired). A nil reg is ignored.
func Install(reg *tools.Registry, store storage.MediaStorageService) {
	if reg == nil {
		return
	}
	if store == nil {
		reg.RegisterExecutor(tools.NewMockStaticExecutor())
		reg.RegisterExecutor(tools.NewMockScriptedExecutor())
		return
	}
	reg.RegisterExecutor(&storingExecutor{mockExecutor: tools.NewMockStaticExecutor(), store: store})
	reg.RegisterExecutor(&storingExecutor{mockExecutor: tools.NewMockScriptedExecutor(), store: store})
}

// mockExecutor is what storingExecutor takes from the mock executor it wraps:
// its name and its synchronous runs.
type mockExecutor interface {
	tools.Executor
	ExecuteMultimodal(
		ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
	) (json.RawMessage, []types.ContentPart, error)
}

// storingExecutor is a mock executor that stores its file outputs in store.
type storingExecutor struct {
	mockExecutor
	store storage.MediaStorageService
}

// ExecuteAsync implements tools.AsyncToolExecutor: it knows no call, so file
// outputs are stored with no run, session or conversation.
func (e *storingExecutor) ExecuteAsync(
	ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	return e.ExecuteCallAsync(ctx, descriptor, tools.ToolCall{Args: args})
}

// ExecuteCallAsync implements tools.AsyncCallExecutor: the mock's result and
// parts with the outputs the tool declares, file outputs stored under the
// call's origin. It never suspends a call. A call that fails, or whose file
// output cannot be read or stored, returns the error and presents nothing.
func (e *storingExecutor) ExecuteCallAsync(
	ctx context.Context, descriptor *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	result, parts, err := e.ExecuteMultimodal(ctx, descriptor, call.Args)
	if err != nil {
		return nil, err
	}
	outputs, err := e.PresentMockOutputs(ctx, descriptor, call.Origin)
	if err != nil {
		return nil, err
	}
	return &tools.ToolExecutionResult{
		Status:  tools.ToolStatusComplete,
		Content: result,
		Parts:   parts,
		Outputs: outputs,
	}, nil
}

// PresentMockOutputs implements tools.MockOutputPresenter: the outputs a mock
// run of descriptor presents, in order: an ID output as it is, and a File
// output stored under origin and presented as its reference. nil when the
// tool declares none.
func (e *storingExecutor) PresentMockOutputs(
	ctx context.Context, descriptor *tools.ToolDescriptor, origin tools.CallOrigin,
) ([]types.PresentedOutput, error) {
	if len(descriptor.MockOutputs) == 0 {
		return nil, nil
	}
	out := make([]types.PresentedOutput, len(descriptor.MockOutputs))
	for i := range descriptor.MockOutputs {
		o := &descriptor.MockOutputs[i]
		if strings.TrimSpace(o.File) == "" {
			out[i] = types.PresentedOutput{ID: o.ID, Filename: o.Filename, MIMEType: o.MIMEType, SizeBytes: o.SizeBytes}
			continue
		}
		presented, err := e.storeFile(ctx, o, i, origin)
		if err != nil {
			return nil, fmt.Errorf("mock_outputs[%d] (file %s): %w", i, o.File, err)
		}
		out[i] = presented
	}
	return out, nil
}

// storeFile reads o.File, stores it under origin's IDs and returns the output
// that presents it. index is the output's place in the tool's list. An ID
// origin leaves empty is passed empty: a store whose organization needs it
// refuses the file.
func (e *storingExecutor) storeFile(
	ctx context.Context, o *tools.MockOutput, index int, origin tools.CallOrigin,
) (types.PresentedOutput, error) {
	path := filepath.Clean(o.File)
	data, err := os.ReadFile(path)
	if err != nil {
		return types.PresentedOutput{}, err
	}
	mimeType := mimeTypeOf(o.MIMEType, path, data)
	size := int64(len(data))
	encoded := base64.StdEncoding.EncodeToString(data)
	ref, err := e.store.StoreMedia(ctx,
		&types.MediaContent{Data: &encoded, FilePath: &path, MIMEType: mimeType},
		&storage.MediaMetadata{
			RunID:          origin.RunID,
			ConversationID: origin.ConversationID,
			SessionID:      origin.SessionID,
			PartIdx:        index,
			MIMEType:       mimeType,
			SizeBytes:      size,
			Timestamp:      time.Now(),
		})
	if err != nil {
		return types.PresentedOutput{}, fmt.Errorf("storing it: %w", err)
	}
	filename := o.Filename
	if filename == "" {
		filename = filepath.Base(path)
	}
	return types.PresentedOutput{ID: string(ref), Filename: filename, MIMEType: mimeType, SizeBytes: size}, nil
}

// mimeTypeOf is declared when set, else the type of path's extension, else
// the type data sniffs as.
func mimeTypeOf(declared, path string, data []byte) string {
	if declared != "" {
		return declared
	}
	if byExt := mime.TypeByExtension(filepath.Ext(path)); byExt != "" {
		return byExt
	}
	return http.DetectContentType(data)
}
