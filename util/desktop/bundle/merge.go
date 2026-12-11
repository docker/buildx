package bundle

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	imgarchive "github.com/containerd/containerd/v2/core/images/archive"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/moby/buildkit/util/contentutil"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
)

const historyReference = "vnd.buildkit.history.reference"

// WalkIndex uses images.Walk's 10,000-descriptor limit. The archive's outer
// index and the record index each consume one descriptor.
const maxMergedRecords = 10_000 - 2

// Merge combines exported build records without connecting to a builder.
func Merge(ctx context.Context, files []string, w io.Writer) error {
	if len(files) == 0 {
		return errors.New("at least one input file is required")
	}
	dir, err := os.MkdirTemp("", "buildx-history-merge-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	mp := contentutil.NewMultiProvider(nil)
	seen := make(map[digest.Digest]struct{})
	var records []ocispecs.Descriptor
	for i, file := range files {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		// Validate each archive against its own content, even when an earlier
		// input contains a blob missing from this one.
		store, err := local.NewStore(filepath.Join(dir, strconv.Itoa(i)))
		if err != nil {
			return err
		}
		descs, err := importRecords(ctx, file, store, mp)
		if err != nil {
			return errors.Wrap(err, file)
		}
		for _, desc := range descs {
			if _, ok := seen[desc.Digest]; ok {
				continue
			}
			if len(records) == maxMergedRecords {
				return errors.Errorf("merged bundle exceeds the limit of %d distinct records", maxMergedRecords)
			}
			seen[desc.Digest] = struct{}{}
			records = append(records, desc)
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if len(records) == 1 {
		delete(records[0].Annotations, historyReference)
	}
	desc, err := recordIndex(ctx, mp, records)
	if err != nil {
		return err
	}
	if err := writeArchive(ctx, mp, contextWriter{ctx, w}, desc); err != nil {
		return err
	}
	return context.Cause(ctx)
}

func importRecords(ctx context.Context, file string, store content.Store, mp *contentutil.MultiProvider) ([]ocispecs.Descriptor, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	r := contextReader{ctx, gz}
	root, err := imgarchive.ImportIndex(ctx, store, r)
	if err != nil {
		return nil, err
	}
	// tar stops at the end marker, before any block padding or gzip checksum.
	const maxPadding = 1 << 20
	trailing, err := io.ReadAll(io.LimitReader(r, maxPadding+1))
	if err != nil {
		return nil, err
	}
	if len(trailing) > maxPadding || len(bytes.Trim(trailing, "\x00")) != 0 {
		return nil, errors.New("unexpected data after end of bundle")
	}
	var records []ocispecs.Descriptor
	err = WalkIndex(ctx, store, root, func(desc ocispecs.Descriptor) error {
		if desc.MediaType != ocispecs.MediaTypeImageManifest {
			return errors.Errorf("unexpected record media type %q", desc.MediaType)
		}
		var mfst ocispecs.Manifest
		if err := readJSON(ctx, store, desc, &mfst); err != nil {
			return err
		}
		if mfst.Config.MediaType != HistoryRecordMediaTypeV0 {
			return errors.Errorf("manifest %s has unexpected config type %q", desc.Digest, mfst.Config.MediaType)
		}
		var record struct{ Ref string }
		if err := readJSON(ctx, store, mfst.Config, &record); err != nil {
			return errors.Wrapf(err, "manifest %s", desc.Digest)
		}
		if record.Ref == "" {
			return errors.Errorf("manifest %s has no record ref", desc.Digest)
		}
		if ref, ok := desc.Annotations[historyReference]; ok && ref != record.Ref {
			return errors.Errorf("manifest %s: index ref %q differs from record %q", desc.Digest, ref, record.Ref)
		}
		err := images.Walk(ctx, images.HandlerFunc(func(ctx context.Context, child ocispecs.Descriptor) ([]ocispecs.Descriptor, error) {
			info, err := store.Info(ctx, child.Digest)
			if err != nil {
				return nil, err
			}
			if info.Size != child.Size {
				return nil, errors.Errorf("incorrect size for %s", child.Digest)
			}
			mp.Add(child.Digest, store)
			return images.Children(ctx, store, child)
		}), desc)
		if err != nil {
			return errors.Wrapf(err, "record %q", record.Ref)
		}
		if desc.Annotations == nil {
			desc.Annotations = make(map[string]string)
		}
		desc.Annotations[historyReference] = record.Ref
		records = append(records, desc)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, errors.New("empty build record index")
	}
	return records, nil
}

func readJSON(ctx context.Context, store content.Provider, desc ocispecs.Descriptor, v any) error {
	ra, err := store.ReaderAt(ctx, desc)
	if err != nil {
		return err
	}
	defer ra.Close()
	if ra.Size() != desc.Size {
		return errors.Errorf("incorrect size for %s", desc.Digest)
	}
	dec := json.NewDecoder(content.NewReader(ra))
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.Errorf("unexpected data after JSON value in %s", desc.Digest)
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := context.Cause(r.ctx); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type contextWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w contextWriter) Write(p []byte) (int, error) {
	if err := context.Cause(w.ctx); err != nil {
		return 0, err
	}
	return w.w.Write(p)
}
