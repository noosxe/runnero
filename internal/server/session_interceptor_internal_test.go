package server

import (
	"context"
	"io"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"

	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
)

// The second session check fails closed: a protected procedure whose call did
// not pass the gate does not reach its handler, even with a good session.
func TestSessionInterceptorNeedsTheGate(t *testing.T) {
	env := newSessionEnv(t)
	auth := &AuthInterceptor{authDB: env.store, cfg: env.server.sessionCfg}
	path, handler := supervisorv1connect.NewPoolServiceHandler(checkedPools{runs: env.runs},
		connect.WithInterceptors(sessionInterceptor{auth: auth}))
	env.server.MountConnectHandler(path, handler)
	ts := httptest.NewServer(env.server.Handler())
	t.Cleanup(ts.Close)
	client := supervisorv1connect.NewPoolServiceClient(ts.Client(), ts.URL)

	_, err := client.ListPools(t.Context(), authed(&supervisorv1.ListPoolsRequest{}))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Errorf("unary: %v", err)
	}
	stream, err := client.WatchPools(t.Context(), authed(&supervisorv1.WatchPoolsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if stream.Receive() || connect.CodeOf(stream.Err()) != connect.CodeInternal {
		t.Errorf("stream: %v", stream.Err())
	}
	if got := env.runs.calls.Load(); got != 0 {
		t.Errorf("handler ran %d times", got)
	}
}

// scriptedConn answers Receive from a list.
type scriptedConn struct {
	connect.StreamingHandlerConn
	replies []error
}

func (c *scriptedConn) Receive(any) error {
	err := c.replies[0]
	c.replies = c.replies[1:]
	return err
}

// A refusal replaces the end of the request and stays in its place; the check
// runs once, and only at the end.
func TestCheckedConnChecksAtTheEndOfTheRequest(t *testing.T) {
	refused := connect.NewError(connect.CodeUnauthenticated, context.Canceled)
	for _, tc := range []struct {
		verdict, atEnd error
	}{{nil, io.EOF}, {refused, refused}} {
		checks := 0
		conn := &checkedConn{
			StreamingHandlerConn: &scriptedConn{replies: []error{nil, io.EOF, io.EOF}},
			check:                func() error { checks++; return tc.verdict },
		}
		if err := conn.Receive(nil); err != nil || checks != 0 {
			t.Errorf("message: %v, checks = %d", err, checks)
		}
		for range 2 {
			if err := conn.Receive(nil); err != tc.atEnd || checks != 1 {
				t.Errorf("end: %v, checks = %d, want %v", err, checks, tc.atEnd)
			}
		}
	}
}
