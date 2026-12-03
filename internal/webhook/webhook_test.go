package webhook_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/webhook"
)

func computeSignature(secret, payload []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func samplePayload(action string, jobID int64) []byte {
	evt := webhook.WorkflowJobEvent{
		Action: action,
		WorkflowJob: webhook.WorkflowJobPayload{
			ID:           jobID,
			RunID:        9999,
			WorkflowName: "CI Workflow",
			Status:       action,
			Labels:       []string{"self-hosted", "linux", "arm64"},
		},
		Repository: webhook.RepositoryPayload{
			ID:       123,
			Name:     "my-repo",
			FullName: "owner/my-repo",
			HTMLURL:  "https://github.com/owner/my-repo",
			CloneURL: "https://github.com/owner/my-repo.git",
		},
	}
	b, _ := json.Marshal(evt)
	return b
}

func TestWebhook_GitHub_ValidSignatureAccepted(t *testing.T) {
	secret := "super-secret-github-key"
	resolver := webhook.StaticSecretResolver(map[string]string{
		"github": secret,
	})

	var handledEvent *webhook.WorkflowJobEvent
	var handledProvider string
	handler := webhook.EventHandlerFunc(func(ctx context.Context, provider string, event *webhook.WorkflowJobEvent) error {
		handledProvider = provider
		handledEvent = event
		return nil
	})

	receiver := webhook.NewReceiver(resolver, webhook.WithEventHandler(handler))

	payload := samplePayload("queued", 1001)
	sig := computeSignature([]byte(secret), payload)

	req := httptest.NewRequest(http.MethodPost, "/hooks/github", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", "sha256="+sig)
	req.Header.Set("X-GitHub-Event", "workflow_job")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode response JSON: %v", err)
	}
	if resp["status"] != "accepted" {
		t.Errorf("expected status accepted, got %v", resp["status"])
	}
	if resp["action"] != "queued" {
		t.Errorf("expected action queued, got %v", resp["action"])
	}

	if handledProvider != "github" {
		t.Errorf("expected provider github, got %s", handledProvider)
	}
	if handledEvent == nil {
		t.Fatalf("expected handledEvent to be populated")
	}
	if handledEvent.WorkflowJob.ID != 1001 {
		t.Errorf("expected job ID 1001, got %d", handledEvent.WorkflowJob.ID)
	}
	if handledEvent.Repository.FullName != "owner/my-repo" {
		t.Errorf("expected repo owner/my-repo, got %s", handledEvent.Repository.FullName)
	}
}

func TestWebhook_GitHub_TamperedSignatureRejected(t *testing.T) {
	secret := "super-secret-github-key"
	resolver := webhook.StaticSecretResolver(map[string]string{
		"github": secret,
	})

	handled := false
	handler := webhook.EventHandlerFunc(func(ctx context.Context, provider string, event *webhook.WorkflowJobEvent) error {
		handled = true
		return nil
	})

	receiver := webhook.NewReceiver(resolver, webhook.WithEventHandler(handler))

	payload := samplePayload("queued", 1002)
	// Compute valid signature for a different body
	tamperedSig := computeSignature([]byte(secret), []byte("tampered-data"))

	req := httptest.NewRequest(http.MethodPost, "/hooks/github", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", "sha256="+tamperedSig)
	req.Header.Set("X-GitHub-Event", "workflow_job")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for tampered signature, got %d", rec.Code)
	}
	if handled {
		t.Fatalf("event handler must not be called when signature is tampered")
	}
}

func TestWebhook_GitHub_MissingSignatureRejected(t *testing.T) {
	secret := "super-secret-github-key"
	resolver := webhook.StaticSecretResolver(map[string]string{
		"github": secret,
	})

	receiver := webhook.NewReceiver(resolver)

	payload := samplePayload("queued", 1003)
	req := httptest.NewRequest(http.MethodPost, "/hooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "workflow_job")

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for missing signature, got %d", rec.Code)
	}
}

func TestWebhook_Gitea_ValidSignatureAccepted(t *testing.T) {
	secret := "super-secret-gitea-key"
	resolver := webhook.StaticSecretResolver(map[string]string{
		"gitea": secret,
	})

	var handledEvent *webhook.WorkflowJobEvent
	handler := webhook.EventHandlerFunc(func(ctx context.Context, provider string, event *webhook.WorkflowJobEvent) error {
		handledEvent = event
		return nil
	})

	receiver := webhook.NewReceiver(resolver, webhook.WithEventHandler(handler))

	payload := samplePayload("in_progress", 2002)
	sig := computeSignature([]byte(secret), payload)

	req := httptest.NewRequest(http.MethodPost, "/hooks/gitea", bytes.NewReader(payload))
	req.Header.Set("X-Gitea-Signature", sig) // Gitea header format
	req.Header.Set("X-Gitea-Event", "workflow_job")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "gitea", req, rec)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for Gitea webhook, got %d: %s", rec.Code, rec.Body.String())
	}
	if handledEvent == nil || handledEvent.WorkflowJob.ID != 2002 {
		t.Fatalf("expected handled event for Gitea job 2002")
	}
}

