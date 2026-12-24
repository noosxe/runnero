package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
	"github.com/noosxe/runnero/internal/server"
	"github.com/noosxe/runnero/internal/tailscale"
)

// fakeTailscaleNode is a hermetic tailscale.Node: real loopback listeners
// instead of a real tailnet, so the production daemon wiring is exercised
// end-to-end without the Tailscale control plane.
type fakeTailscaleNode struct {
	mu        sync.Mutex
	closed    bool
	funnelLn  net.Listener
	tailnetLn net.Listener
	onClose   func() // runs as the node closes, after its servers stopped
}

func (f *fakeTailscaleNode) Start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = false
	return nil
}

func (f *fakeTailscaleNode) ListenFunnel(_, _ string) (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err == nil {
		f.mu.Lock()
		f.funnelLn = ln
		f.mu.Unlock()
	}
	return ln, err
}

func (f *fakeTailscaleNode) ListenTLS(_, _ string) (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err == nil {
		f.mu.Lock()
		f.tailnetLn = ln
		f.mu.Unlock()
	}
	return ln, err
}

func (f *fakeTailscaleNode) DNSName() string { return "runnero.example.ts.net" }

func (f *fakeTailscaleNode) Close() error {
	if f.onClose != nil {
		f.onClose()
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

func (f *fakeTailscaleNode) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// lastTailscaleBoot records what the daemon wiring passed down to
// startTailscale so tests can assert the config plumb-through and reach
// the fake's listeners.
var lastTailscaleBoot struct {
	mu          sync.Mutex
	cfg         tailscale.Config
	node        *fakeTailscaleNode
	constructed bool
}

func resetLastTailscaleBoot() {
	lastTailscaleBoot.mu.Lock()
	defer lastTailscaleBoot.mu.Unlock()
	lastTailscaleBoot.cfg = tailscale.Config{}
	lastTailscaleBoot.node = nil
	lastTailscaleBoot.constructed = false
}

// fakeStartTailscale replaces the production seam: same Start semantics,
// but the embedded node is the loopback fake, with a fast retry budget.
func fakeStartTailscale(ctx context.Context, cfg tailscale.Config, handlers tailscale.Handlers, opts tailscale.Options) (*tailscale.Stack, error) {
	lastTailscaleBoot.mu.Lock()
	lastTailscaleBoot.cfg = cfg
	lastTailscaleBoot.constructed = true
	lastTailscaleBoot.mu.Unlock()

	node := &fakeTailscaleNode{}
	opts.NewNode = func(tailscale.Config) (tailscale.Node, error) { return node, nil }
	opts.StartAttempts = 2
	opts.StartDelay = time.Millisecond

	stack, err := tailscale.Start(ctx, cfg, handlers, opts)
	if err == nil {
		lastTailscaleBoot.mu.Lock()
		lastTailscaleBoot.node = node
		lastTailscaleBoot.mu.Unlock()
	}
	return stack, err
}

func overrideStartTailscale(t *testing.T, fn func(context.Context, tailscale.Config, tailscale.Handlers, tailscale.Options) (*tailscale.Stack, error)) {
	t.Helper()
	resetLastTailscaleBoot()
	orig := startTailscale
	startTailscale = fn
	t.Cleanup(func() { startTailscale = orig })
}

// TestDaemonTailscaleOffByDefault pins the opt-in contract (docs/26 §4):
// without an auth key the integration is completely inert — no node is
// ever constructed, and stray tailscale variables never fail the boot.
func TestDaemonTailscaleOffByDefault(t *testing.T) {
	overrideStartTailscale(t, fakeStartTailscale)
	// Explicit empties beat any ambient values; the bogus bool must be
	// ignored because the feature is off.
	t.Setenv("SUPERVISOR_TAILSCALE_AUTHKEY", "")
	t.Setenv("SUPERVISOR_TAILSCALE_FUNNEL", "bogus")
	t.Setenv("SUPERVISOR_TAILSCALE_UI", "also-bogus")
	bootDaemonForTest(t)

	lastTailscaleBoot.mu.Lock()
	defer lastTailscaleBoot.mu.Unlock()
	if lastTailscaleBoot.constructed {
		t.Error("tailscale node constructed without an auth key")
	}
}

// TestDaemonTailscaleEnabledServesBothListeners is the RUN-155 acceptance
// test: an enabled boot constructs the embedded node, serves the funnel
// mux (webhooks only) and the full tailnet handler, plumbs the resolved
// config through, and tears everything down on shutdown.
func TestDaemonTailscaleEnabledServesBothListeners(t *testing.T) {
	overrideStartTailscale(t, fakeStartTailscale)
	// The daemon shut down by bootDaemonForTest's cleanup before this
	// assertion runs (cleanups are LIFO).
	t.Cleanup(func() {
		lastTailscaleBoot.mu.Lock()
		node := lastTailscaleBoot.node
		lastTailscaleBoot.mu.Unlock()
		if node == nil {
			t.Error("no tailscale node was constructed")
			return
		}
		if !node.isClosed() {
			t.Error("tailscale node not closed after daemon shutdown")
		}
	})
	t.Setenv("SUPERVISOR_TAILSCALE_AUTHKEY", "tskey-authority-0123456789abcdef")
	t.Setenv("SUPERVISOR_WEBHOOK_GITHUB_SECRET", testWebhookSecret)
	// Funnel opted in explicitly: it is off by default (see
	// TestDaemonTailscaleFunnelOffByDefault).
	t.Setenv("SUPERVISOR_TAILSCALE_FUNNEL", "true")
	_ = bootDaemonForTest(t)

	lastTailscaleBoot.mu.Lock()
	if !lastTailscaleBoot.constructed || lastTailscaleBoot.node == nil {
		lastTailscaleBoot.mu.Unlock()
		t.Fatal("enabled boot did not construct the tailscale node")
	}
	cfg := lastTailscaleBoot.cfg
	node := lastTailscaleBoot.node
	lastTailscaleBoot.mu.Unlock()

	// Config plumb-through: defaults resolved by internal/config.
	if cfg.AuthKey != "tskey-authority-0123456789abcdef" {
		t.Errorf("AuthKey = %q, want the configured key", cfg.AuthKey)
	}
	if cfg.Hostname != "runnero" {
		t.Errorf("Hostname = %q, want default %q", cfg.Hostname, "runnero")
	}
	if !cfg.Funnel || !cfg.UI {
		t.Errorf("Funnel/UI = %t/%t, want funnel true (opted in) and UI true (default)", cfg.Funnel, cfg.UI)
	}
	if base := filepath.Base(cfg.StateDir); base != "tailscale" || !filepath.IsAbs(cfg.StateDir) {
		t.Errorf("StateDir = %q, want an absolute <data-dir>/tailscale", cfg.StateDir)
	}
	if cfg.TailnetAddr != ":8443" {
		t.Errorf("TailnetAddr = %q, want default %q", cfg.TailnetAddr, ":8443")
	}

	// Funnel listener: webhook-only surface over the real daemon wiring.
	resp, err := http.Get(fmt.Sprintf("http://%s/", node.funnelLn.Addr().String()))
	if err != nil {
		t.Fatalf("GET funnel /: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("funnel GET / = %d, want 404", resp.StatusCode)
	}
	signResp := signedWebhook(t, fmt.Sprintf("http://%s/hooks/github", node.funnelLn.Addr()), testWebhookSecret, queuedJobPayload, "workflow_job")
	defer func() { _ = signResp.Body.Close() }()
	if signResp.StatusCode != http.StatusAccepted {
		t.Fatalf("signed webhook through the funnel = %d, want 202", signResp.StatusCode)
	}

	// Tailnet listener: the full server handler (health answers).
	healthResp, err := http.Get(fmt.Sprintf("http://%s/healthz", node.tailnetLn.Addr().String()))
	if err != nil {
		t.Fatalf("GET tailnet /healthz: %v", err)
	}
	defer func() { _ = healthResp.Body.Close() }()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("tailnet GET /healthz = %d, want 200", healthResp.StatusCode)
	}

	// The tailnet listener applies the request size limit too (docs/05 §8),
	// to a declared length and to a chunked body alike.
	loginURL := fmt.Sprintf("http://%s%s", node.tailnetLn.Addr(), supervisorv1connect.AuthServiceLoginProcedure)
	oversized := make([]byte, server.MaxPublicRPCMessageBytes+6)
	for name, body := range map[string]io.Reader{
		"declared": bytes.NewReader(oversized),
		"chunked":  io.MultiReader(bytes.NewReader(oversized)),
	} {
		resp, err := http.Post(loginURL, "application/proto", body)
		if err != nil {
			t.Fatalf("%s oversized POST to tailnet: %v", name, err)
		}
		reply, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusTooManyRequests || !bytes.Contains(reply, []byte(`"resource_exhausted"`)) {
			t.Fatalf("%s oversized POST to tailnet = %d %q (%v), want resource_exhausted", name, resp.StatusCode, reply, err)
		}
	}
}

// TestDaemonTailscaleCallsAreLoggedAsTSNet pins that the management listener
// gets the handler which names it in the call log (RUN-316).
func TestDaemonTailscaleCallsAreLoggedAsTSNet(t *testing.T) {
	handlers := make(chan http.Handler, 1)
	overrideStartTailscale(t, func(ctx context.Context, cfg tailscale.Config, h tailscale.Handlers, opts tailscale.Options) (*tailscale.Stack, error) {
		handlers <- h.Tailnet
		return fakeStartTailscale(ctx, cfg, h, opts)
	})
	t.Setenv("SUPERVISOR_TAILSCALE_AUTHKEY", "tskey-authority-0123456789abcdef")
	_ = bootDaemonForTest(t)

	// A call without a session is a warning, written to the boot log file
	// before ServeHTTP returns.
	req := httptest.NewRequest(http.MethodPost, "/supervisor.v1.PoolService/ListPools", nil)
	req.Header.Set("Content-Type", "application/proto")
	(<-handlers).ServeHTTP(httptest.NewRecorder(), req)

	files, err := filepath.Glob(filepath.Join(os.Getenv("SUPERVISOR_DATA_DIR"), "logs", "supervisor", "*.ndjson"))
	if err != nil || len(files) != 1 {
		t.Fatalf("boot log files = %v (%v)", files, err)
	}
	log, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), `"listener":"tsnet"`) {
		t.Errorf("no record with listener=tsnet:\n%s", log)
	}
}

