package docker_test

import (
	"context"
	"errors"
	"testing"

	"github.com/moby/moby/client"

	"github.com/noosxe/runnero/internal/orchestrator/docker"
)

func TestRunnerHasJob(t *testing.T) {
	titles := []string{"UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD"}
	row := func(command string) []string {
		return []string{"runner", "7", "1", "0", "10:00", "?", "00:00:00", command}
	}
	entrypoint := row("/bin/bash /entrypoint.sh")
	listener := row("/home/runner/actions-runner/bin/Runner.Listener run --startuptype service")
	worker := row("/home/runner/actions-runner/bin/Runner.Worker spawnclient 118 121")

	cases := map[string]struct {
		top     client.ContainerTopResult
		err     error
		want    bool
		wantErr bool
	}{
		"waiting for a job": {top: client.ContainerTopResult{Titles: titles, Processes: [][]string{entrypoint, listener}}},
		"running a job":     {top: client.ContainerTopResult{Titles: titles, Processes: [][]string{entrypoint, listener, worker}}, want: true},
		"other column titles": {
			top:  client.ContainerTopResult{Titles: []string{"PID", "COMMAND"}, Processes: [][]string{{"9", "./bin/Runner.Worker spawnclient"}}},
			want: true,
		},
		"a name in an argument is no job": {
			top: client.ContainerTopResult{Titles: titles, Processes: [][]string{listener, row("pgrep -x Runner.Worker")}},
		},
		// Nothing below shows an idle runner.
		"agent not started":  {top: client.ContainerTopResult{Titles: titles, Processes: [][]string{entrypoint}}, wantErr: true},
		"another agent":      {top: client.ContainerTopResult{Titles: titles, Processes: [][]string{row("act_runner daemon")}}, wantErr: true},
		"no processes":       {top: client.ContainerTopResult{Titles: titles}, wantErr: true},
		"no columns":         {wantErr: true},
		"the engine refuses": {err: errors.New("container is not running"), wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			api := &mockDockerAPI{
				containerTopFn: func(_ context.Context, id string, _ client.ContainerTopOptions) (client.ContainerTopResult, error) {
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
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("RunnerHasJob = (%v, %v), want %v, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
