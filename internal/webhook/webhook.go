package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// MaxBodyBytes caps the request body the receiver reads before the HMAC
// signature is verified (docs/26 §5). GitHub documents a 25 MB ceiling for
// webhook payloads, but the only event the receiver acts on, workflow_job,
// is a few KB (one job, its labels, and a repository object). 1 MiB leaves
// two orders of magnitude of headroom while bounding what an
// unauthenticated client can make the supervisor buffer per request.
// Larger bodies are rejected with 413, never truncated.
const MaxBodyBytes int64 = 1 << 20

// DefaultRejectionSummaryInterval is the minimum gap between two WARN
// summaries of rejected deliveries. Individual rejections log at DEBUG, so
// scanners cannot flood the journal or the persisted boot logs, while a
// real misconfiguration (a wrong secret on the provider's side) still
// surfaces as one WARN line per interval with per-reason counts.
const DefaultRejectionSummaryInterval = time.Minute

// DefaultDispatchTimeout bounds one verified event's dispatch to the event
// handler. Dispatch runs after the ack is flushed, on a context detached
// from the request (the provider may disconnect as soon as it has the
// 202, and net/http then cancels the request context). A queued event's
// worst case is a registration-token API call, provider/auth resolution
// and a container create+start (image pulls run in the background), which
// takes seconds; two minutes leaves room for a slow forge API or Docker
// daemon without letting a wedged dispatch hold its goroutine forever.
const DefaultDispatchTimeout = 2 * time.Minute

var (
	// ErrUnknownProvider indicates an unsupported Git provider in the webhook path.
	ErrUnknownProvider = errors.New("unknown or unsupported webhook provider")
	// ErrMissingSignature indicates the required signature header is missing.
	ErrMissingSignature = errors.New("missing signature header")
	// ErrInvalidSignature indicates the webhook HMAC signature did not match.
	ErrInvalidSignature = errors.New("invalid webhook signature")
	// ErrMissingSecret indicates no webhook secret is configured for the provider.
	ErrMissingSecret = errors.New("no webhook secret configured")
)

// SecretResolver retrieves the shared secret used for verifying webhook HMAC signatures.
type SecretResolver interface {
	ResolveSecret(ctx context.Context, provider string) (string, error)
}

// SecretResolverFunc is a functional adapter for SecretResolver.
type SecretResolverFunc func(ctx context.Context, provider string) (string, error)

// ResolveSecret calls the underlying function.
func (f SecretResolverFunc) ResolveSecret(ctx context.Context, provider string) (string, error) {
	return f(ctx, provider)
}

// StaticSecretResolver returns a SecretResolver from a static map of provider -> secret.
func StaticSecretResolver(secrets map[string]string) SecretResolver {
	return SecretResolverFunc(func(_ context.Context, provider string) (string, error) {
		if s, ok := secrets[strings.ToLower(provider)]; ok && s != "" {
			return s, nil
		}
		return "", fmt.Errorf("%w for provider %q", ErrMissingSecret, provider)
	})
}

// EventHandler processes verified webhook events.
type EventHandler interface {
	HandleWorkflowJob(ctx context.Context, provider string, event *WorkflowJobEvent) error
}

// EventHandlerFunc is a functional adapter for EventHandler.
type EventHandlerFunc func(ctx context.Context, provider string, event *WorkflowJobEvent) error

// HandleWorkflowJob calls the underlying function.
func (f EventHandlerFunc) HandleWorkflowJob(ctx context.Context, provider string, event *WorkflowJobEvent) error {
	return f(ctx, provider, event)
}

// WorkflowJobEvent represents a GitHub/Gitea workflow_job webhook payload.
type WorkflowJobEvent struct {
	Action      string             `json:"action"` // "queued", "in_progress", "completed"
	WorkflowJob WorkflowJobPayload `json:"workflow_job"`
	Repository  RepositoryPayload  `json:"repository"`
	Sender      SenderPayload      `json:"sender,omitempty"`
}

