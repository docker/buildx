package dap

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/buildx/dap/common"
	"github.com/docker/buildx/util/daptest"
	"github.com/docker/buildx/util/ioset"
	"github.com/google/go-dap"
	gateway "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/solver/pb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tonistiigi/fsutil/types"
	"golang.org/x/sync/errgroup"
)

func TestResumeWithoutTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := newBreakpointTestContext(t)
		f := &frame{StackFrame: dap.StackFrame{Id: 1, Line: 3}}
		th := &thread{
			sharedState: sharedState{sh: newShell()},
			variables:   newVariableReferences(),
			frames:      map[int32]*frame{1: f},
		}
		refs := map[string]gateway.Reference{"/": nil}
		paused := th.pause(ctx, "/", refs, nil, &step{frame: f}, dap.StoppedEventBody{})

		// Let the shell block waiting for a terminal. Resuming must stop
		// the attach goroutine even if the debug session stays open.
		synctest.Wait()
		th.Continue()
		assert.Equal(t, stepContinue, <-paused)
	})
}

func newConnectedShell(t *testing.T) *shell {
	t.Helper()
	sh := newShell()
	fwd := ioset.NewForwarder()
	t.Cleanup(func() { fwd.Close() })
	sh.fwd = fwd
	close(sh.connected)
	return sh
}

func pauseShellThread(t *testing.T, sh *shell, client gateway.Client) *thread {
	t.Helper()
	th := &thread{
		sharedState: sharedState{sh: sh},
		variables:   newVariableReferences(),
		c:           client,
	}
	refs := map[string]gateway.Reference{"/": &struct{ gateway.Reference }{}}
	th.pause(newBreakpointTestContext(t), "/", refs, nil, nil, dap.StoppedEventBody{})
	synctest.Wait()
	return th
}

func TestResumeWithTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in, out := ioset.Pipe()
		defer out.Close()
		sh := newConnectedShell(t)
		sh.fwd.SetIn(&in)

		// Leave the terminal unread. The forwarder blocks on the first
		// status line and Attach blocks writing the second.
		client := &shellTestClient{}
		th := pauseShellThread(t, sh, client)
		th.Continue()
		assert.True(t, client.released)
		assert.NoError(t, client.releaseErr)
	})
}

func TestResumeWithSharedTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sh := newConnectedShell(t)
		active := &shellTestClient{exit: make(chan struct{})}
		waiting := &shellTestClient{}
		first := pauseShellThread(t, sh, active)
		second := pauseShellThread(t, sh, waiting)

		// A successful shell exit closes the terminal. The waiting thread
		// must wait for a new connection and leave the old forwarder alone.
		close(active.exit)
		synctest.Wait()
		assert.Nil(t, sh.fwd)
		second.Continue()
		first.Continue()
		assert.True(t, active.released)
		assert.False(t, waiting.released)
	})
}

func TestResumeHandsOffTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sh := newConnectedShell(t)
		active := &shellTestClient{deliver: make(chan struct{})}
		canceled := &shellTestClient{}
		waiting := &shellTestClient{exit: make(chan struct{})}
		first := pauseShellThread(t, sh, active)
		second := pauseShellThread(t, sh, canceled)
		third := pauseShellThread(t, sh, waiting)

		// Skip the middle waiter and hand the same terminal to the third.
		second.Next()
		go first.Continue()
		synctest.Wait()
		close(active.deliver)
		synctest.Wait()
		assert.False(t, canceled.released)
		assert.True(t, active.released)
		assert.NotNil(t, sh.fwd)

		close(waiting.exit)
		synctest.Wait()
		assert.Nil(t, sh.fwd)
		third.Continue()
		assert.True(t, waiting.released)
	})
}

func TestResumeDuringContainerCreation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sh := newConnectedShell(t)

		// Hold the successful response until resume has started cleanup.
		client := &shellTestClient{deliver: make(chan struct{})}
		th := pauseShellThread(t, sh, client)
		paused := th.paused
		go th.Continue()
		synctest.Wait()
		select {
		case <-paused:
			t.Error("resumed before the container was released")
		default:
		}
		close(client.deliver)
		<-paused
		synctest.Wait()
		require.ErrorIs(t, client.createCause, context.Canceled)
		assert.True(t, client.released)
		assert.NoError(t, client.releaseErr)
	})
}

type shellTestClient struct {
	gateway.Client
	gateway.Container
	gateway.ContainerProcess
	exit        chan struct{}
	deliver     chan struct{}
	createCause error
	released    bool
	releaseErr  error
}

func (c *shellTestClient) NewContainer(ctx context.Context, _ gateway.NewContainerRequest) (gateway.Container, error) {
	if c.deliver != nil {
		<-c.deliver
		c.createCause = context.Cause(ctx)
	}
	return c, nil
}

func (c *shellTestClient) StatFile(context.Context, gateway.StatContainerRequest) (*types.Stat, error) {
	return &types.Stat{Mode: 0o755}, nil
}

