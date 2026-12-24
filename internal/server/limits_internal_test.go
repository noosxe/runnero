package server

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
)

// The decompressor must stop one byte past the limit however much the input
// would expand to, and forget that count when connect-go reuses it.
func TestCappedGzipReaderStopsPastTheLimit(t *testing.T) {
	compress := func(size int) []byte {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		if _, err := w.Write(make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	reader := &cappedGzipReader{limit: MaxRPCMessageBytes}
	for _, tc := range []struct {
		size    int
		want    int64
		wantErr error
	}{
		{size: MaxRPCMessageBytes + 64<<10, want: MaxRPCMessageBytes + 1, wantErr: errDecompressedTooLarge},
		{size: MaxRPCMessageBytes, want: MaxRPCMessageBytes},
		{size: MaxRPCMessageBytes + 1, want: MaxRPCMessageBytes + 1},
	} {
		if err := reader.Reset(bytes.NewReader(compress(tc.size))); err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, reader)
		if n != tc.want || !errors.Is(err, tc.wantErr) {
			t.Errorf("size %d: read %d, err %v; want %d, %v", tc.size, n, err, tc.want, tc.wantErr)
		}
	}
}

// A size refusal shows up in the RPC call log with its code, whether the
// middleware, connect-go's reader or the decompressor made it.
func TestRPCLogRecordsSizeRefusals(t *testing.T) {
	list := supervisorv1connect.PoolServiceListPoolsProcedure
	watch := supervisorv1connect.PoolServiceWatchPoolsProcedure

	var expanding bytes.Buffer
	w := gzip.NewWriter(&expanding)
	if _, err := w.Write(make([]byte, MaxRPCMessageBytes+1)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, procedure, contentType, encoding string
		body                                   []byte
		undeclared                             bool
	}{
		{name: "declared length", procedure: list, contentType: "application/proto", body: make([]byte, MaxRPCMessageBytes+envelopePrefixBytes+1)},
		{name: "declared length, grpc-web", procedure: list, contentType: "application/grpc-web+proto", body: make([]byte, MaxRPCMessageBytes+envelopePrefixBytes+1)},
		{name: "declared length, stream", procedure: watch, contentType: "application/connect+proto", body: make([]byte, MaxRPCMessageBytes+envelopePrefixBytes+1)},
		{name: "undeclared length", procedure: list, contentType: "application/proto", body: make([]byte, MaxRPCMessageBytes+envelopePrefixBytes+1), undeclared: true},
		{name: "message", procedure: list, contentType: "application/proto", body: make([]byte, MaxRPCMessageBytes+1)},
		{name: "compressed message", procedure: list, contentType: "application/proto", encoding: "gzip", body: expanding.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRPCEnv(t)
			req := rpcRequest(tc.procedure, tc.contentType, tc.body)
			if tc.encoding != "" {
				req.Header.Set("Content-Encoding", tc.encoding)
			}
			if tc.undeclared {
				req.ContentLength = -1
			}
			env.server.Handler().ServeHTTP(httptest.NewRecorder(), req)

			wantRecord(t, env.logs.next(t), map[string]any{
				"level": "WARN", "msg": "rpc call", "procedure": tc.procedure,
				"outcome": "error", "code": "resource_exhausted",
			})
			env.logs.none(t)
		})
	}
}

// A call refused by the session check never reaches the interceptors; it is
// still logged with its code, whatever the protocol or compression.
func TestRPCLogRecordsSessionRefusals(t *testing.T) {
	list := supervisorv1connect.PoolServiceListPoolsProcedure
	watch := supervisorv1connect.PoolServiceWatchPoolsProcedure
	for _, tc := range []struct{ name, procedure, contentType string }{
		{"connect", list, "application/proto"},
		{"connect stream", watch, "application/connect+proto"},
		{"grpc", list, "application/grpc"},
		{"grpc-web", watch, "application/grpc-web+proto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRPCEnv(t)
			req := rpcRequest(tc.procedure, tc.contentType, nil)
			req.Header.Del("Cookie")
			req.Header.Set("Connect-Accept-Encoding", "gzip")
			env.server.Handler().ServeHTTP(httptest.NewRecorder(), req)

			wantRecord(t, env.logs.next(t), map[string]any{
				"level": "WARN", "msg": "rpc call", "procedure": tc.procedure,
				"outcome": "error", "code": "unauthenticated",
			})
			env.logs.none(t)
		})
	}
}