// WorkflowJobPayload represents the workflow_job object within the webhook payload.
type WorkflowJobPayload struct {
	ID           int64  `json:"id"`
	RunID        int64  `json:"run_id"`
	WorkflowName string `json:"workflow_name"`
	HeadBranch   string `json:"head_branch"`
	HeadSHA      string `json:"head_sha"`
	Status       string `json:"status"` // "queued", "in_progress", "completed"
	Conclusion   string `json:"conclusion,omitempty"`
	// Forge-provided RFC3339 timestamps used for job-history enrichment
	// (docs/21 §5.5). Parsed leniently by the orchestrator; empty or invalid
	// values leave the corresponding columns untouched.
	CreatedAt     string   `json:"created_at,omitempty"`
	StartedAt     string   `json:"started_at,omitempty"`
	CompletedAt   string   `json:"completed_at,omitempty"`
	Labels        []string `json:"labels"`
	RunnerID      int64    `json:"runner_id,omitempty"`
	RunnerName    string   `json:"runner_name,omitempty"`
	RunnerGroupID int64    `json:"runner_group_id,omitempty"`
}

// RepositoryPayload represents the repository object within the webhook payload.
type RepositoryPayload struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	FullName string `json:"full_name"` // e.g. "owner/repo"
	HTMLURL  string `json:"html_url"`  // e.g. "https://github.com/owner/repo"
	CloneURL string `json:"clone_url"`
}

// SenderPayload represents the sender object within the webhook payload.
type SenderPayload struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// Option configures Receiver.
type Option func(*Receiver)

// WithEventHandler sets the event handler.
func WithEventHandler(handler EventHandler) Option {
	return func(r *Receiver) {
		r.eventHandler = handler
	}
}

// WithRejectionSummaryInterval overrides DefaultRejectionSummaryInterval.
func WithRejectionSummaryInterval(d time.Duration) Option {
	return func(r *Receiver) {
		r.rejections.interval = d
	}
}

// WithDispatchContext ties event dispatch to a long-lived context (the
// daemon's): cancelling it aborts in-flight dispatches, so shutdown is not
// held up by provisioning. Without it, dispatch is bounded only by
// DefaultDispatchTimeout.
func WithDispatchContext(base context.Context) Option {
	return func(r *Receiver) {
		r.dispatchBase = base
	}
}

// WithDispatchTimeout overrides DefaultDispatchTimeout.
func WithDispatchTimeout(d time.Duration) Option {
	return func(r *Receiver) {
		r.dispatchTimeout = d
	}
}

// WithLogger sets the logger for Receiver.
func WithLogger(logger *slog.Logger) Option {
	return func(r *Receiver) {
		r.logger = logger
	}
}

// Receiver handles POST /hooks/{provider} webhooks with signature verification,
// event validation, rejection logging, and 2xx fast-ack.
type Receiver struct {
	secretResolver SecretResolver
	eventHandler   EventHandler
	logger         *slog.Logger
	rejections     rejectionLog

	dispatchBase    context.Context
	dispatchTimeout time.Duration
}

// Rejection reasons, used as summary counter keys.
const (
	reasonUnknownProvider    = "unknown_provider"
	reasonUnconfigured       = "provider_not_configured"
	reasonMissingSignature   = "missing_signature"
	reasonInvalidSignature   = "invalid_signature"
	reasonBodyTooLarge       = "body_too_large"
	reasonBodyReadFailed     = "body_read_failed"
	rejectionProviderUnknown = "unknown"
)

// rejectionLog counts unauthenticated rejections and emits at most one WARN
// summary per interval. Counter keys are built only from fixed reason
// strings and the three known provider names, so a scanner cannot grow the
// map with arbitrary path segments.
type rejectionLog struct {
	interval time.Duration
	now      func() time.Time

	mu        sync.Mutex
	counts    map[string]uint64
	lastFlush time.Time
}

// record counts one rejection and returns the counts to summarize when the
// interval has elapsed since the last summary (nil otherwise). The first
// rejection after a quiet interval is summarized at once, so a
// misconfiguration shows up on the first failed delivery.
func (l *rejectionLog) record(reason, provider string) map[string]uint64 {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts == nil {
		l.counts = make(map[string]uint64)
	}
	l.counts[reason+"/"+provider]++
	if !l.lastFlush.IsZero() && now.Sub(l.lastFlush) < l.interval {
		return nil
	}
	out := l.counts
	l.counts = make(map[string]uint64)
	l.lastFlush = now
	return out
}

