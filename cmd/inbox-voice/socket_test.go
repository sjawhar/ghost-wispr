//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// overSocket is an HTTP client whose every request goes to the Unix socket
// at path, as tailscale serve's do.
func overSocket(path string) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
}

// status is the status of GET url with the login header login, through
// client, or 0 when no answer came.
func status(t *testing.T, client *http.Client, url, login string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if login != "" {
		req.Header.Set("Tailscale-User-Login", login)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// trustedSocketDir is a new directory, mode 0700, for a test's socket, where
// the voice accepts one: each directory above it is owned by root or the
// test's user and no one else may write it. t.TempDir is under /tmp, a shared
// sticky directory the voice refuses. It is made in the test user's runtime
// directory ($XDG_RUNTIME_DIR), else the home directory, else /run.
func trustedSocketDir(t *testing.T) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	var refused []string
	for _, base := range []string{os.Getenv("XDG_RUNTIME_DIR"), home, "/run"} {
		if !filepath.IsAbs(base) {
			continue
		}
		f, err := openTrustedDir(filepath.Clean(base), os.Geteuid())
		if err != nil {
			refused = append(refused, err.Error())
			continue
		}
		_ = f.Close()
		dir, err := os.MkdirTemp(base, "inbox-voice-test-")
		if err != nil {
			refused = append(refused, err.Error())
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}
	t.Fatalf("no directory the voice accepts for a test socket: %s", strings.Join(refused, "; "))
	return ""
}

// TestTheSocketAdmitsOnlyTailscaled checks the socket mode, and that the
// listener closes an accepted connection from the wrong UID before HTTP.
func TestTheSocketAdmitsOnlyTailscaled(t *testing.T) {
	me := uint32(os.Geteuid())
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, tc := range []struct {
		name string
		peer uint32
		want int
	}{
		{"control: the admitted peer", me, http.StatusOK},
		{"another user", me + 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(trustedSocketDir(t), "v.sock")
			ln, err := listenSocket(path, tc.peer, t.Logf)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			srv := &http.Server{Handler: ok, ReadHeaderTimeout: time.Second}
			go func() { _ = srv.Serve(ln) }()
			defer func() { _ = srv.Close() }()
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Errorf("the socket's mode is %v, want 0600", perm)
			}
			if tc.want == 0 {
				assertPeerClosed(t, path)
				return
			}
			client := overSocket(path)
			defer client.CloseIdleConnections()
			if got := status(t, client, "http://voice/", ""); got != tc.want {
				t.Fatalf("status %d, want %d", got, tc.want)
			}
		})
	}
}

func assertPeerClosed(t *testing.T, path string) {
	t.Helper()
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatalf("could not connect to exercise the peer check: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: voice\r\nTailscale-User-Login: owner@example.com\r\n\r\n")
	var response [1]byte
	if n, err := conn.Read(response[:]); n != 0 || (!errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET)) {
		t.Fatalf("read from a refused peer = %d bytes, %v; want EOF or connection reset", n, err)
	}
}

