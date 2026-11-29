# go-reverse-proxy

A reverse proxy in Go with a built-in HTTP cache, TLS Bumping, Passthrough and plugin ecosystem.

## Install

Needs Go 1.27.4 or later.

```sh
git clone https://github.com/kanurag94/go-reverse-proxy
cd go-reverse-proxy
make build
```

This puts the binary in `bin/proxy`.

## Run

```sh
bin/proxy -config examples/config.json
```

A sample config:

```json
{
  "admin": {"address": "127.0.0.1:9901"},
  "listeners": [{
    "name": "public",
    "address": "127.0.0.1:8080",
    "hosts": [{
      "name": "web",
      "domains": ["example.local"],
      "routes": [{"prefix": "/", "upstream": "web"}]
    }]
  }],
  "upstreams": [{
    "name": "web",
    "endpoints": ["http://127.0.0.1:9002"],
    "cache": {"enabled": true}
  }]
}
```

```sh
$ curl -si -H 'Host: example.local' localhost:8080/ | grep Cache-Status
Cache-Status: go-reverse-proxy; fwd=uri-miss
$ curl -si -H 'Host: example.local' localhost:8080/ | grep Cache-Status
Cache-Status: go-reverse-proxy; hit; ttl=59
```

The second request is a hit because the upstream sent `Cache-Control: max-age=60`.

Config file updates are watched. If the new config is broken it logs the error and keeps the old one. Changing a listener's address or TLS setup currently needs a restart.

Cache counters are at `GET /stats` on the admin address:

```sh
$ curl -s localhost:9901/stats
{"cache":{"entries":1,"bytes":171,"evictions":0,"upstreams":{"web":{"hit":2,"stored":1,"uri-miss":1}}}}
```

## Config

| Key | |
|---|---|
| `listeners[].address` | where to listen |
| `listeners[].tls` | certificates to terminate TLS with, picked by SNI |
| `listeners[].bump` | terminate TLS for the listener's domains with certs minted from a local CA; other TLS passes through |
| `listeners[].connect` | act as an `HTTPS_PROXY` (loopback only) |
| `listeners[].proxy_protocol` | expect a PROXY protocol v2 header (loopback only) |
| `listeners[].hooks` | plugins to run, in order |
| `routes[]` | `prefix`, optional `methods` and `headers`, and the `upstream` |
| `upstreams[].lb_policy` | `round_robin` (default) or `failover` |
| `upstreams[].cache` | `{"enabled": true}`; `private_headers` for headers that identify a user |
| `cache` | `max_size` (64 MiB) and `max_response_size` (1 MiB) |

Upstreams also take `health`, `timeouts`, `retries`, `h2c`, `dns_refresh` and
`tls`. All keys and defaults are in [docs/design.md](docs/design.md#configuration-reference).

## Hooks/ Plugins

Plugins register with `pkg/hook`. A sample plugin that rejects requests without an API key:

```go
package apikey

import (
	"net/http"

	"github.com/kanurag94/go-reverse-proxy/pkg/hook"
)

func init() { hook.Register("apikey", plugin{}) }

type plugin struct{}

func (plugin) Create(listener string, config []byte) (hook.FilterFactory, error) {
	return factory{}, nil
}

type factory struct{}

func (factory) Create(h hook.Handle) hook.Filter { return &filter{h: h} }
func (factory) OnDestroy()                       {}

type filter struct {
	hook.PassThroughFilter
	h hook.Handle
}

func (f *filter) OnRequestHeaders(hdr http.Header, _ bool) hook.Status {
	if hdr.Get("X-Api-Key") == "" {
		f.h.SendLocalReply(http.StatusUnauthorized, nil, nil)
	}
	return hook.Continue
}
```

```go
package main

import (
	"context"
	"log"
	"os"
	"os/signal"

	_ "example.com/myproxy/apikey"

	"github.com/kanurag94/go-reverse-proxy/pkg/server"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := server.Run(ctx, "config.json")
	stop()
	if err != nil {
		log.Fatal(err)
	}
}
```

Turn it on with `"hooks": [{"name": "apikey"}]` on a listener.

## Design

See [docs/design.md](docs/design.md).

![request path](docs/diagrams/overview.svg)

![cache](docs/diagrams/cache-flow.svg)

More in [docs/diagrams](docs/diagrams).
