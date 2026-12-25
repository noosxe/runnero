package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestPullErrorMessage(t *testing.T) {
	const (
		disk    = "the Docker host has no disk space left"
		refused = "the registry refused the request: authentication failed or rate limit reached"
		missing = "the image was not found, or the registry gives no access to it"
		network = "network error or timeout while reaching the registry or the Docker daemon"
		local   = "the Docker host refused the operation: permission denied"
		unknown = "the pull failed; see the supervisor log for the reason"
	)
	image := "example.com/denied/runner:v1"
	tests := []struct{ err, want string }{
		{"failed to register layer: write /var/lib/docker/tmp/x: no space left on device", disk},
		{"toomanyrequests: You have reached your pull rate limit", refused},
		{`unauthorized: authentication required`, refused},
		{"manifest for " + image + " not found: manifest unknown", missing},
		{"pull access denied for runner, repository does not exist or may require 'docker login'", missing},
		{`Get "https://example.com/v2/?sig=s3cr3t": dial tcp 192.0.2.1:443: i/o timeout`, network},
		{"proxyconnect tcp: http://user:hunter2@proxy.example.com:3128: refused", network},
		{"Cannot connect to the Docker daemon at unix:///run/custom/docker.sock", network},
		{`Get "https://cdn.example.com/blob?X-Amz-Signature=abc": received unexpected HTTP status: 500`, unknown},
		{"pulling image " + image + ": open /var/lib/docker/tmp/x: input/output error", unknown},
		{"permission denied while trying to connect to the Docker daemon socket", local},
		{"failed to register layer: open /var/lib/docker/tmp/x: permission denied", local},
		{`Head "https://ghcr.io/v2/example/runner/manifests/v1": denied`, missing},
		{"error from registry: denied\ndenied", missing},
		{"denied: requested access to the resource is denied", missing},
		{"the request was denied by a plugin", unknown},
	}
	for _, tt := range tests {
		if got := pullErrorMessage(image, errors.New(tt.err)); got != tt.want {
			t.Errorf("%q: got %q, want %q", tt.err, got, tt.want)
		}
	}
	wrapped := fmt.Errorf("pulling: %w", context.DeadlineExceeded)
	if got, want := pullErrorMessage(image, wrapped), "the pull did not finish within 15 minutes"; got != want {
		t.Errorf("deadline: got %q", got)
	}
}