func TestWebhook_Gitea_TamperedSignatureRejected(t *testing.T) {
	secret := "super-secret-gitea-key"
	resolver := webhook.StaticSecretResolver(map[string]string{
		"gitea": secret,
	})

	receiver := webhook.NewReceiver(resolver)

	payload := samplePayload("completed", 2003)
	req := httptest.NewRequest(http.MethodPost, "/hooks/gitea", bytes.NewReader(payload))
	req.Header.Set("X-Gitea-Signature", "deadbeef0000111122223333444455556666777788889999aaaabbbbccccdddd")
	req.Header.Set("X-Gitea-Event", "workflow_job")

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "gitea", req, rec)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for tampered Gitea signature, got %d", rec.Code)
	}
}

func TestWebhook_PingAcknowledged(t *testing.T) {
	secret := "ping-secret"
	resolver := webhook.StaticSecretResolver(map[string]string{
		"github": secret,
	})

	receiver := webhook.NewReceiver(resolver)

	payload := []byte(`{"zen": "Favor focus over features."}`)
	sig := computeSignature([]byte(secret), payload)

	req := httptest.NewRequest(http.MethodPost, "/hooks/github", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", "sha256="+sig)
	req.Header.Set("X-GitHub-Event", "ping")

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for ping, got %d", rec.Code)
	}

	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["message"] != "pong" {
		t.Errorf("expected pong response, got %v", resp["message"])
	}
}

func TestWebhook_UnknownProviderRejected(t *testing.T) {
	resolver := webhook.StaticSecretResolver(map[string]string{})
	receiver := webhook.NewReceiver(resolver)

	req := httptest.NewRequest(http.MethodPost, "/hooks/bitbucket", bytes.NewReader([]byte(`{}`)))
	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "bitbucket", req, rec)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown provider, got %d", rec.Code)
	}
}

func TestWebhook_UnconfiguredProviderAnswers404(t *testing.T) {
	resolver := webhook.StaticSecretResolver(map[string]string{})
	receiver := webhook.NewReceiver(resolver)

	payload := samplePayload("queued", 3001)
	req := httptest.NewRequest(http.MethodPost, "/hooks/github", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", "sha256=12345")

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when secret is not configured, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("404 body must not reveal configuration, got %q", rec.Body.String())
	}
}

func TestWebhook_MalformedPayload(t *testing.T) {
	secret := "secret-123"
	resolver := webhook.StaticSecretResolver(map[string]string{
		"github": secret,
	})
	receiver := webhook.NewReceiver(resolver)

	malformed := []byte(`{invalid-json}`)
	sig := computeSignature([]byte(secret), malformed)

	req := httptest.NewRequest(http.MethodPost, "/hooks/github", bytes.NewReader(malformed))
	req.Header.Set("X-Hub-Signature-256", "sha256="+sig)
	req.Header.Set("X-GitHub-Event", "workflow_job")

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for malformed payload, got %d", rec.Code)
	}
}

func TestWebhook_MissingAction(t *testing.T) {
	secret := "secret-123"
	resolver := webhook.StaticSecretResolver(map[string]string{
		"github": secret,
	})
	receiver := webhook.NewReceiver(resolver)

	noAction := []byte(`{"workflow_job": {"id": 123}}`)
	sig := computeSignature([]byte(secret), noAction)

	req := httptest.NewRequest(http.MethodPost, "/hooks/github", bytes.NewReader(noAction))
	req.Header.Set("X-Hub-Signature-256", "sha256="+sig)
	req.Header.Set("X-GitHub-Event", "workflow_job")

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for missing action, got %d", rec.Code)
	}
}

// signedRequest builds a GitHub delivery whose signature matches body.
func signedRequest(secret string, body io.Reader, sigPayload []byte) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/hooks/github", body)
	req.Header.Set("X-Hub-Signature-256", "sha256="+computeSignature([]byte(secret), sigPayload))
	req.Header.Set("X-GitHub-Event", "workflow_job")
	return req
}

