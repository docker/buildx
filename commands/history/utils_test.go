package history

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/docker/buildx/builder"
	"github.com/docker/buildx/driver"
	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestDockerFiltersToBuildkit(t *testing.T) {
	createdAt := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	rec := &controlapi.BuildHistoryRecord{
		Ref:         "build-1",
		CreatedAt:   timestamppb.New(createdAt),
		CompletedAt: timestamppb.New(createdAt.Add(time.Minute)),
	}

	for _, tt := range []struct {
		filter   string
		expected string
		match    bool
	}{
		{filter: "ref=build", expected: "ref~=build", match: true},
		{filter: "ref!=build-1", expected: "ref!=build-1", match: false},
		{filter: "ref=build<=1", expected: "ref~=build<=1", match: false},
		{filter: "repository=https://example.com/a>=b", expected: "repository~=https://example.com/a>=b", match: false},
		{filter: "status=completed", expected: "status==completed", match: true},
		{filter: "duration>1m", expected: "duration>1m", match: false},
		{filter: "duration>=1m", expected: "duration>=1m", match: true},
		{filter: "duration<1m", expected: "duration<1m", match: false},
		{filter: "duration<=1m", expected: "duration<=1m", match: true},
		{filter: "startedAt>=2025-01-02T00:00:00Z", expected: "startedAt>=2025-01-02T00:00:00Z", match: true},
		{filter: "completedAt<=2025-01-02T00:00:00Z", expected: "completedAt<=2025-01-02T00:00:00Z", match: false},
	} {
		t.Run(tt.filter, func(t *testing.T) {
			out, matchers, err := dockerFiltersToBuildkit([]string{tt.filter})
			require.NoError(t, err)
			require.Equal(t, []string{tt.expected}, out)
			require.Len(t, matchers, 1)
			require.Equal(t, tt.match, matchers[0](rec))
		})
	}

	for _, f := range []string{"duration=1m", "ref>=build", "unknown=1", "ref"} {
		t.Run(f, func(t *testing.T) {
			_, _, err := dockerFiltersToBuildkit([]string{f})
			require.Error(t, err)
		})
	}
}

func TestQueryRecordsFiltersMultiNode(t *testing.T) {
	for _, tt := range []struct {
		name     string
		filters  []string
		expected []string // filter sent to every node
		refs     []string
	}{
		{
			name: "no filter",
			refs: []string{"node0-failed", "node0-ok", "node1-failed", "node1-ok"},
		},
		{
			name:     "status",
			filters:  []string{"status=error"},
			expected: []string{"status==error"},
			refs:     []string{"node0-failed", "node1-failed"},
		},
		{
			name:     "ref",
			filters:  []string{"ref=ok"},
			expected: []string{"ref~=ok"},
			refs:     []string{"node0-ok", "node1-ok"},
		},
		{
			name:     "multiple",
			filters:  []string{"repository=https://github.com/docker/buildx.git", "status!=error"},
			expected: []string{"repository~=https://github.com/docker/buildx.git,status!=error"},
			refs:     []string{"node0-ok", "node1-ok"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node0, srv0 := newHistoryNode(t, "node0")
			node1, srv1 := newHistoryNode(t, "node1")

			recs, err := queryRecords(t.Context(), "", []builder.Node{node0, node1}, &queryOptions{Filters: tt.filters})
			require.NoError(t, err)

			var refs []string
			for _, rec := range recs {
				refs = append(refs, rec.Ref)
			}
			require.ElementsMatch(t, tt.refs, refs)
			require.Equal(t, tt.expected, <-srv0.filters)
			require.Equal(t, tt.expected, <-srv1.filters)
		})
	}
}

type historyServer struct {
	controlapi.UnimplementedControlServer
	records []*controlapi.BuildHistoryRecord
	filters chan []string
}

func (s *historyServer) ListenBuildHistory(req *controlapi.BuildHistoryRequest, stream controlapi.Control_ListenBuildHistoryServer) error {
	s.filters <- req.Filter
	for _, rec := range s.records {
		if err := stream.Send(&controlapi.BuildHistoryEvent{
			Type:   controlapi.BuildHistoryEventType_COMPLETE,
			Record: rec,
		}); err != nil {
			return err
		}
	}
	return nil
}

type historyDriver struct {
	driver.Driver
	addr string
}

func (d *historyDriver) Client(ctx context.Context, opts ...client.ClientOpt) (*client.Client, error) {
	return client.New(ctx, "tcp://"+d.addr, opts...)
}

// newHistoryNode returns a node backed by a control server that ignores the
// filters it receives, like BuildKit versions without filter support.
func newHistoryNode(t *testing.T, name string) (builder.Node, *historyServer) {
	t.Helper()

	createdAt := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	newRecord := func(ref string, err *status.Status) *controlapi.BuildHistoryRecord {
		return &controlapi.BuildHistoryRecord{
			Ref:           ref,
			FrontendAttrs: map[string]string{"vcs:source": "https://github.com/docker/buildx.git"},
			CreatedAt:     timestamppb.New(createdAt),
			CompletedAt:   timestamppb.New(createdAt.Add(time.Minute)),
			Error:         err,
		}
	}
	srv := &historyServer{
		records: []*controlapi.BuildHistoryRecord{
			newRecord(name+"-ok", nil),
			newRecord(name+"-failed", &status.Status{Message: "build failed"}),
		},
		filters: make(chan []string, 1),
	}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	controlapi.RegisterControlServer(s, srv)
	go s.Serve(l)
	t.Cleanup(s.Stop)

	node := builder.Node{
		Driver: &driver.DriverHandle{Driver: &historyDriver{addr: l.Addr().String()}},
	}
	node.Name = name
	return node, srv
}
