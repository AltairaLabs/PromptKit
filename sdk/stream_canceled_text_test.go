package sdk

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	streamPkg "github.com/AltairaLabs/PromptKit/sdk/v2/stream"
)

// numberStreamer streams the numbers from 0, until it is canceled.
type numberStreamer struct{ *mock.Provider }

func (p *numberStreamer) SupportsStreaming() bool { return true }

func (p *numberStreamer) PredictStream(
	ctx context.Context, _ providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	out := make(chan providers.StreamChunk)
	go func() {
		defer close(out)
		said := ""
		for i := 0; i < 400; i++ {
			word := fmt.Sprintf("%d ", i)
			said += word
			select {
			case out <- providers.StreamChunk{Content: said, Delta: word}:
			case <-ctx.Done():
				out <- providers.StreamChunk{Content: said, Error: ctx.Err()}
				return
			}
		}
	}()
	return out, nil
}

// A caller that cancels and reads on gets the start of the reply, with no text left out of it.
func TestStream_CanceledTextHasNoHoles(t *testing.T) {
	count := strings.Builder{}
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&count, "%d ", i)
	}
	pack := filepath.Join(t.TempDir(), "p.json")
	require.NoError(t, os.WriteFile(pack, []byte(`{"id":"p","version":"1.0.0","prompts":{"chat":{"id":"chat","system_template":"Count."}}}`), 0o600))
	// text is what a caller reads that cancels after the third text.
	text := func(t *testing.T, read func(ctx context.Context, conv *Conversation, got func(string))) string {
		t.Helper()
		conv, err := Open(pack, "chat", WithSkipSchemaValidation(),
			WithProvider(&numberStreamer{mock.NewProvider("m", "m", false)}))
		require.NoError(t, err)
		defer conv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		said, texts := "", 0
		read(ctx, conv, func(s string) {
			said += s
			if texts++; texts == 3 {
				cancel()
			}
		})
		return said
	}
	for range 60 {
		said := text(t, func(ctx context.Context, conv *Conversation, got func(string)) {
			for c := range conv.Stream(ctx, "go") {
				if c.Type == ChunkText && c.Error == nil {
					got(c.Text)
				}
			}
		})
		require.True(t, strings.HasPrefix(count.String(), said), "Stream gave %q", said)
		said = text(t, func(ctx context.Context, conv *Conversation, got func(string)) {
			ch, err := conv.StreamRaw(ctx, "go")
			assert.NoError(t, err)
			for c := range ch {
				if c.Type == streamPkg.ChunkText && c.Error == nil {
					got(c.Text)
				}
			}
		})
		require.True(t, strings.HasPrefix(count.String(), said), "StreamRaw gave %q", said)

		_ = text(t, func(ctx context.Context, conv *Conversation, got func(string)) {
			err := streamPkg.Process(ctx, conv, "go", func(c streamPkg.Chunk) error {
				got(c.Text)
				return nil
			})
			assert.ErrorIs(t, err, context.Canceled, "a reply that was cut off is not a whole one")
		})
	}
}