func TestTheSocketChecksTheConnectingProcessesUID(t *testing.T) {
	const childSocket = "INBOX_VOICE_TEST_UNPRIVILEGED_SOCKET"
	if path := os.Getenv(childSocket); path != "" {
		if os.Geteuid() != 65534 {
			t.Fatalf("test client UID is %d, want 65534", os.Geteuid())
		}
		assertPeerClosed(t, path)
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("a root test process is needed to launch the client as UID 65534")
	}

	path := filepath.Join(trustedSocketDir(t), "v.sock")
	ln, err := listenSocket(path, tailscaledUID, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	// Deliberately let the child connect: the socket is writable by all, and
	// the child is handed it as an open file, so neither mode 0600 nor the
	// private directories above it keep the child out, and the peer check is
	// what rejects the request.
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	socket, _, err := openSocketInode(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = socket.Close() }()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	exe, err := os.Open("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = exe.Close() }()
	// The Go build directory can be private to root. Inherit the executable
	// so the child can re-exec without traversing that directory.
	cmd := exec.CommandContext(t.Context(), "/proc/self/fd/3", "-test.run=^TestTheSocketChecksTheConnectingProcessesUID$")
	cmd.ExtraFiles = []*os.File{exe, socket}
	cmd.Env = append(os.Environ(), childSocket+"=/proc/self/fd/4")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("unprivileged peer test: %v\n%s", err, out)
	}
	client := overSocket(path)
	defer client.CloseIdleConnections()
	if got := status(t, client, "http://voice/", ""); got != http.StatusOK {
		t.Fatalf("status for the root peer = %d, want 200", got)
	}
}

// TestListenSocketReplacesOnlyASocket fails if listenSocket removes a file
// that is not a socket, or cannot start where a stopped voice left its
// socket. The control is that stale socket, which it replaces.
func TestListenSocketReplacesOnlyASocket(t *testing.T) {
	dir := trustedSocketDir(t)
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ln, err := listenSocket(file, 0, t.Logf); err == nil {
		_ = ln.Close()
		t.Fatal("listenSocket replaced a file that is not a socket")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
		t.Fatalf("the file is now %q, %v", data, err)
	}
	stale := filepath.Join(dir, "stale.sock")
	old, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	old.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = old.Close()
	alias := filepath.Join(dir, "alias.sock")
	if err := os.Symlink(stale, alias); err != nil {
		t.Fatal(err)
	}
	if ln, err := listenSocket(alias, uint32(os.Geteuid()), t.Logf); err == nil {
		_ = ln.Close()
		t.Fatal("listenSocket replaced a symlink to a socket")
	}
	if target, err := os.Readlink(alias); err != nil || target != stale {
		t.Fatalf("the symlink now points to %q, %v", target, err)
	}
	ln, err := listenSocket(stale, uint32(os.Geteuid()), t.Logf)
	if err != nil {
		t.Fatalf("control: a stale socket was not replaced: %v", err)
	}
	defer func() { _ = ln.Close() }()
	conn, err := net.DialTimeout("unix", stale, time.Second)
	if err != nil {
		t.Fatalf("the replacement socket does not accept a dial: %v", err)
	}
	_ = conn.Close()
}

func TestListenSocketPreservesALiveSocket(t *testing.T) {
	path := filepath.Join(trustedSocketDir(t), "v.sock")
	first, err := listenSocket(path, uint32(os.Getuid()), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()

	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := listenSocket(path, uint32(os.Getuid()), t.Logf); err == nil {
		_ = second.Close()
		t.Fatal("a second listener replaced the live socket")
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("a second start changed the live socket: %v", err)
	}
}

func TestListenSocketClosePreservesAReplacement(t *testing.T) {
	dir := trustedSocketDir(t)
	path := filepath.Join(dir, "v.sock")
	ln, err := listenSocket(path, uint32(os.Getuid()), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if err := os.Rename(path, filepath.Join(dir, "moved.sock")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "replacement" {
		t.Fatalf("closing the original listener damaged the replacement: %q, %v", got, err)
	}
}

func TestListenSocketRemovesItsPathOnCloseAndCanRestart(t *testing.T) {
	path := filepath.Join(trustedSocketDir(t), "v.sock")
	for range 2 {
		ln, err := listenSocket(path, uint32(os.Getuid()), t.Logf)
		if err != nil {
			t.Fatal(err)
		}
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("closing the listener left its socket path: %v", err)
		}
	}
}

func TestListenSocketClosesEvenWhenTheDirectoryIsLocked(t *testing.T) {
	dir := trustedSocketDir(t)
	path := filepath.Join(dir, "v.sock")
	ln, err := listenSocket(path, uint32(os.Geteuid()), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	external, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = external.Close() }()
	if err := syscall.Flock(int(external.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- ln.Close() }()
	select {
	case err := <-done:
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("Close = %v, want the cleanup lock error", err)
		}
	case <-time.After(time.Second):
		_ = external.Close()
		err := <-done
		t.Fatalf("another process holding the directory lock blocked Close (it returned %v once released)", err)
	}
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = conn.Close()
		t.Fatal("the old listener still accepts connections")
	}
	if err := external.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := listenSocket(path, uint32(os.Geteuid()), t.Logf)
	if err != nil {
		t.Fatalf("the next start could not reclaim the stale socket: %v", err)
	}
	_ = next.Close()
}

// TestTheSocketMustBeInADirectoryOnlyRootOrTheVoiceCanChange fails if the
// voice listens where its socket's directory, or a directory above it, is
// one that another user can change: that user could move the live socket
// aside and listen at its path, and tailscale serve, which dials the path for
// each connection, would connect to theirs. Each refusal must name that
// directory and leave nothing in the socket's directory. The control is a
// private runtime directory like the one systemd makes for a user
// ($XDG_RUNTIME_DIR, mode 0700), the voice's default, where it listens.
func TestTheSocketMustBeInADirectoryOnlyRootOrTheVoiceCanChange(t *testing.T) {
	t.Run("control: the user's runtime directory", func(t *testing.T) {
		runtime := filepath.Join(trustedSocketDir(t), "runtime")
		if err := os.Mkdir(runtime, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_RUNTIME_DIR", runtime)
		t.Setenv("VOICE_SOCKET", "")
		t.Setenv("PORT", "")
		path, err := voiceSocket(t.Logf)
		if err != nil {
			t.Fatal(err)
		}
		ln, err := listenSocket(path, uint32(os.Geteuid()), t.Logf)
		if err != nil {
			t.Fatalf("the voice refused its runtime directory: %v", err)
		}
		defer func() { _ = ln.Close() }()
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err != nil {
			t.Fatalf("the socket in the runtime directory does not accept a dial: %v", err)
		}
		_ = conn.Close()
	})
	for _, tc := range []struct {
		name  string
		modes []os.FileMode // of directories made one in another below a trusted one
	}{
		{"a parent anyone may write", []os.FileMode{0o777}},
		{"a shared sticky parent, as /tmp", []os.FileMode{os.ModeSticky | 0o777}},
		{"a parent its group may write", []os.FileMode{0o770}},
		{"a private parent in a directory anyone may write", []os.FileMode{0o777, 0o700}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, weak := trustedSocketDir(t), ""
			for _, mode := range tc.modes {
				dir = filepath.Join(dir, "d")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, mode); err != nil {
					t.Fatal(err)
				}
				if weak == "" && mode.Perm()&0o022 != 0 {
					weak = dir
				}
			}
			assertRefusedDirectory(t, filepath.Join(dir, "v.sock"), weak)
		})
	}
	t.Run("a symbolic link to a private directory", func(t *testing.T) {
		base := trustedSocketDir(t)
		private, link := filepath.Join(base, "private"), filepath.Join(base, "link")
		if err := os.Mkdir(private, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(private, link); err != nil {
			t.Fatal(err)
		}
		assertRefusedDirectory(t, filepath.Join(link, "v.sock"), link)
	})
	t.Run("a parent another user owns", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("a root test process is needed to give a directory to another user")
		}
		dir := filepath.Join(trustedSocketDir(t), "d")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(dir, 65534, 65534); err != nil {
			t.Fatal(err)
		}
		assertRefusedDirectory(t, filepath.Join(dir, "v.sock"), dir)
	})
}

