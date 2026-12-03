package sdk

import (
	"net/http"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	a2aserver "github.com/AltairaLabs/PromptKit/server/a2a/v2"
)

// Type aliases for backwards compatibility — re-exported from server/a2a.

// A2ATaskStore is the task persistence interface.
type A2ATaskStore = a2aserver.TaskStore

// InMemoryA2ATaskStore is a concurrency-safe in-memory TaskStore.
type InMemoryA2ATaskStore = a2aserver.InMemoryTaskStore

// A2AServer is the A2A-protocol HTTP server.
type A2AServer = a2aserver.Server

// A2AServerOption configures an A2AServer.
type A2AServerOption = a2aserver.Option

// A2AConversationOpener creates or retrieves a conversation for a context ID.
type A2AConversationOpener = a2aserver.ConversationOpener

// A2AOutputURIResolver returns the URI from which a client fetches a file a
// tool presented (see [WithA2AOutputURIResolver]).
type A2AOutputURIResolver = a2aserver.OutputURIResolver

// A2ARequestConversationOpener creates a conversation for a context ID, given
// the HTTP request that opens it.
type A2ARequestConversationOpener = a2aserver.RequestConversationOpener

// Re-exported constructors and sentinel errors.
var (
	NewInMemoryA2ATaskStore = a2aserver.NewInMemoryTaskStore

	ErrTaskNotFound      = a2aserver.ErrTaskNotFound
	ErrTaskAlreadyExists = a2aserver.ErrTaskAlreadyExists
	ErrInvalidTransition = a2aserver.ErrInvalidTransition
	ErrTaskTerminal      = a2aserver.ErrTaskTerminal
)

// NewA2AServer creates a new A2A server with the given opener and options.
func NewA2AServer(opener A2AConversationOpener, opts ...A2AServerOption) *A2AServer {
	return a2aserver.NewServer(opener, opts...)
}

// NewA2AServerFor creates a new A2A server for conversations that act for
// the caller of each request (see [A2ACallerOpener] and
// a2aserver.NewServerFor). callerID identifies the caller of a request; a
// context's conversation belongs to the caller who opened it, and a message
// from another caller naming that context is refused. Tasks are scoped to
// the caller that created them, as with a2aserver.WithTaskOwner.
func NewA2AServerFor(
	callerID func(*http.Request) string, opener A2ARequestConversationOpener, opts ...A2AServerOption,
) *A2AServer {
	return a2aserver.NewServerFor(callerID, opener, opts...)
}

// Re-exported option functions with backwards-compatible names.

// WithA2ACard sets the agent card served at /.well-known/agent-card.json.
func WithA2ACard(card *a2a.AgentCard) A2AServerOption {
	return a2aserver.WithCard(card)
}

// WithA2APort sets the TCP port for ListenAndServe.
func WithA2APort(port int) A2AServerOption {
	return a2aserver.WithPort(port)
}

// WithA2ATaskStore sets a custom task store.
func WithA2ATaskStore(store A2ATaskStore) A2AServerOption {
	return a2aserver.WithTaskStore(store)
}

// WithA2AReadTimeout sets the read timeout.
func WithA2AReadTimeout(d time.Duration) A2AServerOption {
	return a2aserver.WithReadTimeout(d)
}

// WithA2AWriteTimeout sets the write timeout.
func WithA2AWriteTimeout(d time.Duration) A2AServerOption {
	return a2aserver.WithWriteTimeout(d)
}

// WithA2AIdleTimeout sets the idle timeout.
func WithA2AIdleTimeout(d time.Duration) A2AServerOption {
	return a2aserver.WithIdleTimeout(d)
}

// WithA2AMaxBodySize sets the max body size.
func WithA2AMaxBodySize(n int64) A2AServerOption {
	return a2aserver.WithMaxBodySize(n)
}

// WithA2ATaskTTL sets the task TTL for eviction.
func WithA2ATaskTTL(d time.Duration) A2AServerOption {
	return a2aserver.WithTaskTTL(d)
}

// WithA2AConversationTTL sets the conversation TTL for eviction.
func WithA2AConversationTTL(d time.Duration) A2AServerOption {
	return a2aserver.WithConversationTTL(d)
}

// WithA2AOutputURIResolver sets how the server turns a file a tool presented
// ([Response.Outputs]) into the URI of the task artifact's file part. Without
// one, or when it fails, the artifact describes the file in a data part (see
// a2aserver.WithOutputURIResolver).
func WithA2AOutputURIResolver(resolve A2AOutputURIResolver) A2AServerOption {
	return a2aserver.WithOutputURIResolver(resolve)
}
