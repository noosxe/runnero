package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/noosxe/runnero/internal/orchestrator"
	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
	"github.com/noosxe/runnero/internal/testsupport/fakedocker"
)

// shutdownWithOpenStreams boots the daemon with one running runner, signs in,
// sets the drain timeout through the API the Settings page uses, opens watch
// streams, then signals shutdown.
type shutdownRun struct {
	signalled time.Time
	ended     chan error // one per stream, sent when the stream is over
	done      chan error // the daemon's return
}

const openStreams = 2

func shutdownWithOpenStreams(t *testing.T, fake *fakedocker.Fake, drainSeconds int) shutdownRun {
	t.Helper()
	fake.SetContainers([]fakedocker.Container{{
		Id:     shutdownTestContainer,
		Names:  []string{"/runnero-pool-a-abc123"},
		Image:  "ghcr.io/noosxe/runnero-runner:latest",
		State:  "running",
		Status: "Up 5 minutes",
		Labels: map[string]string{
			orchestrator.LabelManaged:  "true",
			orchestrator.LabelPoolName: "pool-a",
		},
		Created: time.Now().Add(-5 * time.Minute).Unix(),
	}})

	port := freePort(t)
	t.Setenv("SUPERVISOR_DATA_DIR", t.TempDir())
	t.Setenv("SUPERVISOR_PORT", strconv.Itoa(port))
	root := NewRootCommand()
	if err := bindFlagsToConfig(root, nil); err != nil {
		t.Fatalf("loading configuration: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	run := shutdownRun{ended: make(chan error, openStreams), done: make(chan error, 1)}
	go func() { run.done <- runDaemonContext(ctx) }()

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	if body := getHealth(t, base+"/readyz"); body.Status != "ready" {
		t.Fatalf("daemon not ready: %+v", body)
	}

	httpClient := &http.Client{}
	authClient := supervisorv1connect.NewAuthServiceClient(httpClient, base)
	const user, password = "admin", "AdminPassword123!"
	if _, err := authClient.SetupAdmin(t.Context(), connect.NewRequest(&supervisorv1.SetupAdminRequest{Username: user, Password: password})); err != nil {
		t.Fatalf("SetupAdmin: %v", err)
	}
	login, err := authClient.Login(t.Context(), connect.NewRequest(&supervisorv1.LoginRequest{Username: user, Password: password}))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	cookie, err := http.ParseSetCookie(login.Header().Get("Set-Cookie"))
	if err != nil {
		t.Fatalf("session cookie: %v", err)
	}
	session := cookie.Name + "=" + cookie.Value

	set := connect.NewRequest(&supervisorv1.SetAppSettingRequest{Key: "shutdown_timeout_seconds", Value: strconv.Itoa(drainSeconds)})
	set.Header().Set("Cookie", session)
	if _, err := supervisorv1connect.NewOnboardingServiceClient(httpClient, base).SetAppSetting(t.Context(), set); err != nil {
		t.Fatalf("SetAppSetting: %v", err)
	}

	pools := connect.NewRequest(&supervisorv1.WatchPoolsRequest{})
	pools.Header().Set("Cookie", session)
	poolStream, err := supervisorv1connect.NewPoolServiceClient(httpClient, base).WatchPools(t.Context(), pools)
	if err != nil || !poolStream.Receive() {
		t.Fatalf("WatchPools: %v %v", err, poolStream.Err())
	}
	dash := connect.NewRequest(&supervisorv1.WatchDashboardRequest{})
	dash.Header().Set("Cookie", session)
	dashStream, err := supervisorv1connect.NewAnalyticsServiceClient(httpClient, base).WatchDashboard(t.Context(), dash)
	if err != nil || !dashStream.Receive() {
		t.Fatalf("WatchDashboard: %v %v", err, dashStream.Err())
	}
	go func() {
		for poolStream.Receive() {
		}
		run.ended <- poolStream.Err()
	}()
	go func() {
		for dashStream.Receive() {
		}
		run.ended <- dashStream.Err()
	}()

	run.signalled = time.Now()
	cancel()
	return run
}

// wantStreamsEnded requires every open stream to end cleanly and promptly.
func (r shutdownRun) wantStreamsEnded(t *testing.T) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for range openStreams {
		select {
		case err := <-r.ended:
			if err != nil {
				t.Errorf("stream ended with %v, want a clean end", err)
			}
		case <-deadline:
			t.Fatal("a watch stream was still open 2s after the shutdown signal")
		}
	}
}

func (r shutdownRun) wantReturn(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatalf("daemon returned %v", err)
		}
	case <-time.After(within):
		t.Fatalf("daemon still running %v after the shutdown signal", within)
	}
}

// A busy runner gets the whole drain timeout while the web UI has live views
// open, and no longer (docs/03 §7).
func TestDaemonDrainShutdownWithOpenStreams(t *testing.T) {
	validKeyEnv(t)
	t.Setenv("SUPERVISOR_SHUTDOWN_MODE", "drain")
	fake := setFakeDocker(t)
	fake.SetProcesses("Runner.Listener", "Runner.Worker")

	const drain = 3 * time.Second
	run := shutdownWithOpenStreams(t, fake, int(drain/time.Second))
	run.wantStreamsEnded(t)

	for len(containerMutations(fake)) == 0 {
		if time.Since(run.signalled) > drain+5*time.Second {
			t.Fatalf("busy runner not stopped %v after the signal, drain timeout %v", time.Since(run.signalled), drain)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := time.Since(run.signalled); got < drain {
		t.Errorf("busy runner stopped after %v, before its %v drain timeout", got, drain)
	}
	run.wantReturn(t, 10*time.Second)
}

func TestDaemonDetachShutdownWithOpenStreams(t *testing.T) {
	validKeyEnv(t)
	fake := setFakeDocker(t)

	run := shutdownWithOpenStreams(t, fake, 300)
	run.wantStreamsEnded(t)
	run.wantReturn(t, 3*time.Second)

	if got := containerMutations(fake); len(got) != 0 {
		t.Fatalf("detach shutdown touched the runner container: %v", got)
	}
}
