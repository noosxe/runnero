package docker_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/orchestrator/docker"
)

func TestRunnerHasJob(t *testing.T) {
	// The engine's answer to "ps -eo pid,comm".
	titles := []string{"PID", "COMMAND"}
	row := func(name string) []string { return []string{"7", name} }
	entrypoint := row("entrypoint.sh")
	listener := row("Runner.Listener")
	worker := row("Runner.Worker")

	cases := map[string]struct {
		top  client.ContainerTopResult
		err  error
		want bool
		// wantNoAgent: the processes were read and no agent is among them.
		wantNoAgent bool
		wantErr     bool
	}{
		"waiting for a job": {top: client.ContainerTopResult{Titles: titles, Processes: [][]string{entrypoint, listener}}},
		"running a job":     {top: client.ContainerTopResult{Titles: titles, Processes: [][]string{entrypoint, listener, worker}}, want: true},
		"a job that has exited": {
			top: client.ContainerTopResult{Titles: titles, Processes: [][]string{listener, row("Runner.Worker <defunct>")}},
		},
		// Nothing below shows an idle runner.
		"agent not started": {top: client.ContainerTopResult{Titles: titles, Processes: [][]string{entrypoint}}, wantNoAgent: true, wantErr: true},
		"another agent":     {top: client.ContainerTopResult{Titles: titles, Processes: [][]string{row("act_runner")}}, wantNoAgent: true, wantErr: true},
		// A running container has a process, so this list is broken.
		"no processes":       {top: client.ContainerTopResult{Titles: titles}, wantErr: true},
		"no name column":     {top: client.ContainerTopResult{Titles: []string{"PID", "%CPU"}, Processes: [][]string{{"7", "0.0"}}}, wantErr: true},
		"no columns":         {wantErr: true},
		"the engine refuses": {err: errors.New("container is not running"), wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			api := &mockDockerAPI{
				containerTopFn: func(_ context.Context, id string, options client.ContainerTopOptions) (client.ContainerTopResult, error) {
					// Names only: command lines are unbounded and may hold
					// secrets.
					if want := []string{"-eo", "pid,comm"}; !slices.Equal(options.Arguments, want) {
						t.Errorf("ps arguments = %q, want %q", options.Arguments, want)
					}
					if id != "cnt" {
						t.Errorf("asked about container %q", id)
					}
					return tc.top, tc.err
				},
			}
			cli, err := docker.NewClient(context.Background(), docker.WithAPIClient(api))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			got, err := cli.RunnerHasJob(context.Background(), "cnt")
			if got != tc.want || (err != nil) != tc.wantErr || errors.Is(err, orchestrator.ErrNoRunnerAgent) != tc.wantNoAgent {
				t.Errorf("RunnerHasJob = (%v, %v), want %v, error %v, no agent %v", got, err, tc.want, tc.wantErr, tc.wantNoAgent)
			}
		})
	}
}

func TestAuditRunnersMarksTaskContainers(t *testing.T) {
	api := &mockDockerAPI{
		containerListFn: func(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
			item := func(id, taskType string) container.Summary {
				return container.Summary{ID: id, Labels: map[string]string{orchestrator.LabelTaskType: taskType}}
			}
			return client.ContainerListResult{Items: []container.Summary{
				item("runner", orchestrator.TaskTypeRunner), item("task", orchestrator.TaskTypeJob), {ID: "unlabelled"},
			}}, nil
		},
	}
	cli, err := docker.NewClient(context.Background(), docker.WithAPIClient(api))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	statuses, err := cli.AuditRunners(context.Background())
	if err != nil {
		t.Fatalf("AuditRunners: %v", err)
	}
	for _, s := range statuses {
		if want := s.ID == "task"; s.Task != want {
			t.Errorf("%s: Task = %v, want %v", s.ID, s.Task, want)
		}
	}
}
