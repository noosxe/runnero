package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/keys"
	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
)

// sessionWrites counts what the server writes to sessions.
type sessionWrites struct {
	*db.DB
	touches, deletes atomic.Int32
}

func (s *sessionWrites) TouchSession(ctx context.Context, arg db.TouchSessionParams) error {
	s.touches.Add(1)
	return s.DB.TouchSession(ctx, arg)
}

func (s *sessionWrites) DeleteSessionByTokenHash(ctx context.Context, tokenHash string) error {
	s.deletes.Add(1)
	return s.DB.DeleteSessionByTokenHash(ctx, tokenHash)
}

// handlerRuns records the calls that reached a handler.
type handlerRuns struct {
	calls atomic.Int32
	user  atomic.Pointer[UserContext]
}

func (h *handlerRuns) ran(ctx context.Context) {
	h.calls.Add(1)
	user, _ := GetUserContext(ctx)
	h.user.Store(user)
}

type checkedPools struct {
	supervisorv1connect.UnimplementedPoolServiceHandler
	runs *handlerRuns
}

func (p checkedPools) ListPools(ctx context.Context, _ *connect.Request[supervisorv1.ListPoolsRequest]) (*connect.Response[supervisorv1.ListPoolsResponse], error) {
	p.runs.ran(ctx)
	return connect.NewResponse(&supervisorv1.ListPoolsResponse{}), nil
}

func (p checkedPools) DeletePool(ctx context.Context, _ *connect.Request[supervisorv1.DeletePoolRequest]) (*connect.Response[supervisorv1.DeletePoolResponse], error) {
	p.runs.ran(ctx)
	return connect.NewResponse(&supervisorv1.DeletePoolResponse{}), nil
}

func (p checkedPools) WatchPools(ctx context.Context, _ *connect.Request[supervisorv1.WatchPoolsRequest], stream *connect.ServerStream[supervisorv1.WatchPoolsResponse]) error {
	p.runs.ran(ctx)
	return stream.Send(&supervisorv1.WatchPoolsResponse{})
}

type checkedLogs struct {
	supervisorv1connect.UnimplementedLogServiceHandler
	runs *handlerRuns
}

func (l checkedLogs) StreamSupervisorLog(ctx context.Context, _ *connect.Request[supervisorv1.StreamSupervisorLogRequest], stream *connect.ServerStream[supervisorv1.LogChunk]) error {
	l.runs.ran(ctx)
	return stream.Send(&supervisorv1.LogChunk{})
}

type checkedOnboarding struct {
	supervisorv1connect.UnimplementedOnboardingServiceHandler
	runs *handlerRuns
}

func (o checkedOnboarding) GetOnboardingStatus(ctx context.Context, _ *connect.Request[supervisorv1.GetOnboardingStatusRequest]) (*connect.Response[supervisorv1.GetOnboardingStatusResponse], error) {
	o.runs.ran(ctx)
	return connect.NewResponse(&supervisorv1.GetOnboardingStatusResponse{}), nil
}

type sessionEnv struct {
	server *Server
	store  *sessionWrites
	logs   *logLines
	runs   *handlerRuns
	user   db.AdminUser
}

