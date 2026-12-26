package db

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/noosxe/runnero/internal/labels"
)

// Definition identifies what a runner of the pool is started with (docs/22
// §5.2). Each runner container carries the one it was started with, so that the
// supervisor can replace idle runners of an older one. Settings that only steer
// the control loop are not part of it, and labels and targets count as sets.
func (p RunnerPool) Definition(targets []string) string {
	// A marshalling error cannot happen: every value is a string, a number or a
	// boolean.
	encoded, _ := json.Marshal([]any{
		p.Provider, p.Scope, p.AuthProfileID, sortedSet(labels.Parse(p.Labels)),
		p.RunnerImage, p.AllowDocker, p.CpuLimit.String, p.MemoryLimit.String, p.MemorySwapLimit.String,
		p.PidsLimit.Valid, p.PidsLimit.Int64, sortedSet(targets),
	})
	sum := sha256.Sum256(encoded)
	// The prefix changes if what is hashed does: a runner marked by another
	// version is not judged.
	return definitionVersion + hex.EncodeToString(sum[:16])
}

const definitionVersion = "1:"

// DefinitionOutdated reports whether a runner marked with started was started
// with another definition than current. A runner without a mark, or with one
// this version cannot compare, is not outdated.
func DefinitionOutdated(started, current string) bool {
	return strings.HasPrefix(started, definitionVersion) && started != current
}

func sortedSet(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
