// Package labels reads and writes the labels of a runner pool as the database
// stores them.
package labels

import (
	"encoding/json"
	"strings"
)

// Parse returns the labels of a stored pool, which holds them either separated
// by commas, as the web UI writes them, or as a JSON array.
func Parse(stored string) []string {
	var list []string
	if json.Unmarshal([]byte(stored), &list) != nil {
		list = []string{stored}
	}
	return Split(list...)
}

// Split returns the labels the entries hold. No label contains a comma, as a
// runner is registered with its labels separated by them.
func Split(entries ...string) []string {
	var out []string
	for _, entry := range entries {
		for label := range strings.SplitSeq(entry, ",") {
			if label = strings.TrimSpace(label); label != "" {
				out = append(out, label)
			}
		}
	}
	return out
}

// Join returns the stored form of the labels, which the web UI and job matching
// both read.
func Join(list []string) string {
	return strings.Join(list, ",")
}