// NewReceiver creates a new webhook Receiver.
func NewReceiver(secretResolver SecretResolver, opts ...Option) *Receiver {
	r := &Receiver{
		secretResolver:  secretResolver,
		logger:          slog.Default(),
		dispatchTimeout: DefaultDispatchTimeout,
		rejections: rejectionLog{
			interval: DefaultRejectionSummaryInterval,
			now:      time.Now,
		},
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// SignPayload computes the HMAC-SHA256 hex signature for payload and secret.
func SignPayload(payload []byte, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature checks the HMAC-SHA256 signature against the payload using constant-time comparison.
func VerifySignature(secret []byte, payload []byte, signatureHeader string) bool {
	if len(secret) == 0 || signatureHeader == "" {
		return false
	}

	sigHex := strings.TrimSpace(signatureHeader)
	if strings.HasPrefix(strings.ToLower(sigHex), "sha256=") {
		sigHex = sigHex[7:]
	}

	expectedMAC := hmac.New(sha256.New, secret)
	expectedMAC.Write(payload)
	expectedHex := hex.EncodeToString(expectedMAC.Sum(nil))

	return subtle.ConstantTimeCompare([]byte(sigHex), []byte(expectedHex)) == 1
}

// ExtractSignatureHeader finds the HMAC signature header based on provider conventions.
func ExtractSignatureHeader(req *http.Request, provider string) string {
	switch strings.ToLower(provider) {
	case "github":
		return req.Header.Get("X-Hub-Signature-256")
	case "gitea":
		if sig := req.Header.Get("X-Gitea-Signature"); sig != "" {
			return sig
		}
		return req.Header.Get("X-Hub-Signature-256")
	case "forgejo":
		if sig := req.Header.Get("X-Forgejo-Signature"); sig != "" {
			return sig
		}
		if sig := req.Header.Get("X-Gitea-Signature"); sig != "" {
			return sig
		}
		return req.Header.Get("X-Hub-Signature-256")
	default:
		// Fallback checking common headers
		if sig := req.Header.Get("X-Hub-Signature-256"); sig != "" {
			return sig
		}
		return req.Header.Get("X-Gitea-Signature")
	}
}

// ExtractEventHeader extracts the event type header based on provider conventions.
func ExtractEventHeader(req *http.Request, provider string) string {
	switch strings.ToLower(provider) {
	case "github":
		return req.Header.Get("X-GitHub-Event")
	case "gitea":
		if ev := req.Header.Get("X-Gitea-Event"); ev != "" {
			return ev
		}
		return req.Header.Get("X-GitHub-Event")
	case "forgejo":
		if ev := req.Header.Get("X-Forgejo-Event"); ev != "" {
			return ev
		}
		return req.Header.Get("X-Gitea-Event")
	default:
		if ev := req.Header.Get("X-GitHub-Event"); ev != "" {
			return ev
		}
		return req.Header.Get("X-Gitea-Event")
	}
}

// reject answers an unauthenticated request and accounts for it: a DEBUG
// line per rejection, plus a rate-limited WARN summary (see
// rejectionLog). Nothing about the request is logged above DEBUG, so
// unauthenticated traffic cannot flood the logs.
func (r *Receiver) reject(w http.ResponseWriter, req *http.Request, provider, reason string, status int, body string) {
	r.logger.Debug("rejected webhook", "reason", reason, "provider", provider, "status", status, "remote_ip", req.RemoteAddr)
	if counts := r.rejections.record(reason, provider); counts != nil {
		attrs := make([]any, 0, 2*len(counts)+2)
		attrs = append(attrs, "interval", r.rejections.interval.String())
		for _, k := range slices.Sorted(maps.Keys(counts)) {
			attrs = append(attrs, k, counts[k])
		}
		r.logger.Warn("rejected unauthenticated webhook deliveries (counts by reason/provider since the last summary; per-request detail at DEBUG)", attrs...)
	}
	if status == http.StatusNotFound {
		// Byte-identical to the funnel listener's answer for any other path,
		// so probing cannot tell which providers are configured.
		http.NotFound(w, req)
		return
	}
	http.Error(w, body, status)
}

// Handle processes an incoming webhook request for a given provider.
//
// Unauthenticated outcomes (docs/03 §4, docs/26 §5): unsupported providers
// and providers without a configured secret answer 404, like any unknown
// route; a missing or wrong signature answers 401; a body over
// MaxBodyBytes answers 413 (checked against Content-Length before reading,
// and enforced while reading).
func (r *Receiver) Handle(ctx context.Context, provider string, req *http.Request, w http.ResponseWriter) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider != "github" && provider != "gitea" && provider != "forgejo" {
		r.reject(w, req, rejectionProviderUnknown, reasonUnknownProvider, http.StatusNotFound, "")
		return
	}

	secret, err := r.secretResolver.ResolveSecret(ctx, provider)
	if err != nil || secret == "" {
		r.reject(w, req, provider, reasonUnconfigured, http.StatusNotFound, "")
		return
	}

	sigHeader := ExtractSignatureHeader(req, provider)
	if sigHeader == "" {
		r.reject(w, req, provider, reasonMissingSignature, http.StatusUnauthorized, `{"error": "missing signature"}`)
		return
	}

	// Pre-auth body cap: refuse a declared oversize body without reading
	// it, and stop reading an undeclared (chunked) one at the cap.
	if req.ContentLength > MaxBodyBytes {
		r.reject(w, req, provider, reasonBodyTooLarge, http.StatusRequestEntityTooLarge, `{"error": "payload too large"}`)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, MaxBodyBytes))
	if err != nil {
		if maxErr := (*http.MaxBytesError)(nil); errors.As(err, &maxErr) {
			r.reject(w, req, provider, reasonBodyTooLarge, http.StatusRequestEntityTooLarge, `{"error": "payload too large"}`)
			return
		}
		r.reject(w, req, provider, reasonBodyReadFailed, http.StatusBadRequest, `{"error": "failed reading request body"}`)
		return
	}

	// Constant-time HMAC signature verification
	if !VerifySignature([]byte(secret), body, sigHeader) {
		r.reject(w, req, provider, reasonInvalidSignature, http.StatusUnauthorized, `{"error": "invalid signature"}`)
		return
	}

	eventHeader := ExtractEventHeader(req, provider)
	if eventHeader == "ping" {
		r.logger.Info("acknowledged webhook ping", "provider", provider)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status": "ok", "message": "pong"}`))
		return
	}

	// Parse workflow_job payload
	var event WorkflowJobEvent
	if err := json.Unmarshal(body, &event); err != nil {
		r.logger.Warn("failed parsing webhook JSON body", "provider", provider, "err", err)
		http.Error(w, `{"error": "invalid json payload"}`, http.StatusBadRequest)
		return
	}

	// Validate action
	switch event.Action {
	case "queued", "in_progress", "completed", "waiting":
		// Valid workflow job action
	case "":
		r.logger.Warn("webhook payload missing action field", "provider", provider)
		http.Error(w, `{"error": "action is required"}`, http.StatusBadRequest)
		return
	default:
		// Unsupported or unhandled action (e.g. non-job event sent to workflow_job endpoint)
		r.logger.Info("ignoring unhandled webhook action", "provider", provider, "action", event.Action)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"status": "ignored", "action": %q}`, event.Action)
		return
	}

	// Fast-ack response (202 Accepted)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":   "accepted",
		"provider": provider,
		"action":   event.Action,
		"job_id":   event.WorkflowJob.ID,
		"repo":     event.Repository.FullName,
	})
	// Push the ack out before dispatching: provisioning may take longer
	// than the provider's delivery timeout or the listener's WriteTimeout
	// (docs/26 §5), and neither should turn an accepted event into a
	// failed delivery.
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	r.logger.Info("accepted webhook workflow_job event",
		"provider", provider,
		"action", event.Action,
		"job_id", event.WorkflowJob.ID,
		"repo", event.Repository.FullName,
	)

	// Dispatch to event handler if configured, on a context detached from
	// the request: once the ack is out the provider may close the
	// connection, which cancels the request context mid-provisioning
	// ("context canceled" spawn failures). Dispatch stays inline, so the
	// listener's graceful Shutdown still waits for it; it is bounded by
	// dispatchTimeout and aborted when the dispatch base (the daemon's
	// context) is cancelled.
	if r.eventHandler != nil {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.dispatchTimeout)
		defer cancel()
		if r.dispatchBase != nil {
			stop := context.AfterFunc(r.dispatchBase, cancel)
			defer stop()
		}
		if err := r.eventHandler.HandleWorkflowJob(dctx, provider, &event); err != nil {
			r.logger.Error("error handling webhook workflow_job event", "provider", provider, "job_id", event.WorkflowJob.ID, "err", err)
		}
	}
}
