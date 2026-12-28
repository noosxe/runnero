package docker

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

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

// RunnerHasJob implements orchestrator.JobProbe from the container's process
// list. Seeing neither agent process is an error, not an idle runner: the agent
// may still be starting, or the image may run another agent.
func (c *Client) RunnerHasJob(ctx context.Context, containerID string) (bool, error) {
	c.mu.RLock()
	docker := c.docker
	c.mu.RUnlock()

	if docker == nil {
		return false, ErrNilClient
	}

	top, err := docker.ContainerTop(ctx, containerID, client.ContainerTopOptions{})
	if err != nil {
		return false, fmt.Errorf("listing the processes of container %s: %w", containerID, err)
	}

	// The command line is the last column, unless the titles say otherwise.
	command := slices.IndexFunc(top.Titles, func(title string) bool {
		return title == "CMD" || title == "COMMAND"
	})
	if command < 0 {
		command = len(top.Titles) - 1
	}

	listening := false
	for _, process := range top.Processes {
		if command < 0 || command >= len(process) {
			continue
		}
		fields := strings.Fields(process[command])
		if len(fields) == 0 {
			continue
		}
		switch path.Base(fields[0]) {
		case agentWorkerProcess:
			return true, nil
		case agentListenerProcess:
			listening = true
		}
	}
	if !listening {
		return false, fmt.Errorf("container %s shows no runner agent", containerID)
	}
	return false, nil
}
