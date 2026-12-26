package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

// newListener - listen on host and port, or with inetd use the listening socket passed on stdin
func newListener(host string, port int, inetd bool) (net.Listener, error) {
	if !inetd {
		return net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	}

	listener, err := net.FileListener(os.Stdin)
	if err != nil {
		return nil, fmt.Errorf("-inetd: stdin is not a listening socket: %w", err)
	}
	return listener, nil
}

// isSameSocket - both descriptors are the same socket, false for other files (eg: a terminal)
func isSameSocket(a, b *os.File) bool {
	statA, errA := a.Stat()
	statB, errB := b.Stat()
	return errA == nil && errB == nil && statA.Mode()&os.ModeSocket != 0 && os.SameFile(statA, statB)
}

// waitGroupContext - wait for the group until the context is done, returns false if the group is not finished
func waitGroupContext(ctx context.Context, wg *sync.WaitGroup) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// pausableListener - listener which can stop accepting for a while, new connections wait in the queue of the socket
type pausableListener struct {
	net.Listener
	setDeadline func(time.Time) error
	parked      chan struct{} // Accept has stopped
	resumed     chan struct{} // Accept can continue
	closed      chan struct{}
	closeOnce   sync.Once
}

func newPausableListener(listener net.Listener) (*pausableListener, error) {
	withDeadline, ok := listener.(interface{ SetDeadline(time.Time) error })
	if !ok {
		return nil, fmt.Errorf("-idle-timeout is not supported for %T", listener)
	}
	return &pausableListener{
		Listener:    listener,
		setDeadline: withDeadline.SetDeadline,
		parked:      make(chan struct{}),
		resumed:     make(chan struct{}),
		closed:      make(chan struct{}),
	}, nil
}

// Accept - waits while the listener is paused
func (l *pausableListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return conn, err
		}

		select {
		case l.parked <- struct{}{}:
		case <-l.closed:
			return nil, net.ErrClosed
		}
		select {
		case <-l.resumed:
		case <-l.closed:
			return nil, net.ErrClosed
		}
	}
}

// Close - also stops a paused Accept
func (l *pausableListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

// pause - stop accepting. After it returns, the server already knows about all accepted connections,
// because it calls Accept again only after registering the previous connection
func (l *pausableListener) pause() error {
	if err := l.setDeadline(time.Unix(1, 0)); err != nil {
		return err
	}
	<-l.parked
	return nil
}

// resume - accept connections again after pause
func (l *pausableListener) resume() error {
	if err := l.setDeadline(time.Time{}); err != nil {
		return err
	}
	l.resumed <- struct{}{}
	return nil
}

// waitIdle - wait until the server is idle and can exit, the listener stays paused then.
// Returns false if the context is done first
func waitIdle(ctx context.Context, watcher *idleWatcher, listener *pausableListener) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		case <-watcher.idle:
		}

		// a connection could be accepted at the last moment, and server.Shutdown drops connections without a request,
		// so stop accepting and wait for requests from the accepted connections first
		if err := listener.pause(); err != nil {
			log.Fatal(err)
		}
		confirmCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
		idle := watcher.confirm(confirmCtx)
		cancel()
		if ctx.Err() != nil {
			return false
		}
		if idle {
			return true
		}

		// there is a new request, it can run for a long time, so accept other connections too
		if err := listener.resume(); err != nil {
			log.Fatal(err)
		}
	}
}

// connContextKey - key of the connection in the request context
type connContextKey struct{}

// idleWatcher - finds out that there were no running requests for the timeout,
// a websocket or a stream is a running request until it is closed
type idleWatcher struct {
	timeout time.Duration
	idle    chan struct{} // the timeout has expired, must be checked by confirm
	changed chan struct{} // wakes up confirm

	mu       sync.Mutex
	timer    *time.Timer
	active   int                   // running requests
	expired  bool                  // no requests since the timeout has expired
	newConns map[net.Conn]struct{} // open connections which have not sent a request yet
}

// newIdleWatcher - watch the requests and connections of the server
func newIdleWatcher(server *http.Server, handler http.Handler, timeout time.Duration) *idleWatcher {
	w := &idleWatcher{
		timeout:  timeout,
		idle:     make(chan struct{}, 1),
		changed:  make(chan struct{}, 1),
		newConns: map[net.Conn]struct{}{},
	}

	server.Handler = w.middleware(handler)
	server.ConnState = w.connState
	server.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, connContextKey{}, conn)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer = time.AfterFunc(timeout, w.onTimer)
	return w
}

// notify - non-blocking send to a channel with a buffer
func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (w *idleWatcher) onTimer() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active == 0 {
		w.expired = true
		notify(w.idle)
	}
}

func (w *idleWatcher) connState(conn net.Conn, state http.ConnState) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch state {
	case http.StateNew:
		w.newConns[conn] = struct{}{}
	case http.StateClosed, http.StateHijacked:
		delete(w.newConns, conn)
		notify(w.changed)
	}
}

func (w *idleWatcher) middleware(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		conn, _ := req.Context().Value(connContextKey{}).(net.Conn)

		w.mu.Lock()
		w.active++
		w.expired = false
		w.timer.Stop()
		delete(w.newConns, conn)
		notify(w.changed)
		w.mu.Unlock()

		defer func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.active--; w.active == 0 {
				w.timer.Reset(w.timeout)
			}
		}()

		handler.ServeHTTP(rw, req)
	})
}

// confirm - give the already accepted connections a chance to send the first request, not longer than until the context is done.
// Returns false if there was a request after the timeout has expired, so the server must continue
func (w *idleWatcher) confirm(ctx context.Context) bool {
	for {
		w.mu.Lock()
		expired, waiting := w.expired, len(w.newConns) > 0
		w.mu.Unlock()
		if !expired || !waiting || ctx.Err() != nil {
			return expired
		}

		select {
		case <-w.changed:
		case <-ctx.Done():
		}
	}
}
