package bundle

import (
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
	refs := make(map[string]digest.Digest)
	var records []ocispecs.Descriptor
	for i, file := range files {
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
			ref := desc.Annotations[historyReference]
			if prev, ok := refs[ref]; ok {
				if prev != desc.Digest {
					return errors.Errorf("%s: conflicting manifests for record %q: %s and %s", file, ref, prev, desc.Digest)
				}
				continue
			}
			refs[ref] = desc.Digest
			records = append(records, desc)
		}
	}
	if len(records) == 1 {
		delete(records[0].Annotations, historyReference)
	}
	desc, err := recordIndex(ctx, mp, records)
	if err != nil {
		return err
	}
	return writeArchive(ctx, mp, w, desc)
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
	root, err := imgarchive.ImportIndex(ctx, store, gz)
	if err != nil {
		return nil, err
	}
	// tar stops at the end marker, before gzip verifies its checksum.
	var trailing [1]byte
	if n, err := io.ReadFull(gz, trailing[:]); n != 0 {
		return nil, errors.New("unexpected data after end of bundle")
	} else if err != io.EOF {
		return nil, err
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
