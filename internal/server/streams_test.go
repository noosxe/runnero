package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/keys"
	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
)

// followStreamer is a running container's log: one line, then nothing until
// it is closed.
type followStreamer struct{}

func (followStreamer) StreamLogs(context.Context, string) (io.ReadCloser, error) {
	r, w := io.Pipe()
	go func() { _, _ = w.Write([]byte("a line of output\n")) }()
	return r, nil
}

type fixedBootFile string

func (f fixedBootFile) CurrentBootFile() string { return string(f) }

// liveStream is one open server stream, read to its first message.
type liveStream struct {
	receive func() bool
	err     func() error
}

// streamOpeners opens each server stream the API has.
func streamOpeners(poolID int64, bootFile string) map[string]func(context.Context, *http.Client, string) (liveStream, error) {
	return map[string]func(context.Context, *http.Client, string) (liveStream, error){
		supervisorv1connect.PoolServiceWatchPoolsProcedure: func(ctx context.Context, c *http.Client, url string) (liveStream, error) {
			return live(supervisorv1connect.NewPoolServiceClient(c, url).WatchPools(ctx, authed(&supervisorv1.WatchPoolsRequest{})))
		},
		supervisorv1connect.PoolServiceWatchRunnersProcedure: func(ctx context.Context, c *http.Client, url string) (liveStream, error) {
			return live(supervisorv1connect.NewPoolServiceClient(c, url).WatchRunners(ctx, authed(&supervisorv1.WatchRunnersRequest{PoolId: poolID})))
		},
		supervisorv1connect.AnalyticsServiceWatchDashboardProcedure: func(ctx context.Context, c *http.Client, url string) (liveStream, error) {
			return live(supervisorv1connect.NewAnalyticsServiceClient(c, url).WatchDashboard(ctx, authed(&supervisorv1.WatchDashboardRequest{})))
		},
		supervisorv1connect.LogServiceStreamRunnerLogsProcedure: func(ctx context.Context, c *http.Client, url string) (liveStream, error) {
			return live(supervisorv1connect.NewLogServiceClient(c, url).StreamRunnerLogs(ctx, authed(&supervisorv1.StreamRunnerLogsRequest{RunnerId: "runner-1"})))
		},
		supervisorv1connect.LogServiceStreamSupervisorLogProcedure: func(ctx context.Context, c *http.Client, url string) (liveStream, error) {
			return live(supervisorv1connect.NewLogServiceClient(c, url).StreamSupervisorLog(ctx, authed(&supervisorv1.StreamSupervisorLogRequest{File: bootFile, Follow: true})))
		},
	}
}

func live[T any](s *connect.ServerStreamForClient[T], err error) (liveStream, error) {
	if err != nil {
		return liveStream{}, err
	}
	return liveStream{receive: s.Receive, err: s.Err}, nil
}

