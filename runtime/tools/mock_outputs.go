package tools

import (
	"context"
	"encoding/base64"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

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

// presentMockOutputs returns the outputs a mock run of descriptor presents,
// in order: an ID output as it is, and a File output stored in store, under
// the run, session and conversation the call is made in (origin), and
// presented as its reference. nil when the tool declares none.
func presentMockOutputs(
	ctx context.Context, store storage.MediaStorageService, descriptor *ToolDescriptor, origin CallOrigin,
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
		presented, err := storeMockOutputFile(ctx, store, o, i, origin)
		if err != nil {
			return nil, fmt.Errorf("mock_outputs[%d] (file %s): %w", i, o.File, err)
		}
		out[i] = presented
	}
	return out, nil
}

// storeMockOutputFile reads o.File, stores it in store under origin's IDs and
// returns the output that presents it. index is the output's place in the
// tool's list. An ID origin leaves empty is passed empty: a store whose
// organization needs it refuses the file.
func storeMockOutputFile(
	ctx context.Context, store storage.MediaStorageService, o *MockOutput, index int, origin CallOrigin,
) (types.PresentedOutput, error) {
	if store == nil {
		return types.PresentedOutput{}, ErrMockOutputStorageRequired
	}
	path := filepath.Clean(o.File)
	data, err := os.ReadFile(path)
	if err != nil {
		return types.PresentedOutput{}, err
	}
	mimeType := mockOutputMIMEType(o.MIMEType, path, data)
	size := int64(len(data))
	encoded := base64.StdEncoding.EncodeToString(data)
	ref, err := store.StoreMedia(ctx,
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

// mockOutputMIMEType is declared when set, else the type of path's extension,
// else the type data sniffs as.
func mockOutputMIMEType(declared, path string, data []byte) string {
	if declared != "" {
		return declared
	}
	if byExt := mime.TypeByExtension(filepath.Ext(path)); byExt != "" {
		return byExt
	}
	return http.DetectContentType(data)
}
