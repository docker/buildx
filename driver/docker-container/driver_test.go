package docker

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/buildx/driver"
	"github.com/moby/moby/api/types/container"
	dockerclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestClientStartup(t *testing.T) {
	for _, tt := range []struct {
		name      string
		stalls    int32
		wantDials int32
	}{
		{
			name:      "slow handshake",
			wantDials: 1,
		},
		{
			name:      "stalled first handshake",
			stalls:    1,
			wantDials: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				api := &startupExecClient{stalls: tt.stalls}
				api.listener = execListener{
					conns: make(chan net.Conn),
					done:  make(chan struct{}),
				}
				// BuildKit accepts an Unimplemented response to Info as ready.
				srv := grpc.NewServer()
				defer srv.Stop()
				go srv.Serve(&api.listener)

				d := &Driver{InitConfig: driver.InitConfig{DockerAPI: api}}
				c, err := d.Client(t.Context())
				require.NoError(t, err)
				defer c.Close()
				// The initial timeout must not close a ready connection.
				time.Sleep(buildkitdReadyTimeout)
				require.NoError(t, c.Wait(t.Context()))
				require.Equal(t, tt.wantDials, api.attempts.Load())
			})
		})
	}
}

func TestClientStartupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &startupExecClient{stalls: 2}
		d := &Driver{InitConfig: driver.InitConfig{DockerAPI: api}}
		start := time.Now()
		_, err := d.Client(t.Context())
		require.ErrorContains(t, err, "waiting for BuildKit")
		require.Equal(t, buildkitdReadyTimeout, time.Since(start))
		require.Equal(t, int32(2), api.attempts.Load())
	})
}

func TestClientStartupCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &startupExecClient{stalls: 1}
		d := &Driver{InitConfig: driver.InitConfig{DockerAPI: api}}
		ctx, cancel := context.WithCancelCause(t.Context())
		time.AfterFunc(time.Second, func() {
			cancel(context.Canceled)
		})
		start := time.Now()
		_, err := d.Client(ctx)
		require.ErrorContains(t, err, "waiting for BuildKit")
		require.Equal(t, time.Second, time.Since(start))
		require.Equal(t, int32(1), api.attempts.Load())
	})
}

func TestDemuxCloseWithUnreadOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		stream := demuxConn(conn)
		_, err := (execStdout{peer}).Write([]byte("unread"))
		require.NoError(t, err)
		synctest.Wait()
		// The copy goroutine is blocked writing to the pipe.
		require.NoError(t, stream.Close())
	})
}

func TestClientWaitReady(t *testing.T) {
	now := time.Now()
	running := func(startedAt string) *container.State {
		return &container.State{Running: true, StartedAt: startedAt}
	}
	tests := []struct {
		name     string
		state    *container.State
		wantWait bool
		wantErr  error
	}{
		{name: "missing-state-fails-fast", wantErr: driver.ErrNotRunning{}},
		{name: "stopped-builder-fails-fast", state: &container.State{}, wantErr: driver.ErrNotRunning{}},
		{name: "established-builder-skips-wait", state: running(now.Add(-2 * buildkitdStartupWindow).Format(time.RFC3339Nano))},
		{name: "recent-start-builder-waits", state: running(now.Add(-time.Second).Format(time.RFC3339Nano)), wantWait: true},
		{name: "nearly-expired-startup-window-waits", state: running(now.Add(-buildkitdStartupWindow + time.Nanosecond).Format(time.RFC3339Nano)), wantWait: true},
		{name: "expired-startup-window-skips-wait", state: running(now.Add(-buildkitdStartupWindow).Format(time.RFC3339Nano))},
		{name: "invalid-start-time-skips-wait", state: running("invalid")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wait, err := clientWaitReady(tt.state, now)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantWait, wait)
		})
	}
}

type startupExecClient struct {
	dockerclient.APIClient
	attempts atomic.Int32
	stalls   int32
	listener execListener
}

func (*startupExecClient) ContainerInspect(context.Context, string, dockerclient.ContainerInspectOptions) (dockerclient.ContainerInspectResult, error) {
	return dockerclient.ContainerInspectResult{Container: container.InspectResponse{
		State: &container.State{Running: true, StartedAt: time.Now().Format(time.RFC3339Nano)},
	}}, nil
}

func (*startupExecClient) ExecCreate(context.Context, string, dockerclient.ExecCreateOptions) (dockerclient.ExecCreateResult, error) {
	return dockerclient.ExecCreateResult{ID: "exec"}, nil
}

func (c *startupExecClient) ExecAttach(ctx context.Context, _ string, _ dockerclient.ExecAttachOptions) (dockerclient.ExecAttachResult, error) {
	conn, peer := net.Pipe()
	if c.attempts.Add(1) <= c.stalls {
		// Accept the client preface without returning any data.
		go func() {
			defer peer.Close()
			_, _ = io.Copy(io.Discard, peer)
		}()
	} else {
		var err error
		select {
		case <-ctx.Done():
			err = context.Cause(ctx)
		case <-c.listener.done:
			err = net.ErrClosed
		case c.listener.conns <- execStdout{peer}:
		}
		if err != nil {
			conn.Close()
			peer.Close()
			return dockerclient.ExecAttachResult{}, err
		}
	}
	return dockerclient.ExecAttachResult{HijackedResponse: dockerclient.NewHijackedResponse(conn, "")}, nil
}

type execListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *execListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case conn := <-l.conns:
		// Delay the handshake after Docker has attached the exec stream.
		select {
		case <-l.done:
			conn.Close()
			return nil, net.ErrClosed
		case <-time.After(6 * time.Second):
			return conn, nil
		}
	}
}

func (l *execListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *execListener) Addr() net.Addr { return &net.TCPAddr{} }

// execStdout frames server responses as Docker exec stdout.
type execStdout struct{ net.Conn }

func (c execStdout) Write(p []byte) (int, error) {
	header := [8]byte{1}
	binary.BigEndian.PutUint32(header[4:], uint32(len(p)))
	if _, err := c.Conn.Write(header[:]); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}