func (c *shellTestClient) Start(context.Context, gateway.StartRequest) (gateway.ContainerProcess, error) {
	if c.exit == nil {
		return nil, io.EOF
	}
	return c, nil
}

func (c *shellTestClient) Wait() error {
	<-c.exit
	return nil
}

func (c *shellTestClient) Release(ctx context.Context) error {
	c.released = true
	c.releaseErr = context.Cause(ctx)
	return nil
}

func TestLaunch(t *testing.T) {
	adapter, conn, client := NewTestAdapter[common.Config](t)

	ctx, cancel := context.WithTimeoutCause(context.Background(), 10*time.Second, context.DeadlineExceeded)
	defer cancel()

	eg, _ := errgroup.WithContext(ctx)
	eg.Go(func() error {
		_, err := adapter.Start(conn)
		assert.NoError(t, err)
		return nil
	})

	var (
		initialized       = make(chan struct{})
		configurationDone <-chan *dap.ConfigurationDoneResponse
	)

	client.RegisterEvent("initialized", func(em dap.EventMessage) {
		// Send configuration done since we don't do any configuration.
		configurationDone = daptest.DoRequest[*dap.ConfigurationDoneResponse](t, client, &dap.ConfigurationDoneRequest{
			Request: dap.Request{Command: "configurationDone"},
		})
		close(initialized)
	})

	eg.Go(func() error {
		initializeResp := <-daptest.DoRequest[*dap.InitializeResponse](t, client, &dap.InitializeRequest{
			Request: dap.Request{Command: "initialize"},
		})
		assert.True(t, initializeResp.Success)
		assert.True(t, initializeResp.Body.SupportsConfigurationDoneRequest)

		launchResp := <-daptest.DoRequest[*dap.LaunchResponse](t, client, &dap.LaunchRequest{
			Request: dap.Request{Command: "launch"},
		})
		assert.True(t, launchResp.Success)

		// We should have received the initialized event.
		select {
		case <-initialized:
		case <-ctx.Done():
			assert.Fail(t, "did not receive initialized event")
		}

		select {
		case <-configurationDone:
		case <-ctx.Done():
			assert.Fail(t, "did not receive configurationDone response")
		}
		return nil
	})

	eg.Wait()
}

// TestSetBreakpoints will test sending a setBreakpoints request with no breakpoints.
// The response should be an empty array instead of null in the JSON.
func TestSetBreakpoints(t *testing.T) {
	adapter, conn, client := NewTestAdapter[common.Config](t)

	ctx, cancel := context.WithTimeoutCause(context.Background(), 10*time.Second, context.DeadlineExceeded)
	defer cancel()

	eg, _ := errgroup.WithContext(ctx)
	eg.Go(func() error {
		_, err := adapter.Start(conn)
		assert.NoError(t, err)
		return nil
	})

	var (
		initialized    = make(chan struct{})
		setBreakpoints <-chan *dap.SetBreakpointsResponse
	)

	client.RegisterEvent("initialized", func(em dap.EventMessage) {
		setBreakpoints = daptest.DoRequest[*dap.SetBreakpointsResponse](t, client, &dap.SetBreakpointsRequest{
			Request: dap.Request{Command: "setBreakpoints"},
			Arguments: dap.SetBreakpointsArguments{
				Source:      dap.Source{Name: "Dockerfile", Path: filepath.Join(t.TempDir(), "Dockerfile")},
				Breakpoints: []dap.SourceBreakpoint{},
			},
		})
		close(initialized)
	})

	eg.Go(func() error {
		initializeResp := <-daptest.DoRequest[*dap.InitializeResponse](t, client, &dap.InitializeRequest{
			Request: dap.Request{Command: "initialize"},
		})
		assert.True(t, initializeResp.Success)
		assert.True(t, initializeResp.Body.SupportsConfigurationDoneRequest)

		launchResp := <-daptest.DoRequest[*dap.LaunchResponse](t, client, &dap.LaunchRequest{
			Request: dap.Request{Command: "launch"},
		})
		assert.True(t, launchResp.Success)

		// We should have received the initialized event.
		select {
		case <-initialized:
		case <-ctx.Done():
			assert.Fail(t, "did not receive initialized event")
		}

		select {
		case setBreakpointsResp := <-setBreakpoints:
			assert.True(t, setBreakpointsResp.Success)
			assert.Len(t, setBreakpointsResp.Body.Breakpoints, 0)
			assert.NotNil(t, setBreakpointsResp.Body.Breakpoints, "breakpoints should be an empty array instead of null in the JSON")
		case <-ctx.Done():
			assert.Fail(t, "did not receive setBreakpoints response")
		}
		return nil
	})

	eg.Wait()
}

