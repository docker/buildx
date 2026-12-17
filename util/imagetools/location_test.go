package imagetools

import (
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

func TestRepositoryOnlyOmitsTag(t *testing.T) {
	loc, err := ParseRepositoryLocation("registry.example.com/user/app")
	require.NoError(t, err)
	require.Empty(t, loc.Tag())
	require.Equal(t, "registry.example.com/user/app", loc.Name())

	withDigest, err := loc.WithDigest(digest.FromString("index"))
	require.NoError(t, err)
	require.NotContains(t, withDigest.String(), ":latest")
	require.Contains(t, withDigest.String(), "@")

	tagged, err := ParseLocation("registry.example.com/user/app")
	require.NoError(t, err)
	require.Equal(t, "latest", tagged.Tag())
}
