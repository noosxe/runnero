package server_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/labstack/echo/v5"
	"google.golang.org/protobuf/proto"

	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
	"github.com/noosxe/runnero/internal/server"
)

const (
	limit = server.MaxRPCMessageBytes
	// bodyLimit is one message and its five-byte envelope prefix.
	bodyLimit   = limit + 5
	publicLimit = server.MaxPublicRPCMessageBytes
	// oversize is a size just past the limit. Keep every input finite and
	// small.
	oversize = limit + 64<<10
)

// publicProcedures are the ones callable without a session, which have the
// smaller limit.
var publicProcedures = map[string]bool{
	supervisorv1connect.AuthServiceSetupAdminProcedure:                true,
	supervisorv1connect.AuthServiceLoginProcedure:                     true,
	supervisorv1connect.AuthServiceBeginPasskeyLoginProcedure:         true,
	supervisorv1connect.AuthServiceFinishPasskeyLoginProcedure:        true,
	supervisorv1connect.OnboardingServiceGetOnboardingStatusProcedure: true,
}

// forEachProcedure visits every procedure in the schema, including ones added
// later. A request body holds only one message, so a procedure taking a
// stream of requests would need a limit of its own.
func forEachProcedure(t *testing.T, visit func(procedure string, stream bool, limit int)) {
	t.Helper()
	services := supervisorv1.File_api_proto.Services()
	for i := range services.Len() {
		methods := services.Get(i).Methods()
		for j := range methods.Len() {
			method := methods.Get(j)
			procedure := fmt.Sprintf("/%s/%s", services.Get(i).FullName(), method.Name())
			if method.IsStreamingClient() {
				t.Fatalf("%s takes a stream of requests (docs/05 §8)", procedure)
			}
			size := limit
			if publicProcedures[procedure] {
				size = publicLimit
			}
			visit(procedure, method.IsStreamingServer(), size)
		}
	}
}

// newLimitServer mounts every service and returns a signed-in cookie.
func newLimitServer(t *testing.T) (*server.Server, string) {
	t.Helper()
	database := setupTestDB(t)
	srv := server.New(server.Options{
		Port:            8080,
		AuthDB:          database,
		PoolDB:          database,
		PoolStats:       newMockStatsProvider(),
		AuthProfileDB:   database,
		DBEncryptionKey: []byte("01234567890123456789012345678901"),
		OnboardingDB:    database,
		AnalyticsDB:     database,
		RenovateDB:      database,
		DataDir:         t.TempDir(),
		Session:         testSessionConfig(),
	})

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	auth := supervisorv1connect.NewAuthServiceClient(ts.Client(), ts.URL)
	ctx := context.Background()
	if _, err := auth.SetupAdmin(ctx, connect.NewRequest(&supervisorv1.SetupAdminRequest{
		Username: "admin", Password: "password123456",
	})); err != nil {
		t.Fatalf("SetupAdmin: %v", err)
	}
	res, err := auth.Login(ctx, connect.NewRequest(&supervisorv1.LoginRequest{
		Username: "admin", Password: "password123456",
	}))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	cookie, _, _ := strings.Cut(res.Header().Get("Set-Cookie"), ";")
	return srv, cookie
}

// countingBody counts what the server takes from a request body.
type countingBody struct {
	io.ReadCloser
	read atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read.Add(int64(n))
	return n, err
}

// source is a body of size zero bytes that counts what is taken from it.
func source(size int64) *countingBody {
	return &countingBody{ReadCloser: io.NopCloser(io.LimitReader(zeros{}, size))}
}

// zeros generates a body without holding it. Only ever read it through a
// limit.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// padded returns a string that makes the message build returns encode to
// exactly size bytes.
func padded(t *testing.T, size int, build func(string) proto.Message) string {
	t.Helper()
	n := size
	for range 3 {
		n -= proto.Size(build(strings.Repeat("a", n))) - size
	}
	s := strings.Repeat("a", n)
	if got := proto.Size(build(s)); got != size {
		t.Fatalf("padded message is %d bytes, want %d", got, size)
	}
	return s
}

