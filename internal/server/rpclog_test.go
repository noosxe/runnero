package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/descope/virtualwebauthn"
	"google.golang.org/protobuf/proto"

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
	name  func() string
}

func (f *fakeRPCPools) ListPools(ctx context.Context, _ *connect.Request[supervisorv1.ListPoolsRequest]) (*connect.Response[supervisorv1.ListPoolsResponse], error) {
	if f.list != nil {
		if err := f.list(ctx); err != nil {
			return nil, err
		}
	}
	// Not empty, so that the response takes a Write.
	name := "p"
	if f.name != nil {
		name = f.name()
	}
	return connect.NewResponse(&supervisorv1.ListPoolsResponse{Pools: []*supervisorv1.Pool{{Name: name}}}), nil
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

func newRPCEnv(t *testing.T, configure ...func(*Options)) *rpcEnv {
	t.Helper()
	auth := &mockAuthDB{
		session: db.Session{ID: 7, UserID: 1, TokenHash: HashToken(rpcTestToken), ExpiresAt: time.Now().Add(24 * time.Hour), AbsoluteExpiresAt: time.Now().Add(48 * time.Hour)},
		user:    db.AdminUser{ID: 1, Username: "admin", Role: "admin"},
	}
	opts := Options{AuthDB: auth, Session: SessionConfig{IdleTimeout: time.Hour, AbsoluteTimeout: 48 * time.Hour}}
	for _, apply := range configure {
		apply(&opts)
	}
	env := &rpcEnv{
		server: New(opts),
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

// As on HTTP/1.x, where a failed connection write also cancels the request.
func TestRPCLogStreamUnexplainedWriteFailure(t *testing.T) {
	env := newRPCEnv(t)
	env.pools.watch = func(_ context.Context, s *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
		return s.Send(&supervisorv1.WatchPoolsResponse{})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := rpcRequest(supervisorv1connect.PoolServiceWatchPoolsProcedure, "application/connect+proto", make([]byte, 5)).WithContext(ctx)
	env.server.Handler().ServeHTTP(&brokenWriter{header: http.Header{}, writeErr: errors.New("boom"), onWrite: cancel}, req)

	wantRecord(t, env.logs.next(t), map[string]any{"level": "WARN", "outcome": "write_failed", "write_error": "other"})
}

// The netstack behind tsnet reports failures as text alone.
func TestClassifyWriteError(t *testing.T) {
	for text, want := range map[string]string{
		"connection reset by peer":     writeErrorDisconnected,
		"endpoint is closed for send":  writeErrorDisconnected,
		"connection aborted":           writeErrorDisconnected,
		"operation aborted":            writeErrorDisconnected,
		"operation timed out":          writeErrorDisconnected,
		"no route to host":             writeErrorDisconnected,
		"network is unreachable":       writeErrorDisconnected,
		"no buffer space is available": writeErrorOther,
		"endpoint is in invalid state": writeErrorOther,
	} {
		err := &net.OpError{Op: "write", Net: "tcp", Err: errors.New(text)}
		if got := classifyWriteError(err); got != want {
			t.Errorf("%q = %s, want %s", text, got, want)
		}
	}
	if got := classifyWriteError(&net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.ETIMEDOUT)}); got != writeErrorDisconnected {
		t.Errorf("ETIMEDOUT = %s", got)
	}
}

// brokenWriter fails writes or flushes the way a lost connection does.
type brokenWriter struct {
	header             http.Header
	writeErr, flushErr error
	onWrite            func()
}

func (w *brokenWriter) Header() http.Header { return w.header }
func (w *brokenWriter) WriteHeader(int)     {}
func (w *brokenWriter) Write(b []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite()
	}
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

	t.Run("own error after the client left", func(t *testing.T) {
		env := newRPCEnv(t)
		env.pools.watch = func(ctx context.Context, s *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
			_ = sendThenWait(ctx, s)
			return connect.NewError(connect.CodeInternal, errors.New("disk full"))
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stream, err := env.client(t).WatchPools(ctx, authed(&supervisorv1.WatchPoolsRequest{}))
		if err != nil || !stream.Receive() {
			t.Fatal("no message", err)
		}
		cancel()
		_ = stream.Close()

		wantRecord(t, env.logs.next(t), map[string]any{"level": "WARN", "outcome": "error", "code": "internal"})
	})

	// The refusal is the news, not that nobody was there to read it: only the
	// outermost interceptor knows this was a stream that was refused.
	t.Run("refused, and the refusal cannot be written", func(t *testing.T) {
		env := newRPCEnv(t)
		req := rpcRequest(supervisorv1connect.PoolServiceWatchPoolsProcedure, "application/connect+proto", make([]byte, 5))
		req.Header.Del("Cookie")
		env.server.Handler().ServeHTTP(&brokenWriter{header: http.Header{}, writeErr: syscall.EPIPE}, req)

		wantRecord(t, env.logs.next(t), map[string]any{"level": "WARN", "outcome": "error", "code": "unauthenticated"})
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

func TestRPCLogSignInAllowance(t *testing.T) {
	env := newRPCEnv(t)
	handler := env.server.Handler()
	body, err := proto.Marshal(&supervisorv1.LoginRequest{Username: "admin", Password: "wrong-password"})
	if err != nil {
		t.Fatal(err)
	}
	// login makes one attempt and returns the level of its record, along with
	// any notices logged before it.
	login := func(origin string) (string, []map[string]any) {
		t.Helper()
		req := rpcRequest(supervisorv1connect.AuthServiceLoginProcedure, "application/proto", body)
		req.Header.Del("Cookie")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		handler.ServeHTTP(httptest.NewRecorder(), req)
		var notices []map[string]any
		for {
			r := env.logs.next(t)
			if r["msg"] == "rpc call" {
				return fmt.Sprint(r["level"]), notices
			}
			notices = append(notices, r)
		}
	}

	// Cross-origin requests to Login never reach the sign-in logic, so they
	// use up the general allowance alone.
	for range rpcWarnBurst + 5 {
		login("https://elsewhere.example.com")
	}
	for i := range rpcWarnBurst {
		if level, _ := login(""); level != "WARN" {
			t.Fatalf("failed sign-in %d = %s, want WARN", i, level)
		}
	}
	level, notices := login("")
	if level != "DEBUG" || len(notices) != 1 {
		t.Fatalf("sign-in over the limit = %s %v", level, notices)
	}
	wantRecord(t, notices[0], map[string]any{"allowance": "sign_in"})

	// Both counts go out with the next call of any kind once their window
	// has ended, even a successful one.
	env.clock.Advance(rpcWarnWindow)
	handler.ServeHTTP(httptest.NewRecorder(), rpcRequest(supervisorv1connect.PoolServiceListPoolsProcedure, "application/proto", nil))
	wantRecord(t, env.logs.next(t), map[string]any{"msg": "suppressed unauthenticated rpc warnings", "allowance": "general", "count": 5})
	wantRecord(t, env.logs.next(t), map[string]any{"msg": "suppressed unauthenticated rpc warnings", "allowance": "sign_in", "count": 1})
	wantRecord(t, env.logs.next(t), map[string]any{"msg": "rpc call", "level": "DEBUG"})
	env.logs.none(t)
}

// Requests that never become a sign-in attempt must not use up the sign-in
// allowance, whatever refuses them.
func TestRPCLogNonAttemptsLeaveSignInAllowance(t *testing.T) {
	passkeys := func(o *Options) {
		auth := o.AuthDB.(*mockAuthDB)
		o.AuthDB = struct {
			*mockAuthDB
			*mockPasskeyStore
		}{auth, newMockPasskeyStore()}
		o.WebAuthn = &WebAuthnConfig{RPID: "localhost", Origins: []string{"http://localhost:8090"}}
	}
	request := func(t *testing.T, procedure string, msg proto.Message) *http.Request {
		t.Helper()
		body, err := proto.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		req := rpcRequest(procedure, "application/proto", body)
		req.Header.Del("Cookie")
		return req
	}
	login := supervisorv1connect.AuthServiceLoginProcedure
	finish := supervisorv1connect.AuthServiceFinishPasskeyLoginProcedure
	assertion := virtualwebauthn.CreateAssertionResponse(
		virtualwebauthn.RelyingParty{ID: "localhost", Origin: "http://localhost:8090"},
		virtualwebauthn.NewAuthenticator(),
		virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2),
		virtualwebauthn.AssertionOptions{Challenge: []byte("never issued"), RelyingPartyID: "localhost"},
	)

	for _, tc := range []struct {
		name      string
		configure []func(*Options)
		junk      proto.Message
		procedure string
		code      string
		attempt   proto.Message
	}{
		{"empty login", nil, &supervisorv1.LoginRequest{}, login, "invalid_argument",
			&supervisorv1.LoginRequest{Username: "admin", Password: "wrong-password"}},
		{"blank username", nil, &supervisorv1.LoginRequest{Username: "  ", Password: "x"}, login, "invalid_argument",
			&supervisorv1.LoginRequest{Username: "admin", Password: "wrong-password"}},
		{"empty passkey login", []func(*Options){passkeys}, &supervisorv1.FinishPasskeyLoginRequest{}, finish, "invalid_argument",
			&supervisorv1.FinishPasskeyLoginRequest{AssertionResponseJson: []byte(assertion)}},
		{"passkeys off", nil, &supervisorv1.FinishPasskeyLoginRequest{}, finish, "failed_precondition",
			&supervisorv1.LoginRequest{Username: "admin", Password: "wrong-password"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRPCEnv(t, tc.configure...)
			handler := env.server.Handler()
			// call returns the call's record, skipping limiter notices.
			call := func(procedure string, msg proto.Message) map[string]any {
				t.Helper()
				handler.ServeHTTP(httptest.NewRecorder(), request(t, procedure, msg))
				for {
					if r := env.logs.next(t); r["msg"] == "rpc call" {
						return r
					}
				}
			}
			for range rpcWarnBurst {
				wantRecord(t, call(tc.procedure, tc.junk), map[string]any{"level": "WARN", "code": tc.code})
			}
			wantRecord(t, call(tc.procedure, tc.junk), map[string]any{"level": "DEBUG"})

			attempt := tc.procedure
			if _, password := tc.attempt.(*supervisorv1.LoginRequest); password {
				attempt = login
			}
			wantRecord(t, call(attempt, tc.attempt), map[string]any{"level": "WARN", "code": "unauthenticated"})
		})
	}
}

func TestRPCLogShutdownReportsSuppressed(t *testing.T) {
	env := newRPCEnv(t)
	handler := env.server.TailnetHandler()
	for range rpcWarnBurst + 3 {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, supervisorv1connect.PoolServiceListPoolsProcedure, nil))
	}
	for range rpcWarnBurst + 4 { // the calls and one notice
		env.logs.next(t)
	}
	env.server.FlushRPCLog()
	wantRecord(t, env.logs.next(t), map[string]any{"listener": "tsnet", "allowance": "general", "count": 3})
	env.server.FlushRPCLog() // each count goes out once
	env.logs.none(t)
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

// The wrapper flushes to see write failures, which must not change what the
// client receives: compare each response with the unwrapped handler's.
func TestRPCLogKeepsResponseFraming(t *testing.T) {
	env := newRPCEnv(t)
	env.server.rpcLog.logger = slog.New(slog.DiscardHandler)
	var mu sync.Mutex
	name, fail := "p", false
	env.pools.list = func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return connect.NewError(connect.CodeInternal, errors.New("x"))
		}
		return nil
	}
	env.pools.name = func() string {
		mu.Lock()
		defer mu.Unlock()
		return name
	}
	env.pools.watch = func(_ context.Context, s *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
		return s.Send(&supervisorv1.WatchPoolsResponse{})
	}

	list, watch := supervisorv1connect.PoolServiceListPoolsProcedure, supervisorv1connect.PoolServiceWatchPoolsProcedure
	type request struct {
		name, method, path, contentType string
		body                            []byte
		header                          map[string]string
		poolName                        string
		fail                            bool
	}
	requests := []request{
		{name: "success"},
		{name: "error", fail: true},
		{name: "no session", header: map[string]string{"Cookie": ""}},
		{name: "cross origin", header: map[string]string{"Origin": "https://elsewhere.example.com"}},
		{name: "json", contentType: "application/json"},
		{name: "wrong method", method: http.MethodPut},
		{name: "head", method: http.MethodHead},
		{name: "unknown method", path: "/supervisor.v1.PoolService/Nope"},
		{name: "unknown service", path: "/supervisor.v1.Nope/Nope"},
		{name: "compressed", poolName: strings.Repeat("a", 10000), header: map[string]string{"Accept-Encoding": "gzip"}},
		{name: "large", poolName: strings.Repeat("a", 100000)},
		{name: "stream", path: watch, contentType: "application/connect+proto", body: make([]byte, 5)},
		{name: "refused stream", path: watch, contentType: "application/connect+proto", body: make([]byte, 5), header: map[string]string{"Cookie": ""}},
	}
	// Sizes on both sides of what net/http buffers for HTTP/1 and HTTP/2.
	for _, buffer := range []int{http1ResponseBuffer, http2ResponseBuffer} {
		for n := buffer - 10; n <= buffer+2; n++ {
			requests = append(requests, request{name: fmt.Sprintf("name of %d bytes", n), poolName: strings.Repeat("a", n)})
		}
	}

	servers := map[string][2]*httptest.Server{}
	for _, http2 := range []bool{false, true} {
		var pair [2]*httptest.Server
		for i, handler := range []http.Handler{env.server.echo, env.server.Handler()} {
			ts := httptest.NewUnstartedServer(handler)
			ts.EnableHTTP2 = http2
			if http2 {
				ts.StartTLS()
				ts.Client().Transport.(*http.Transport).DisableCompression = true
			} else {
				ts.Start()
			}
			t.Cleanup(ts.Close)
			pair[i] = ts
		}
		if http2 {
			servers["HTTP/2.0"] = pair
		} else {
			servers["HTTP/1.0"], servers["HTTP/1.1"] = pair, pair
		}
	}

	send := func(t *testing.T, proto string, ts *httptest.Server, r request) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), r.method, ts.URL+r.path, bytes.NewReader(r.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", r.contentType)
		req.Header.Set("Cookie", "session_token="+rpcTestToken)
		for k, v := range r.header {
			req.Header.Set(k, v)
		}
		var res *http.Response
		if proto == "HTTP/2.0" {
			res, err = ts.Client().Do(req)
		} else {
			conn, dialErr := net.Dial("tcp", ts.Listener.Addr().String())
			if dialErr != nil {
				t.Fatal(dialErr)
			}
			defer func() { _ = conn.Close() }()
			head := fmt.Sprintf("%s %s %s\r\nHost: example.com\r\nContent-Length: %d\r\n", r.method, r.path, proto, len(r.body))
			var headers bytes.Buffer
			_ = req.Header.Write(&headers)
			if _, err := fmt.Fprintf(conn, "%s%s\r\n%s", head, headers.String(), r.body); err != nil {
				t.Fatal(err)
			}
			res, err = http.ReadResponse(bufio.NewReader(conn), req)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.Proto != proto && proto == "HTTP/2.0" {
			t.Fatalf("spoke %s", res.Proto)
		}
		res.Header.Del("Date")
		return fmt.Sprintf("status=%d length=%d encoding=%v close=%v header=%v body=%q",
			res.StatusCode, res.ContentLength, res.TransferEncoding, res.Close, res.Header, body)
	}

	for proto, pair := range servers {
		for _, r := range requests {
			t.Run(proto+" "+r.name, func(t *testing.T) {
				if r.method == "" {
					r.method = http.MethodPost
				}
				if r.path == "" {
					r.path = list
				}
				if r.contentType == "" {
					r.contentType = "application/proto"
				}
				mu.Lock()
				name, fail = "p", r.fail
				if r.poolName != "" {
					name = r.poolName
				}
				mu.Unlock()

				if bare, wrapped := send(t, proto, pair[0], r), send(t, proto, pair[1], r); bare != wrapped {
					t.Errorf("response changed\nbare:    %.600s\nwrapped: %.600s", bare, wrapped)
				}
			})
		}
	}
}