// trackingReader counts how many bytes the receiver pulled from the body.
type trackingReader struct {
	r    io.Reader
	read int64
}

func (t *trackingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	t.read += int64(n)
	return n, err
}

// TestWebhook_OversizeDeclaredBodyRejectedBeforeReading: a Content-Length
// over the cap answers 413 without reading the body at all.
func TestWebhook_OversizeDeclaredBodyRejectedBeforeReading(t *testing.T) {
	const secret = "s3cret"
	receiver := webhook.NewReceiver(webhook.StaticSecretResolver(map[string]string{"github": secret}))

	payload := bytes.Repeat([]byte("a"), int(webhook.MaxBodyBytes)+1)
	body := &trackingReader{r: bytes.NewReader(payload)}
	req := signedRequest(secret, body, payload)
	req.ContentLength = int64(len(payload))

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for declared oversize body, got %d", rec.Code)
	}
	if body.read != 0 {
		t.Fatalf("receiver read %d bytes of a declared oversize body, want 0", body.read)
	}
}

// TestWebhook_OversizeUndeclaredBodyRejected: without a Content-Length
// (chunked), the read stops at the cap and answers 413 instead of
// verifying a truncated body.
func TestWebhook_OversizeUndeclaredBodyRejected(t *testing.T) {
	const secret = "s3cret"
	handled := false
	receiver := webhook.NewReceiver(
		webhook.StaticSecretResolver(map[string]string{"github": secret}),
		webhook.WithEventHandler(webhook.EventHandlerFunc(func(context.Context, string, *webhook.WorkflowJobEvent) error {
			handled = true
			return nil
		})),
	)

	payload := bytes.Repeat([]byte("a"), int(webhook.MaxBodyBytes)*4)
	body := &trackingReader{r: bytes.NewReader(payload)}
	// Signed over the first MaxBodyBytes: a truncating reader would verify.
	req := signedRequest(secret, body, payload[:webhook.MaxBodyBytes])
	req.ContentLength = -1

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for undeclared oversize body, got %d", rec.Code)
	}
	if body.read > webhook.MaxBodyBytes+64*1024 {
		t.Fatalf("receiver read %d bytes, want it to stop near the %d cap", body.read, webhook.MaxBodyBytes)
	}
	if handled {
		t.Fatalf("event handler must not run for an oversize body")
	}
}

// TestWebhook_BodyAtCapAccepted: a body exactly at the cap is still read
// and verified (the cap is inclusive).
func TestWebhook_BodyAtCapAccepted(t *testing.T) {
	const secret = "s3cret"
	receiver := webhook.NewReceiver(webhook.StaticSecretResolver(map[string]string{"github": secret}))

	base := samplePayload("queued", 4242)
	// Pad with trailing JSON whitespace up to exactly MaxBodyBytes.
	payload := append(append([]byte{}, base...), bytes.Repeat([]byte(" "), int(webhook.MaxBodyBytes)-len(base))...)
	req := signedRequest(secret, bytes.NewReader(payload), payload)

	rec := httptest.NewRecorder()
	receiver.Handle(context.Background(), "github", req, rec)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for a body at the cap, got %d: %s", rec.Code, rec.Body.String())
	}
}

// captureHandler records slog records for assertions.
type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r)
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) count(level slog.Level) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == level {
			n++
		}
	}
	return n
}

func (h *captureHandler) lastAttrs(level slog.Level) map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]string{}
	for i := len(h.records) - 1; i >= 0; i-- {
		if h.records[i].Level != level {
			continue
		}
		h.records[i].Attrs(func(a slog.Attr) bool {
			out[a.Key] = a.Value.String()
			return true
		})
		break
	}
	return out
}

