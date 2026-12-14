package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// shutdownGrace is how long in-flight requests get to finish once the server
// is told to stop.
const shutdownGrace = 5 * time.Second

// ListenAndServe serves handler on addr until ctx is cancelled. ready is
// called with the server's URL once it is accepting connections, which is the
// moment it is safe to point a browser at it; with a port of 0 it is also the
// only way to learn which port was chosen.
//
// Only requests addressed to the listening host and port are answered; see
// RequireHost.
func ListenAndServe(ctx context.Context, addr string, handler http.Handler, ready func(url string)) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}

	bound := ln.Addr().(*net.TCPAddr)
	hostPort := ln.Addr().String()
	hosts := []string{hostPort}
	if bound.IP.IsLoopback() {
		hosts = append(hosts, fmt.Sprintf("localhost:%d", bound.Port))
	}

	srv := &http.Server{
		Handler:           RequireHost(handler, hosts...),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	ready("http://" + hostPort + "/")

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}

	// ctx is already done, so the grace period needs a context of its own.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutting down: %w", err)
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