// TestDaemonShutdownReportsTailnetSuppressedWarnings pins that the call log's
// pending counts are written after the Tailscale listener has stopped too,
// which is after the direct one (RUN-316).
func TestDaemonShutdownReportsTailnetSuppressedWarnings(t *testing.T) {
	overrideStartTailscale(t, func(ctx context.Context, cfg tailscale.Config, h tailscale.Handlers, opts tailscale.Options) (*tailscale.Stack, error) {
		stack, err := fakeStartTailscale(ctx, cfg, h, opts)
		lastTailscaleBoot.mu.Lock()
		defer lastTailscaleBoot.mu.Unlock()
		if node := lastTailscaleBoot.node; node != nil {
			// Three more refused calls than the allowance, all made once the
			// direct listener is already down.
			node.onClose = func() {
				for range 13 {
					req := httptest.NewRequest(http.MethodPost, "/supervisor.v1.PoolService/ListPools", nil)
					req.Header.Set("Content-Type", "application/proto")
					h.Tailnet.ServeHTTP(httptest.NewRecorder(), req)
				}
			}
		}
		return stack, err
	})
	t.Setenv("SUPERVISOR_TAILSCALE_AUTHKEY", "tskey-authority-0123456789abcdef")
	validKeyEnv(t)
	setFakeDocker(t)
	dataDir, port := t.TempDir(), freePort(t)
	t.Setenv("SUPERVISOR_DATA_DIR", dataDir)
	t.Setenv("SUPERVISOR_PORT", strconv.Itoa(port))
	root := NewRootCommand()
	if err := bindFlagsToConfig(root, nil); err != nil {
		t.Fatalf("loading configuration: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runDaemonContext(ctx) }()
	getHealth(t, fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	http.DefaultClient.CloseIdleConnections() // see bootDaemonForTest
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("daemon returned %v after shutdown", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("daemon did not shut down after context cancellation")
	}

	files, err := filepath.Glob(filepath.Join(dataDir, "logs", "supervisor", "*.ndjson"))
	if err != nil || len(files) != 1 {
		t.Fatalf("boot log files = %v (%v)", files, err)
	}
	log, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	const summary = `"msg":"suppressed unauthenticated rpc warnings","module":"server","listener":"tsnet","allowance":"general","count":3}`
	if got := strings.Count(string(log), summary); got != 1 {
		t.Errorf("summaries = %d, want 1:\n%s", got, log)
	}
}

// TestDaemonTailscaleFunnelOffByDefault pins the opt-in posture: an auth
// key alone constructs the node and serves the tailnet UI, but never the
// public funnel listener — only the deployment that receives provider
// webhooks opts in with SUPERVISOR_TAILSCALE_FUNNEL=true.
func TestDaemonTailscaleFunnelOffByDefault(t *testing.T) {
	overrideStartTailscale(t, fakeStartTailscale)
	t.Cleanup(func() {
		lastTailscaleBoot.mu.Lock()
		node := lastTailscaleBoot.node
		cfg := lastTailscaleBoot.cfg
		lastTailscaleBoot.mu.Unlock()
		if node == nil {
			t.Error("no tailscale node was constructed")
			return
		}
		if !node.isClosed() {
			t.Error("tailscale node not closed after daemon shutdown")
		}
		if node.funnelLn != nil {
			t.Error("funnel listener opened with default config, want opt-in only")
		}
		if cfg.Funnel {
			t.Error("cfg.Funnel = true with default config, want false")
		}
		if !cfg.UI {
			t.Error("cfg.UI = false with default config, want true")
		}
	})
	t.Setenv("SUPERVISOR_TAILSCALE_AUTHKEY", "tskey-authority-0123456789abcdef")
	_ = bootDaemonForTest(t)
}

// TestDaemonTailscaleBootFailureAbortsBoot pins fail-fast (docs/26 §3): a
// node that cannot start aborts the daemon boot with a clear error — no
// silent degrade to LAN-only.
func TestDaemonTailscaleBootFailureAbortsBoot(t *testing.T) {
	overrideStartTailscale(t, func(context.Context, tailscale.Config, tailscale.Handlers, tailscale.Options) (*tailscale.Stack, error) {
		return nil, errors.New("tailscale: node failed to start after 2 attempts: control plane unreachable")
	})
	t.Setenv("SUPERVISOR_TAILSCALE_AUTHKEY", "tskey-authority-0123456789abcdef")

	validKeyEnv(t)
	fake := setFakeDocker(t)
	t.Setenv("SUPERVISOR_DATA_DIR", t.TempDir())
	t.Setenv("SUPERVISOR_PORT", strconv.Itoa(freePort(t)))
	root := NewRootCommand()
	if err := bindFlagsToConfig(root, nil); err != nil {
		t.Fatalf("loading configuration: %v", err)
	}

	// RUN-160: an uncancellable Background context is deliberate here. A
	// failed boot must tear down its own background loops (the pool
	// controller's /events stream in particular) before returning — the
	// pre-RUN-160 daemon leaked them, and this test hung for exactly 300s in
	// fakedocker's eventsBackstop, dominating the Go CI Test step (RUN-159).
	err := runDaemonContext(context.Background())
	if err == nil {
		t.Fatal("daemon booted despite tailscale failure, want abort")
	}
	if !strings.Contains(err.Error(), "tailscale") {
		t.Fatalf("boot error = %v, want it to name tailscale", err)
	}

	// RUN-160: the daemon's teardown must have released the /events stream by
	// the time the boot error returns — otherwise fakedocker's Close below
	// blocks until its 5-minute eventsBackstop (the old 300s CI hang).
	deadline := time.Now().Add(5 * time.Second)
	for fake.EventsStreamsActive() > 0 {
		if time.Now().After(deadline) {
			// Force-release the leaked stream so cleanup's fake.Close isn't
			// itself blocked until the backstop — fail fast instead.
			fake.CloseClientConnections()
			t.Fatal("daemon leaked its /events stream after a failed boot")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
