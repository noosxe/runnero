// Package tailscale embeds a Tailscale node in the supervisor process
// (RUN-155, docs/26): a public Funnel listener serving only the
// HMAC-verified webhook route group, and a tailnet-only HTTPS listener
// serving the full management handler. The integration is completely off
// unless the operator sets SUPERVISOR_TAILSCALE_AUTHKEY.
package tailscale

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"tailscale.com/tsnet"

	"github.com/noosxe/runnero/internal/httpconn"
	"github.com/noosxe/runnero/internal/logging"
)

var logger = logging.For("tailscale")

// Listener addresses (docs/26 §3, docs/38): the funnel is pinned to :443 —
// upstream Funnel allows 443/8443/10000 only, and :443 is the only port that
// yields a suffix-free public webhook URL. The tailnet-only management
// listener defaults to :8443 and is configurable via
// SUPERVISOR_TAILSCALE_UI_PORT (docs/38). Funnel and tailnet listeners
// cannot share a port (upstream serve/funnel limitation).
const (
	FunnelAddr         = ":443"
	DefaultTailnetAddr = ":8443"
)

// Boot retry defaults (docs/26 §3): ride transient control-plane hiccups,
// then fail the boot — the operator explicitly asked for Tailscale, so a
// silent degrade would hide breakage.
const (
	DefaultStartAttempts = 3
	DefaultStartDelay    = 10 * time.Second
)

// ServerLimits bounds how long a client may hold an HTTP connection and how
// much header data it may send (docs/26 §5). A zero field means "no limit"
// (net/http semantics), except MaxHeaderBytes where zero means the net/http
// default.
type ServerLimits struct {
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	MaxHeaderBytes    int
}

// DefaultFunnelLimits bounds every connection on the public funnel listener.
// tsnet's ListenFunnel wraps the netstack listener in tls.NewListener and
// sets no deadlines of its own, so without these a slow client could hold a
// connection and its goroutine forever (slowloris). The funnel serves a
// single short request type (a webhook of at most webhook.MaxBodyBytes):
//   - ReadHeaderTimeout 10s: request headers arrive in one round trip.
//   - ReadTimeout 30s: headers plus a 1 MiB body, even over a slow link.
//   - WriteTimeout 30s: the receiver flushes its ack before dispatching.
//   - IdleTimeout 60s: keep-alive between deliveries.
//   - MaxHeaderBytes 64 KiB: provider webhook headers are well under 4 KiB.
var DefaultFunnelLimits = ServerLimits{
	ReadHeaderTimeout: 10 * time.Second,
	ReadTimeout:       30 * time.Second,
	WriteTimeout:      30 * time.Second,
	IdleTimeout:       60 * time.Second,
	MaxHeaderBytes:    64 << 10,
}

// DefaultTailnetLimits bounds the tailnet-only management listener. It only
// limits the header phase: the management handler serves long-lived
// ConnectRPC server streams (log tailing, events), which a ReadTimeout or
// WriteTimeout would cut. The listener is reachable only from tailnet
// members, and the management API sits behind supervisor authentication.
var DefaultTailnetLimits = ServerLimits{
	ReadHeaderTimeout: 10 * time.Second,
}

// Node abstracts the embedded tsnet server behind the exact surface the
// supervisor needs, so daemon tests can substitute a fake
// (docs/26 §7). The concrete implementation always applies
// tsnet.FunnelOnly() to funnel listeners: even tailnet clients are meant
// to use the tailnet listener, never the public one.
type Node interface {
	// Start connects the node to the tailnet, blocking until it is online
	// (using AuthKey when the node is not yet enrolled; state in the state
	// dir short-circuits later boots).
	Start() error
	// ListenFunnel opens the public Funnel TLS listener (automatic ts.net
	// certificates).
	ListenFunnel(network, addr string) (net.Listener, error)
	// ListenTLS opens a tailnet-only TLS listener (automatic ts.net
	// certificates); reachable only inside the tailnet by construction.
	ListenTLS(network, addr string) (net.Listener, error)
	// DNSName returns the node's fully-qualified ts.net DNS name, or ""
	// before the node is online.
	DNSName() string
	// Close shuts the node down and releases its resources.
	Close() error
}

