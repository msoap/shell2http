//go:build unix

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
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
	cmd.Env = append(os.Environ(),
		inetdArgsVar+"="+strings.Join(args, "\n"),
		// with -race a process sleeps for 1 second at exit by default, it breaks the measurement of the exit time
		"GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"),
	)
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

// a request on a connection accepted before the idle timeout, but sent after it, is not cut off,
// and the server accepts other connections while it is running
func Test_inetd_requestAfterIdleTimeout(t *testing.T) {
	t.Parallel()
	socket, addr := inetdSocket(t)
	exited := startInetd(t, socket, "-inetd", "-idle-timeout=1", "/slow", "sleep 7; echo done", "/fast", "echo ok")
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	expectRunning(t, exited, 2500*time.Millisecond) // the timeout has expired, the server waits for the silent connection
	if _, err := io.WriteString(conn, "GET /slow HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second}
	if got := inetdGet(t, client, "http://"+addr+"/fast"); got != "ok" {
		t.Errorf("got %q", got)
	}

	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	resp, err := io.ReadAll(conn)
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(resp)), "done") {
		t.Errorf("got %q, %v", resp, err)
	}
	expectExit(t, exited)
}

// writeTestCert - create a self-signed certificate, returns paths of the certificate and the key
func writeTestCert(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func Test_inetd_idleHTTP2ConnectionDoesNotDelayExit(t *testing.T) {
	t.Parallel()
	certFile, keyFile := writeTestCert(t)
	socket, addr := inetdSocket(t)
	exited := startInetd(t, socket, "-inetd", "-idle-timeout=1", "-cert="+certFile, "-key="+keyFile, "/x", "echo ok")
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // self-signed certificate of this test
	}}

	resp, err := client.Get("https://" + addr + "/x")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("want HTTP/2, got %s", resp.Proto)
	}

	start := time.Now()
	expectExit(t, exited)
	// 1 second of the idle timeout, and up to 1 second more if the client doesn't close the connection after GOAWAY
	// (eg: Go 1.26), then the server closes it. Waiting for the connection until shutdownTimeout takes 4 seconds
	if elapsed := time.Since(start); elapsed > 3500*time.Millisecond {
		t.Errorf("the open connection has delayed the exit: %s", elapsed)
	}
}

// in a terminal STDIN and STDERR are the same file, but not a socket, so errors must be printed
func Test_inetd_errorWithSameStdinAndStderr(t *testing.T) {
	t.Parallel()
	file, err := os.OpenFile(filepath.Join(t.TempDir(), "tty"), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()

	cmd := inetdCommand(t, "-inetd", "/x", "date")
	cmd.Stdin, cmd.Stderr = file, file
	if err := cmd.Run(); err == nil {
		t.Error("exit code must not be 0")
	}
	out, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if want := "stdin is not a listening socket"; !strings.Contains(string(out), want) {
		t.Errorf("got %q, want %q", out, want)
	}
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
