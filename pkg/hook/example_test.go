package hook_test

import (
	"encoding/json"
	"net/http"

	"github.com/kanurag94/go-reverse-proxy/pkg/hook"
)

// stamp is a plugin that adds a fixed header to every response. Its config is
// {"value": "..."}.
type stamp struct{}

func (stamp) Create(listener string, config []byte) (hook.FilterFactory, error) {
	var c struct{ Value string }
	if err := json.Unmarshal(config, &c); err != nil {
		return nil, err
	}
	return stampFactory(c.Value), nil
}

// stampFactory creates a stamping filter for each request.
type stampFactory string

func (f stampFactory) Create(hook.Handle) hook.Filter { return stampFilter{value: string(f)} }
func (stampFactory) OnDestroy()                       {}

// stampFilter adds the header. PassThroughFilter supplies the callbacks it leaves alone.
type stampFilter struct {
	hook.PassThroughFilter
	value string
}

func (f stampFilter) OnResponseHeaders(status int, h http.Header, endOfStream bool) hook.Status {
	h.Set("X-Stamp", f.value)
	return hook.Continue
}

// A plugin registers itself under the name a listener's hooks list uses:
//
//	"hooks": [{"name": "stamp", "config": {"value": "v1"}}]
func Example() {
	hook.Register("stamp", stamp{})
}
