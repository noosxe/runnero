package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect"

	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
)

// The RPC call log (RUN-316, docs/08 "RPC call log") writes one record per ConnectRPC
// call. It has two halves because neither sees everything:
//
//   - rpcHandler wraps each listener's handler. It sees requests rejected
//     before any interceptor runs, and failed response writes, which
//     connect-go discards.
//   - rpcRecorder, the outermost interceptor, reports how the handler ended,
//     which the HTTP response alone does not show (a stream's error travels
//     in a 200 response).
//
// Records carry only values the server chooses: never bodies, headers,
// query strings, addresses, error texts, or an unrecognized path.

// Listener names logged in the "listener" field.
const (
	listenerDirect = "direct"
	listenerTSNet  = "tsnet"
)

const (
	rpcPathPrefix = "/supervisor.v1."

	// slowRPCThreshold is how long a successful unary call may take before
	// it is logged as a warning.
	slowRPCThreshold = 5 * time.Second

	// Warnings about calls without a validated session are limited per
	// listener and allowance to rpcWarnBurst records in each rpcWarnWindow.
	rpcWarnBurst  = 10
	rpcWarnWindow = time.Minute

	unknownProcedure = "unknown"

	// errorBodyCap bounds how much of an error response is kept to read
	// its Connect code, which comes first in the body.
	errorBodyCap = 128

	// How much of a response net/http holds before it commits to a framing.
	// A response that ends within it gets a Content-Length.
	http1ResponseBuffer = 2048
	http2ResponseBuffer = 4096
)

// Outcomes logged in the "outcome" field.
const (
	outcomeOK           = "ok"
	outcomeError        = "error"
	outcomeSlow         = "slow"
	outcomeWriteFailed  = "write_failed"
	outcomeClientGone   = "client_gone"
	outcomeClientClosed = "client_closed"
	outcomeShutdown     = "server_shutdown"
	outcomeAborted      = "aborted"
)

// rpcLog holds the state shared by the listeners' handlers.
type rpcLog struct {
	logger   *slog.Logger
	now      func() time.Time
	stopping atomic.Bool

	direct, tsnet listenerLimits
}

// listenerLimits rations one listener's unauthenticated warnings. Failed
// sign-ins have an allowance of their own, so that other requests cannot
// use it up.
type listenerLimits struct {
	general, signIn warnLimiter
}

// Allowance names logged in the "allowance" field.
const (
	allowanceGeneral = "general"
	allowanceSignIn  = "sign_in"
)

func newRPCLog() *rpcLog {
	return &rpcLog{logger: logger, now: time.Now}
}

// rpcCall is what the interceptors learn about one request. It is only
// touched by the request's own goroutine.
type rpcCall struct {
	writer *rpcWriter

	handled   bool // the interceptor chain ran and returned
	procedure string
	stream    bool
	code      connect.Code // zero means OK
	// cancelled reports that the handler ended because of a cancellation or
	// a failed send, as opposed to a failure of its own.
	cancelled     bool
	authenticated bool
	// signInAttempt is set by the sign-in handlers once a request is a real
	// attempt, which picks the allowance its warnings are counted against.
	signInAttempt bool
	// sessionProbe marks GetSession without a session cookie: the web UI
	// asking whether it is signed in, where "no" is an ordinary answer.
	sessionProbe bool
}

type rpcCallKey struct{}

func rpcCallFrom(ctx context.Context) *rpcCall {
	call, _ := ctx.Value(rpcCallKey{}).(*rpcCall)
	return call
}

// markRPCAuthenticated records that the call carries a validated session,
// which exempts its warnings from rate limiting.
func markRPCAuthenticated(ctx context.Context) {
	if call := rpcCallFrom(ctx); call != nil {
		call.authenticated = true
	}
}

// clearRPCAuthenticated takes that back when the second session check finds
// no valid session.
func clearRPCAuthenticated(ctx context.Context) {
	if call := rpcCallFrom(ctx); call != nil {
		call.authenticated = false
	}
}

// markRPCSignInAttempt records that the call carries credentials the server
// is about to check. Requests refused before that point, by middleware,
// validation or the handler itself, must not use up the sign-in allowance.
func markRPCSignInAttempt(ctx context.Context) {
	if call := rpcCallFrom(ctx); call != nil {
		call.signInAttempt = true
	}
}

