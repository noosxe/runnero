package server

import (
	"context"

	"connectrpc.com/connect"
)

// A server stream lasts as long as its client wants it, so a graceful HTTP
// shutdown would wait for it until its deadline. Shutdown instead tells every
// stream that the server is stopping (docs/03 §7), and each handler returns:
// the client sees its stream end cleanly, and connects again when it can.
//
// The signal is separate from the request context on purpose: cancelling that
// would fail whatever the handler is in the middle of, and report it to the
// client as an error. A new stream handler has to watch streamStopping.

type streamStopKey struct{}

// streamStopping is closed when the server is shutting down. It is nil, and so
// never ready, on a context that did not come through a stream handler.
func streamStopping(ctx context.Context) <-chan struct{} {
	stop, _ := ctx.Value(streamStopKey{}).(<-chan struct{})
	return stop
}

// streamStopInterceptor hands each server stream the shutdown signal.
type streamStopInterceptor struct{ stop <-chan struct{} }

func (streamStopInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc { return next }

func (streamStopInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i streamStopInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(context.WithValue(ctx, streamStopKey{}, i.stop), conn)
	}
}