func TestRequestSizeLimitAcrossProtocols(t *testing.T) {
	srv, cookie := newLimitServer(t)

	// The direct listener speaks HTTP/1.1, the Tailscale one TLS; gRPC
	// needs HTTP/2.
	http1 := httptest.NewServer(srv.Handler())
	t.Cleanup(http1.Close)
	http2 := httptest.NewUnstartedServer(srv.TailnetHandler())
	http2.EnableHTTP2 = true
	http2.StartTLS()
	t.Cleanup(http2.Close)

	protocols := []struct {
		name string
		ts   *httptest.Server
		opts []connect.ClientOption
	}{
		{"connect/http1", http1, nil},
		{"grpcweb/http1", http1, []connect.ClientOption{connect.WithGRPCWeb()}},
		{"connect/http2", http2, nil},
		{"grpcweb/http2", http2, []connect.ClientOption{connect.WithGRPCWeb()}},
		{"grpc/http2", http2, []connect.ClientOption{connect.WithGRPC()}},
	}

	// call sends one request whose message encodes to size bytes.
	type call func(t *testing.T, ts *httptest.Server, cookie string, size int, opts []connect.ClientOption) error
	rpcs := []struct {
		name   string
		public bool
		limit  int
		call   call
	}{
		{name: "SetupAdmin", public: true, limit: publicLimit, call: func(t *testing.T, ts *httptest.Server, cookie string, size int, opts []connect.ClientOption) error {
			build := func(s string) proto.Message {
				return &supervisorv1.SetupAdminRequest{Username: s, Password: "password123456"}
			}
			req := connect.NewRequest(build(padded(t, size, build)).(*supervisorv1.SetupAdminRequest))
			req.Header().Set("Cookie", cookie)
			_, err := supervisorv1connect.NewAuthServiceClient(ts.Client(), ts.URL, opts...).SetupAdmin(context.Background(), req)
			return err
		}},
		{name: "CreatePool", limit: limit, call: func(t *testing.T, ts *httptest.Server, cookie string, size int, opts []connect.ClientOption) error {
			build := func(s string) proto.Message {
				return &supervisorv1.CreatePoolRequest{Pool: &supervisorv1.Pool{Name: s}}
			}
			req := connect.NewRequest(build(padded(t, size, build)).(*supervisorv1.CreatePoolRequest))
			req.Header().Set("Cookie", cookie)
			_, err := supervisorv1connect.NewPoolServiceClient(ts.Client(), ts.URL, opts...).CreatePool(context.Background(), req)
			return err
		}},
		{name: "StreamRunnerLogs", limit: limit, call: func(t *testing.T, ts *httptest.Server, cookie string, size int, opts []connect.ClientOption) error {
			build := func(s string) proto.Message { return &supervisorv1.StreamRunnerLogsRequest{RunnerId: s} }
			req := connect.NewRequest(build(padded(t, size, build)).(*supervisorv1.StreamRunnerLogsRequest))
			req.Header().Set("Cookie", cookie)
			stream, err := supervisorv1connect.NewLogServiceClient(ts.Client(), ts.URL, opts...).StreamRunnerLogs(context.Background(), req)
			if err != nil {
				return err
			}
			defer func() { _ = stream.Close() }()
			for stream.Receive() {
			}
			return stream.Err()
		}},
	}

	for _, p := range protocols {
		for _, rpc := range rpcs {
			for _, signedIn := range []bool{false, true} {
				session := ""
				if signedIn {
					session = cookie
				}
				name := fmt.Sprintf("%s/%s/session=%t", p.name, rpc.name, signedIn)
				// The session is checked before the message is read.
				refusedUnread := !rpc.public && !signedIn

				t.Run(name+"/at the limit", func(t *testing.T) {
					err := rpc.call(t, p.ts, session, rpc.limit, p.opts)
					if code := connect.CodeOf(err); err == nil || code == connect.CodeResourceExhausted {
						t.Fatalf("err = %v, want a refusal unrelated to size", err)
					} else if refusedUnread && code != connect.CodeUnauthenticated {
						t.Fatalf("code = %v, want unauthenticated", code)
					}
				})
				for _, over := range []struct {
					name string
					size int
					opts []connect.ClientOption
				}{
					{"one byte over", rpc.limit + 1, p.opts},
					{"past the body limit", rpc.limit + 64<<10, p.opts},
					{"compressed expanding past the limit", rpc.limit + 64<<10, append([]connect.ClientOption{connect.WithSendGzip()}, p.opts...)},
				} {
					t.Run(name+"/"+over.name, func(t *testing.T) {
						err := rpc.call(t, p.ts, session, over.size, over.opts)
						code := connect.CodeOf(err)
						if refusedUnread && code == connect.CodeUnauthenticated {
							return
						}
						if code != connect.CodeResourceExhausted {
							t.Fatalf("err = %v, want resource_exhausted", err)
						}
					})
				}
			}
		}
	}
}

