package tailscale

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

// fakeNode is a hermetic Node: real loopback listeners, scripted Start
// failures, and counters for lifecycle assertions.
type fakeNode struct {
	mu          sync.Mutex
	startErrs   []error // popped one per Start call; empty → success
	starts      int
	closed      bool
	failTLS     bool
	funnelLn    net.Listener
	tailnetLn   net.Listener
	lastTLSAddr string // most recent ListenTLS addr (docs/38 tests)

	closeHangs chan struct{} // when set, Close blocks until it is closed
}

func (f *fakeNode) Start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	if len(f.startErrs) > 0 {
		err := f.startErrs[0]
		f.startErrs = f.startErrs[1:]
		return err
	}
	return nil
}

func (f *fakeNode) listen() (net.Listener, error) {
	if f.failTLS {
		return nil, errors.New("tls listen blocked by fake")
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

func (f *fakeNode) ListenFunnel(_, _ string) (net.Listener, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ln, err := f.listen()
	if err == nil {
		f.funnelLn = ln
	}
	return ln, err
}

func (f *fakeNode) ListenTLS(_, addr string) (net.Listener, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastTLSAddr = addr
	ln, err := f.listen()
	if err == nil {
		f.tailnetLn = ln
	}
	return ln, err
}

func (f *fakeNode) DNSName() string { return "runnero.example.ts.net" }

func (f *fakeNode) Close() error {
	if f.closeHangs != nil {
		<-f.closeHangs
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for _, ln := range []net.Listener{f.funnelLn, f.tailnetLn} {
		if ln != nil {
			_ = ln.Close()
		}
	}
	return nil
}

func (f *fakeNode) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeNode) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

// okHandler answers 200 to everything; okBody marks which listener served.
var okHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, "tailnet")
})

// startFake runs Start against a fake node with fast retries.
func startFake(t *testing.T, ctx context.Context, fake *fakeNode, cfg Config, handlers Handlers) (*Stack, error) {
	t.Helper()
	return Start(ctx, cfg, handlers, Options{
		NewNode:       func(Config) (Node, error) { return fake, nil },
		StartAttempts: 3,
		StartDelay:    time.Millisecond,
	})
}

// request walks plain HTTP against a loopback listener until it answers or
// the deadline passes (the serve goroutine races the first request).
func request(t *testing.T, ln net.Listener, method, path string) *http.Response {
	t.Helper()
	url := fmt.Sprintf("http://%s%s", ln.Addr().String(), path)
	deadline := time.Now().Add(2 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			t.Fatalf("building %s %s: %v", method, path, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			return resp
		}
		lastErr = err
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s %s never came up: %v", method, url, lastErr)
	return nil
}

func TestStartServesBothListenersWithExpectedHandlers(t *testing.T) {
	fake := &fakeNode{}
	stack, err := startFake(t, context.Background(), fake, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: true, UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = stack.Shutdown(context.Background()) })

	if fake.startCount() != 1 {
		t.Fatalf("node started %d times, want 1", fake.startCount())
	}

	// Funnel listener: webhook-only surface — root 404, unmounted hook 405.
	resp := request(t, fake.funnelLn, http.MethodGet, "/")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("funnel GET / = %d, want 404", resp.StatusCode)
	}
	_ = resp.Body.Close()
	resp = request(t, fake.funnelLn, http.MethodPost, "/hooks/github")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("funnel POST /hooks/github = %d, want 405 (receiver unmounted)", resp.StatusCode)
	}

	// Tailnet listener: full handler.
	resp = request(t, fake.tailnetLn, http.MethodGet, "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tailnet GET / = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

// TestStartHonorsListenerToggles: UI-only boots open exactly one listener.
func TestStartHonorsListenerToggles(t *testing.T) {
	fake := &fakeNode{}
	stack, err := startFake(t, context.Background(), fake, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: false, UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = stack.Shutdown(context.Background()) })

	if fake.funnelLn != nil {
		t.Error("funnel listener opened despite Funnel=false")
	}
	if fake.tailnetLn == nil {
		t.Error("tailnet listener missing despite UI=true")
	}
}

// TestStartHonorsCustomTailnetAddr: the management listener opens on the
// configured address (docs/38); an empty TailnetAddr falls back to the
// default. The fake records the addr it was asked to listen on.
func TestStartHonorsCustomTailnetAddr(t *testing.T) {
	custom := &fakeNode{}
	stack, err := startFake(t, context.Background(), custom, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), UI: true, TailnetAddr: ":9090",
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = stack.Shutdown(context.Background()) })
	if custom.lastTLSAddr != ":9090" {
		t.Errorf("ListenTLS addr = %q, want %q", custom.lastTLSAddr, ":9090")
	}

	def := &fakeNode{}
	stack, err = startFake(t, context.Background(), def, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err != nil {
		t.Fatalf("Start (default addr): %v", err)
	}
	t.Cleanup(func() { _ = stack.Shutdown(context.Background()) })
	if def.lastTLSAddr != DefaultTailnetAddr {
		t.Errorf("ListenTLS addr = %q, want default %q", def.lastTLSAddr, DefaultTailnetAddr)
	}
}

