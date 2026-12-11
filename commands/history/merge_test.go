package history

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergeCancelled(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "bundle.dockerbuild")
	require.NoError(t, os.WriteFile(output, []byte("existing output"), 0600))
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(context.Canceled)
	err := runMerge(ctx, nil, mergeOptions{files: []string{output}, output: output})
	require.ErrorIs(t, err, context.Canceled)
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	require.Equal(t, "existing output", string(data))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
}
