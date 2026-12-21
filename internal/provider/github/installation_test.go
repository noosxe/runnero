package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/provider"
	"github.com/noosxe/runnero/internal/provider/github"
)

func TestInstallationLookupErrors(t *testing.T) {
	const (
		repoPath = "/repos/my-org/my-repo/installation"
		orgPath  = "/orgs/my-org/installation"
		userPath = "/users/my-org/installation"
	)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})

	cases := []struct {
		name     string
		statuses map[string]int // lookup path -> status; absent means 404
		body     string
		header   map[string]string
		cancel   bool
		wantErr  string // substring; empty means a token is returned
		notFound bool
		wantSeen []string
	}{
		{name: "all 404", notFound: true, wantErr: "my-org/my-repo", wantSeen: []string{repoPath, orgPath, userPath}},
		{name: "404 falls through to org", statuses: map[string]int{orgPath: 200}, wantSeen: []string{repoPath, orgPath}},
		{name: "404 falls through to user", statuses: map[string]int{userPath: 200}, wantSeen: []string{repoPath, orgPath, userPath}},
		{name: "5xx on repo", statuses: map[string]int{repoPath: 502, orgPath: 200}, body: "bad gateway", wantErr: "status 502): bad gateway", wantSeen: []string{repoPath}},
		{name: "5xx on org", statuses: map[string]int{orgPath: 500, userPath: 200}, wantErr: "status 500", wantSeen: []string{repoPath, orgPath}},
		{name: "5xx on user", statuses: map[string]int{userPath: 503}, wantErr: "status 503", wantSeen: []string{repoPath, orgPath, userPath}},
		{name: "primary rate limit", statuses: map[string]int{repoPath: 403}, header: map[string]string{"X-RateLimit-Remaining": "0"}, body: "API rate limit exceeded", wantErr: "rate limit exceeded", wantSeen: []string{repoPath}},
		{name: "secondary rate limit", statuses: map[string]int{repoPath: 429}, body: "secondary rate limit", wantErr: "status 429", wantSeen: []string{repoPath}},
		{name: "context canceled", cancel: true, wantErr: "context canceled"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seen []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/access_tokens") {
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
					return
				}
				seen = append(seen, r.URL.Path)
				status, ok := tc.statuses[r.URL.Path]
				if !ok {
					status = http.StatusNotFound
				}
				for k, v := range tc.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(status)
				if status == http.StatusOK {
					_, _ = w.Write([]byte(`{"id":7777}`))
					return
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			// The production rate-limit transport, without its backoff sleeps.
			transport := provider.NewRateLimitTransport("github", http.DefaultTransport)
			transport.Tracker = provider.NewRateLimitTracker(nil)
			transport.SleepFn = func(context.Context, time.Duration) error { return nil }
			client, err := github.NewAppProvider(12345, string(keyPEM), github.WithBaseURL(server.URL),
				github.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatalf("NewAppProvider: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}

			token, err := client.GetRenovateToken(ctx, "https://github.com/my-org/my-repo")

			if tc.wantErr == "" {
				if err != nil || token != "ghs_test" {
					t.Fatalf("token = %q, err = %v", token, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
			}
			if got := errors.Is(err, github.ErrInstallationNotFound); got != tc.notFound {
				t.Errorf("errors.Is(ErrInstallationNotFound) = %v, want %v (err: %v)", got, tc.notFound, err)
			}
			if tc.cancel && !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want errors.Is(context.Canceled)", err)
			}
			// The transport retries a rate-limited request; compare the order of
			// endpoints tried.
			if seen = slices.Compact(seen); !slices.Equal(seen, tc.wantSeen) {
				t.Errorf("lookups = %v, want %v", seen, tc.wantSeen)
			}
		})
	}
}

// Only failures no retry can fix wrap provider.ErrDeregistrationImpossible.
func TestDeregisterRunnerPermanentErrors(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	const target = "https://github.com/my-org/my-repo"

	cases := []struct {
		name      string
		target    string
		install   int // status of every installation lookup
		list      int
		remove    int
		cancel    bool
		permanent bool
	}{
		{name: "invalid target URL", target: "https://github.com/", permanent: true},
		{name: "repo scope without a repository", target: "https://github.com/my-org", install: 200, permanent: true},
		{name: "app not installed", install: 404, permanent: true},
		{name: "installation lookup 500", install: 500},
		{name: "listing 404", install: 200, list: 404, permanent: true},
		{name: "listing 401", install: 200, list: 401},
		{name: "listing 403", install: 200, list: 403},
		{name: "listing 500", install: 200, list: 500},
		{name: "delete 403", install: 200, list: 200, remove: 403},
		{name: "delete 500", install: 200, list: 200, remove: 500},
		{name: "context canceled", cancel: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/installation"):
					w.WriteHeader(tc.install)
					_, _ = w.Write([]byte(`{"id":7777}`))
				case strings.HasSuffix(r.URL.Path, "/access_tokens"):
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
				case r.Method == http.MethodDelete:
					w.WriteHeader(tc.remove)
				default:
					w.WriteHeader(tc.list)
					_, _ = w.Write([]byte(`{"runners":[{"id":1,"name":"runnero-a"}]}`))
				}
			}))
			defer server.Close()

			client, err := github.NewAppProvider(12345, string(keyPEM), github.WithBaseURL(server.URL),
				github.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatalf("NewAppProvider: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			url := tc.target
			if url == "" {
				url = target
			}

			err = client.DeregisterRunner(ctx, provider.ScopeRepo, url, "runnero-a")
			if err == nil {
				t.Fatal("want an error")
			}
			if got := errors.Is(err, provider.ErrDeregistrationImpossible); got != tc.permanent {
				t.Errorf("permanent = %v, want %v (err: %v)", got, tc.permanent, err)
			}
		})
	}
}