// assertRefusedDirectory checks that the voice refuses to listen at path
// because of weak, a directory another user can change, before it put
// anything in the socket's directory.
func assertRefusedDirectory(t *testing.T, path, weak string) {
	t.Helper()
	ln, err := listenSocket(path, uint32(os.Geteuid()), t.Logf)
	if err == nil {
		_ = ln.Close()
		t.Fatalf("the voice listened at %s, below %s", path, weak)
	}
	var unsafe *unsafeDirError
	if !errors.As(err, &unsafe) || unsafe.dir != weak {
		t.Fatalf("listen at %s = %v, want a refusal that names %s", path, err, weak)
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 0 {
		t.Errorf("a refused start left %v in the socket's directory (%v)", entries, err)
	}
}

// TestTheVoiceRefusesToStartOnASocketAnotherUserCouldReplace fails if the
// command starts with VOICE_SOCKET in a directory anyone may write, or if its
// error does not name that directory as the stop reason. The control is
// TestTheVoiceAsksDispatchOnceAtStart, whose socket is in a private directory.
func TestTheVoiceRefusesToStartOnASocketAnotherUserCouldReplace(t *testing.T) {
	dispatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/me" || r.Header.Get("Authorization") != "Bearer token" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"kind":"agent","person":"owner@example.com","session":"s-1"}`)
	}))
	defer dispatch.Close()
	configureTestVoice(t, dispatch.URL, "startup-test-path-token")
	shared := filepath.Join(trustedSocketDir(t), "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(shared, "inbox-voice.sock")
	t.Setenv("VOICE_SOCKET", socket)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := run(ctx, uint32(os.Geteuid()))
	var unsafe *unsafeDirError
	if !errors.As(err, &unsafe) || unsafe.dir != shared || !strings.Contains(err.Error(), "can be changed by a user other than root and user") {
		t.Fatalf("start = %v, want the refusal that names %s", err, shared)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused start left its socket path: %v", err)
	}
}