// handler wraps next, logging every ConnectRPC request that arrives on the
// named listener. Other requests pass through untouched.
func (l *rpcLog) handler(listener string, next http.Handler) http.Handler {
	limits := &l.direct
	if listener == listenerTSNet {
		limits = &l.tsnet
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, rpcPathPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		start := l.now()
		writer := &rpcWriter{ResponseWriter: w, head: r.Method == http.MethodHead, limit: http1ResponseBuffer}
		if r.ProtoMajor >= 2 {
			writer.limit = http2ResponseBuffer
		}
		call := &rpcCall{writer: writer, procedure: unknownProcedure}
		writer.call = call
		// The path is client input: log it only when it names a procedure
		// this server knows.
		if _, known := procedureRoles[r.URL.Path]; known {
			call.procedure = r.URL.Path
		}
		call.sessionProbe = r.URL.Path == supervisorv1connect.AuthServiceGetSessionProcedure &&
			ExtractSessionToken(r.Header) == ""
		r = r.WithContext(context.WithValue(r.Context(), rpcCallKey{}, call))

		completed := false
		defer func() {
			if !completed {
				// The handler panicked; net/http reports the panic itself.
				l.emit(limits, listener, call, slog.LevelWarn, outcomeAborted, l.now().Sub(start), "")
			}
		}()
		next.ServeHTTP(writer, r)
		completed = true

		// Read before flushing: until the handler returns, the client cannot
		// have the whole response, so a cancellation seen here means it left
		// too early.
		gone := r.Context().Err() != nil
		// net/http drops the error of its final flush, so send the response
		// and flush here to see it.
		writer.finalFlush()

		l.finish(limits, listener, call, l.now().Sub(start), gone)
	})
}

func (l *rpcLog) finish(limits *listenerLimits, listener string, call *rpcCall, duration time.Duration, gone bool) {
	writer := call.writer
	code := call.code
	if !call.handled || (code == 0 && writer.status >= http.StatusBadRequest) {
		code = writer.responseCode()
	}

	writeError := ""
	if writer.err != nil {
		writeError = classifyWriteError(writer.err)
	}

	level, outcome := slog.LevelDebug, outcomeOK
	switch {
	case call.stream:
		// Closing a tab ends its streams; that is not a failure.
		left := gone || writeError == writeErrorDisconnected
		switch {
		case l.stopping.Load():
			outcome = outcomeShutdown
		// On HTTP/1.x any failed write also cancels the request, so "gone"
		// does not excuse a write that failed for another reason.
		case writeError != "" && writeError != writeErrorDisconnected:
			level, outcome = slog.LevelWarn, outcomeWriteFailed
		case code != 0 && (!left || !call.cancelled):
			level, outcome = slog.LevelWarn, outcomeError
		case left:
			outcome = outcomeClientClosed
		}
	case writeError != "":
		level, outcome = slog.LevelWarn, outcomeWriteFailed
	case gone:
		level, outcome = slog.LevelWarn, outcomeClientGone
	case code != 0:
		level, outcome = slog.LevelWarn, outcomeError
	case duration >= slowRPCThreshold:
		level, outcome = slog.LevelWarn, outcomeSlow
	}

	if call.sessionProbe && outcome == outcomeError && code == connect.CodeUnauthenticated {
		level = slog.LevelDebug
	}

	l.emit(limits, listener, call, level, outcome, duration, writeError, slog.String("code", codeName(code)))
}

func (l *rpcLog) emit(limits *listenerLimits, listener string, call *rpcCall, level slog.Level, outcome string,
	duration time.Duration, writeError string, extra ...slog.Attr,
) {
	attrs := []slog.Attr{
		slog.String("procedure", call.procedure),
		slog.String("listener", listener),
		slog.String("duration", duration.String()),
		slog.String("outcome", outcome),
	}
	attrs = append(attrs, extra...)
	if call.writer.status != 0 {
		attrs = append(attrs, slog.Int("status", call.writer.status))
	}
	if writeError != "" {
		attrs = append(attrs, slog.String("write_error", writeError))
	}

	// Counts left over from a window that has ended go out with the next
	// call of any kind.
	l.reportSuppressed(false)

	// Anyone who reaches the listener can cause these, so they are rationed.
	if level >= slog.LevelWarn && !call.authenticated {
		limiter, allowance := &limits.general, allowanceGeneral
		if call.signInAttempt {
			limiter, allowance = &limits.signIn, allowanceSignIn
		}
		allowed, first, ended := limiter.admit(l.now())
		l.logSuppressed(listener, allowance, ended)
		if !allowed {
			if first {
				l.logger.LogAttrs(context.Background(), slog.LevelWarn,
					"too many unauthenticated rpc warnings; further ones are logged at debug and counted",
					slog.String("listener", listener), slog.String("allowance", allowance),
					slog.String("interval", rpcWarnWindow.String()))
			}
			level = slog.LevelDebug
		}
	}
	l.logger.LogAttrs(context.Background(), level, "rpc call", attrs...)
}

