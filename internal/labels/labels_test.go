package labels_test

import (
	"slices"
	"testing"

	"github.com/noosxe/runnero/internal/labels"
)

func TestParse(t *testing.T) {
	both := []string{"self-hosted", "linux"}
	for stored, want := range map[string][]string{
		"self-hosted,linux":       both,
		" self-hosted , linux ,":  both,
		`["self-hosted","linux"]`: both,
		// What an import up to v1.0.0-rc.2 made of a pool from the web UI.
		`["self-hosted,linux"]`: both,
		"":                      nil,
		"[]":                    nil,
		" , ":                   nil,
	} {
		if got := labels.Parse(stored); !slices.Equal(got, want) {
			t.Errorf("Parse(%q) = %q, want %q", stored, got, want)
		}
	}
	if got := labels.Join(both); got != "self-hosted,linux" {
		t.Errorf("Join = %q", got)
	}
}