// TestTheVoiceAsksDispatchOnceAtStart fails if the started command asks
// Dispatch whose token it holds more or less than once, admits another login
// than that person, or stops admitting the person when Dispatch goes away
// after start. It runs the command's own start (run) against a stand-in
// Dispatch, over the voice's Unix socket.
func TestTheVoiceAsksDispatchOnceAtStart(t *testing.T) {
	const owner, pathToken = "owner@example.com", "startup-test-path-token"
	var lookups atomic.Int32
	dispatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/me" {
			lookups.Add(1)
			if r.Method == http.MethodGet && r.Header.Get("Authorization") == "Bearer token" {
				_, _ = io.WriteString(w, `{"kind":"agent","person":"`+owner+`","session":"s-1","service":null}`)
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer dispatch.Close()
	socket := configureTestVoice(t, dispatch.URL, pathToken)
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().(*net.TCPAddr)
	_ = free.Close()
	t.Setenv("PORT", strconv.Itoa(addr.Port))
	var ignoredPort atomic.Bool
	originalLog := log.Writer()
	log.SetOutput(io.MultiWriter(originalLog, logSink(func(p []byte) (int, error) {
		if bytes.Contains(p, []byte("PORT is no longer read")) {
			ignoredPort.Store(true)
		}
		return len(p), nil
	})))
	defer log.SetOutput(originalLog)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, uint32(os.Geteuid())) }()
	client, page := overSocket(socket), "http://voice/"+pathToken+"/"
	defer client.CloseIdleConnections()
	deadline := time.Now().Add(30 * time.Second)
	for status(t, client, page, owner) != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("the voice did not serve its owner within 30s")
		}
		select {
		case err := <-done:
			t.Fatalf("the voice stopped before it served the page: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if conn, err := net.DialTimeout("tcp4", addr.String(), time.Second); err == nil {
		_ = conn.Close()
		t.Errorf("the configured PORT is accepting TCP connections at %s", addr)
	} else if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("the configured PORT did not refuse TCP dial: %v", err)
	}
	if got := status(t, client, page, "other@example.com"); got != http.StatusNotFound {
		t.Errorf("another login: status %d, want 404", got)
	}
	dispatch.Close()
	if got := status(t, client, page, owner); got != http.StatusOK {
		t.Errorf("the owner after Dispatch went away: status %d, want 200", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("the voice stopped with %v", err)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stopping the voice left its socket behind: %v", err)
	}
	if n := lookups.Load(); n != 1 {
		t.Errorf("the voice asked Dispatch whose token it holds %d times, want once, at start", n)
	}
	if !ignoredPort.Load() {
		t.Error("the voice skipped the warning that PORT is ignored")
	}
}