// reportSuppressed logs the counts of refused warnings whose window has
// ended, or all of them when all is set.
func (l *rpcLog) reportSuppressed(all bool) {
	now := l.now()
	for _, entry := range []struct {
		listener, allowance string
		limiter             *warnLimiter
	}{
		{listenerDirect, allowanceGeneral, &l.direct.general},
		{listenerDirect, allowanceSignIn, &l.direct.signIn},
		{listenerTSNet, allowanceGeneral, &l.tsnet.general},
		{listenerTSNet, allowanceSignIn, &l.tsnet.signIn},
	} {
		l.logSuppressed(entry.listener, entry.allowance, entry.limiter.take(now, all))
	}
}

func (l *rpcLog) logSuppressed(listener, allowance string, count uint64) {
	if count == 0 {
		return
	}
	l.logger.LogAttrs(context.Background(), slog.LevelWarn, "suppressed unauthenticated rpc warnings",
		slog.String("listener", listener), slog.String("allowance", allowance), slog.Uint64("count", count))
}

// warnLimiter admits rpcWarnBurst warnings per window and counts the rest.
type warnLimiter struct {
	mu         sync.Mutex
	start      time.Time
	admitted   int
	suppressed uint64
	noticed    bool
}

// admit reports whether the warning may be logged, whether it is the first
// one refused in its window, and how many were refused in the window that
// just ended and have not been taken.
func (w *warnLimiter) admit(now time.Time) (allowed, firstRefused bool, ended uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.start.IsZero() || now.Sub(w.start) >= rpcWarnWindow {
		ended = w.suppressed
		w.start, w.admitted, w.suppressed, w.noticed = now, 0, 0, false
	}
	if w.admitted < rpcWarnBurst {
		w.admitted++
		return true, false, ended
	}
	w.suppressed++
	firstRefused, w.noticed = !w.noticed, true
	return false, firstRefused, ended
}

// take returns and clears the count of refused warnings, if their window has
// ended or all is set.
func (w *warnLimiter) take(now time.Time, all bool) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !all && now.Sub(w.start) < rpcWarnWindow {
		return 0
	}
	count := w.suppressed
	w.suppressed = 0
	return count
}

// Write failure classes. The error text is never logged: net errors carry
// the client's address.
const (
	writeErrorDisconnected = "client_disconnected"
	writeErrorDeadline     = "deadline"
	writeErrorOther        = "other"
)

func classifyWriteError(err error) string {
	// A connection that vanished (a sleeping device) ends in one of the
	// network errnos; a deadline is one this server set.
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return writeErrorDeadline
	case errors.Is(err, context.Canceled), errors.Is(err, net.ErrClosed),
		errors.Is(err, syscall.EPIPE), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ECONNABORTED),
		errors.Is(err, syscall.ETIMEDOUT), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return writeErrorDisconnected
	}
	// net/http's HTTP/2 errors and the netstack behind tsnet have no
	// exported sentinels.
	text := err.Error()
	for _, s := range []string{
		"stream closed", "client disconnected", "broken pipe", "connection reset",
		"closed network connection", "endpoint is closed", "connection aborted",
		"operation aborted", "operation timed out", "no route to host", "network is unreachable",
	} {
		if strings.Contains(text, s) {
			return writeErrorDisconnected
		}
	}
	return writeErrorOther
}

// rpcWriter observes a response without changing how it is framed. Unwrap
// keeps http.ResponseController working; Flush and FlushError keep streaming
// working.
//
// Flushing after the handler is how a failed write is seen, but net/http
// sends a Content-Length only for a response that was never flushed. So the
// writer holds back up to limit bytes of a response that is not a stream,
// and sets the length itself if the response ends within them. Streams, and
// anything larger, pass straight through.
type rpcWriter struct {
	http.ResponseWriter
	call      *rpcCall
	head      bool
	limit     int
	status    int
	committed bool // the header has been handed to the wrapped writer
	held      []byte
	err       error // first failed write or flush
	errorBody []byte
}

