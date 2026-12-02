package sdk

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// Retry schedule for a server whose tools could not be listed: the delay
// starts at mcpRetryBase and grows by mcpRetryBackoff up to mcpRetryMax.
// Each attempt is bounded by mcpRetryAttemptTimeout.
const (
	mcpRetryBase           = time.Second
	mcpRetryBackoff        = 2
	mcpRetryMax            = time.Minute
	mcpRetryAttemptTimeout = 30 * time.Second
)

// mcpToolSync passes the servers' tool listings to the conversations over one
// MCP registry: a conversation and its forks share one. It keeps each
// server's latest successful listing, and retries a server whose tools could
// not be listed. Each conversation decides what a listing means to it
// (Conversation.takeMCPListing): the first successful listing of a server is
// the conversation's snapshot of it, and a later one is held for sessions
// that start afterwards (#2958).
type mcpToolSync struct {
	servers   mcp.Registry
	retryBase time.Duration
	retryMax  time.Duration

	mu sync.Mutex
	// sessions are the conversations that take this registry's listings.
	sessions map[*Conversation]struct{}
	// latest is each server's latest successful listing, unfiltered.
	latest   map[string][]mcp.Tool
	retrying map[string]bool
	stop     chan struct{}
	stopped  bool
}

func newMCPToolSync(servers mcp.Registry) *mcpToolSync {
	return &mcpToolSync{
		servers:   servers,
		retryBase: mcpRetryBase,
		retryMax:  mcpRetryMax,
		sessions:  make(map[*Conversation]struct{}),
		latest:    make(map[string][]mcp.Tool),
		retrying:  make(map[string]bool),
		stop:      make(chan struct{}),
	}
}

// retry lists serverName's tools again in the background until the server
// answers, then passes the listing to every tracked conversation. Without
// this, a server that could not be listed when a conversation opened would
// have no tools for the conversation's life.
func (s *mcpToolSync) retry(serverName string) {
	s.mu.Lock()
	if s.stopped || s.retrying[serverName] {
		s.mu.Unlock()
		return
	}
	s.retrying[serverName] = true
	s.mu.Unlock()

	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.retrying, serverName)
			s.mu.Unlock()
		}()
		delay := s.retryBase
		for attempt := 1; ; attempt++ {
			timer := time.NewTimer(delay)
			select {
			case <-s.stop:
				timer.Stop()
				return
			case <-timer.C:
			}
			serverTools, err := s.list(serverName)
			if err == nil {
				logger.Info("mcp tools listed after an earlier failure to list them",
					"server", serverName, "attempt", attempt, "tools", len(serverTools))
				s.listed(serverName, serverTools)
				return
			}
			logger.Debug("mcp tools still cannot be listed; retrying", "server", serverName, "attempt", attempt, "error", err)
			delay = min(delay*mcpRetryBackoff, s.retryMax)
		}
	}()
}

// list asks one server for its tools.
func (s *mcpToolSync) list(serverName string) ([]mcp.Tool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), mcpRetryAttemptTimeout)
	defer cancel()
	client, err := s.servers.GetClient(ctx, serverName)
	if err != nil {
		return nil, err
	}
	return client.ListTools(ctx)
}

// close stops retries, when the MCP registry is closed.
func (s *mcpToolSync) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped {
		s.stopped = true
		close(s.stop)
	}
}

// track adds a conversation that takes this registry's listings.
func (s *mcpToolSync) track(c *Conversation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[c] = struct{}{}
}

// untrack stops passing listings to a conversation, when it closes.
func (s *mcpToolSync) untrack(c *Conversation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, c)
}

// toolsChanged is the MCP registry's OnToolsChanged: a server reported a
// new tool list.
func (s *mcpToolSync) toolsChanged(serverName string, serverTools []mcp.Tool) {
	s.listed(serverName, serverTools)
}

// listed records a server's successful listing and passes it to every
// tracked conversation.
func (s *mcpToolSync) listed(serverName string, serverTools []mcp.Tool) {
	s.mu.Lock()
	s.latest[serverName] = serverTools
	sessions := make([]*Conversation, 0, len(s.sessions))
	for c := range s.sessions {
		sessions = append(sessions, c)
	}
	s.mu.Unlock()
	for _, c := range sessions {
		c.takeMCPListing(serverName, serverTools)
	}
}

// record records a server's successful listing that one conversation took
// itself, when it opened, without passing it to the others.
func (s *mcpToolSync) record(serverName string, serverTools []mcp.Tool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest[serverName] = serverTools
}

// provides reports whether serverName's latest listing has toolName (the
// server's own name for it). A server not listed yet counts as providing it.
func (s *mcpToolSync) provides(serverName, toolName string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	listed, ok := s.latest[serverName]
	if !ok {
		return true
	}
	return slices.ContainsFunc(listed, func(t mcp.Tool) bool { return t.Name == toolName })
}

// mcpToolName is the name a server's tool is offered under.
func mcpToolName(serverName, toolName string) string {
	return fmt.Sprintf("mcp__%s__%s", serverName, toolName)
}

// mcpDescriptors returns the descriptors of serverName's tools in listed,
// after the server's ToolFilter, sorted by name.
func mcpDescriptors(servers mcp.Registry, serverName string, listed []mcp.Tool) []*tools.ToolDescriptor {
	var filter *mcp.ToolFilter
	if servers != nil {
		if cfg, ok := servers.GetServerConfig(serverName); ok {
			filter = cfg.ToolFilter
		}
	}
	out := make([]*tools.ToolDescriptor, 0, len(listed))
	for i := range listed {
		tool := &listed[i]
		if filter != nil && !filter.Includes(tool.Name) {
			continue
		}
		// The runtime MCPExecutor strips the namespace and looks up the
		// owning server via mcp.Registry.toolIndex.
		d := &tools.ToolDescriptor{
			Name:        mcpToolName(serverName, tool.Name),
			Description: tool.Description,
			InputSchema: tool.InputSchema,
			// The executor checks structured results against it.
			OutputSchema: tool.OutputSchema,
			Mode:         "mcp",
		}
		d.Namespace, _ = tools.ParseToolName(d.Name)
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b *tools.ToolDescriptor) int { return strings.Compare(a.Name, b.Name) })
	return out
}
