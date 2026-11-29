// Package server runs the proxy. It serves every listener in a config file and
// the admin endpoint, applies changes to the file as it is saved, and drains
// in-flight requests when asked to stop.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/kanurag94/go-reverse-proxy/internal/accesslog"
	"github.com/kanurag94/go-reverse-proxy/internal/cache"
	"github.com/kanurag94/go-reverse-proxy/internal/watch"
	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

// shutdownGrace is how long in-flight requests get to finish once Run is stopping.
const shutdownGrace = 30 * time.Second

// readHeaderTimeout is how long a client may take to send a request's headers.
const readHeaderTimeout = 10 * time.Second

// Run serves the config at path until ctx ends or a server fails. It applies
// changes to the file as they are saved, keeping the current config when a
// change is invalid. On the way out it stops accepting connections, waits up to
// 30 seconds for in-flight requests, and releases the config's plugins and
// upstream connections. It returns nil once ctx ends and the servers have
// drained, or else the error that stopped it, joined with any error from
// draining. Plugins must be registered with hook.Register before Run.
func Run(ctx context.Context, path string) error {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	return run(ctx, cfg, path)
}

// RunConfig serves cfg as Run serves a file's config, for a program that builds
// its config in Go. The config never changes while it runs. It returns an error
// if cfg is invalid.
func RunConfig(ctx context.Context, cfg *config.Config) error {
	return run(ctx, cfg, "")
}

// run serves cfg until ctx ends or a server fails, applying changes to the file
// at path unless path is empty. It returns what Run returns.
func run(ctx context.Context, cfg *config.Config, path string) (err error) {
	s, err := newServer(cfg)
	if err != nil {
		return err
	}
	defer s.live.close() // runs last, once the servers have drained
	if path != "" {
		stopWatch, err := watch.File(path, func(content []byte) {
			if err := s.reload(content); err != nil {
				slog.Error("config reload rejected, keeping the current one", "path", path, "err", err)
				return
			}
			slog.Info("config reloaded", "path", path)
		})
		if err != nil {
			return err
		}
		defer stopWatch()
	}
	defer func() { err = errors.Join(err, s.shutdown(shutdownGrace)) }()

	if err := s.listen(cfg); err != nil {
		return err
	}
	select {
	case err := <-s.failed:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		return nil
	}
}

// server is the running proxy. It holds the config being served and the HTTP
// servers serving it.
type server struct {
	store   *cache.Store // one for the process, shared by every snapshot
	admin   string       // the admin endpoint's address, or "" if none
	live    *live
	servers []*http.Server
	failed  chan error // the error of the first server that stops on its own
}

// newServer returns a server for cfg, not yet listening.
func newServer(cfg *config.Config) (*server, error) {
	store := cache.NewStore(cfg.CacheLimits())
	snap, err := buildSnapshot(cfg, store)
	if err != nil {
		return nil, err
	}
	return &server{store: store, admin: adminAddress(cfg), live: newLive(snap), failed: make(chan error, 1)}, nil
}

// adminAddress returns the address of cfg's admin endpoint, or "" if it has none.
func adminAddress(cfg *config.Config) string {
	if cfg.Admin == nil {
		return ""
	}
	return cfg.Admin.Address
}

// listen opens every listener in cfg, and the admin endpoint if configured, and
// serves them in the background.
func (s *server) listen(cfg *config.Config) error {
	for _, l := range cfg.Listeners {
		if err := s.listenOn(l); err != nil {
			return fmt.Errorf("listener %s: %w", l.Name, err)
		}
	}
	if cfg.Admin == nil {
		return nil
	}
	ln, err := net.Listen("tcp", cfg.Admin.Address)
	if err != nil {
		return fmt.Errorf("admin: %w", err)
	}
	slog.Info("admin listening", "address", ln.Addr().String())
	s.serve(&http.Server{Handler: adminHandler(s.store), ReadHeaderTimeout: readHeaderTimeout}, "admin", ln)
	return nil
}

// listenOn opens listener l's socket and serves it in the background.
func (s *server) listenOn(l config.Listener) error {
	h, err := s.live.handler(l.Name)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", l.Address)
	if err != nil {
		return err
	}
	bumps := func(name string) bool { return s.live.hasDomain(l.Name, name) }
	sockets, h, err := socketsFor(l, ln, accesslog.New(h), bumps)
	if err != nil {
		ln.Close()
		return err
	}
	slog.Info("listening", "listener", l.Name, "address", ln.Addr().String())
	s.serve(newHTTPServer(h), "listener "+l.Name, sockets...)
	return nil
}

// serve runs srv on each of sockets in the background. The first server to stop
// on its own reports why on s.failed.
func (s *server) serve(srv *http.Server, name string, sockets ...net.Listener) {
	s.servers = append(s.servers, srv)
	for _, socket := range sockets {
		go func() {
			err := srv.Serve(socket)
			if errors.Is(err, http.ErrServerClosed) {
				return
			}
			select {
			case s.failed <- fmt.Errorf("%s: %w", name, err):
			default:
			}
		}()
	}
}

// reload builds the config in content and serves it in place of the current one,
// resizing the cache to its limits. It returns an error, and the current config
// keeps serving, if the new one is invalid or changes the admin endpoint or a
// listener's socket, which need a restart.
func (s *server) reload(content []byte) error {
	cfg, err := config.Parse(content)
	if err != nil {
		return err
	}
	if adminAddress(cfg) != s.admin {
		return errors.New("admin changes need a restart")
	}
	snap, err := buildSnapshot(cfg, s.store)
	if err != nil {
		return err
	}
	if err := s.live.swap(snap); err != nil {
		return err
	}
	s.store.Resize(cfg.CacheLimits())
	return nil
}

// shutdown stops every server from accepting connections and waits up to grace
// for their in-flight requests. It shuts them down together, because one at a
// time the others would keep accepting connections while the first drains.
func (s *server) shutdown(grace time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	errs := make([]error, len(s.servers))
	var wg sync.WaitGroup
	for i, srv := range s.servers {
		wg.Go(func() { errs[i] = srv.Shutdown(ctx) })
	}
	wg.Wait()
	return errors.Join(errs...)
}
