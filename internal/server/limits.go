package server

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/labstack/echo/v5"
)

// Request size limits (docs/05 §8). Both are needed. The HTTP limit bounds
// what is read from a client at all; the message limit bounds what a
// compressed message may expand to. A procedure that needs a session is
// refused without one before its message is read; a public one has a much
// smaller limit.
const (
	// MaxRPCMessageBytes is the largest request message an RPC accepts, as
	// sent and after decompression. The largest real requests carry a
	// private key or a pool's target list, a few tens of KiB at the very
	// most.
	MaxRPCMessageBytes = 1 << 20

	// MaxPublicRPCMessageBytes is that limit for the procedures callable
	// without a session. The largest real one is a passkey assertion, a few
	// KiB.
	MaxPublicRPCMessageBytes = 16 << 10

	// envelopePrefixBytes is what the streaming and gRPC protocols put in
	// front of a message.
	envelopePrefixBytes = 5

	// webhookRoute caps its own body (webhook.MaxBodyBytes) and logs the
	// refusal, so limitRequestBodyMiddleware leaves it alone.
	webhookRoute = "/hooks/:provider"
)

// messageLimit is the largest request message the procedure accepts.
func messageLimit(procedure string) int {
	if isPublicProcedure(procedure) {
		return MaxPublicRPCMessageBytes
	}
	return MaxRPCMessageBytes
}

// limitRequestBodyMiddleware caps the body of every request except webhooks,
// so that a route added later is covered without asking for it. A declared
// length over the limit is refused without reading anything; a body of
// unknown length is cut off at the limit, which connect-go reports as
// resource_exhausted.
func (s *Server) limitRequestBodyMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	errorWriter := connect.NewErrorWriter(BinaryConnectHandlerOptions()...)
	return func(c *echo.Context) error {
		if c.Path() == webhookRoute {
			return next(c)
		}
		req := c.Request()
		// The largest body is one message and its prefix: no RPC takes a
		// stream of requests.
		message := messageLimit(req.URL.Path)
		body := int64(message + envelopePrefixBytes)
		// MaxBytesReader tells net/http to close the connection instead of
		// draining the rest of the body, but only when handed net/http's own
		// writer rather than a wrapper.
		w := rawResponseWriter(c.Response())

		if req.ContentLength > body {
			w.Header().Set("Connection", "close")
			err := connect.NewError(connect.CodeResourceExhausted,
				fmt.Errorf("request is too large: the limit is %d bytes", message))
			// IsSupported takes any GET for an RPC, so check the path too.
			if strings.HasPrefix(req.URL.Path, rpcPathPrefix) && errorWriter.IsSupported(req) {
				return errorWriter.Write(c.Response(), req, err)
			}
			return echo.NewHTTPError(http.StatusRequestEntityTooLarge, err.Message())
		}

		req.Body = http.MaxBytesReader(w, req.Body, body)
		return next(c)
	}
}

// rawResponseWriter returns the writer at the bottom of a chain of wrappers.
func rawResponseWriter(w http.ResponseWriter) http.ResponseWriter {
	for {
		wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return w
		}
		w = wrapper.Unwrap()
	}
}

var errDecompressedTooLarge = errors.New("decompressed message is too large")

// cappedGzipReader is a gzip decompressor that stops one byte past limit, which
// is enough for connect-go to refuse the message.
type cappedGzipReader struct {
	gzip.Reader
	limit    int64
	produced int64
}

func (r *cappedGzipReader) Read(p []byte) (int, error) {
	remaining := r.limit + 1 - r.produced
	if remaining <= 0 {
		return 0, errDecompressedTooLarge
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := r.Reader.Read(p)
	r.produced += int64(n)
	return n, err
}

func (r *cappedGzipReader) Reset(src io.Reader) error {
	r.produced = 0
	return r.Reader.Reset(src)
}

// messageLimitOption limits request messages to size bytes, as sent and after
// decompression.
func messageLimitOption(size int) connect.HandlerOption {
	return connect.WithHandlerOptions(
		connect.WithReadMaxBytes(size),
		// Replaces connect-go's own "gzip"; responses are compressed as before.
		connect.WithCompression("gzip",
			func() connect.Decompressor { return &cappedGzipReader{limit: int64(size)} },
			func() connect.Compressor { return gzip.NewWriter(io.Discard) },
		),
	)
}

// requestLimitOptions applies the message limit to a Connect handler.
func requestLimitOptions() []connect.HandlerOption {
	return []connect.HandlerOption{
		messageLimitOption(MaxRPCMessageBytes),
		connect.WithConditionalHandlerOptions(func(spec connect.Spec) []connect.HandlerOption {
			return []connect.HandlerOption{messageLimitOption(messageLimit(spec.Procedure))}
		}),
	}
}