// rawRequest is a Connect request with a body of the test's own making.
func rawRequest(t *testing.T, procedure string, stream bool, cookie string, message []byte, compressed bool) *http.Request {
	t.Helper()
	contentType, encodingHeader := "application/proto", "Content-Encoding"
	if stream {
		contentType, encodingHeader = "application/connect+proto", "Connect-Content-Encoding"
		prefix := [5]byte{}
		if compressed {
			prefix[0] = 1
		}
		binary.BigEndian.PutUint32(prefix[1:], uint32(len(message)))
		message = append(prefix[:], message...)
	}
	req := httptest.NewRequest(http.MethodPost, procedure, bytes.NewReader(message))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Cookie", cookie)
	if compressed {
		req.Header.Set(encodingHeader, "gzip")
	}
	return req
}

func gzipped(t *testing.T, size int) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := io.CopyN(w, zeros{}, int64(size)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// replyText is the body of a reply; a stream compresses its end message.
func replyText(t *testing.T, rec *httptest.ResponseRecorder, stream bool) string {
	t.Helper()
	b := rec.Body.Bytes()
	if !stream || len(b) < 5 || b[0]&1 == 0 {
		return string(b)
	}
	r, err := gzip.NewReader(bytes.NewReader(b[5:]))
	if err != nil {
		t.Fatal(err)
	}
	text, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// Every procedure must apply both limits, the public ones the smaller pair. A
// service that is not mounted here fails too.
func TestEveryProcedureLimitsRequestSize(t *testing.T) {
	srv, cookie := newLimitServer(t)

	forEachProcedure(t, func(procedure string, stream bool, size int) {
		t.Run(procedure+"/compressed", func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, rawRequest(t, procedure, stream, cookie, gzipped(t, size+64<<10), true))
			// "unable to determine" means decompression stopped early.
			if body := replyText(t, rec, stream); !strings.Contains(body, `"resource_exhausted"`) || !strings.Contains(body, "unable to determine message size") {
				t.Fatalf("status %d, body %q", rec.Code, body)
			}
		})

		for _, tc := range []struct {
			name    string
			size    int
			refused bool
		}{
			{"at the limit", size, false},
			{"one byte over", size + 1, true},
		} {
			t.Run(procedure+"/"+tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				// Zeros do not parse, so no handler runs either way.
				srv.Handler().ServeHTTP(rec, rawRequest(t, procedure, stream, cookie, make([]byte, tc.size), false))
				reply := replyText(t, rec, stream)
				if refused := strings.Contains(reply, `"resource_exhausted"`); refused != tc.refused {
					t.Fatalf("refused = %t, want %t: status %d, body %q", refused, tc.refused, rec.Code, reply)
				}
			})
		}

		t.Run(procedure+"/undeclared length", func(t *testing.T) {
			req := rawRequest(t, procedure, stream, cookie, nil, false)
			var start []byte
			if stream {
				// A prefix promising twice the limit.
				start = binary.BigEndian.AppendUint32([]byte{0}, uint32(2*size))
			}
			body := &countingBody{ReadCloser: io.NopCloser(io.MultiReader(bytes.NewReader(start), io.LimitReader(zeros{}, int64(size+64<<10))))}
			req.Body, req.ContentLength = body, -1
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if reply := replyText(t, rec, stream); !strings.Contains(reply, `"resource_exhausted"`) {
				t.Fatalf("status %d, body %q", rec.Code, reply)
			}
			if n := body.read.Load(); n > int64(size)+5+1 {
				t.Fatalf("read %d bytes, want at most %d", n, size+5+1)
			}
		})
	})
}

