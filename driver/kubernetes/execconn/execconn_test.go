package execconn

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/docker/buildx/driver/kubernetes/kubeclient"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	protocol "k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

// fakeExecutor stands in for the real SPDY exec stream. The connection is only
// considered established once StreamWithContext reads stdin, matching the real
// executor which copies stdin to the pod once all its streams are created. It
// reads stdin just enough to signal readiness and then stops consuming it, so a
// write after the stream ends observes the closed pipe rather than being read.
type fakeExecutor struct {
	// startErr, if set, is returned before the stream is established, without ever
	// reading stdin (a failed SPDY/TLS upgrade).
	startErr error
	// stall, if set, blocks without establishing the stream until the context is
	// cancelled (an upgrade that never completes).
	stall bool
	// echo, if set, copies stdin to stdout once the stream is established.
	echo bool
	// unblock ends an established stream when closed; endErr is then returned.
	unblock chan struct{}
	endErr  error
	// finished is closed when StreamWithContext returns.
	finished chan struct{}
	// readerDone is closed when the stdin reader has stopped (non-echo streams).
	readerDone chan struct{}
}

func (f *fakeExecutor) Stream(_ remotecommand.StreamOptions) error {
	panic("unimplemented")
}

func (f *fakeExecutor) StreamWithContext(ctx context.Context, opts remotecommand.StreamOptions) error {
	if f.finished != nil {
		defer close(f.finished)
	}

	if f.startErr != nil {
		return f.startErr
	}
	if f.stall {
		<-ctx.Done()
		return context.Cause(ctx)
	}

	go func() {
		if f.echo {
			_, _ = io.Copy(opts.Stdout, opts.Stdin)
			return
		}
		if f.readerDone != nil {
			defer close(f.readerDone)
		}
		// A single read is enough to signal readiness; stop consuming afterwards.
		_, _ = opts.Stdin.Read(make([]byte, 1))
	}()

	select {
	case <-f.unblock:
		return f.endErr
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func TestNewExecConnReadyWithData(t *testing.T) {
	fe := &fakeExecutor{
		echo:     true,
		unblock:  make(chan struct{}),
		finished: make(chan struct{}),
	}
	defer close(fe.unblock)

	conn, err := newExecConn(context.Background(), fe)
	require.NoError(t, err)
	require.NotNil(t, conn)

	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)

	buf := make([]byte, 4)
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))
}

func TestNewExecConnStartupFailure(t *testing.T) {
	startErr := errors.New("unable to upgrade connection: remote error: tls: internal error")
	fe := &fakeExecutor{
		startErr: startErr,
		finished: make(chan struct{}),
	}

	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conn, err := newExecConn(context.Background(), fe)
		done <- result{conn, err}
	}()

	select {
	case r := <-done:
		require.ErrorIs(t, r.err, startErr)
		require.Nil(t, r.conn)
	case <-time.After(5 * time.Second):
		t.Fatal("newExecConn blocked on a startup failure instead of returning the error")
	}

	select {
	case <-fe.finished:
	case <-time.After(time.Second):
		t.Fatal("executor goroutine leaked after a startup failure")
	}
}

func TestNewExecConnContextCancellation(t *testing.T) {
	fe := &fakeExecutor{
		stall:    true,
		finished: make(chan struct{}),
	}
	ctx, cancel := context.WithCancelCause(context.Background())

	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conn, err := newExecConn(ctx, fe)
		done <- result{conn, err}
	}()

	cancel(context.Canceled)

	select {
	case r := <-done:
		require.ErrorIs(t, r.err, context.Canceled)
		require.Nil(t, r.conn)
	case <-time.After(5 * time.Second):
		t.Fatal("newExecConn did not unblock on context cancellation")
	}

	select {
	case <-fe.finished:
	case <-time.After(time.Second):
		t.Fatal("executor goroutine leaked after context cancellation")
	}
}

func TestNewExecConnStreamEndPropagates(t *testing.T) {
	t.Run("stream ends with an error", func(t *testing.T) {
		streamErr := errors.New("exec stream terminated")
		fe := &fakeExecutor{
			unblock:    make(chan struct{}),
			endErr:     streamErr,
			readerDone: make(chan struct{}),
		}

		conn, err := newExecConn(context.Background(), fe)
		require.NoError(t, err)

		close(fe.unblock)
		waitClosed(t, fe.readerDone)

		_, err = conn.Read(make([]byte, 16))
		require.ErrorIs(t, err, streamErr)

		_, err = conn.Write([]byte("test"))
		require.ErrorIs(t, err, streamErr)
	})

	t.Run("stream ends with no error", func(t *testing.T) {
		fe := &fakeExecutor{
			unblock:    make(chan struct{}),
			readerDone: make(chan struct{}),
		}

		conn, err := newExecConn(context.Background(), fe)
		require.NoError(t, err)

		close(fe.unblock)
		waitClosed(t, fe.readerDone)

		_, err = conn.Read(make([]byte, 16))
		require.ErrorIs(t, err, io.EOF)

		_, err = conn.Write([]byte("test"))
		require.ErrorIs(t, err, io.ErrClosedPipe)
	})

	t.Run("stream still active: reads stay blocked", func(t *testing.T) {
		fe := &fakeExecutor{unblock: make(chan struct{})}
		conn, err := newExecConn(context.Background(), fe)
		require.NoError(t, err)
		defer close(fe.unblock)

		done := make(chan struct{})
		go func() {
			buf := make([]byte, 16)
			_, _ = conn.Read(buf) //nolint:errcheck
			close(done)
		}()
		select {
		case <-done:
			t.Fatal("Read returned before the exec stream ended; it should still be blocked")
		case <-time.After(200 * time.Millisecond):
		}
	})
}

