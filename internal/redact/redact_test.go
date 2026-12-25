package redact

import (
	"strings"
	"testing"
)

func TestWithURLs(t *testing.T) {
	tests := []struct{ in, secret, keep string }{
		{`Get "https://cdn.example.com/blob?X-Amz-Signature=abc123&X-Amz-Credential=key": EOF`, "abc123", "https://cdn.example.com/blob?[REDACTED]"},
		{`Get "https://example.com/layer?sig=s3cr3t": EOF`, "s3cr3t", "https://example.com/layer"},
		{`Get https://example.com/token?token=abc.def: denied`, "abc.def", "denied"},
		{`proxyconnect tcp: http://user:hunter2@proxy.example.com:3128`, "hunter2", "proxy.example.com:3128"},
		{`Authorization: Basic dXNlcjpodW50ZXIy rejected`, "dXNlcjpodW50ZXIy", "rejected"},
		{`bearer abc.def.ghi rejected`, "abc.def.ghi", "rejected"},
	}
	for _, tt := range tests {
		got := WithURLs(tt.in)
		if strings.Contains(got, tt.secret) || !strings.Contains(got, tt.keep) {
			t.Errorf("WithURLs(%q) = %q", tt.in, got)
		}
	}
}
