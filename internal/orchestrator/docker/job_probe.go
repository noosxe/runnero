package docker

import (
	"context"
	"fmt"
	"slices"

	"github.com/moby/moby/client"

	"github.com/noosxe/runnero/internal/orchestrator"
)

// The processes of the GitHub runner agent: it listens for jobs in one and runs
// each job in a child of it (docs/18 §3.9).
const (
	agentListenerProcess = "Runner.Listener"
	agentWorkerProcess   = "Runner.Worker"
)

var _ orchestrator.JobProbe = (*Client)(nil)

// processNames makes the engine's "ps" report names only. Command lines, its
// default, have no size limit and may hold a job's secrets. The engine needs
// the PID column. The kernel cuts names to 15 characters, which the longest of
// the two agent names just fits.
var processNames = []string{"-eo", "pid,comm"}

// RunnerHasJob implements orchestrator.JobProbe from the container's process
// list. Seeing neither agent process is orchestrator.ErrNoRunnerAgent, not an
// idle runner: the agent may still be starting, or the image may run another
// agent.
func (c *Client) RunnerHasJob(ctx context.Context, containerID string) (bool, error) {
	c.mu.RLock()
	docker := c.docker
	c.mu.RUnlock()

	if docker == nil {
		return false, ErrNilClient
	}

	top, err := docker.ContainerTop(ctx, containerID, client.ContainerTopOptions{Arguments: processNames})
	if err != nil {
		return false, fmt.Errorf("listing the processes of container %s: %w", containerID, err)
	}

	name := slices.IndexFunc(top.Titles, func(title string) bool {
		return title == "COMMAND" || title == "CMD"
	})
	// A running container has a process. An answer without one, or without
	// names, shows nothing about the agent.
	if name < 0 || len(top.Processes) == 0 {
		return false, fmt.Errorf("container %s: unexpected process list with columns %q", containerID, top.Titles)
	}

	listening := false
	for _, process := range top.Processes {
		if name >= len(process) {
			continue
		}
		// An exited process is listed as "<name> <defunct>" and matches neither.
		switch process[name] {
		case agentWorkerProcess:
			return true, nil
		case agentListenerProcess:
			listening = true
		}
	}
	if !listening {
		return false, fmt.Errorf("container %s: %w", containerID, orchestrator.ErrNoRunnerAgent)
	}
	return false, nil
}