func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("fake executor kept reading stdin after the stream ended")
	}
}

func TestCloseCancelsExecStream(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	fe := &fakeExecutor{unblock: make(chan struct{}), finished: make(chan struct{}), readerDone: make(chan struct{})}
	conn, err := newExecConn(ctx, fe)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.NoError(t, conn.Close())
	select {
	case <-fe.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the connection did not terminate the exec stream")
	}
	waitClosed(t, fe.readerDone)
	require.NoError(t, context.Cause(ctx), "closing a connection must not cancel the build")
}

func TestClosePreservesReadError(t *testing.T) {
	stdinR, stdinW := io.Pipe()
	defer stdinR.Close()
	stdoutR, stdoutW := io.Pipe()
	defer stdoutW.Close()

	readDone := make(chan error, 1)
	var readErr error
	conn := &kubeConn{
		stdin:  stdinW,
		stdout: stdoutR,
		cancel: func(cause error) {
			// Model an executor that immediately returns its cancellation error.
			// Wait for the read so the result cannot depend on goroutine scheduling.
			require.NoError(t, stdoutW.CloseWithError(cause))
			select {
			case readErr = <-readDone:
			case <-time.After(5 * time.Second):
				t.Fatal("read remained blocked after closing the connection")
			}
		},
	}
	go func() {
		_, err := conn.Read(make([]byte, 1))
		readDone <- err
	}()

	require.NoError(t, conn.Close())
	require.ErrorIs(t, readErr, io.ErrClosedPipe)
}

func TestExecConnectionSPDYLifecycle(t *testing.T) {
	for _, clientCloses := range []bool{false, true} {
		name := "server_disconnect"
		if clientCloses {
			name = "client_close_cancels_transport"
		}
		t.Run(name, func(t *testing.T) {
			opened := make(chan httpstream.Connection, 1)
			handlerErrors := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := httpstream.Handshake(r, w, []string{protocol.StreamProtocolV4Name}); err != nil {
					handlerErrors <- err
					return
				}
				streams := make(chan httpstream.Stream, 4)
				connection := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, _ <-chan struct{}) error { streams <- s; return nil })
				if connection == nil {
					handlerErrors <- errors.New("SPDY upgrade failed")
					return
				}
				defer connection.Close()
				opened <- connection
				byType := map[string]httpstream.Stream{}
				for len(byType) < 4 {
					select {
					case s := <-streams:
						byType[s.Headers().Get(corev1.StreamType)] = s
					case <-connection.CloseChan():
						return
					case <-time.After(5 * time.Second):
						handlerErrors <- errors.New("stream setup timed out")
						return
					}
				}
				if _, err := byType[corev1.StreamTypeStdout].Write([]byte("READY")); err != nil {
					handlerErrors <- err
					return
				}
				<-connection.CloseChan()
			}))
			defer server.Close()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(context.Canceled)
			cfg := &rest.Config{Host: server.URL, APIPath: "/api", ContentConfig: rest.ContentConfig{GroupVersion: &schema.GroupVersion{Version: "v1"}, NegotiatedSerializer: kubeclient.Codecs().WithoutConversion()}}
			restClient, err := rest.RESTClientFor(cfg)
			if err != nil {
				t.Fatal(err)
			}
			setupTimer := time.AfterFunc(5*time.Second, func() { cancel(errors.New("SPDY exec setup timed out")) })
			defer setupTimer.Stop()
			conn, err := ExecConn(ctx, restClient, cfg, "repro", "worker", "buildkitd", []string{"buildctl", "dial-stdio"})
			setupStopped := setupTimer.Stop()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			require.True(t, setupStopped, "exec setup exceeded its timeout")
			var wire httpstream.Connection
			select {
			case wire = <-opened:
			case err := <-handlerErrors:
				t.Fatal(err)
			case <-time.After(5 * time.Second):
				t.Fatal("exec connection never upgraded")
			}
			defer wire.Close()
			ready := make(chan error, 1)
			go func() {
				b := make([]byte, 5)
				_, err := io.ReadFull(conn, b)
				if err == nil && string(b) != "READY" {
					err = errors.New("unexpected control payload")
				}
				ready <- err
			}()
			select {
			case err := <-ready:
				if err != nil {
					t.Fatal(err)
				}
			case err := <-handlerErrors:
				t.Fatal(err)
			case <-time.After(5 * time.Second):
				t.Fatal("control payload was not delivered")
			}
			t.Log("control: real SPDY upgrade and stdout payload READY received")
			if clientCloses {
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
				select {
				case <-wire.CloseChan():
					t.Log("client Close: server observed SPDY connection closure within 1s")
				case <-time.After(time.Second):
					t.Fatal("client Close left real SPDY transport open")
				}
				if context.Cause(ctx) != nil {
					t.Fatal("connection close cancelled parent build context")
				}
				t.Log("isolation: parent build context remains usable")
			} else {
				readDone := make(chan error, 1)
				go func() { _, err := conn.Read(make([]byte, 1)); readDone <- err }()
				wire.Close()
				select {
				case err := <-readDone:
					if err == nil {
						t.Fatal("disconnect produced a successful read")
					}
					t.Logf("server disconnect surfaced: %v", err)
				case <-time.After(time.Second):
					t.Fatal("read remained blocked after actual transport close")
				}
			}
		})
	}
}