// TestStartRetriesTransientStartFailures: two failures then success stay
// inside the 3-attempt budget.
func TestStartRetriesTransientStartFailures(t *testing.T) {
	boom := errors.New("control plane hiccup")
	fake := &fakeNode{startErrs: []error{boom, boom}}
	stack, err := startFake(t, context.Background(), fake, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: true, UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = stack.Shutdown(context.Background()) })
	if fake.startCount() != 3 {
		t.Fatalf("node started %d times, want 3 (two failures + success)", fake.startCount())
	}
}

// TestStartFailsAfterExhaustedBudget: permanent failure aborts the boot.
func TestStartFailsAfterExhaustedBudget(t *testing.T) {
	fake := &fakeNode{startErrs: []error{errors.New("down"), errors.New("down"), errors.New("down")}}
	_, err := startFake(t, context.Background(), fake, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: true, UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err == nil {
		t.Fatal("Start succeeded, want failure after the retry budget")
	}
	if got := fake.startCount(); got != 3 {
		t.Fatalf("node started %d times, want exactly the 3-attempt budget", got)
	}
}

// TestStartAbortOnContextCancel: a canceled context during the retry wait
// stops the boot and closes the node.
func TestStartAbortOnContextCancel(t *testing.T) {
	fake := &fakeNode{startErrs: []error{errors.New("down")}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	_, err := Start(ctx, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: true, UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler}, Options{
		NewNode:       func(Config) (Node, error) { return fake, nil },
		StartAttempts: 3,
		StartDelay:    50 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("Start succeeded, want abort after context cancellation")
	}
	if !fake.isClosed() {
		t.Error("node not closed after abort")
	}
}

// TestStartRejectsNoListenerConfig: a node with neither listener serves
// nothing; the defensive error keeps the misconfiguration from booting
// even if config validation was bypassed.
func TestStartRejectsNoListenerConfig(t *testing.T) {
	constructed := false
	_, err := Start(context.Background(), Config{AuthKey: "k", StateDir: t.TempDir()},
		Handlers{}, Options{NewNode: func(Config) (Node, error) {
			constructed = true
			return &fakeNode{}, nil
		}})
	if err == nil {
		t.Fatal("Start succeeded with no listeners, want error")
	}
	if constructed {
		t.Error("node constructed despite no-listener config")
	}
}

// TestStartListenerFailureShutsEverythingDown: if the second listener
// cannot open, the first is torn down and the error aborts the boot.
func TestStartListenerFailureShutsEverythingDown(t *testing.T) {
	fake := &fakeNode{failTLS: true}
	_, err := startFake(t, context.Background(), fake, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: true, UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err == nil {
		t.Fatal("Start succeeded with a failing listener, want error")
	}
	if !fake.isClosed() {
		t.Error("node not closed after listener failure")
	}
}

// TestShutdownDrainsServersAndClosesNode: after Shutdown the listeners are
// gone and the node is closed.
func TestShutdownDrainsServersAndClosesNode(t *testing.T) {
	fake := &fakeNode{}
	stack, err := startFake(t, context.Background(), fake, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: true, UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := stack.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if !fake.isClosed() {
		t.Error("node not closed after shutdown")
	}
	addr := fake.funnelLn.Addr().String()
	if resp, err := http.Get(fmt.Sprintf("http://%s/", addr)); err == nil {
		_ = resp.Body.Close()
		t.Error("funnel listener still accepting connections after shutdown")
	}
}

// A connection that has sent no request has nothing to wait for, on either
// listener (docs/03 §7).
func TestShutdownClosesUnusedConnections(t *testing.T) {
	fake := &fakeNode{}
	stack, err := startFake(t, context.Background(), fake, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: true, UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	for _, ln := range []net.Listener{fake.funnelLn, fake.tailnetLn} {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		// Connections are accepted in order: a later one's answer means
		// this one has been.
		_ = request(t, ln, http.MethodGet, "/").Body.Close()
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := time.Now()
	if err := stack.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := time.Since(start); got > 2*time.Second {
		t.Errorf("shutdown took %v", got)
	}
}

// Closing the node takes no context, so Shutdown stops waiting for it when its
// own ends (docs/03 §7).
func TestShutdownDoesNotOutwaitNodeClose(t *testing.T) {
	fake := &fakeNode{closeHangs: make(chan struct{})}
	stack, err := startFake(t, context.Background(), fake, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), UI: true,
	}, Handlers{Tailnet: okHandler})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer close(fake.closeHangs)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- stack.Shutdown(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown still waiting for the node after its deadline")
	}
}

// TestNewTSNetNodeCreatesStateDir0700 pins the security posture of the
// state dir (node keys live there, docs/26 §5).
func TestNewTSNetNodeCreatesStateDir0700(t *testing.T) {
	dir := t.TempDir() + "/tailscale"
	node, err := newTSNetNode(Config{StateDir: dir, Hostname: "runnero"})
	if err != nil {
		t.Fatalf("newTSNetNode: %v", err)
	}
	tsn, ok := node.(*tsnetNode)
	if !ok {
		t.Fatalf("newTSNetNode returned %T, want *tsnetNode", node)
	}
	if tsn.srv.Dir != dir || tsn.srv.Hostname != "runnero" || tsn.srv.AuthKey != "" {
		t.Errorf("tsnet.Server fields = (dir=%q hostname=%q authkey set: %v), unexpected", tsn.srv.Dir, tsn.srv.Hostname, tsn.srv.AuthKey != "")
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat state dir: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("state dir mode = %o, want 700", got)
	}
}

// TestFunnelListenerCutsSlowHeaderClient pins the slowloris bound: a client
// that opens a connection and never finishes its request headers is
// disconnected once ReadHeaderTimeout elapses (tsnet's funnel listener sets
// no deadlines of its own, docs/26 §5).
func TestFunnelListenerCutsSlowHeaderClient(t *testing.T) {
	fake := &fakeNode{}
	limits := DefaultFunnelLimits
	limits.ReadHeaderTimeout = 100 * time.Millisecond
	limits.ReadTimeout = 100 * time.Millisecond
	stack, err := Start(context.Background(), Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: true,
	}, Handlers{Funnel: FunnelHandler(nil)}, Options{
		NewNode:      func(Config) (Node, error) { return fake, nil },
		FunnelLimits: &limits,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = stack.Shutdown(context.Background()) })

	conn, err := net.Dial("tcp", fake.funnelLn.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	// Half a request line, then silence.
	if _, err := io.WriteString(conn, "POST /hooks/github HTTP/1.1\r\nHost: example.ts.net\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}

	start := time.Now()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 512)
	for {
		_, err := conn.Read(buf)
		if err == nil {
			continue // net/http may answer 408 before closing
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatalf("server held a slow-header connection for %s; want it closed after ~100ms", time.Since(start))
		}
		break // EOF / reset: the server closed the connection
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("slow-header connection closed after %s, want ~100ms", elapsed)
	}
}

// TestListenerLimitsAreScopedPerListener pins the timeout split: the public
// funnel gets the full set of bounds, the tailnet management listener only
// a header timeout, so long-lived ConnectRPC streams there are never cut by
// a ReadTimeout or WriteTimeout.
func TestListenerLimitsAreScopedPerListener(t *testing.T) {
	fake := &fakeNode{}
	stack, err := startFake(t, context.Background(), fake, Config{
		AuthKey: "k", Hostname: "runnero", StateDir: t.TempDir(), Funnel: true, UI: true,
	}, Handlers{Funnel: FunnelHandler(nil), Tailnet: okHandler})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = stack.Shutdown(context.Background()) })

	if len(stack.servers) != 2 {
		t.Fatalf("got %d servers, want 2", len(stack.servers))
	}
	funnel, tailnet := stack.servers[0], stack.servers[1]
	if funnel.ReadHeaderTimeout != DefaultFunnelLimits.ReadHeaderTimeout ||
		funnel.ReadTimeout != DefaultFunnelLimits.ReadTimeout ||
		funnel.WriteTimeout != DefaultFunnelLimits.WriteTimeout ||
		funnel.IdleTimeout != DefaultFunnelLimits.IdleTimeout ||
		funnel.MaxHeaderBytes != DefaultFunnelLimits.MaxHeaderBytes {
		t.Fatalf("funnel server limits = %+v, want DefaultFunnelLimits", funnel)
	}
	for name, d := range map[string]time.Duration{
		"ReadHeaderTimeout": funnel.ReadHeaderTimeout,
		"ReadTimeout":       funnel.ReadTimeout,
		"WriteTimeout":      funnel.WriteTimeout,
		"IdleTimeout":       funnel.IdleTimeout,
	} {
		if d <= 0 {
			t.Fatalf("funnel %s = %s, want > 0", name, d)
		}
	}
	if tailnet.ReadHeaderTimeout <= 0 {
		t.Fatalf("tailnet ReadHeaderTimeout = %s, want > 0", tailnet.ReadHeaderTimeout)
	}
	if tailnet.ReadTimeout != 0 || tailnet.WriteTimeout != 0 {
		t.Fatalf("tailnet ReadTimeout/WriteTimeout = %s/%s, want 0 (streams must not be cut)", tailnet.ReadTimeout, tailnet.WriteTimeout)
	}
}
