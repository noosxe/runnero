package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/noosxe/runnero/internal/db"
	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
)

const (
	rpcTestToken = "rpc-test-session"
	rpcSecret    = "s3cr3t-do-not-log"
)

// fakeRPCPools scripts one unary and one streaming procedure.
type fakeRPCPools struct {
	supervisorv1connect.UnimplementedPoolServiceHandler
	list  func(context.Context) error
	watch func(context.Context, *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error
}

func (f *fakeRPCPools) ListPools(ctx context.Context, _ *connect.Request[supervisorv1.ListPoolsRequest]) (*connect.Response[supervisorv1.ListPoolsResponse], error) {
	if f.list != nil {
		if err := f.list(ctx); err != nil {
			return nil, err
		}
	}
	// Not empty, so that the response takes a Write.
	return connect.NewResponse(&supervisorv1.ListPoolsResponse{Pools: []*supervisorv1.Pool{{Name: "p"}}}), nil
}

func (f *fakeRPCPools) WatchPools(ctx context.Context, _ *connect.Request[supervisorv1.WatchPoolsRequest], stream *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
	return f.watch(ctx, stream)
}

// logLines collects the records the call log writes, one per Write.
type logLines struct {
	mu    sync.Mutex
	all   bytes.Buffer
	lines chan map[string]any
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	l.all.Write(p)
	l.mu.Unlock()
	var record map[string]any
	if err := json.Unmarshal(p, &record); err != nil {
		return 0, err
	}
	l.lines <- record
	return len(p), nil
}

func (l *logLines) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all.String()
}

// next returns the next record, waiting for the request to finish.
func (l *logLines) next(t *testing.T) map[string]any {
	t.Helper()
	select {
	case r := <-l.lines:
		return r
	case <-time.After(30 * time.Second):
		t.Fatal("no log record")
		return nil
	}
}

func (l *logLines) none(t *testing.T) {
	t.Helper()
	select {
	case r := <-l.lines:
		t.Fatalf("unexpected log record: %v", r)
	default:
	}
}

type rpcTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *rpcTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *rpcTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type rpcEnv struct {
	server *Server
	pools  *fakeRPCPools
	logs   *logLines
	clock  *rpcTestClock
}

