package filterchain

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/kanurag94/go-reverse-proxy/pkg/config"
	"github.com/kanurag94/go-reverse-proxy/pkg/hook"
)

// Chain holds one listener's plugins, loaded from its config. It has a filter
// factory for each configured hook, in order.
type Chain struct {
	factories []hook.FilterFactory
}

// Load creates the filter factories of the hooks configured on listener, in
// order, from the plugins registered with hook.Register. It returns an error if
// a hook names an unregistered plugin or its plugin fails to create a factory,
// after destroying the factories already created.
func Load(listener string, hooks []config.Hook) (*Chain, error) {
	c := &Chain{}
	for i, h := range hooks {
		factory, err := newFilterFactory(listener, h)
		if err != nil {
			c.Close()
			return nil, fmt.Errorf("hook %d %q: %w", i, h.Name, err)
		}
		c.factories = append(c.factories, factory)
	}
	return c, nil
}

// newFilterFactory creates a filter factory from h's config, using the plugin
// registered under h.Name. It returns an error if no such plugin is registered.
func newFilterFactory(listener string, h config.Hook) (hook.FilterFactory, error) {
	plugin, ok := hook.Lookup(h.Name)
	if !ok {
		return nil, errors.New("not registered")
	}
	return plugin.Create(listener, h.Config)
}

// Handler returns next wrapped in c's filters.
func (c *Chain) Handler(next http.Handler) http.Handler {
	return New(next, c.factories...)
}

// Close destroys c's filter factories. Call it once nothing is served through c.
func (c *Chain) Close() {
	for _, factory := range c.factories {
		factory.OnDestroy()
	}
}