// newSessionEnv signs one administrator in under rpcTestToken, with a
// session far enough into its idle window to be renewed by the next call.
func newSessionEnv(t *testing.T) *sessionEnv {
	t.Helper()
	derived, err := keys.Derive("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(db.Options{Path: ":memory:", EncryptionKey: derived.DBEncryptionKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	user, err := database.CreateAdminUser(t.Context(), db.CreateAdminUserParams{Username: "admin", PasswordHash: "unused", Role: RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := database.CreateSession(t.Context(), db.CreateSessionParams{
		UserID: user.ID, TokenHash: HashToken(rpcTestToken), LastSeenAt: now,
		ExpiresAt: now.Add(10 * time.Minute), AbsoluteExpiresAt: now.Add(48 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	env := &sessionEnv{
		store: &sessionWrites{DB: database},
		logs:  &logLines{lines: make(chan map[string]any, 16)},
		runs:  &handlerRuns{},
		user:  user,
	}
	env.server = New(Options{AuthDB: env.store, Session: SessionConfig{IdleTimeout: time.Hour, AbsoluteTimeout: 48 * time.Hour}})
	env.server.rpcLog.logger = slog.New(slog.NewJSONHandler(env.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	options := env.server.ConnectHandlerOptions()
	env.server.MountConnectHandler(supervisorv1connect.NewPoolServiceHandler(checkedPools{runs: env.runs}, options...))
	env.server.MountConnectHandler(supervisorv1connect.NewLogServiceHandler(checkedLogs{runs: env.runs}, options...))
	env.server.MountConnectHandler(supervisorv1connect.NewOnboardingServiceHandler(checkedOnboarding{runs: env.runs}, options...))
	return env
}

// heldBody lets a test act between the two session checks: it gives out
// before, closes waiting, and gives out after once release is closed.
type heldBody struct {
	before, after    []byte
	waiting, release chan struct{}
	held             bool
}

func (b *heldBody) Read(p []byte) (int, error) {
	if len(b.before) > 0 {
		n := copy(p, b.before)
		b.before = b.before[n:]
		return n, nil
	}
	if !b.held {
		b.held = true
		close(b.waiting)
		<-b.release
	}
	if len(b.after) > 0 {
		n := copy(p, b.after)
		b.after = b.after[n:]
		return n, nil
	}
	return 0, io.EOF
}

func (b *heldBody) Close() error { return nil }

// wireProtocol is one of the three protocols a handler speaks.
type wireProtocol struct {
	name, unaryType, streamType string
	enveloped                   bool // unary messages are enveloped too
}

var wireProtocols = []wireProtocol{
	{"connect", "application/proto", "application/connect+proto", false},
	{"grpc", "application/grpc+proto", "application/grpc+proto", true},
	{"grpc-web", "application/grpc-web+proto", "application/grpc-web+proto", true},
}

type rpcMethod struct {
	name, procedure string
	stream          bool
	message         proto.Message
}

var (
	viewerUnary  = rpcMethod{"viewer unary", supervisorv1connect.PoolServiceListPoolsProcedure, false, &supervisorv1.ListPoolsRequest{}}
	viewerStream = rpcMethod{"viewer stream", supervisorv1connect.PoolServiceWatchPoolsProcedure, true, &supervisorv1.WatchPoolsRequest{}}
	adminStream  = rpcMethod{"admin stream", supervisorv1connect.LogServiceStreamSupervisorLogProcedure, true, &supervisorv1.StreamSupervisorLogRequest{}}
	publicUnary  = rpcMethod{"public unary", supervisorv1connect.OnboardingServiceGetOnboardingStatusProcedure, false, &supervisorv1.GetOnboardingStatusRequest{}}
	adminUnary   = rpcMethod{"admin unary", supervisorv1connect.PoolServiceDeletePoolProcedure, false, &supervisorv1.DeletePoolRequest{Id: 1}}
)

func envelope(flags byte, payload []byte) []byte {
	out := []byte{flags, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(out[1:], uint32(len(payload)))
	return append(out, payload...)
}

// call serves one request and runs change between the two session checks:
// ahead of the message, or with afterMessage between it and the end of the
// request.
func (e *sessionEnv) call(t *testing.T, p wireProtocol, m rpcMethod, afterMessage bool, change func()) *httptest.ResponseRecorder {
	t.Helper()
	body, err := proto.Marshal(m.message)
	if err != nil {
		t.Fatal(err)
	}
	contentType := p.unaryType
	if m.stream {
		contentType = p.streamType
	}
	if m.stream || p.enveloped {
		body = envelope(0, body)
	}
	held := &heldBody{after: body, waiting: make(chan struct{}), release: make(chan struct{})}
	if afterMessage {
		held.before, held.after = body, nil
	}

	req := httptest.NewRequest(http.MethodPost, m.procedure, nil)
	req.Body, req.ContentLength = held, -1
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Cookie", "session_token="+rpcTestToken)
	if p.name == "grpc" {
		req.Proto, req.ProtoMajor, req.ProtoMinor = "HTTP/2.0", 2, 0
		req.Header.Set("Te", "trailers")
	}

	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.server.Handler().ServeHTTP(recorder, req)
	}()
	select {
	case <-held.waiting:
	case <-done:
		t.Fatalf("answered before the body was read: %d %q", recorder.Code, recorder.Body)
	case <-time.After(30 * time.Second):
		t.Fatal("the body was never read")
	}
	change()
	close(held.release)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("no answer")
	}
	return recorder
}

// replyCode reads the Connect code name the client was sent, "ok" if none.
func replyCode(t *testing.T, p wireProtocol, m rpcMethod, r *httptest.ResponseRecorder) string {
	t.Helper()
	response := r.Result()
	body := r.Body.Bytes()
	if p.name == "connect" {
		var reply struct {
			Code  string `json:"code"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		switch {
		case !m.stream:
			if response.StatusCode == http.StatusOK {
				return "ok"
			}
		default:
			// The end of a stream is an envelope with flag 2.
			for len(body) >= 5 && body[0] != 2 {
				body = body[5+binary.BigEndian.Uint32(body[1:5]):]
			}
			if len(body) < 5 {
				t.Fatalf("no end of stream in %q", r.Body)
			}
			body = body[5:]
		}
		if err := json.Unmarshal(body, &reply); err != nil {
			t.Fatalf("reply %q: %v", body, err)
		}
		if code := reply.Code + reply.Error.Code; code != "" {
			return code
		}
		return "ok"
	}

	status := response.Header.Get("Grpc-Status")
	if status == "" {
		status = response.Trailer.Get("Grpc-Status")
	}
	// gRPC-Web puts trailers in a last envelope with flag 0x80.
	for status == "" && len(body) >= 5 {
		length := int(binary.BigEndian.Uint32(body[1:5]))
		if body[0] == 0x80 {
			for _, line := range bytes.Split(body[5:5+length], []byte("\r\n")) {
				if name, value, ok := bytes.Cut(line, []byte(":")); ok && bytes.EqualFold(name, []byte("grpc-status")) {
					status = string(bytes.TrimSpace(value))
				}
			}
		}
		body = body[5+length:]
	}
	n, err := strconv.Atoi(status)
	if err != nil {
		t.Fatalf("no grpc status in %v %q", response.Header, r.Body)
	}
	return codeName(connect.Code(n))
}

// The session and role are checked before the request is read, and again
// before the handler runs, which acts on what the second check finds.
func TestHandlerRunsOnTheCurrentSession(t *testing.T) {
	signedOut := func(t *testing.T, e *sessionEnv) {
		if err := e.store.DB.DeleteSessionByTokenHash(t.Context(), HashToken(rpcTestToken)); err != nil {
			t.Fatal(err)
		}
	}
	userDeleted := func(t *testing.T, e *sessionEnv) {
		if err := e.store.DeleteAdminUser(t.Context(), e.user.ID); err != nil {
			t.Fatal(err)
		}
	}
	expired := func(t *testing.T, e *sessionEnv) {
		if err := e.store.DB.TouchSession(t.Context(), db.TouchSessionParams{
			ExpiresAt: time.Now().Add(-time.Minute), TokenHash: HashToken(rpcTestToken),
		}); err != nil {
			t.Fatal(err)
		}
	}
	demoted := func(t *testing.T, e *sessionEnv) {
		if _, err := e.store.UpdateAdminRole(t.Context(), db.UpdateAdminRoleParams{ID: e.user.ID, Role: RoleViewer}); err != nil {
			t.Fatal(err)
		}
	}
	unchanged := func(*testing.T, *sessionEnv) {}

	every := []rpcMethod{viewerUnary, adminUnary, viewerStream, adminStream}
	for _, tc := range []struct {
		name    string
		change  func(*testing.T, *sessionEnv)
		methods []rpcMethod
		code    string
		role    string // of the handler's user; empty if it must not run
		audits  int64
		general int // warnings counted against the unauthenticated allowance
	}{
		{"unchanged", unchanged, every, "ok", RoleAdmin, 0, 0},
		{"signed out", signedOut, every, "unauthenticated", "", 0, 1},
		{"user deleted", userDeleted, every, "unauthenticated", "", 0, 1},
		{"expired", expired, every, "unauthenticated", "", 0, 1},
		{"demoted", demoted, []rpcMethod{adminUnary, adminStream}, "permission_denied", "", 1, 0},
		{"demoted, viewer procedure", demoted, []rpcMethod{viewerUnary, viewerStream}, "ok", RoleViewer, 0, 0},
	} {
		for _, p := range wireProtocols {
			for _, m := range tc.methods {
				// A stream's handler starts at the end of the request, so
				// try a change on either side of its message.
				holds := []bool{false}
				if m.stream {
					holds = []bool{false, true}
				}
				for _, afterMessage := range holds {
					name := tc.name + "/" + p.name + "/" + m.name
					if afterMessage {
						name += "/after the message"
					}
					t.Run(name, func(t *testing.T) {
						env := newSessionEnv(t)
						recorder := env.call(t, p, m, afterMessage, func() { tc.change(t, env) })

						if got := replyCode(t, p, m, recorder); got != tc.code {
							t.Errorf("code = %s, want %s", got, tc.code)
						}
						wantRuns := int32(0)
						if tc.role != "" {
							wantRuns = 1
						}
						if got := env.runs.calls.Load(); got != wantRuns {
							t.Fatalf("handler ran %d times, want %d", got, wantRuns)
						}
						if user := env.runs.user.Load(); tc.role != "" && (user == nil || user.Role != tc.role || user.UserID != env.user.ID || user.SessionID == 0) {
							t.Errorf("handler's user = %+v, want role %s", user, tc.role)
						}

						// The request renews the session once and removes
						// nothing, whatever the second look finds.
						if touches, deletes := env.store.touches.Load(), env.store.deletes.Load(); touches != 1 || deletes != 0 {
							t.Errorf("touches = %d, deletes = %d, want 1 and 0", touches, deletes)
						}
						if tc.name == "expired" {
							if _, err := env.store.GetSessionByTokenHash(t.Context(), HashToken(rpcTestToken)); err != nil {
								t.Errorf("session row: %v", err)
							}
						}
						if got := len(recorder.Result().Header["Set-Cookie"]); (got == 1) != (tc.role != "") || got > 1 {
							t.Errorf("renewal cookies = %d with code %s", got, tc.code)
						}

						audits, err := env.store.CountAuditLogs(t.Context())
						if err != nil || audits != tc.audits {
							t.Errorf("audit rows = %d (%v), want %d", audits, err, tc.audits)
						}
						record := env.logs.next(t)
						wantRecord(t, record, map[string]any{"msg": "rpc call", "procedure": m.procedure, "code": tc.code})
						env.logs.none(t)
						if got := env.server.rpcLog.direct.general.admitted; got != tc.general {
							t.Errorf("unauthenticated warnings = %d, want %d", got, tc.general)
						}
					})
				}
			}
		}
	}
}

// A public procedure needs no session, so a session that is no longer valid
// leaves the call anonymous.
func TestPublicHandlerRunsOnTheCurrentSession(t *testing.T) {
	for _, p := range wireProtocols {
		for _, signOut := range []bool{false, true} {
			t.Run(p.name+"/signed out "+strconv.FormatBool(signOut), func(t *testing.T) {
				env := newSessionEnv(t)
				recorder := env.call(t, p, publicUnary, false, func() {
					if signOut {
						if err := env.store.DB.DeleteSessionByTokenHash(t.Context(), HashToken(rpcTestToken)); err != nil {
							t.Fatal(err)
						}
					}
				})
				if got := replyCode(t, p, publicUnary, recorder); got != "ok" {
					t.Errorf("code = %s", got)
				}
				if got := env.runs.calls.Load(); got != 1 {
					t.Fatalf("handler ran %d times", got)
				}
				if user := env.runs.user.Load(); (user == nil) != signOut {
					t.Errorf("handler's user = %+v", user)
				}
				if deletes := env.store.deletes.Load(); deletes != 0 {
					t.Errorf("deletes = %d", deletes)
				}
			})
		}
	}
}

// A sliding renewal reaches the client on a stream too.
func TestRenewalCookieOnStreams(t *testing.T) {
	for _, p := range wireProtocols {
		for _, m := range []rpcMethod{viewerUnary, viewerStream, adminStream} {
			t.Run(p.name+"/"+m.name, func(t *testing.T) {
				env := newSessionEnv(t)
				recorder := env.call(t, p, m, false, func() {})
				cookies := recorder.Result().Cookies()
				if !slices.ContainsFunc(cookies, func(c *http.Cookie) bool {
					return c.Name == SessionCookieName && c.Value == rpcTestToken && c.MaxAge == int(time.Hour.Seconds())
				}) || len(cookies) != 1 {
					t.Errorf("cookies = %v", cookies)
				}
			})
		}
	}
}
