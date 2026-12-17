package progress

import (
	"context"
	"testing"
	"time"

	"github.com/moby/buildkit/client"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

func TestTimeDifferenceMs(t *testing.T) {
	start := time.Unix(100, 0)
	end := start.Add(1250 * time.Microsecond)
	for _, tt := range []struct {
		name      string
		started   *time.Time
		completed *time.Time
		ms        float64
		ok        bool
	}{
		{
			name:      "clock moved backwards",
			started:   &end,
			completed: &start,
			ok:        true,
		},
		{
			name:      "equal timestamps",
			started:   &start,
			completed: &start,
			ok:        true,
		},
		{
			name:      "fractional milliseconds",
			started:   &start,
			completed: &end,
			ms:        1.25,
			ok:        true,
		},
		{
			name:      "missing start",
			completed: &end,
		},
		{
			name:    "missing completion",
			started: &start,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ms, ok := timeDifferenceMs(tt.completed, tt.started)
			assert.Equal(t, tt.ok, ok)
			assert.InDelta(t, tt.ms, ms, 0)
		})
	}
}

type transferCounter struct {
	noop.Int64Counter
	increments []int64
}

func (c *transferCounter) Add(_ context.Context, n int64, _ ...metric.AddOption) {
	c.increments = append(c.increments, n)
}

func TestLocalSourceTransferSize(t *testing.T) {
	recorder := newLocalSourceTransferMetricRecorder(noop.Meter{}, attribute.NewSet())
	counter := &transferCounter{}
	recorder.TransferSize = counter
	vertex := &client.Vertex{Digest: digest.FromString("context"), Name: "[internal] load build context"}
	recorder.Record(&client.SolveStatus{Vertexes: []*client.Vertex{vertex}})

	for _, current := range []int64{100, 150, 150, 125, 200} {
		recorder.Record(&client.SolveStatus{
			Statuses: []*client.VertexStatus{
				{
					Vertex:  vertex.Digest,
					Name:    "transferring context:",
					Current: current,
				},
			},
		})
	}
	assert.Equal(t, []int64{100, 50, 50}, counter.increments)
}

func TestCalculateIdleTime(t *testing.T) {
	for _, tt := range []struct {
		started   []int64
		completed []int64
		ms        int64
	}{
		{
			started:   []int64{0, 1, 3},
			completed: []int64{2, 10, 5},
			ms:        0,
		},
		{
			started:   []int64{0, 3},
			completed: []int64{2, 5},
			ms:        1,
		},
		{
			started:   []int64{3, 0, 7},
			completed: []int64{5, 2, 10},
			ms:        3,
		},
	} {
		started := unixMillis(tt.started...)
		completed := unixMillis(tt.completed...)

		actual := int64(calculateIdleTime(started, completed) / time.Millisecond)
		assert.Equal(t, tt.ms, actual)
	}
}

func unixMillis(ts ...int64) []time.Time {
	times := make([]time.Time, len(ts))
	for i, ms := range ts {
		times[i] = time.UnixMilli(ms)
	}
	return times
}
