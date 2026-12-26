//go:build unix

package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const inetdArgsVar = "SHELL2HTTP_TEST_ARGS"

// Test_inetdHelper - not a test: runs main() in a child process of the tests below
func Test_inetdHelper(t *testing.T) {
	args := os.Getenv(inetdArgsVar)
	if args == "" {
		t.Skip("helper process of other tests")
	}
	os.Args = append([]string{"shell2http"}, strings.Split(args, "\n")...)
	main()
	os.Exit(0)
}

// inetdCommand - command for running the server in a child process
func inetdCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable() // not os.Args[0], it is changed by Test_main
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^Test_inetdHelper$")
	cmd.Env = append(os.Environ(), inetdArgsVar+"="+strings.Join(args, "\n"))
	return cmd
}

// inetdSocket - listening socket which is kept open by the test, like by an init system
func inetdSocket(t *testing.T) (*os.File, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	file, err := listener.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file, listener.Addr().String()
}

// startInetd - start the server on the socket, returns the channel with the result of the process
func startInetd(t *testing.T, socket *os.File, args ...string) <-chan error {
	t.Helper()
	cmd := inetdCommand(t, args...)
	// all descriptors are the socket, as with inetd and by default with systemd
	cmd.Stdin, cmd.Stdout, cmd.Stderr = socket, socket, socket
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return exited
}

func expectRunning(t *testing.T, exited <-chan error, period time.Duration) {
	t.Helper()
	select {
	case err := <-exited:
		t.Fatalf("server has exited too early: %v", err)
	case <-time.After(period):
	}
}

func expectExit(t *testing.T, exited <-chan error) {
	t.Helper()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("exit code must be 0: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("server is still running")
	}
}

func inetdGet(t *testing.T, client *http.Client, url string) string {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(body))
}

func Test_inetd_idleExitAndStartAgain(t *testing.T) {
	t.Parallel()
	socket, addr := inetdSocket(t)
	logFile := filepath.Join(t.TempDir(), "test.log")
	args := []string{"-inetd", "-idle-timeout=1", "-cgi", "-port=1", "-log=" + logFile, "/x", `echo; echo "$PPID $SERVER_PORT"`}
	_, port, _ := net.SplitHostPort(addr)

	pids := map[string]bool{}
	for range 2 {
		// the client keeps the connection open, it must not block the exit
		client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
		exited := startInetd(t, socket, args...)
		pid, gotPort, _ := strings.Cut(inetdGet(t, client, "http://"+addr+"/x"), " ")
		if gotPort != port {
			t.Errorf("SERVER_PORT: got %q, want %q", gotPort, port)
		}
		pids[pid] = true
		expectExit(t, exited)
	}
	if len(pids) != 2 {
		t.Errorf("requests must be served by different processes, got: %v", pids)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if want := "listen http://localhost:" + port + "/"; strings.Count(string(logData), want) != 2 {
		t.Errorf("the log must have %q for each start, got:\n%s", want, logData)
	}
}

func Test_inetd_runningCommandIsNotIdle(t *testing.T) {
	t.Parallel()
	socket, addr := inetdSocket(t)
	exited := startInetd(t, socket, "-inetd", "-idle-timeout=1", "/x", "sleep 2; echo done")
	client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	if got := inetdGet(t, client, "http://"+addr+"/x"); got != "done" {
		t.Errorf("got %q", got)
	}
	expectExit(t, exited)
}

func Test_inetd_websocketIsNotIdle(t *testing.T) {
	t.Parallel()
	socket, addr := inetdSocket(t)
	exited := startInetd(t, socket, "-inetd", "-idle-timeout=1", "/ws?websocket=1", "cat")
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	expectRunning(t, exited, 2*time.Second)
	if err := conn.WriteMessage(websocket.TextMessage, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, msg, err := conn.ReadMessage(); err != nil || string(msg) != "hi" {
		t.Errorf("got %q, %v", msg, err)
	}
	_ = conn.Close()
	expectExit(t, exited)
}

func Test_inetd_silentConnectionDoesNotBlockExit(t *testing.T) {
	t.Parallel()
	socket, addr := inetdSocket(t)
	exited := startInetd(t, socket, "-inetd", "-idle-timeout=1", "/x", "date")
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	expectExit(t, exited)
}

func Test_inetd_noIdleTimeout(t *testing.T) {
	t.Parallel()
	socket, addr := inetdSocket(t)
	exited := startInetd(t, socket, "-inetd", "/x", "echo ok")
	client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	if got := inetdGet(t, client, "http://"+addr+"/x"); got != "ok" {
		t.Errorf("got %q", got)
	}
	expectRunning(t, exited, 2*time.Second)
}

func Test_inetd_errors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, wantErr string
		args          []string
	}{
		{name: "stdin is not a socket", wantErr: "stdin is not a listening socket", args: []string{"-inetd", "/x", "date"}},
		{name: "negative idle timeout", wantErr: "-idle-timeout must not be negative", args: []string{"-idle-timeout=-1", "/x", "date"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := inetdCommand(t, tt.args...).CombinedOutput() // stdin is /dev/null
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Errorf("exit code must be 1, got: %v", err)
			}
			if !strings.Contains(string(out), tt.wantErr) {
				t.Errorf("got %q, want %q", out, tt.wantErr)
			}
		})
	}
}
