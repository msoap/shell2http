package main

import (
	"context"
	"fmt"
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

// isSameFile - both descriptors are the same file or socket
func isSameFile(a, b *os.File) bool {
	statA, errA := a.Stat()
	statB, errB := b.Stat()
	return errA == nil && errB == nil && os.SameFile(statA, statB)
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

// mwIdleExit - call onIdle when there were no running requests for the timeout,
// a websocket or a stream is a running request until it is closed
func mwIdleExit(handler http.Handler, timeout time.Duration, onIdle func()) http.Handler {
	var mu sync.Mutex
	active := 0
	timer := time.AfterFunc(timeout, onIdle)

	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		mu.Lock()
		active++
		timer.Stop()
		mu.Unlock()

		defer func() {
			mu.Lock()
			defer mu.Unlock()
			if active--; active == 0 {
				timer.Reset(timeout)
			}
		}()

		handler.ServeHTTP(rw, req)
	})
}