// assertRefusedUnread sends a call over each protocol and requires the wanted
// code without a byte of the body having been read.
func assertRefusedUnread(t *testing.T, srv *server.Server, procedure string, stream bool, cookie, code, grpcStatus string) {
	t.Helper()
	connectType := "application/proto"
	if stream {
		connectType = "application/connect+proto"
	}
	for _, contentType := range []string{connectType, "application/grpc", "application/grpc-web+proto"} {
		for _, declared := range []int64{1 << 10, -1} {
			req := httptest.NewRequest(http.MethodPost, procedure, nil)
			req.Header.Set("Content-Type", contentType)
			req.Header.Set("Cookie", cookie)
			if contentType == "application/grpc" {
				req.Proto, req.ProtoMajor, req.ProtoMinor = "HTTP/2.0", 2, 0
			}
			body := source(1 << 10)
			req.Body, req.ContentLength = body, declared
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if strings.HasPrefix(contentType, "application/grpc") {
				res := rec.Result()
				got := res.Header.Get("Grpc-Status") + res.Trailer.Get("Grpc-Status")
				if got != grpcStatus {
					t.Errorf("%s: grpc status %q, want %q (body %q)", contentType, got, grpcStatus, rec.Body.String())
				}
			} else if reply := replyText(t, rec, stream); !strings.Contains(reply, `"`+code+`"`) {
				t.Errorf("%s: status %d, body %q, want %s", contentType, rec.Code, reply, code)
			}
			if n := body.read.Load(); n != 0 {
				t.Errorf("%s: read %d bytes of a refused call", contentType, n)
			}
		}
	}
}

func TestProtectedProceduresAreRefusedUnread(t *testing.T) {
	srv, _ := newLimitServer(t)
	forEachProcedure(t, func(procedure string, stream bool, _ int) {
		if publicProcedures[procedure] {
			return
		}
		for name, cookie := range map[string]string{"no session": "", "unknown session": "session_token=nope"} {
			t.Run(procedure+"/"+name, func(t *testing.T) {
				assertRefusedUnread(t, srv, procedure, stream, cookie, "unauthenticated", "16")
			})
		}
	})
}

// A procedure that nobody classified is refused before its body is read, even
// with a session.
func TestNewProcedureIsProtectedByDefault(t *testing.T) {
	srv, cookie := newLimitServer(t)
	const procedure = "/supervisor.v1.FutureService/NotYetShipped"
	srv.MountConnectHandler("/supervisor.v1.FutureService/", connect.NewUnaryHandler(procedure,
		func(context.Context, *connect.Request[supervisorv1.LogoutRequest]) (*connect.Response[supervisorv1.LogoutResponse], error) {
			t.Error("the handler ran")
			return nil, nil
		}, srv.ConnectHandlerOptions()...))

	assertRefusedUnread(t, srv, procedure, false, "", "internal", "13")
	assertRefusedUnread(t, srv, procedure, false, cookie, "internal", "13")
}

