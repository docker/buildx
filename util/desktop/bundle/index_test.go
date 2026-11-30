package bundle

import (
	"testing"

	"github.com/containerd/errdefs"
	"github.com/moby/buildkit/util/contentutil"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestWalkIndex(t *testing.T) {
	ctx := t.Context()
	mp := contentutil.NewMultiProvider(nil)
	leaves := []ocispecs.Descriptor{
		{Digest: digest.FromString("a")},
		{Digest: digest.FromString("b")},
		{Digest: digest.FromString("c")},
	}
	inner, err := recordIndex(ctx, mp, leaves[:2])
	require.NoError(t, err)
	root, err := recordIndex(ctx, mp, []ocispecs.Descriptor{inner, leaves[2]})
	require.NoError(t, err)
	var got []ocispecs.Descriptor
	require.NoError(t, WalkIndex(ctx, mp, root, func(desc ocispecs.Descriptor) error {
		got = append(got, desc)
		return nil
	}))
	require.Equal(t, leaves, got)
}

func TestMergedIndexLimit(t *testing.T) {
	ctx := t.Context()
	mp := contentutil.NewMultiProvider(nil)
	records := make([]ocispecs.Descriptor, maxMergedRecords+1)
	leaf := ocispecs.Descriptor{Digest: digest.FromString("record")}
	for i := range records {
		records[i] = leaf
	}
	for _, n := range []int{maxMergedRecords, maxMergedRecords + 1} {
		inner, err := recordIndex(ctx, mp, records[:n])
		require.NoError(t, err)
		root, err := writeJSON(ctx, mp, ocispecs.MediaTypeImageIndex, ocispecs.Index{Manifests: []ocispecs.Descriptor{inner}})
		require.NoError(t, err)
		err = WalkIndex(ctx, mp, root, func(ocispecs.Descriptor) error { return nil })
		if n == maxMergedRecords {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, errdefs.ErrResourceExhausted)
		}
	}
}
