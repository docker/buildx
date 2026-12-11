package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"testing"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/util/contentutil"
	"github.com/moby/buildkit/util/testutil"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestMerge(t *testing.T) {
	ctx := t.Context()
	mp := contentutil.NewMultiProvider(nil)

	log, err := writeJSON(ctx, mp, "application/octet-stream", "shared log")
	require.NoError(t, err)

	var attestation ocispecs.Manifest
	attestation.SchemaVersion = 2
	attestation.MediaType = ocispecs.MediaTypeImageManifest
	attestation.Config, err = writeJSON(ctx, mp, ocispecs.MediaTypeImageConfig, "attachment config")
	require.NoError(t, err)

	attachment, err := writeJSON(ctx, mp, attestation.MediaType, attestation)
	require.NoError(t, err)

	record := func(ref string) *Record {
		return &Record{BuildHistoryRecord: &controlapi.BuildHistoryRecord{
			Ref: ref,
			Result: &controlapi.BuildResultInfo{Attestations: []*controlapi.Descriptor{{
				Digest: attachment.Digest.String(), Size: attachment.Size, MediaType: attachment.MediaType,
			}}},
			Logs: &controlapi.Descriptor{Digest: log.Digest.String(), Size: log.Size, MediaType: log.MediaType},
		}}
	}
	writeBundle := func(records ...*Record) string {
		t.Helper()
		desc, err := export(ctx, mp, records)
		require.NoError(t, err)
		f, err := os.CreateTemp(t.TempDir(), "*.dockerbuild")
		require.NoError(t, err)
		require.NoError(t, writeArchive(ctx, mp, f, desc))
		require.NoError(t, f.Close())
		return f.Name()
	}

	a, b, c := record("a"), record("b"), record("c")
	single := writeBundle(a)
	multi := writeBundle(b, c)
	want, err := os.ReadFile(writeBundle(a, b, c))
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, Merge(ctx, []string{single, multi, single}, &out))
	require.Equal(t, archiveFiles(t, want), archiveFiles(t, out.Bytes()))

	out.Reset()
	require.NoError(t, Merge(ctx, []string{single, single}, &out))
	original, err := os.ReadFile(single)
	require.NoError(t, err)
	require.Equal(t, archiveFiles(t, original), archiveFiles(t, out.Bytes()))

	malformed := archiveFiles(t, original)
	malformed[ocispecs.ImageIndexFile] = append(malformed[ocispecs.ImageIndexFile], []byte("{}")...)
	require.ErrorContains(t, Merge(ctx, []string{writeArchiveFiles(t, malformed)}, io.Discard), "unexpected data after JSON value")

	truncated, err := os.CreateTemp(t.TempDir(), "*.dockerbuild")
	require.NoError(t, err)
	_, err = truncated.Write(original[:len(original)-1])
	require.NoError(t, err)
	require.NoError(t, truncated.Close())
	require.ErrorIs(t, Merge(ctx, []string{truncated.Name()}, io.Discard), io.ErrUnexpectedEOF)

	otherNode := record(a.Ref)
	otherNode.DefaultPlatform = "linux/arm64"
	distributed := writeBundle(a, otherNode)
	expected, err := os.ReadFile(distributed)
	require.NoError(t, err)
	out.Reset()
	require.NoError(t, Merge(ctx, []string{single, distributed, writeBundle(otherNode)}, &out))
	require.Equal(t, archiveFiles(t, expected), archiveFiles(t, out.Bytes()))

	cancelled, cancel := context.WithCancelCause(ctx)
	cancel(context.Canceled)
	out.Reset()
	require.ErrorIs(t, Merge(cancelled, []string{single}, &out), context.Canceled)
	require.Zero(t, out.Len())

	t.Run("cancel during output", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		cause := errors.New("stop writing")
		var writes int
		err := Merge(ctx, []string{single}, writerFunc(func(p []byte) (int, error) {
			writes++
			cancel(cause)
			return len(p), nil
		}))
		require.ErrorIs(t, err, cause)
		require.Equal(t, 1, writes)
	})

	require.NoError(t, Merge(ctx, []string{writeArchiveFiles(t, archiveFiles(t, original), make([]byte, 3072)...)}, io.Discard))
	require.ErrorContains(t, Merge(ctx, []string{writeArchiveFiles(t, archiveFiles(t, original), 0, 1)}, io.Discard), "unexpected data after end of bundle")

	// A prior input with the same log must not mask a damaged archive.
	files := archiveFiles(t, want)
	delete(files, path.Join(ocispecs.ImageBlobsDir, log.Digest.Algorithm().String(), log.Digest.Encoded()))
	damaged := writeArchiveFiles(t, files)
	err = Merge(ctx, []string{single, damaged}, io.Discard)
	require.ErrorContains(t, err, damaged)
	require.ErrorContains(t, err, "record \"a\"")
	require.ErrorContains(t, err, log.Digest.String())
}

func archiveFiles(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	items, err := testutil.ReadTarToMap(data, true)
	require.NoError(t, err)
	files := make(map[string][]byte)
	for name, item := range items {
		if item.Header.Typeflag == tar.TypeReg {
			files[name] = item.Data
		}
	}
	return files
}

func writeArchiveFiles(t *testing.T, files map[string][]byte, padding ...byte) string {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "input.dockerbuild")
	f, err := os.Create(filename)
	require.NoError(t, err)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}))
		_, err := tw.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	_, err = gz.Write(padding)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.NoError(t, f.Close())
	return filename
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) {
	return f(p)
}
