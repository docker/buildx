package bundle

import (
	"testing"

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