// TestWebhook_RejectionsAreRateLimited: a flood of unauthenticated
// requests produces DEBUG lines plus at most one WARN summary per
// interval, and nothing at ERROR; the summary still names the reason so a
// wrong provider-side secret stays visible.
func TestWebhook_RejectionsAreRateLimited(t *testing.T) {
	capture := &captureHandler{}
	receiver := webhook.NewReceiver(
		webhook.StaticSecretResolver(map[string]string{"github": "right"}),
		webhook.WithLogger(slog.New(capture)),
		webhook.WithRejectionSummaryInterval(time.Hour),
	)

	payload := samplePayload("queued", 1)
	send := func(provider string, sig string) int {
		req := httptest.NewRequest(http.MethodPost, "/hooks/"+provider, bytes.NewReader(payload))
		if sig != "" {
			req.Header.Set("X-Hub-Signature-256", sig)
		}
		rec := httptest.NewRecorder()
		receiver.Handle(context.Background(), provider, req, rec)
		return rec.Code
	}

	if got := send("github", "sha256="+computeSignature([]byte("wrong"), payload)); got != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d, want 401", got)
	}
	if capture.count(slog.LevelWarn) != 1 {
		t.Fatalf("first rejection must emit one WARN summary immediately, got %d", capture.count(slog.LevelWarn))
	}
	if got := capture.lastAttrs(slog.LevelWarn)["invalid_signature/github"]; got != "1" {
		t.Fatalf("summary invalid_signature/github = %q, want 1", got)
	}

	for range 200 {
		send("github", "sha256="+computeSignature([]byte("wrong"), payload))
		send("github", "")
		send("gitea", "sha256=00")
		send("wp-login.php", "")
	}
	if got := capture.count(slog.LevelWarn); got != 1 {
		t.Fatalf("WARN lines after a flood = %d, want 1 (rate-limited)", got)
	}
	if got := capture.count(slog.LevelError); got != 0 {
		t.Fatalf("ERROR lines for unauthenticated traffic = %d, want 0", got)
	}
	if got := capture.count(slog.LevelDebug); got != 801 {
		t.Fatalf("DEBUG lines = %d, want one per rejection (801)", got)
	}
}

// TestWebhook_RejectionSummaryAfterInterval: once the interval elapses the
// next rejection emits a summary carrying everything counted since the
// previous one, keyed only by fixed reasons and known provider names.
func TestWebhook_RejectionSummaryAfterInterval(t *testing.T) {
	capture := &captureHandler{}
	receiver := webhook.NewReceiver(
		webhook.StaticSecretResolver(map[string]string{"github": "right"}),
		webhook.WithLogger(slog.New(capture)),
		webhook.WithRejectionSummaryInterval(20*time.Millisecond),
	)
	send := func(provider string) {
		req := httptest.NewRequest(http.MethodPost, "/hooks/"+provider, bytes.NewReader([]byte(`{}`)))
		receiver.Handle(context.Background(), provider, req, httptest.NewRecorder())
	}

	send("github") // immediate summary
	send("github")
	send("../../etc/passwd")
	time.Sleep(40 * time.Millisecond)
	send("gitea")

	if got := capture.count(slog.LevelWarn); got != 2 {
		t.Fatalf("WARN summaries = %d, want 2", got)
	}
	attrs := capture.lastAttrs(slog.LevelWarn)
	want := map[string]string{
		"missing_signature/github":      "1",
		"unknown_provider/unknown":      "1",
		"provider_not_configured/gitea": "1",
	}
	for k, v := range want {
		if attrs[k] != v {
			t.Fatalf("summary %s = %q, want %q (attrs %v)", k, attrs[k], v, attrs)
		}
	}
	for k := range attrs {
		if strings.Contains(k, "passwd") {
			t.Fatalf("summary key %q carries attacker-controlled input", k)
		}
	}
}

// flushRecorder records whether the receiver flushed before dispatching.
type flushRecorder struct {
	*httptest.ResponseRecorder
	flushedBeforeDispatch bool
	dispatched            bool
}

func (f *flushRecorder) Flush() {
	if !f.dispatched {
		f.flushedBeforeDispatch = true
	}
	f.ResponseRecorder.Flush()
}

// TestWebhook_AckFlushedBeforeDispatch: the 202 reaches the client before
// the event handler runs, so slow provisioning never runs into the
// listener's WriteTimeout or the provider's delivery timeout.
func TestWebhook_AckFlushedBeforeDispatch(t *testing.T) {
	const secret = "s3cret"
	rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	receiver := webhook.NewReceiver(
		webhook.StaticSecretResolver(map[string]string{"github": secret}),
		webhook.WithEventHandler(webhook.EventHandlerFunc(func(context.Context, string, *webhook.WorkflowJobEvent) error {
			rec.dispatched = true
			return nil
		})),
	)
	payload := samplePayload("queued", 7)
	receiver.Handle(context.Background(), "github", signedRequest(secret, bytes.NewReader(payload), payload), rec)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", rec.Code)
	}
	if !rec.dispatched || !rec.flushedBeforeDispatch {
		t.Fatalf("dispatched=%v flushedBeforeDispatch=%v, want both true", rec.dispatched, rec.flushedBeforeDispatch)
	}
}
