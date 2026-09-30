package history

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
)

func TestLoadErrorOutput(t *testing.T) {
	t.Run("no error", func(t *testing.T) {
		out, err := loadErrorOutput(t.Context(), nil, &historyRecord{
			BuildHistoryRecord: &controlapi.BuildHistoryRecord{},
		}, false)
		require.NoError(t, err)
		require.Nil(t, out)
	})

	t.Run("record error", func(t *testing.T) {
		out, err := loadErrorOutput(t.Context(), nil, &historyRecord{
			BuildHistoryRecord: &controlapi.BuildHistoryRecord{
				Error: &spb.Status{
					Code:    int32(codes.Internal),
					Message: "failed to solve",
				},
			},
		}, false)
		require.NoError(t, err)
		require.Equal(t, &errorOutput{
			Code:    int(codes.Internal),
			Message: "failed to solve",
		}, out)
	})

	t.Run("unavailable error details", func(t *testing.T) {
		c, err := client.New(t.Context(), "tcp://buildkit.invalid:1234", client.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return nil, errors.New("unavailable")
		}))
		require.NoError(t, err)
		defer c.Close()

		out, err := loadErrorOutput(t.Context(), c, &historyRecord{
			BuildHistoryRecord: &controlapi.BuildHistoryRecord{
				Error: &spb.Status{
					Code:    int32(codes.Internal),
					Message: "failed to solve",
				},
				ExternalError: &controlapi.Descriptor{},
			},
		}, false)
		require.ErrorContains(t, err, "failed to read external error")
		require.Equal(t, "failed to solve", out.Message)
		require.Equal(t, int(codes.Internal), out.Code)
	})
}

func TestPrintLogError(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   *errorOutput
		want string
	}{
		{
			name: "none",
		},
		{
			name: "error",
			in: &errorOutput{
				Code:    int(codes.Internal),
				Message: "failed to solve",
			},
			want: "\nError: Internal failed to solve\n",
		},
		{
			name: "canceled",
			in: &errorOutput{
				Code:    int(codes.Canceled),
				Message: "context canceled",
			},
			want: "\nBuild canceled\n",
		},
		{
			name: "details",
			in: &errorOutput{
				Code:    int(codes.Internal),
				Message: "failed to solve",
				Name:    "[1/1] RUN exit 1",
				Logs:    []string{"process exited with code 1"},
				Sources: []byte("Dockerfile:1\n"),
			},
			want: "\nError: Internal failed to solve\nDockerfile:1\nLogs:\n> => [1/1] RUN exit 1:\n> process exited with code 1\n\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			printLogError(&buf, tt.in)
			require.Equal(t, tt.want, buf.String())
		})
	}
}