func TestBreakpointMapIntersectVerified(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	filename := "Dockerfile"
	fpath := filepath.Join(ws, filename)

	type breakpointCase struct {
		desc           string
		sbp            dap.SourceBreakpoint
		expectVerified bool
	}

	docRanges := []*pb.Range{
		{Start: &pb.Position{Line: 10, Character: 0}, End: &pb.Position{Line: 10, Character: 10}},
		{Start: &pb.Position{Line: 20, Character: 5}, End: &pb.Position{Line: 20, Character: 5}},
		{Start: &pb.Position{Line: 30, Character: 0}, End: &pb.Position{Line: 30, Character: 10}},
		{Start: &pb.Position{Line: 35, Character: 2}, End: &pb.Position{Line: 35, Character: 7}},
	}

	breakpointCases := []breakpointCase{
		{desc: "inside range 0", sbp: dap.SourceBreakpoint{Line: 10, Column: 5}, expectVerified: true},
		{desc: "before range 0", sbp: dap.SourceBreakpoint{Line: 10, Column: -1}},
		{desc: "range 1 point", sbp: dap.SourceBreakpoint{Line: 20, Column: 5}, expectVerified: true},
		{desc: "before range 1 point", sbp: dap.SourceBreakpoint{Line: 20, Column: 4}},
		{desc: "range 2 end", sbp: dap.SourceBreakpoint{Line: 30, Column: 10}, expectVerified: true},
		{desc: "after range 2", sbp: dap.SourceBreakpoint{Line: 30, Column: 11}},
		{desc: "inside range 3", sbp: dap.SourceBreakpoint{Line: 35, Column: 4}, expectVerified: true},
		{desc: "different line", sbp: dap.SourceBreakpoint{Line: 40, Column: 0}},
	}

	bm := newBreakpointMap()
	sbps := make([]dap.SourceBreakpoint, len(breakpointCases))
	for i, bc := range breakpointCases {
		sbps[i] = bc.sbp
	}
	bm.Set(fpath, sbps)

	srcLocs := make(map[string]*pb.Locations, len(docRanges))
	for i, rng := range docRanges {
		srcLocs[fmt.Sprintf("doc-%d", i)] = &pb.Locations{
			Locations: []*pb.Location{{
				SourceIndex: 0,
				Ranges:      []*pb.Range{rng},
			}},
		}
	}

	src := &pb.Source{
		Locations: srcLocs,
		Infos: []*pb.SourceInfo{
			{Filename: fpath},
		},
	}

	ctx := newBreakpointTestContext(t)
	digests := bm.Intersect(ctx, src)
	wantMatches := 0
	for _, bc := range breakpointCases {
		if bc.expectVerified {
			wantMatches++
		}
	}
	assert.Len(t, digests, wantMatches)

	expectedEvents := make(map[int]struct{})
	for i, bp := range bm.getByPath(fpath) {
		if breakpointCases[i].expectVerified {
			expectedEvents[bp.Id] = struct{}{}
		}
	}

	for len(expectedEvents) > 0 {
		select {
		case msg := <-ctx.messages:
			evt, ok := msg.(*dap.BreakpointEvent)
			if !assert.True(t, ok, "expected breakpoint event message") {
				continue
			}
			if _, ok := expectedEvents[evt.Body.Breakpoint.Id]; ok {
				delete(expectedEvents, evt.Body.Breakpoint.Id)
				assert.True(t, evt.Body.Breakpoint.Verified)
			} else {
				t.Fatalf("unexpected breakpoint event for id %d", evt.Body.Breakpoint.Id)
			}
		case <-time.After(time.Second):
			t.Fatalf("expected %d more breakpoint events", len(expectedEvents))
		}
	}

	stored := bm.getByPath(fpath)
	if assert.Len(t, stored, len(breakpointCases)) {
		for i, bc := range breakpointCases {
			assert.Equal(t, bc.expectVerified, stored[i].Verified, "breakpoint %d (%s) mismatch", i, bc.desc)
		}
	}
}

func NewTestAdapter[C LaunchConfig](t *testing.T) (*Adapter[C], Conn, *daptest.Client) {
	t.Helper()

	rd1, wr1 := io.Pipe()
	rd2, wr2 := io.Pipe()

	srvConn := daptest.LogConn(t, "server", NewConn(rd1, wr2))
	t.Cleanup(func() {
		srvConn.Close()
	})

	clientConn := daptest.LogConn(t, "client", NewConn(rd2, wr1))
	t.Cleanup(func() { clientConn.Close() })

	adapter := New[C]()

	client := daptest.NewClient(clientConn)
	t.Cleanup(func() { client.Close() })

	t.Cleanup(func() { adapter.Stop(nil) })
	return adapter, srvConn, client
}

type breakpointTestContext struct {
	context.Context
	messages chan dap.Message
}

func newBreakpointTestContext(t *testing.T) *breakpointTestContext {
	t.Helper()
	return &breakpointTestContext{
		Context:  context.Background(),
		messages: make(chan dap.Message, 16),
	}
}

func (c *breakpointTestContext) C() chan<- dap.Message {
	return c.messages
}

func (c *breakpointTestContext) Go(f func(Context)) bool {
	go f(c)
	return true
}

func (c *breakpointTestContext) Request(dap.RequestMessage) dap.ResponseMessage {
	return nil
}
