package transport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Serve serves handler on address until ctx is done or the server fails.
func Serve(ctx context.Context, address string, handler http.Handler) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	slog.Info("agency listening", "address", listener.Addr(), "mode", "dry-run")
	return serve(ctx, listener, &http.Server{Handler: handler,
		BaseContext: func(net.Listener) context.Context { return ctx }})
}

// ListenLoopback listens on a loopback address, and refuses any other.
func ListenLoopback(address string) (net.Listener, error) {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	// The address listened on, not the text, which may be a name or lack a host.
	if a, ok := listener.Addr().(*net.TCPAddr); !ok || !a.IP.IsLoopback() {
		_ = listener.Close()
		return nil, fmt.Errorf("listen address %q is not a loopback address: use 127.0.0.1, [::1] or localhost", address)
	}
	return listener, nil
}

// ServeExecute serves the executing API until ctx is done or the server fails.
// Requests under way when ctx is done are not canceled by it: a start is carried
// out to its answer. Only streams of events end then. It closes the listener.
func ServeExecute(ctx context.Context, listener net.Listener, handler http.Handler, files TokenFiles) error {
	// As text: a JSON handler would write the address as an object.
	slog.Info("agency listening", "address", listener.Addr().String(), "mode", "execute",
		"token_file", files.Client, "operator_token_file", files.Operator)
	stopping := make(chan struct{})
	base := context.WithValue(context.WithoutCancel(ctx), stoppingKey{}, (<-chan struct{})(stopping))
	// OPTIONS * is for the handler too, which checks every request.
	server := &http.Server{Handler: handler, DisableGeneralOptionsHandler: true,
		BaseContext: func(net.Listener) context.Context { return base }}
	server.RegisterOnShutdown(func() { close(stopping) })
	err := serve(ctx, listener, server)
	if err != nil && ctx.Err() != nil {
		slog.Warn("the server did not stop cleanly", "error", err)
		return nil
	}
	return err
}

// serve runs server on listener until ctx is done or the server fails.
func serve(ctx context.Context, listener net.Listener, server *http.Server) error {
	server.ReadHeaderTimeout = 5 * time.Second
	server.ReadTimeout = 10 * time.Second
	server.WriteTimeout = 70 * time.Second
	server.IdleTimeout = 60 * time.Second
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			return err
		}
		return nil
	}
}
