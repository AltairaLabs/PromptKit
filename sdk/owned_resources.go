package sdk

import (
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// own records a resource the options built for the conversation (a TTS, STT,
// embedding, rerank or inference provider, a runtime config's sandbox), so
// the conversation closes it when it is done with it. A resource with no
// Close needs nothing. A config the options are only read into (peekOptions)
// builds no such resource.
func (c *config) own(resource any) {
	if closer, ok := resource.(io.Closer); ok {
		c.built = append(c.built, closer)
	}
}

// closeBuiltStateStore closes the state store the options built, if any, and
// forgets it: an option that sets another store replaces it.
func (c *config) closeBuiltStateStore() {
	if c.stateStoreCloser != nil {
		_ = c.stateStoreCloser.Close()
		c.stateStoreCloser = nil
	}
}

// closeBuilt closes what the options built when no conversation takes it:
// an open refused before the conversation existed, or a config only read.
// Of the providers in the pool only those the options built are closed: the
// pool holds the host's own providers (WithProvider) too, which a refused
// open leaves to the host.
func (c *config) closeBuilt() {
	if c == nil {
		return
	}
	for _, p := range c.builtPool {
		_ = p.Close()
	}
	for _, closer := range c.built {
		_ = closer.Close()
	}
	c.built, c.builtPool = nil, nil
	c.closeBuiltStateStore()
}

// ownedResources is what a conversation closes when it is done: the provider
// pool and what its options built. A fork shares its parent's (Fork), so they
// are closed once, when the last conversation holding them closes.
type ownedResources struct {
	mu      sync.Mutex
	refs    int
	closers []io.Closer
	pool    *providers.Registry
	// builtPool is the pool's providers the options built: a refused open
	// closes those, and leaves the host's own (WithProvider) to the host.
	builtPool []providers.Provider
	// borrowed leaves the host's providers open (config.borrows).
	borrowed bool
}

// sharedUse counts a conversation and its forks, which share the MCP servers and capabilities:
// the last of them to close closes those.
type sharedUse struct {
	mu   sync.Mutex
	refs int // those besides the first
}

func (u *sharedUse) acquire() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.refs++
}

// release reports whether the last one has let go. Nil is not shared.
func (u *sharedUse) release() bool {
	if u == nil {
		return true
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.refs--
	return u.refs < 0
}

// newOwnedResources takes over what cfg's options built, and its pool. cfg
// no longer holds them: closeBuilt on it then closes nothing.
func newOwnedResources(cfg *config) *ownedResources {
	o := &ownedResources{
		refs: 1, closers: cfg.built, pool: cfg.providers, builtPool: cfg.builtPool, borrowed: cfg.borrows,
	}
	if cfg.stateStoreCloser != nil {
		o.closers = append(o.closers, cfg.stateStoreCloser)
	}
	cfg.built, cfg.builtPool, cfg.stateStoreCloser = nil, nil, nil
	return o
}

// acquire takes another reference, for a fork. It reports false once the
// resources were closed.
func (o *ownedResources) acquire() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.refs == 0 {
		return false
	}
	o.refs++
	return true
}

// release drops a reference; the last one closes the resources, returning
// what failed to close.
func (o *ownedResources) release() error {
	if o != nil && o.borrowed {
		return o.releaseRefused()
	}
	closers, pool, _ := o.drop()
	return closeOwned(closers, pool)
}

// releaseRefused is release for a conversation whose open was refused: the
// host never received it, so of the pool only what the options built is
// closed, and the host's own providers are left to the host.
func (o *ownedResources) releaseRefused() error {
	closers, _, built := o.drop()
	for _, p := range built {
		closers = append(closers, io.Closer(p))
	}
	return closeOwned(closers, nil)
}

// drop drops a reference and, for the last, hands over what to close.
func (o *ownedResources) drop() ([]io.Closer, *providers.Registry, []providers.Provider) {
	if o == nil {
		return nil, nil, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.refs == 0 {
		return nil, nil, nil
	}
	o.refs--
	if o.refs > 0 {
		return nil, nil, nil
	}
	closers, pool, built := o.closers, o.pool, o.builtPool
	o.closers, o.pool, o.builtPool = nil, nil, nil
	return closers, pool, built
}

// closeOwned closes the pool, then closers, returning what failed.
func closeOwned(closers []io.Closer, pool *providers.Registry) error {
	var errs []error
	if pool != nil {
		if err := pool.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close provider pool: %w", err))
		}
	}
	for _, closer := range closers {
		if err := closer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