func newRPCEnv(t *testing.T) *rpcEnv {
	t.Helper()
	auth := &mockAuthDB{
		session: db.Session{ID: 7, UserID: 1, TokenHash: HashToken(rpcTestToken), ExpiresAt: time.Now().Add(24 * time.Hour), AbsoluteExpiresAt: time.Now().Add(48 * time.Hour)},
		user:    db.AdminUser{ID: 1, Username: "admin", Role: "admin"},
	}
	env := &rpcEnv{
		server: New(Options{AuthDB: auth, Session: SessionConfig{IdleTimeout: time.Hour, AbsoluteTimeout: 48 * time.Hour}}),
		pools:  &fakeRPCPools{},
		logs:   &logLines{lines: make(chan map[string]any, 256)},
		clock:  &rpcTestClock{now: time.Unix(1000, 0)},
	}
	env.server.rpcLog.logger = slog.New(slog.NewJSONHandler(env.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	env.server.rpcLog.now = env.clock.Now
	path, handler := supervisorv1connect.NewPoolServiceHandler(env.pools, env.server.ConnectHandlerOptions()...)
	env.server.MountConnectHandler(path, handler)
	return env
}

func (e *rpcEnv) serve(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts
}

func (e *rpcEnv) client(t *testing.T) supervisorv1connect.PoolServiceClient {
	t.Helper()
	ts := e.serve(t, e.server.Handler())
	return supervisorv1connect.NewPoolServiceClient(ts.Client(), ts.URL)
}

func authed[T any](msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set("Cookie", "session_token="+rpcTestToken)
	return req
}

func wantRecord(t *testing.T, got map[string]any, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if fmt.Sprint(got[k]) != fmt.Sprint(v) {
			t.Errorf("%s = %v, want %v (record %v)", k, got[k], v, got)
		}
	}
}

func TestRPCLogUnaryOutcomes(t *testing.T) {
	procedure := supervisorv1connect.PoolServiceListPoolsProcedure
	for _, tc := range []struct {
		name string
		list func(*rpcEnv) error
		want map[string]any
	}{
		{"success", func(*rpcEnv) error { return nil }, map[string]any{
			"level": "DEBUG", "outcome": "ok", "code": "ok", "status": 200, "duration": "0s",
		}},
		{"handler error", func(*rpcEnv) error {
			return connect.NewError(connect.CodeInternal, errors.New("provider said "+rpcSecret))
		}, map[string]any{"level": "WARN", "outcome": "error", "code": "internal", "status": 500}},
		{"slow", func(e *rpcEnv) error { e.clock.Advance(slowRPCThreshold); return nil }, map[string]any{
			"level": "WARN", "outcome": "slow", "code": "ok", "duration": "5s",
		}},
		{"just under the threshold", func(e *rpcEnv) error { e.clock.Advance(slowRPCThreshold - time.Millisecond); return nil }, map[string]any{
			"level": "DEBUG", "outcome": "ok",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRPCEnv(t)
			env.pools.list = func(context.Context) error { return tc.list(env) }
			_, _ = env.client(t).ListPools(t.Context(), authed(&supervisorv1.ListPoolsRequest{}))

			got := env.logs.next(t)
			tc.want["procedure"], tc.want["listener"], tc.want["msg"] = procedure, "direct", "rpc call"
			wantRecord(t, got, tc.want)
			env.logs.none(t)
			if strings.Contains(env.logs.text(), rpcSecret) {
				t.Errorf("error text leaked: %s", env.logs.text())
			}
		})
	}
}

func TestRPCLogClientGoneBeforeResponse(t *testing.T) {
	env := newRPCEnv(t)
	started := make(chan struct{})
	env.pools.list = func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return nil // the handler succeeds; nobody is there to hear it
	}
	client := env.client(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = client.ListPools(ctx, authed(&supervisorv1.ListPoolsRequest{}))
	}()
	<-started
	cancel()
	<-done

	wantRecord(t, env.logs.next(t), map[string]any{"level": "WARN", "outcome": "client_gone", "code": "ok"})
}

// brokenWriter fails writes or flushes the way a lost connection does.
type brokenWriter struct {
	header             http.Header
	writeErr, flushErr error
}

func (w *brokenWriter) Header() http.Header { return w.header }
func (w *brokenWriter) WriteHeader(int)     {}
func (w *brokenWriter) Write(b []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return len(b), nil
}
func (w *brokenWriter) FlushError() error { return w.flushErr }

func rpcRequest(procedure, contentType string, body []byte) *http.Request {
	req := httptest.NewRequest(http.MethodPost, procedure, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Cookie", "session_token="+rpcTestToken)
	return req
}

func TestRPCLogFailedResponseWrite(t *testing.T) {
	// The address in a real net error must not reach the log.
	reset := &net.OpError{Op: "write", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 4242}, Err: syscall.ECONNRESET}
	for _, tc := range []struct {
		name  string
		w     brokenWriter
		class string
	}{
		{"write", brokenWriter{writeErr: reset}, "client_disconnected"},
		{"final flush only", brokenWriter{flushErr: reset}, "client_disconnected"},
		{"deadline", brokenWriter{flushErr: os.ErrDeadlineExceeded}, "deadline"},
		{"http2 stream reset", brokenWriter{writeErr: errors.New("http2: stream closed")}, "client_disconnected"},
		{"other", brokenWriter{writeErr: errors.New("boom " + rpcSecret)}, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRPCEnv(t)
			tc.w.header = http.Header{}
			env.server.Handler().ServeHTTP(&tc.w, rpcRequest(supervisorv1connect.PoolServiceListPoolsProcedure, "application/proto", nil))

			wantRecord(t, env.logs.next(t), map[string]any{
				"level": "WARN", "outcome": "write_failed", "code": "ok", "write_error": tc.class,
			})
			if out := env.logs.text(); strings.Contains(out, "192.0.2.1") || strings.Contains(out, rpcSecret) {
				t.Errorf("write error text leaked: %s", out)
			}
		})
	}
}

func TestRPCLogStreamWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want map[string]any
	}{
		{"client gone", syscall.EPIPE, map[string]any{"level": "DEBUG", "outcome": "client_closed", "write_error": "client_disconnected"}},
		{"deadline", os.ErrDeadlineExceeded, map[string]any{"level": "WARN", "outcome": "write_failed", "write_error": "deadline"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRPCEnv(t)
			env.pools.watch = func(_ context.Context, s *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
				return s.Send(&supervisorv1.WatchPoolsResponse{})
			}
			w := &brokenWriter{header: http.Header{}, writeErr: tc.err}
			// An empty request message in a Connect stream envelope.
			env.server.Handler().ServeHTTP(w, rpcRequest(supervisorv1connect.PoolServiceWatchPoolsProcedure, "application/connect+proto", make([]byte, 5)))

			wantRecord(t, env.logs.next(t), tc.want)
		})
	}
}

func TestRPCLogStreams(t *testing.T) {
	sendThenWait := func(ctx context.Context, s *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
		if err := s.Send(&supervisorv1.WatchPoolsResponse{}); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	}

	for _, http2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed by the client, http2=%v", http2), func(t *testing.T) {
			env := newRPCEnv(t)
			env.pools.watch = sendThenWait
			ts := httptest.NewUnstartedServer(env.server.Handler())
			ts.EnableHTTP2 = http2
			if http2 {
				ts.StartTLS()
			} else {
				ts.Start()
			}
			defer ts.Close()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stream, err := supervisorv1connect.NewPoolServiceClient(ts.Client(), ts.URL).WatchPools(ctx, authed(&supervisorv1.WatchPoolsRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			// The message arrives while the handler is still running, so
			// flushing works through the wrapper.
			if !stream.Receive() {
				t.Fatalf("no message: %v", stream.Err())
			}
			env.clock.Advance(time.Hour) // streams are never "slow"
			cancel()
			_ = stream.Close()

			wantRecord(t, env.logs.next(t), map[string]any{
				"level": "DEBUG", "outcome": "client_closed", "code": "ok", "duration": "1h0m0s",
				"procedure": supervisorv1connect.PoolServiceWatchPoolsProcedure,
			})
		})
	}

	t.Run("cancellation error after the client left", func(t *testing.T) {
		env := newRPCEnv(t)
		env.pools.watch = func(ctx context.Context, s *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
			_ = sendThenWait(ctx, s)
			return connect.NewError(connect.CodeInternal, fmt.Errorf("listing: %w", ctx.Err()))
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stream, err := env.client(t).WatchPools(ctx, authed(&supervisorv1.WatchPoolsRequest{}))
		if err != nil || !stream.Receive() {
			t.Fatal("no message", err)
		}
		cancel()
		_ = stream.Close()

		wantRecord(t, env.logs.next(t), map[string]any{"level": "DEBUG", "outcome": "client_closed"})
	})

	t.Run("error", func(t *testing.T) {
		env := newRPCEnv(t)
		env.pools.watch = func(context.Context, *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
			return connect.NewError(connect.CodeInternal, errors.New(rpcSecret))
		}
		stream, err := env.client(t).WatchPools(t.Context(), authed(&supervisorv1.WatchPoolsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if stream.Receive() || connect.CodeOf(stream.Err()) != connect.CodeInternal {
			t.Fatalf("err = %v", stream.Err())
		}

		wantRecord(t, env.logs.next(t), map[string]any{"level": "WARN", "outcome": "error", "code": "internal", "status": 200})
		if strings.Contains(env.logs.text(), rpcSecret) {
			t.Error("error text leaked")
		}
	})

	t.Run("ending during shutdown", func(t *testing.T) {
		env := newRPCEnv(t)
		release := make(chan struct{})
		env.pools.watch = func(_ context.Context, s *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
			if err := s.Send(&supervisorv1.WatchPoolsResponse{}); err != nil {
				return err
			}
			<-release
			return connect.NewError(connect.CodeInternal, errors.New("database is closed"))
		}
		stream, err := env.client(t).WatchPools(t.Context(), authed(&supervisorv1.WatchPoolsRequest{}))
		if err != nil || !stream.Receive() {
			t.Fatal("no message", err)
		}
		if err := env.server.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		close(release)
		for stream.Receive() {
		}

		wantRecord(t, env.logs.next(t), map[string]any{"level": "DEBUG", "outcome": "server_shutdown", "code": "internal"})
	})
}

func TestRPCLogListeners(t *testing.T) {
	env := newRPCEnv(t)
	for name, handler := range map[string]http.Handler{"direct": env.server.Handler(), "tsnet": env.server.TailnetHandler()} {
		ts := env.serve(t, handler)
		_, err := supervisorv1connect.NewPoolServiceClient(ts.Client(), ts.URL).ListPools(t.Context(), authed(&supervisorv1.ListPoolsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		wantRecord(t, env.logs.next(t), map[string]any{"listener": name})
	}
}

// Requests refused before, or without reaching, the interceptor still leave
// one record, and no part of the request appears in it.
func TestRPCLogRejectedRequestsLeakNothing(t *testing.T) {
	list := supervisorv1connect.PoolServiceListPoolsProcedure
	for _, tc := range []struct {
		name          string
		method, path  string
		contentType   string
		header        map[string]string
		procedure     string
		code, outcome string
		status        int
		validBody     bool // a valid empty request, so that auth is reached
	}{
		{name: "no session", validBody: true, path: list, header: map[string]string{"Cookie": ""}, procedure: list, code: "unauthenticated", status: 401},
		{name: "bad session", validBody: true, path: list, header: map[string]string{"Cookie": "session_token=" + rpcSecret}, procedure: list, code: "unauthenticated", status: 401},
		{name: "cross origin", path: list, header: map[string]string{"Origin": "https://" + rpcSecret + ".example.com"}, procedure: list, code: "permission_denied", status: 403},
		{name: "json", path: list, contentType: "application/json", procedure: list, code: "invalid_argument", status: 415},
		{name: "malformed body", path: list, procedure: list, code: "invalid_argument", status: 400},
		{name: "bad protocol", path: list, contentType: "text/" + rpcSecret, procedure: list, code: "unknown", status: 415},
		{name: "bad stream compression", path: supervisorv1connect.PoolServiceWatchPoolsProcedure, contentType: "application/connect+proto", header: map[string]string{"Connect-Content-Encoding": rpcSecret}, procedure: supervisorv1connect.PoolServiceWatchPoolsProcedure, code: "unimplemented", status: 200},
		{name: "wrong method", method: http.MethodPut, path: list, procedure: list, code: "unknown", status: 405},
		{name: "unknown method", path: "/supervisor.v1.PoolService/" + rpcSecret, procedure: "unknown", code: "unimplemented", status: 404},
		{name: "unknown service", method: http.MethodGet, path: "/supervisor.v1." + rpcSecret + "%0A/" + strings.Repeat("x", 4096), procedure: "unknown", code: "unimplemented", status: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRPCEnv(t)
			method, contentType := tc.method, tc.contentType
			if method == "" {
				method = http.MethodPost
			}
			if contentType == "" {
				contentType = "application/proto"
			}
			// 0xff never starts a protobuf field, so the body is malformed
			// and carries the secret.
			body := "\xff" + rpcSecret
			if tc.validBody {
				body = ""
			}
			req := httptest.NewRequest(method, tc.path+"?token="+rpcSecret, strings.NewReader(body))
			req.Header.Set("Content-Type", contentType)
			req.Header.Set("Cookie", "session_token="+rpcTestToken)
			req.Header.Set("Authorization", "Bearer "+rpcSecret)
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			env.server.Handler().ServeHTTP(rec, req)

			wantRecord(t, env.logs.next(t), map[string]any{
				"level": "WARN", "outcome": "error", "procedure": tc.procedure, "code": tc.code, "status": tc.status,
			})
			env.logs.none(t)
			out := env.logs.text()
			for _, leak := range []string{rpcSecret, rpcTestToken, "xxxx", "192.0.2.1"} {
				if strings.Contains(out, leak) {
					t.Errorf("%q leaked: %s", leak, out)
				}
			}
		})
	}
}

func TestRPCLogLimitsUnauthenticatedWarnings(t *testing.T) {
	env := newRPCEnv(t)
	handler := env.server.Handler()
	call := func(handler http.Handler, cookie string) {
		req := rpcRequest(supervisorv1connect.PoolServiceListPoolsProcedure, "application/proto", nil)
		req.Header.Set("Cookie", cookie)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}
	levels := func(n int) map[string]int {
		t.Helper()
		seen := map[string]int{}
		for range n {
			r := env.logs.next(t)
			seen[fmt.Sprintf("%s %s", r["level"], r["msg"])]++
		}
		env.logs.none(t)
		return seen
	}

	for range 15 {
		call(handler, "")
	}
	got := levels(16) // 15 calls and one notice
	if got["WARN rpc call"] != rpcWarnBurst || got["DEBUG rpc call"] != 15-rpcWarnBurst || len(got) != 3 {
		t.Errorf("first window: %v", got)
	}

	// An authenticated call's failure is never rationed.
	env.pools.list = func(context.Context) error {
		return connect.NewError(connect.CodeInternal, errors.New("x"))
	}
	call(handler, "session_token="+rpcTestToken)
	wantRecord(t, env.logs.next(t), map[string]any{"level": "WARN", "code": "internal"})

	// Each listener has its own allowance.
	call(env.server.TailnetHandler(), "")
	wantRecord(t, env.logs.next(t), map[string]any{"level": "WARN", "listener": "tsnet"})

	env.clock.Advance(rpcWarnWindow)
	call(handler, "")
	wantRecord(t, env.logs.next(t), map[string]any{
		"level": "WARN", "msg": "suppressed unauthenticated rpc warnings", "count": 15 - rpcWarnBurst,
	})
	wantRecord(t, env.logs.next(t), map[string]any{"level": "WARN", "msg": "rpc call"})
}

func TestRPCLogSessionProbe(t *testing.T) {
	env := newRPCEnv(t)
	for _, tc := range []struct{ cookie, level string }{
		{"", "DEBUG"},
		{"session_token=" + rpcSecret, "WARN"},
	} {
		req := rpcRequest(supervisorv1connect.AuthServiceGetSessionProcedure, "application/proto", nil)
		req.Header.Set("Cookie", tc.cookie)
		env.server.Handler().ServeHTTP(httptest.NewRecorder(), req)

		wantRecord(t, env.logs.next(t), map[string]any{"level": tc.level, "outcome": "error", "code": "unauthenticated"})
	}
}

func TestRPCLogPanicAndUntouchedRoutes(t *testing.T) {
	env := newRPCEnv(t)
	env.pools.list = func(context.Context) error { panic(rpcSecret) }
	func() {
		defer func() { _ = recover() }()
		env.server.Handler().ServeHTTP(httptest.NewRecorder(), rpcRequest(supervisorv1connect.PoolServiceListPoolsProcedure, "application/proto", nil))
	}()
	wantRecord(t, env.logs.next(t), map[string]any{"level": "WARN", "outcome": "aborted"})
	if strings.Contains(env.logs.text(), rpcSecret) {
		t.Error("panic value leaked")
	}

	env.server.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	env.logs.none(t)
}