func TestDeclaredOversizeIsRefusedUnread(t *testing.T) {
	srv, _ := newLimitServer(t)
	for _, tc := range []struct {
		name, contentType string
		status            int
		grpcStatus        string
	}{
		{name: "connect unary", contentType: "application/proto", status: http.StatusTooManyRequests},
		{name: "connect stream", contentType: "application/connect+proto", status: http.StatusOK},
		{name: "grpc", contentType: "application/grpc", status: http.StatusOK, grpcStatus: "8"},
		{name: "grpc-web", contentType: "application/grpc-web+proto", status: http.StatusOK, grpcStatus: "8"},
		{name: "unknown", contentType: "text/plain", status: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, supervisorv1connect.AuthServiceLoginProcedure, nil)
			req.Header.Set("Content-Type", tc.contentType)
			// Login has the public limit.
			body := source(publicLimit + 64<<10)
			req.Body, req.ContentLength = body, publicLimit+5+1
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.status, rec.Body.String())
			}
			if got := rec.Header().Get("Grpc-Status"); got != tc.grpcStatus {
				t.Fatalf("Grpc-Status = %q, want %q", got, tc.grpcStatus)
			}
			if rec.Header().Get("Connection") != "close" || rec.Header().Get(server.HeaderXFrameOptions) == "" {
				t.Fatalf("headers = %v", rec.Header())
			}
			if n := body.read.Load(); n != 0 {
				t.Fatalf("read %d bytes of a refused body", n)
			}
		})
	}
}

// A real connection: the declared length is believed only as far as refusing
// goes, and net/http reads no further than it says.
func TestFalseContentLength(t *testing.T) {
	srv, _ := newLimitServer(t)
	var body atomic.Pointer[countingBody]
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counted := &countingBody{ReadCloser: r.Body}
		body.Store(counted)
		r.Body = counted
		srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	send := func(t *testing.T, declared int, sent string) *http.Response {
		t.Helper()
		conn, err := net.Dial("tcp", ts.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/proto\r\nContent-Length: %d\r\n\r\n%s",
			supervisorv1connect.AuthServiceLoginProcedure, ts.Listener.Addr(), declared, sent)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("no response: %v", err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		return res
	}

	t.Run("declares more than it sends", func(t *testing.T) {
		res := send(t, 1<<30, "")
		if res.StatusCode != http.StatusTooManyRequests || !res.Close {
			t.Fatalf("status = %d, close = %t", res.StatusCode, res.Close)
		}
		if n := body.Load().read.Load(); n != 0 {
			t.Fatalf("read %d bytes", n)
		}
	})

	t.Run("declares less than it sends", func(t *testing.T) {
		res := send(t, 4, strings.Repeat("a", 64<<10))
		if res.StatusCode == http.StatusOK {
			t.Fatalf("status = %d", res.StatusCode)
		}
		if n := body.Load().read.Load(); n != 4 {
			t.Fatalf("read %d bytes, want the 4 declared", n)
		}
	})
}

// A route added without thought for its body is still covered; the webhook
// route keeps its own limit and refusal.
func TestRequestBodyLimitCoversOtherRoutes(t *testing.T) {
	srv, _ := newLimitServer(t)
	srv.Echo().POST("/later", func(c *echo.Context) error {
		n, err := io.Copy(io.Discard, c.Request().Body)
		if err == nil {
			return c.String(http.StatusOK, fmt.Sprint(n))
		}
		return c.String(http.StatusBadRequest, err.Error())
	})

	for _, tc := range []struct {
		name   string
		size   int64
		length int64
		status int
	}{
		{"at the limit", bodyLimit, bodyLimit, http.StatusOK},
		{"declared over", bodyLimit + 1, bodyLimit + 1, http.StatusRequestEntityTooLarge},
		{"undeclared over", oversize, -1, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/later", nil)
			body := source(tc.size)
			req.Body, req.ContentLength = body, tc.length
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.status, rec.Body.String())
			}
			if n := body.read.Load(); n > bodyLimit+1 {
				t.Fatalf("read %d bytes", n)
			}
		})
	}
}

// ErrorWriter takes any GET for an RPC; other routes still answer 413.
func TestDeclaredOversizeGet(t *testing.T) {
	srv, _ := newLimitServer(t)
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/healthz", http.StatusRequestEntityTooLarge},
		{"/some/page", http.StatusRequestEntityTooLarge},
		{supervisorv1connect.PoolServiceListPoolsProcedure, http.StatusTooManyRequests},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Body, req.ContentLength = source(oversize), oversize
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Errorf("%s: status = %d, want %d (body %q)", tc.path, rec.Code, tc.status, rec.Body.String())
		}
	}
}