// Config carries the resolved supervisor configuration for the embedded
// node (from config.Config after validation).
type Config struct {
	// AuthKey enrolls the node on first boot; ignored on later boots while
	// node state exists (upstream behavior).
	AuthKey string
	// Hostname is the node name inside the tailnet; the final DNS name is
	// <hostname>.<tailnet>.ts.net.
	Hostname string
	// StateDir holds node identity and certificates; keep it inside the
	// supervisor data volume (created 0700).
	StateDir string
	// Funnel opens the public webhook listener on FunnelAddr.
	Funnel bool
	// UI opens the tailnet-only management listener on TailnetAddr (the
	// Config.TailnetAddr address, default DefaultTailnetAddr).
	UI bool
	// TailnetAddr is the listen address for the tailnet-only management
	// listener (docs/38); empty resolves to DefaultTailnetAddr. The funnel
	// has no equivalent — it stays pinned to FunnelAddr.
	TailnetAddr string
}

// Handlers pairs the http.Handler served on each listener.
type Handlers struct {
	// Funnel serves POST /hooks/{provider} only (FunnelHandler).
	Funnel http.Handler
	// Tailnet serves the full management handler (server.Handler()).
	Tailnet http.Handler
}

// Options parameterizes Start. The zero value is production behavior.
type Options struct {
	// NewNode constructs the node; tests inject a fake. nil uses the real
	// tsnet implementation.
	NewNode func(Config) (Node, error)
	// StartAttempts bounds the boot retry (default DefaultStartAttempts).
	StartAttempts int
	// StartDelay separates the attempts (default DefaultStartDelay).
	StartDelay time.Duration
	// FunnelLimits overrides DefaultFunnelLimits; tests use short timeouts.
	FunnelLimits *ServerLimits
	// TailnetLimits overrides DefaultTailnetLimits.
	TailnetLimits *ServerLimits
}

// Stack owns the embedded node and the HTTPS servers it serves.
type Stack struct {
	node    Node
	servers []*http.Server
}

// Start constructs the embedded node, connects it with a bounded retry,
// opens the configured listeners, and serves their handlers in background
// goroutines. It returns once everything is serving; any error aborts the
// caller's boot (docs/26 §3: on-mode boot is fail-fast).
func Start(ctx context.Context, cfg Config, handlers Handlers, opts Options) (*Stack, error) {
	if !cfg.Funnel && !cfg.UI {
		return nil, fmt.Errorf("tailscale: enabled with no listeners: open the funnel (%s) and/or the management listener (%s), or unset the auth key", FunnelAddr, DefaultTailnetAddr)
	}

	newNode := opts.NewNode
	if newNode == nil {
		newNode = newTSNetNode
	}
	node, err := newNode(cfg)
	if err != nil {
		return nil, fmt.Errorf("tailscale: constructing node: %w", err)
	}

	attempts := opts.StartAttempts
	if attempts <= 0 {
		attempts = DefaultStartAttempts
	}
	delay := opts.StartDelay
	if delay <= 0 {
		delay = DefaultStartDelay
	}
	for attempt := 1; ; attempt++ {
		err = node.Start()
		if err == nil {
			break
		}
		if attempt == attempts {
			return nil, fmt.Errorf("tailscale: node failed to start after %d attempts: %w", attempts, err)
		}
		logger.Warn("tailscale node failed to start, retrying",
			"attempt", attempt,
			"attempts", attempts,
			"retry_in", delay.String(),
			"err", err,
		)
		select {
		case <-ctx.Done():
			_ = node.Close()
			return nil, fmt.Errorf("tailscale: node start aborted: %w", ctx.Err())
		case <-time.After(delay):
		}
	}

	funnelLimits := DefaultFunnelLimits
	if opts.FunnelLimits != nil {
		funnelLimits = *opts.FunnelLimits
	}
	tailnetLimits := DefaultTailnetLimits
	if opts.TailnetLimits != nil {
		tailnetLimits = *opts.TailnetLimits
	}

	stack := &Stack{node: node}
	if err := stack.serve(cfg, handlers, funnelLimits, tailnetLimits); err != nil {
		_ = stack.Shutdown(context.Background())
		return nil, err
	}
	return stack, nil
}

// serve opens the configured listeners and serves them. Any failure is
// fatal for the stack; the caller shuts down what already came up.
func (s *Stack) serve(cfg Config, handlers Handlers, funnelLimits, tailnetLimits ServerLimits) error {
	dns := s.node.DNSName()
	tailnetAddr := cfg.TailnetAddr
	if tailnetAddr == "" {
		tailnetAddr = DefaultTailnetAddr
	}
	if cfg.Funnel {
		if err := s.serveOne(FunnelAddr, handlers.Funnel, funnelLimits, s.node.ListenFunnel); err != nil {
			return err
		}
		logger.Info("tailscale funnel listener serving",
			"url", "https://"+dns+FunnelAddr,
			"routes", "POST /hooks/{github,gitea,forgejo}",
		)
	}
	if cfg.UI {
		if err := s.serveOne(tailnetAddr, handlers.Tailnet, tailnetLimits, s.node.ListenTLS); err != nil {
			return err
		}
		logger.Info("tailscale management listener serving",
			"url", "https://"+dns+tailnetAddr,
		)
	}
	return nil
}