func (w *rpcWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *rpcWriter) WriteHeader(status int) {
	if status < http.StatusOK || w.committed {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	if w.status == 0 {
		w.status = status
		if w.streaming() {
			w.commit()
		}
	}
}

// streaming reports whether the response is a Connect or gRPC stream, which
// connect-go flushes as it goes.
func (w *rpcWriter) streaming() bool {
	contentType := w.Header().Get("Content-Type")
	return strings.HasPrefix(contentType, "application/connect+") || strings.HasPrefix(contentType, "application/grpc")
}

func (w *rpcWriter) commit() {
	if w.committed {
		return
	}
	w.committed = true
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.ResponseWriter.WriteHeader(w.status)
	if len(w.held) > 0 {
		_, err := w.ResponseWriter.Write(w.held)
		w.fail(err)
		w.held = nil
	}
}

func (w *rpcWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	// Keep the start of a response that may be an error the interceptor
	// never saw.
	if (!w.call.handled || w.status >= http.StatusBadRequest) && len(w.errorBody) < errorBodyCap {
		w.errorBody = append(w.errorBody, b[:min(len(b), errorBodyCap-len(w.errorBody))]...)
	}
	if !w.committed {
		if !w.streaming() && len(w.held)+len(b) <= w.limit {
			w.held = append(w.held, b...)
			return len(b), nil
		}
		w.commit()
	}
	n, err := w.ResponseWriter.Write(b)
	w.fail(err)
	return n, err
}

// FlushError is what http.ResponseController calls.
func (w *rpcWriter) FlushError() error {
	w.commit()
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if !errors.Is(err, http.ErrNotSupported) {
		w.fail(err)
	}
	return err
}

func (w *rpcWriter) Flush() { _ = w.FlushError() }

// finalFlush sends what is left once the handler has returned.
func (w *rpcWriter) finalFlush() {
	if !w.committed {
		w.setContentLength()
	}
	_ = w.FlushError()
}

// setContentLength does what net/http does for a response that is complete
// before its header goes out.
func (w *rpcWriter) setContentLength() {
	header := w.Header()
	noBody := w.status == http.StatusNoContent || w.status == http.StatusNotModified
	if noBody || (w.head && len(w.held) == 0) ||
		header.Get("Content-Length") != "" || header.Get("Transfer-Encoding") != "" {
		return
	}
	header.Set("Content-Length", strconv.Itoa(len(w.held)))
}

func (w *rpcWriter) fail(err error) {
	if w.err == nil {
		w.err = err
	}
}

var errorCodePattern = regexp.MustCompile(`"code":"([a-z_]+)"`)

// responseCode derives the Connect code of a response the interceptor did
// not account for: from the error body or gRPC status if there is one,
// otherwise from the HTTP status.
func (w *rpcWriter) responseCode() connect.Code {
	if m := errorCodePattern.FindSubmatch(w.errorBody); m != nil {
		var code connect.Code
		if err := code.UnmarshalText(m[1]); err == nil {
			return code
		}
	}
	for _, key := range []string{"Grpc-Status", http.TrailerPrefix + "Grpc-Status"} {
		if n, err := strconv.ParseUint(w.Header().Get(key), 10, 32); err == nil {
			return connect.Code(n)
		}
	}
	switch {
	case w.status < http.StatusBadRequest:
		return 0
	case w.status == http.StatusUnauthorized:
		return connect.CodeUnauthenticated
	case w.status == http.StatusForbidden:
		return connect.CodePermissionDenied
	case w.status == http.StatusNotFound:
		return connect.CodeUnimplemented
	default:
		return connect.CodeUnknown
	}
}

func codeName(code connect.Code) string {
	if code == 0 {
		return "ok"
	}
	return code.String()
}

// rpcRecorder is the outermost interceptor: it reports each call's result to
// the listener's handler.
type rpcRecorder struct{}

func (rpcRecorder) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		resp, err := next(ctx, req)
		recordRPCResult(ctx, req.Spec().Procedure, false, err)
		return resp, err
	}
}

func (rpcRecorder) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (rpcRecorder) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		err := next(ctx, conn)
		recordRPCResult(ctx, conn.Spec().Procedure, true, err)
		return err
	}
}

func recordRPCResult(ctx context.Context, procedure string, stream bool, err error) {
	call := rpcCallFrom(ctx)
	if call == nil {
		return
	}
	call.handled, call.procedure, call.stream = true, procedure, stream
	if err == nil {
		return
	}
	var connectErr *connect.Error
	switch {
	case errors.As(err, &connectErr):
		call.code = connectErr.Code()
	case errors.Is(err, context.Canceled):
		call.code = connect.CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		call.code = connect.CodeDeadlineExceeded
	default:
		call.code = connect.CodeUnknown
	}
	call.cancelled = call.code == connect.CodeCanceled || errors.Is(err, context.Canceled) || call.writer.err != nil
}
