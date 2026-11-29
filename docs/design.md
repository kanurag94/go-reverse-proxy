# Design

## The request path

![How a request flows](diagrams/overview.svg)

Note that the filters run before the cache, so that a filter can see responses. Filter changes in a response is not stored in cache.

## The cache

The cache follows RFC 9111 for a shared cache. It is off unless an upstream sets `"cache": {"enabled": true}`. All cached upstreams share one in-memory store, sized by the top-level `cache` key, and the store is kept across config reloads.

![How the cache decides](diagrams/cache-flow.svg)

### Keys and variants

Cache key = upstream's name + the request's `Host` (lowercase, no trailing dot) + request URI with its query:

```
web example.local/images/logo.png?v=3
```

The upstream's name is in the key so that a reload that points a route at a different upstream does not serve the old upstream's responses.

Each key holds one response per variant. If a response, for example, has `Vary: Accept-Language`, the English and French versions are stored side by side under the same key.

A lookup can find:
1. nothing for the key (`uri-miss`)
2. responses for the key but not this variant (`vary-miss`)
3. a hit-for-miss mark (below)
4. a stale response
5. or a fresh one.

### What gets stored

A response is stored only if:

- the request was a GET without `Cache-Control: no-store`;
- the status is cacheable by default: 200, 203, 204, 300, 301, 308, 404, 405, 410, 414 or 501;
- the response has no `no-store`, `private`, `Set-Cookie`, `Trailer` or `Vary: *`;
- it has a lifetime, or an `ETag` or `Last-Modified` to revalidate with;
- the body arrived complete and is no larger than `max_response_size`.

A request with `Authorization`, `Cookie` or one of the upstream's `private_headers` is stored only if the response says it can be shared, with `public`, `s-maxage` or `must-revalidate` (as per RFC).

The response streams to the client while the cache keeps a copy, so the client does not have to wait for the cache. If the copy gets too large or the client goes away, the copy is dropped. The client will still get the whole response.

A successful POST, PUT, DELETE or other unsafe request removes the stored entry for its URI (as per RFC).

### Freshness

- Lifetime = `s-maxage`, else `max-age`, else `Expires` minus `Date`
- `no-cache` means a lifetime of zero
- A response without a lifetime is stored only if it has a validator (ETag or Last Modified), and is revalidated on every use.
- Age = the `Age` it arrived with + time since its request was sent.

### Revalidation

When a stored response is stale and has a validator, the cache asks the upstream whether it changed instead of fetching it again. It sends `If-None-Match` with the stored `ETag` and `If-Modified-Since` with the stored `Last-Modified`.

- **304:** the stored response gets the new headers and a fresh age. The client gets a normal 200 with the stored body.
- **Anything else:** the new response goes to the client and replaces the stored one.

### Client conditional requests

If a client sends `If-None-Match` matching the stored `ETag`, or `If-Modified-Since` < `Last-Modified`, the cache can answer 304 itself.

`Range`, `If-Range`, `If-Match` and `If-Unmodified-Since` are not handled and currently go to the upstream.

### Serving stale responses

Two cool `Cache-Control` functionality which can serve stale cache:

- **`stale-while-revalidate=N`:** for N seconds past its lifetime, the stale response is served at once and a background request refreshes it.
- **`stale-if-error=N`:** for N seconds past its lifetime, if the upstream returns 500, 502, 503 or 504, or can't be reached, the stale response is served instead.

### Coalescing and hit-for-miss

When many requests miss on the same key at once, only the first goes to the upstream. The rest wait for it and are served from the store. Like a small leader election. If the first request finds out its response won't be stored, it lets the others go straight away.

When a response can't be stored because of its uncacheable headers such as `Set-Cookie`, waiting on it is pointless. The cache remembers that for 2 minutes, and requests for it go straight to the upstream without waiting.

### Cache stats

`GET /stats` on the admin address returns the number of entries, bytes used, evictions, and per-upstream counts of each outcome.

### Memory

The store is an LRU bounded by bytes (`max_size`, default 64 MiB), counting keys, headers and bodies. No single body over `max_response_size` (default 1 MiB) is kept.

![After a cache miss](diagrams/cache-upstream.svg)

## Plugins

![Plugins](diagrams/hooks.svg)

A plugin is a Go package compiled into the binary. It registers itself with `hook.Register(name, factory)` in `init`, and a listener turns it on by name in its `hooks` list.

- **`ConfigFactory`** is what the plugin registers. Returns a `FilterFactory`.
- **`FilterFactory`** exists once per listener. It creates a `Filter` for each request, or returns nil to skip one. `OnDestroy` is called when listener reloads or proxy restarts.
- **`Filter`** handles one request.

Filters see the request in list order and the response in reverse. `OnStreamComplete` always runs at the end, even after a panic.

A filter that needs the whole body can return `StopAndBuffer` from its headers callback, and gets the body in one call, up to 32 MiB. A filter can answer the request itself with `SendLocalReply`, which skips the later filters and the upstream.

## TLS, CONNECT and the PROXY protocol

![TLS: decrypt or pass through](diagrams/connect.svg)

**TLS.** A listener with `tls` certificates can terminate TLS.

**Bump.** A listener with `bump` decrypts TLS for the hosts it routes, like Squid's `ssl_bump`. It reads the client's TLS hello first, then decides:

- If the host is configured: it finishes the handshake with a certificate it signs on the fly, and the requests go through;
- anything else: the connection is passed through untouched to where it was going.

The CA lives in `ca_dir` as `ca.pem` and `ca-key.pem`, and is created on first start. Clients must trust `ca.pem`. Certificates are cached per host for 24 hours.

