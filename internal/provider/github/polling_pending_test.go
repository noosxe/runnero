package github_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/noosxe/runnero/internal/provider"
	"github.com/noosxe/runnero/internal/provider/github"
)

// GitHub can park a workflow run in status "pending" (also "waiting" and
// "requested") while its jobs are already queued — observed live for a
// reusable-workflow job that sat queued for hours. The runs listing filters by
// exact status, so a poll limited to queued + in_progress never sees such a
// run and the demand signal for its job stays zero.
func TestGitHubPollQueuedJobsCountsJobsInPendingRuns(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		runs := []map[string]any{}
		if r.URL.Query().Get("status") == "pending" {
			runs = append(runs, map[string]any{"id": 501})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "workflow_runs": runs})
	})
	mux.HandleFunc("GET /repos/o/r/actions/runs/501/jobs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 1,
			"jobs":        []pollJob{{ID: 1, Status: "queued", Labels: []string{"self-hosted", "linux"}}},
		})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	client, err := github.NewPATProvider("pat-token", github.WithBaseURL(server.URL))
	if err != nil {
		t.Fatalf("NewPATProvider failed: %v", err)
	}
	queued, err := client.PollQueuedJobs(ctxTest(), provider.PollTarget{
		URL:    server.URL + "/o/r",
		Scope:  provider.ScopeRepo,
		Labels: `["self-hosted","linux"]`,
	})
	if err != nil {
		t.Fatalf("PollQueuedJobs failed: %v", err)
	}
	if queued != 1 {
		t.Fatalf("queued job in a pending run must count as demand, got %d", queued)
	}
}