// serveOne opens one listener and serves handler on it in a goroutine, with
// its own http.Server bounded by limits.
func (s *Stack) serveOne(addr string, handler http.Handler, limits ServerLimits, listen func(network, addr string) (net.Listener, error)) error {
	if handler == nil {
		return fmt.Errorf("tailscale: no handler configured for listener %s", addr)
	}
	ln, err := listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("tailscale: opening listener %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: limits.ReadHeaderTimeout,
		ReadTimeout:       limits.ReadTimeout,
		WriteTimeout:      limits.WriteTimeout,
		IdleTimeout:       limits.IdleTimeout,
		MaxHeaderBytes:    limits.MaxHeaderBytes,
	}
	httpconn.CloseUnusedOnShutdown(srv)
	s.servers = append(s.servers, srv)
	go func() {
		if err := srv.Serve(ln); err != nil && !strings.Contains(err.Error(), "Server closed") {
			logger.Error("tailscale listener failed", "addr", addr, "err", err)
		}
	}()
	return nil
}

// Shutdown drains the HTTPS servers, then closes the node, waiting for both no
// longer than ctx. Tailscale failure must never block the supervisor's core
// shutdown path, so callers treat any returned error as warn-and-continue.
func (s *Stack) Shutdown(ctx context.Context) error {
	var firstErr error
	for _, srv := range s.servers {
		if err := srv.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := s.closeNode(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	if firstErr != nil {
		return fmt.Errorf("tailscale: shutdown: %w", firstErr)
	}
	return nil
}

// closeNode closes the node, giving up on the wait when ctx ends: tsnet's Close
// takes no context and can block for seconds. It carries on meanwhile. A
// process exit that cuts it short does no harm: tsnet replaces its state file
// atomically, and nothing uses the node after Shutdown.
func (s *Stack) closeNode(ctx context.Context) error {
	closed := make(chan error, 1)
	go func() { closed <- s.node.Close() }()
	select {
	case err := <-closed:
		return err
	case <-ctx.Done():
		return fmt.Errorf("closing the node: %w", ctx.Err())
	}
}

// tsnetNode is the real Node implementation backed by tailscale.com/tsnet.
type tsnetNode struct {
	srv *tsnet.Server
}

// newTSNetNode builds the embedded node: state under the (0700) state dir,
// tsnet's own logs routed into the supervisor logger so enrollment and
// boot problems are visible locally (docs/26 §5).
func newTSNetNode(cfg Config) (Node, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating state dir %q: %w", cfg.StateDir, err)
	}
	logf := func(format string, args ...any) {
		logger.Info(strings.TrimSpace(fmt.Sprintf(format, args...)))
	}
	return &tsnetNode{
		srv: &tsnet.Server{
			Dir:      cfg.StateDir,
			Hostname: cfg.Hostname,
			AuthKey:  cfg.AuthKey,
			UserLogf: logf,
			Logf:     logf,
		},
	}, nil
}

func (n *tsnetNode) Start() error { return n.srv.Start() }

func (n *tsnetNode) ListenFunnel(network, addr string) (net.Listener, error) {
	return n.srv.ListenFunnel(network, addr, tsnet.FunnelOnly())
}

func (n *tsnetNode) ListenTLS(network, addr string) (net.Listener, error) {
	return n.srv.ListenTLS(network, addr)
}

// DNSName reports the node's fully-qualified ts.net DNS name
// (<hostname>.<tailnet>.ts.net), or "" before the node is online.
//
// CertDomains is the preferred source but only fills once a certificate
// exists (issued lazily on first TLS use), so fall back to the node's
// status — otherwise the boot log would print a URL without a host
// (observed live: "https://:443").
func (n *tsnetNode) DNSName() string {
	if domains := n.srv.CertDomains(); len(domains) > 0 {
		return domains[0]
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return ""
	}
	st, err := lc.Status(context.Background())
	if err != nil || st == nil || st.Self == nil {
		return ""
	}
	return strings.TrimSuffix(st.Self.DNSName, ".")
}

func (n *tsnetNode) Close() error { return n.srv.Close() }