A workaround for clients using protocols such as MySQL or SSH where the server tells the protocol first is to let the proxy wait for 10 seconds and if there is no data, the request is instead passthrough. This is added to currently workaround a MITM sort of proxy to run and capture all TCP traffic on a laptop.

**CONNECT.** A listener with `connect: true` works as an `HTTPS_PROXY`. It answers `CONNECT host:port` with 200 and hands the tunnel to the same decrypt-or-pass-through logic. The tunnel's `Proxy-Authorization` is copied onto each decrypted request, so a plugin can check it. The listener must be on loopback for this.

**PROXY protocol.** With `proxy_protocol: true`, each connection must start with a PROXY v2 header. This makes it usable by a local redirector such as pf or iptables. The header gives the real client address. The current use case for this is to map the request from the caller. This can be used to find out if "chrome" started this request.

## Live reload

![Config reload](diagrams/reload.svg)

The proxy watches the config file's directory. When the content changes, it parses and validates the new config and builds everything it needs: upstream pools, routes and plugin factories. If all of that works, it swaps the live config.

Requests already in flight keep using the old config. New requests use the new one. The old config's connections and plugins are then released.

If anything fails, the new config is rejected, and the old one keeps serving. Changing a listener's properties require a restart currently.

On SIGINT or SIGTERM, the proxy stops accepting connections and gives in-flight requests up to 30 seconds (drain time) to finish.

## Upstreams

Each upstream creates its own transport. It keeps up to 100 idle connections per host.

**Headers.** The proxy removes hop-by-hop headers, adds the client to `X-Forwarded-For`, sets `X-Forwarded-Host` and `X-Forwarded-Proto`, and adds itself to `Via`.

**Streaming.** Responses stream through. Server-sent events and responses without a length are flushed on every write. If the upstream fails midway, the client's gets RST as well.

**Load balancing.** Currently only `round_robin` rotates across healthy endpoints.

**Health.** An endpoint that fails to connect `max_failures` times in a row (default 1) is ejected for `eject_duration` (default 10s). Only connection errors count. There are no active health checks yet.

**Retries.** After a connection error, a request is retried on another endpoint, up to `retries.attempts` endpoints in total (default 2).

**Errors.** If no endpoint answers, the client gets 502, or 504 on a timeout. If the client gave up first, the access log shows 499, similar to nginx.

**DNS.** Endpoints are refreshed after `dns_refresh` interval if set.

## Known limits

- The cache is in memory only and has one lock. No external cache pluggable yet.
- No heuristic caching. A response without a lifetime is stored only if it has a validator.
- Health checks are passive and only count connection errors. A 5xx doesn't eject an endpoint.
- Retries have no backoff or budget.
- Listener certificates are read at start, so rotating them needs a restart.
- WebSocket works only over HTTP/1.1.
- No HTTP/3 support.
- PROXY protocol support is only minimal.
- Observability is the access log and `/stats`. There are no Prometheus metrics or traces yet.

## Configuration reference

| Key | Type | Default | Notes |
|---|---|---|---|
| `admin.address` | `host:port` | none | Serves `GET /stats`. Loopback only. Changing it needs a restart. |
| `cache.max_size` | bytes | 64 MiB | Total size of the shared store. |
| `cache.max_response_size` | bytes | 1 MiB | Largest body kept. |
| `listeners[].name` | string | required | Unique. |
| `listeners[].address` | `host:port` | required | Unique. `:8080` and `0.0.0.0:8080` count as the same. |
| `listeners[].tls[]` | `{cert_file, key_file}` | none | PEM files. Not with `bump` or `connect`. |
| `listeners[].bump.ca_dir` | path | none | Where `ca.pem` and `ca-key.pem` live. Created if missing. |
| `listeners[].connect` | bool | false | Accept CONNECT. Loopback only. Not with `tls` or `proxy_protocol`. |
| `listeners[].proxy_protocol` | bool | false | Expect a PROXY v2 header. Loopback only. |
| `listeners[].hooks[]` | `{name, config}` | none | Plugins, in order. `config` is passed to the plugin as raw JSON. |
| `listeners[].hosts[].name` | string | required | Unique per listener. |
| `listeners[].hosts[].domains` | strings | required | Lowercase, no port, unique per listener. |
| `listeners[].hosts[].routes[].prefix` | string | required | Starts with `/`. No trailing `/` except for `/` itself. |
| `listeners[].hosts[].routes[].methods` | strings | any | Uppercase. |
| `listeners[].hosts[].routes[].headers[]` | `{name, value}` | none | All must match. An empty `value` means the header just has to be present. |
| `listeners[].hosts[].routes[].upstream` | string | required | An upstream's name. |
| `upstreams[].name` | string | required | Unique. |
| `upstreams[].endpoints` | URLs | required | `http://` or `https://`. `http://` only with `h2c`. |
| `upstreams[].lb_policy` | string | `round_robin` | Or `failover`. |
| `upstreams[].health.max_failures` | int | 1 | Connection failures in a row before an endpoint is skipped. |
| `upstreams[].health.eject_duration` | duration | `10s` | How long it is skipped. |
| `upstreams[].timeouts.connect` | duration | `5s` | TCP connect. |
| `upstreams[].timeouts.response_header` | duration | `30s` | From the request being sent to the response headers. |
| `upstreams[].retries.attempts` | int | 2 | Endpoints one request may try. 1 turns retries off. |
| `upstreams[].h2c` | bool | false | HTTP/2 without TLS. |
| `upstreams[].dns_refresh` | duration | off | At least `1s`. One endpoint per resolved address. |
| `upstreams[].tls.ca_file` | path | system roots | CA to verify endpoints with. |
| `upstreams[].cache.enabled` | bool | false | Cache this upstream's responses. |
| `upstreams[].cache.private_headers` | strings | none | Extra request headers that, like `Cookie`, make a response private unless it says otherwise. |
