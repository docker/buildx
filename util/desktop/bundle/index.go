package bundle

import (
	"context"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
)

// WalkIndex visits the non-index descriptors in a bundle in depth-first index
// order. The caller decides which descriptors to accept as history records.
// Traversal follows images.Walk's descriptor limit and ErrSkipDesc semantics.
func WalkIndex(ctx context.Context, provider content.Provider, root ocispecs.Descriptor, visit func(ocispecs.Descriptor) error) error {
	return images.Walk(ctx, images.HandlerFunc(func(ctx context.Context, desc ocispecs.Descriptor) ([]ocispecs.Descriptor, error) {
		if err := desc.Digest.Validate(); err != nil {
			return nil, err
		}
		if desc.MediaType != ocispecs.MediaTypeImageIndex {
			return nil, visit(desc)
		}
		var idx ocispecs.Index
		if err := readJSON(ctx, provider, desc, &idx); err != nil {
			return nil, errors.Wrapf(err, "read index %s", desc.Digest)
		}
		if idx.Manifests == nil {
			return nil, errors.Errorf("index %s is missing manifests", desc.Digest)
		}
		return idx.Manifests, nil
	}), root)
}
