package imagetools

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestIsWholeManifestTemplate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		format string
		match  bool
	}{
		{
			name:   "exact",
			format: "{{.Manifest}}",
			match:  true,
		},
		{
			name:   "trimmed-whitespace",
			format: "  {{.Manifest}}  ",
			match:  true,
		},
		{
			name:   "inner-whitespace",
			format: "{{ .Manifest }}",
			match:  true,
		},
		{
			name:   "not-whole-template",
			format: "{{.Manifest.Digest}}",
			match:  false,
		},
		{
			name:   "split-field-name-does-not-match",
			format: "{{.Mani   fest   }}",
			match:  false,
		},
		{
			name:   "extra-text",
			format: "{{.Manifest}}\n",
			match:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isWholeManifestTemplate(tc.format); got != tc.match {
				t.Fatalf("isWholeManifestTemplate(%q) = %v, want %v", tc.format, got, tc.match)
			}
		})
	}
}

func TestPrintAnnotations(t *testing.T) {
	t.Parallel()

	ref, err := ParseLocation("example.com/org/app:latest")
	require.NoError(t, err)

	indexDigest := digest.FromString("index")
	amd64Digest := digest.FromString("amd64")
	attestDigest := digest.FromString("attest")
	manifestDigest := digest.FromString("manifest")

	t.Run("oci index and descriptor annotations", func(t *testing.T) {
		t.Parallel()

		idx := ocispecs.Index{
			MediaType: ocispecs.MediaTypeImageIndex,
			Annotations: map[string]string{
				"org.opencontainers.image.source":  "https://example.com/repo",
				"org.opencontainers.image.version": "1.2.3",
			},
			Manifests: []ocispecs.Descriptor{
				{
					MediaType: ocispecs.MediaTypeImageManifest,
					Digest:    amd64Digest,
					Platform: &ocispecs.Platform{
						OS:           "linux",
						Architecture: "amd64",
					},
					Annotations: map[string]string{
						"z.key": "z-val",
						"a.key": "a-val",
					},
				},
				{
					MediaType: ocispecs.MediaTypeImageManifest,
					Digest:    attestDigest,
					URLs:      []string{"https://example.com/attest"},
					Annotations: map[string]string{
						"vnd.docker.reference.type": "attestation-manifest",
					},
				},
			},
		}
		raw, err := json.Marshal(idx)
		require.NoError(t, err)

		p := &Printer{
			ref: ref,
			manifest: ocispecs.Descriptor{
				MediaType: ocispecs.MediaTypeImageIndex,
				Digest:    indexDigest,
			},
			index: idx,
			raw:   raw,
		}

		var out bytes.Buffer
		require.NoError(t, p.Print(false, &out))

		expected := "Name:        example.com/org/app:latest\n" +
			"MediaType:   application/vnd.oci.image.index.v1+json\n" +
			"Digest:      " + indexDigest.String() + "\n" +
			"Annotations: \n" +
			"  org.opencontainers.image.source:  https://example.com/repo\n" +
			"  org.opencontainers.image.version: 1.2.3\n" +
			"           \n" +
			"Manifests: \n" +
			"  Name:        example.com/org/app:latest@" + amd64Digest.String() + "\n" +
			"  MediaType:   application/vnd.oci.image.manifest.v1+json\n" +
			"  Platform:    linux/amd64\n" +
			"  Annotations: \n" +
			"    a.key: a-val\n" +
			"    z.key: z-val\n" +
			"               \n" +
			"  Name:        example.com/org/app:latest@" + attestDigest.String() + "\n" +
			"  MediaType:   application/vnd.oci.image.manifest.v1+json\n" +
			"  URLs:        https://example.com/attest\n" +
			"  Annotations: \n" +
			"    vnd.docker.reference.type: attestation-manifest\n"

		require.Equal(t, expected, out.String())
	})

	t.Run("single oci manifest annotations", func(t *testing.T) {
		t.Parallel()

		mfst := ocispecs.Manifest{
			MediaType: ocispecs.MediaTypeImageManifest,
			Annotations: map[string]string{
				"org.opencontainers.image.title":   "app",
				"org.opencontainers.image.authors": "maintainers",
			},
		}
		raw, err := json.Marshal(mfst)
		require.NoError(t, err)

		var idx ocispecs.Index
		require.NoError(t, json.Unmarshal(raw, &idx))

		p := &Printer{
			ref: ref,
			manifest: ocispecs.Descriptor{
				MediaType: ocispecs.MediaTypeImageManifest,
				Digest:    manifestDigest,
			},
			index: idx,
			raw:   raw,
		}

		var out bytes.Buffer
		require.NoError(t, p.Print(false, &out))

		expected := "Name:        example.com/org/app:latest\n" +
			"MediaType:   application/vnd.oci.image.manifest.v1+json\n" +
			"Digest:      " + manifestDigest.String() + "\n" +
			"Annotations: \n" +
			"  org.opencontainers.image.authors: maintainers\n" +
			"  org.opencontainers.image.title:   app\n"

		require.Equal(t, expected, out.String())
	})

	t.Run("escapes control characters in annotation keys and values", func(t *testing.T) {
		t.Parallel()

		mfst := ocispecs.Manifest{
			MediaType: ocispecs.MediaTypeImageManifest,
			Annotations: map[string]string{
				"org.opencontainers.image.description": "First line\nDigest: second line",
				"bad\tkey\n":                           "val\twith\x1b[31mcolor",
			},
		}
		raw, err := json.Marshal(mfst)
		require.NoError(t, err)

		var idx ocispecs.Index
		require.NoError(t, json.Unmarshal(raw, &idx))

		p := &Printer{
			ref: ref,
			manifest: ocispecs.Descriptor{
				MediaType: ocispecs.MediaTypeImageManifest,
				Digest:    manifestDigest,
			},
			index: idx,
			raw:   raw,
		}

		var out bytes.Buffer
		require.NoError(t, p.Print(false, &out))

		expected := "Name:        example.com/org/app:latest\n" +
			"MediaType:   application/vnd.oci.image.manifest.v1+json\n" +
			"Digest:      " + manifestDigest.String() + "\n" +
			"Annotations: \n" +
			`  bad\tkey\n:                           val\twith\x1b[31mcolor` + "\n" +
			`  org.opencontainers.image.description: First line\nDigest: second line` + "\n"

		require.Equal(t, expected, out.String())
	})
}