// newStreamServer serves every streaming handler for real, bound to a port.
func newStreamServer(t *testing.T) (srv *Server, poolID int64, bootFile, url string) {
	t.Helper()
	derived, err := keys.Derive("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(db.Options{Path: ":memory:", EncryptionKey: derived.DBEncryptionKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	user, err := database.CreateAdminUser(t.Context(), db.CreateAdminUserParams{Username: "admin", PasswordHash: "unused", Role: RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := database.CreateSession(t.Context(), db.CreateSessionParams{
		UserID: user.ID, TokenHash: HashToken(rpcTestToken), LastSeenAt: now,
		ExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(48 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	profile, err := database.CreateAuthProfile(t.Context(), db.CreateAuthProfileParams{Name: "p", AuthMethod: "pat"})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := database.CreateRunnerPool(t.Context(), db.CreateRunnerPoolParams{
		Name: "pool-a", Provider: "github", AuthProfileID: profile.ID, Scope: "repo",
		MaxConcurrency: 1, RunnerImage: "runner:latest",
	})
	if err != nil {
		t.Fatal(err)
	}

	dataDir := t.TempDir()
	bootFile = "boot-1737000000-9f2c11ab.ndjson"
	if err := os.MkdirAll(supervisorLogsDir(dataDir), 0o700); err != nil {
		t.Fatal(err)
	}
	record := `{"time":"2026-01-01T00:00:00Z","level":"INFO","msg":"started"}` + "\n"
	if err := os.WriteFile(filepath.Join(supervisorLogsDir(dataDir), bootFile), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	srv = New(Options{
		Port: port, AuthDB: database, PoolDB: database, AnalyticsDB: database,
		DataDir: dataDir, BootLog: fixedBootFile(bootFile), LogStreamer: followStreamer{},
		Session: SessionConfig{IdleTimeout: time.Hour, AbsoluteTimeout: 48 * time.Hour},
	})
	served := make(chan error, 1)
	go func() { served <- srv.Start() }()
	t.Cleanup(func() {
		_ = srv.http.Close()
		if err := <-served; err != nil {
			t.Errorf("Start: %v", err)
		}
	})
	url = "http://" + l.Addr().String()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		conn, err := net.Dial("tcp", l.Addr().String())
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
	}
	return srv, pool.ID, bootFile, url
}

// Shutdown ends every open stream cleanly and does not wait out its deadline,
// on the direct listener and on the one Tailscale serves (docs/03 §7).
func TestShutdownEndsStreams(t *testing.T) {
	for procedure := range streamOpeners(0, "") {
		for _, listener := range []string{listenerDirect, listenerTSNet} {
			t.Run(procedure+"/"+listener, func(t *testing.T) {
				srv, poolID, bootFile, url := newStreamServer(t)
				if listener == listenerTSNet {
					ts := httptest.NewServer(srv.TailnetHandler())
					t.Cleanup(ts.Close)
					url = ts.URL
				}
				client := &http.Client{}
				open := streamOpeners(poolID, bootFile)[procedure]
				stream, err := open(t.Context(), client, url)
				if err != nil || !stream.receive() {
					t.Fatalf("no first message: %v", err)
				}

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				start := time.Now()
				if err := srv.Shutdown(ctx); err != nil {
					t.Fatalf("Shutdown: %v", err)
				}
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					for stream.receive() {
					}
				}()
				select {
				case <-ended:
				case <-time.After(2 * time.Second):
					t.Fatal("stream still open")
				}
				if err := stream.err(); err != nil {
					t.Errorf("stream error = %v, want a clean end", err)
				}
				if got := time.Since(start); got > 2*time.Second {
					t.Errorf("shutdown took %v", got)
				}

				// One opened after that ends at once too: the Tailscale
				// listener is still up while the direct one drains.
				if listener == listenerTSNet {
					late, err := open(t.Context(), client, url)
					if err != nil {
						t.Fatalf("late stream: %v", err)
					}
					for late.receive() {
					}
					if err := late.err(); err != nil {
						t.Errorf("late stream error = %v, want a clean end", err)
					}
				}
			})
		}
	}
}

// Every server stream in the API is in the table above.
func TestShutdownStreamsCovered(t *testing.T) {
	var want []string
	services := supervisorv1.File_api_proto.Services()
	for i := range services.Len() {
		methods := services.Get(i).Methods()
		for j := range methods.Len() {
			if m := methods.Get(j); m.IsStreamingServer() || m.IsStreamingClient() {
				want = append(want, "/"+string(m.Parent().(protoreflect.ServiceDescriptor).FullName())+"/"+string(m.Name()))
			}
		}
	}
	var got []string
	for procedure := range streamOpeners(0, "") {
		got = append(got, procedure)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("tested streams = %v, want %v", got, want)
	}
}

// A connection that has sent no request (a browser's preconnect, a port probe)
// has nothing to wait for.
func TestShutdownClosesUnusedConnections(t *testing.T) {
	srv, _, _, url := newStreamServer(t)
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// Connections are accepted in order: a later one's answer means this one
	// has been.
	resp, err := http.Get(url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := time.Now()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := time.Since(start); got > 2*time.Second {
		t.Errorf("shutdown took %v", got)
	}
}

// A connection that is not done when the deadline passes is closed, so no
// stream outlives Shutdown.
func TestShutdownClosesStragglers(t *testing.T) {
	srv, _, _, url := newStreamServer(t)
	release := make(chan struct{})
	defer close(release)
	path, handler := "/stuck/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		<-release
	})
	srv.MountConnectHandler(path, handler)
	resp, err := http.Get(url + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := srv.Shutdown(ctx); err == nil {
		t.Fatal("Shutdown reported no error for a cut-off connection")
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		_, _ = io.ReadAll(resp.Body)
	}()
	select {
	case <-read:
	case <-time.After(2 * time.Second):
		t.Fatal("connection still open after Shutdown")
	}
}
