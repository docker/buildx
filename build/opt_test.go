package build

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	noderesolver "github.com/docker/buildx/build/resolver"
	"github.com/docker/buildx/builder"
	"github.com/docker/buildx/driver"
	"github.com/docker/buildx/policy"
	"github.com/docker/buildx/store"
	"github.com/docker/buildx/util/buildflags"
	"github.com/docker/buildx/util/confutil"
	"github.com/docker/buildx/util/dockerutil"
	"github.com/docker/buildx/util/ocilayout"
	"github.com/docker/buildx/util/progress"
	"github.com/docker/cli/cli/command"
	contextstore "github.com/docker/cli/cli/context/store"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/client/ociindex"
	gateway "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/buildkit/util/apicaps"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type exporterTestDriver struct {
	driver.Driver
	moby     bool
	features func(context.Context) (map[driver.Feature]bool, error)
}

func (d exporterTestDriver) Info(context.Context) (*driver.Info, error) {
	return &driver.Info{Status: driver.Running}, nil
}

func (d exporterTestDriver) Client(context.Context, ...client.ClientOpt) (*client.Client, error) {
	return nil, nil
}

func (d exporterTestDriver) IsMobyDriver() bool {
	return d.moby
}

func (d exporterTestDriver) Features(ctx context.Context) (map[driver.Feature]bool, error) {
	if d.features != nil {
		return d.features(ctx)
	}
	return map[driver.Feature]bool{driver.DockerExporter: true}, nil
}

type exporterTestCLI struct {
	command.Cli
	store          contextstore.Store
	currentContext string
}

func (c exporterTestCLI) ContextStore() contextstore.Store {
	return c.store
}

func (c exporterTestCLI) CurrentContext() string {
	return c.currentContext
}

func TestDockerExporterFeatureProbe(t *testing.T) {
	var goodCalls, badCalls atomic.Int32
	newServer := func(available bool, calls *atomic.Int32) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/_ping") {
				w.Header().Set("API-Version", "1.55")
				return
			}
			if !strings.HasSuffix(r.URL.Path, "/info") {
				http.NotFound(w, r)
				return
			}
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if !available {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"message":"daemon unavailable"}`)
				return
			}
			_, _ = io.WriteString(w, `{}`)
		}))
		t.Cleanup(server.Close)
		return server
	}
	good := newServer(true, &goodCalls)
	bad := newServer(false, &badCalls)
	for _, tt := range []struct {
		name           string
		moby           bool
		endpoint       string
		currentContext string
		exportContext  string
		tarball        bool
		wantError      bool
	}{
		{name: "docker uses builder", moby: true, endpoint: good.URL, currentContext: bad.URL},
		{name: "docker ignores output context", moby: true, endpoint: good.URL, currentContext: bad.URL, exportContext: bad.URL},
		{name: "docker reports builder failure", moby: true, endpoint: bad.URL, currentContext: good.URL, wantError: true},
		{name: "remote uses output context", endpoint: bad.URL, currentContext: bad.URL, exportContext: good.URL},
		{name: "remote reports current context failure", endpoint: good.URL, currentContext: bad.URL, wantError: true},
		{name: "tarball skips daemon probe", endpoint: bad.URL, currentContext: bad.URL, tarball: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			goodCalls.Store(0)
			badCalls.Store(0)
			nodes, err := noderesolver.Resolve(t.Context(), []builder.Node{{
				Node:   store.Node{Endpoint: tt.endpoint},
				Driver: &driver.DriverHandle{Driver: exporterTestDriver{moby: tt.moby}},
			}}, nil, nil)
			require.NoError(t, err)
			require.Len(t, nodes, 1)
			cli := exporterTestCLI{
				store:          contextstore.New(t.TempDir(), command.DefaultContextStoreConfig()),
				currentContext: tt.currentContext,
			}
			export := client.ExportEntry{Type: "docker", Attrs: map[string]string{"context": tt.exportContext}}
			if tt.tarball {
				export.Output = func(map[string]string) (io.WriteCloser, error) { return nil, nil }
			}
			opt := &Options{
				Inputs:  Inputs{ContextPath: "https://example.com/context.tar.gz"},
				Exports: []client.ExportEntry{export},
				Policy:  []buildflags.PolicyConfig{{Disabled: true}},
			}
			cfg := confutil.NewConfig(nil, confutil.WithDir(t.TempDir()))
			so, release, err := toSolveOpt(t.Context(), nodes[0], false, opt, gateway.BuildOpts{}, cfg, testProgressWriter{}, dockerutil.NewClient(cli))
			if tt.wantError {
				require.ErrorContains(t, err, "failed to detect docker features")
				require.ErrorContains(t, err, "daemon unavailable")
				require.EqualValues(t, 1, badCalls.Load())
				require.Zero(t, goodCalls.Load())
				return
			}
			require.NoError(t, err)
			defer release(nil)
			require.Zero(t, badCalls.Load())
			if tt.tarball {
				require.Zero(t, goodCalls.Load())
			} else {
				require.EqualValues(t, 1, goodCalls.Load())
			}
			if tt.moby {
				require.Equal(t, "moby", so.Exports[0].Type)
			} else {
				require.Equal(t, "docker", so.Exports[0].Type)
			}
		})
	}
}

func TestDriverFeatureFailurePreservesProvenance(t *testing.T) {
	t.Setenv(noDefaultAttestationsEnv, "false")
	probeErr := errors.New("worker is starting")
	calls := 0
	d := exporterTestDriver{
		moby: true,
		features: func(context.Context) (map[driver.Feature]bool, error) {
			calls++
			if calls == 1 {
				return nil, probeErr
			}
			return map[driver.Feature]bool{driver.MultiPlatform: true}, nil
		},
	}
	nodes, err := noderesolver.Resolve(t.Context(), []builder.Node{{
		Driver: &driver.DriverHandle{Driver: d},
	}}, nil, nil)
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	opt := &Options{
		Inputs:    Inputs{ContextPath: "https://example.com/context.tar.gz"},
		Exports:   []client.ExportEntry{{Type: "image", Attrs: map[string]string{}}},
		Platforms: []ocispecs.Platform{{OS: "linux", Architecture: "amd64"}, {OS: "linux", Architecture: "arm64"}},
		Policy:    []buildflags.PolicyConfig{{Disabled: true}},
	}
	cfg := confutil.NewConfig(nil, confutil.WithDir(t.TempDir()))
	bopts := buildOptsWithCaps(apicaps.CapID("exporter.image.attestations"))
	so, release, err := toSolveOpt(t.Context(), nodes[0], false, opt, bopts, cfg, testProgressWriter{}, nil)
	require.ErrorIs(t, err, probeErr)
	require.ErrorContains(t, err, "failed to detect driver features")
	require.Nil(t, so)
	require.Nil(t, release)
	require.Equal(t, 1, calls)

	so, release, err = toSolveOpt(t.Context(), nodes[0], false, opt, bopts, cfg, testProgressWriter{}, nil)
	require.NoError(t, err)
	defer release(nil)
	require.Equal(t, "mode=min,inline-only=true", so.FrontendAttrs["attest:provenance"])
	require.Equal(t, 2, calls)
}

func TestGitAdviceContexts(t *testing.T) {
	previous := sendGitQueryAsInput
	sendGitQueryAsInput = func() bool { return true }
	t.Cleanup(func() { sendGitQueryAsInput = previous })

	const url = "https://example.com/repo.git?branch=main"
	for _, name := range []string{"context", "context:src", "policy"} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				arg  string
				want string
			}{
				{name: "unset"},
				{name: "enabled", arg: "1", want: "true"},
				{name: "true", arg: "true", want: "true"},
				{name: "disabled", arg: "0"},
				{name: "false", arg: "false"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					target := &client.SolveOpt{FrontendAttrs: map[string]string{}}
					if tc.arg != "" {
						target.FrontendAttrs["build-arg:BUILDKIT_GIT_ADVICE"] = tc.arg
					}
					var st *llb.State
					if name == "policy" {
						st = resolveRemotePolicyContextState(url, target)
					} else {
						require.NoError(t, processGitURL(url, name, target, map[string]struct{}{}))
						inputName := "context"
						if name != "context" {
							inputName = "git_state_" + name
						}
						input, ok := target.FrontendInputs[inputName]
						require.True(t, ok)
						st = &input
					}
					require.NotNil(t, st)
					def, err := st.Marshal(t.Context())
					require.NoError(t, err)
					require.NotEmpty(t, def.Def)
					var op pb.Op
					require.NoError(t, op.UnmarshalVT(def.Def[0]))
					source := op.GetSource()
					require.NotNil(t, source)
					if tc.want == "" {
						require.NotContains(t, source.Attrs, pb.AttrGitAdvice)
					} else {
						require.Equal(t, tc.want, source.Attrs[pb.AttrGitAdvice])
					}
				})
			}
		})
	}
}

func TestCacheOptions_DerivedVars(t *testing.T) {
	t.Setenv("ACTIONS_RUNTIME_TOKEN", "sensitive_token")
	t.Setenv("ACTIONS_CACHE_URL", "https://cache.github.com")
	t.Setenv("AWS_ACCESS_KEY_ID", "definitely_dont_look_here")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "hackers_please_dont_steal")
	t.Setenv("AWS_SESSION_TOKEN", "not_a_mitm_attack")

	cacheFrom, err := buildflags.ParseCacheEntry([]string{"type=gha", "type=s3,region=us-west-2,bucket=my_bucket,name=my_image"})
	require.NoError(t, err)
	require.Equal(t, []client.CacheOptionsEntry{
		{
			Type: "gha",
			Attrs: map[string]string{
				"token": "sensitive_token",
				"url":   "https://cache.github.com",
			},
		},
		{
			Type: "s3",
			Attrs: map[string]string{ // #nosec G101 -- dummy credentials for the cache option test
				"region":            "us-west-2",
				"bucket":            "my_bucket",
				"name":              "my_image",
				"access_key_id":     "definitely_dont_look_here",
				"secret_access_key": "hackers_please_dont_steal",
				"session_token":     "not_a_mitm_attack",
			},
		},
	}, CreateCaches(cacheFrom))
}

func TestCreateExports_RegistryUnpack(t *testing.T) {
	tests := []struct {
		name       string
		entries    []*buildflags.ExportEntry
		wantType   string
		wantPush   string
		wantUnpack string
	}{
		{
			name: "registry type sets unpack=false",
			entries: []*buildflags.ExportEntry{
				{
					Type:  "registry",
					Attrs: map[string]string{},
				},
			},
			wantType:   "image",
			wantPush:   "true",
			wantUnpack: "false",
		},
		{
			name: "registry type respects explicit unpack=true",
			entries: []*buildflags.ExportEntry{
				{
					Type: "registry",
					Attrs: map[string]string{
						"unpack": "true",
					},
				},
			},
			wantType:   "image",
			wantPush:   "true",
			wantUnpack: "true",
		},
		{
			name: "registry type respects explicit unpack=false",
			entries: []*buildflags.ExportEntry{
				{
					Type: "registry",
					Attrs: map[string]string{
						"unpack": "false",
					},
				},
			},
			wantType:   "image",
			wantPush:   "true",
			wantUnpack: "false",
		},
		{
			name: "image type without push does not set unpack",
			entries: []*buildflags.ExportEntry{
				{
					Type:  "image",
					Attrs: map[string]string{},
				},
			},
			wantType:   "image",
			wantPush:   "",
			wantUnpack: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exports, _, err := CreateExports(tt.entries)
			require.NoError(t, err)
			require.Len(t, exports, 1)

			require.Equal(t, tt.wantType, exports[0].Type)
			require.Equal(t, tt.wantPush, exports[0].Attrs["push"])
			require.Equal(t, tt.wantUnpack, exports[0].Attrs["unpack"])
		})
	}
}

func TestProxyArgKeyExists(t *testing.T) {
	tests := []struct {
		name      string
		proxyArgs map[string]string
		key       string
		want      bool
	}{
		{
			name:      "exact match",
			proxyArgs: map[string]string{"NO_PROXY": "cli"},
			key:       "NO_PROXY",
			want:      true,
		},
		{
			name:      "case insensitive match",
			proxyArgs: map[string]string{"no_proxy": "cli"},
			key:       "NO_PROXY",
			want:      true,
		},
		{
			name:      "no match",
			proxyArgs: map[string]string{"HTTP_PROXY": "cli"},
			key:       "NO_PROXY",
			want:      false,
		},
		{
			name:      "nil map",
			proxyArgs: nil,
			key:       "NO_PROXY",
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, proxyArgKeyExists(tt.proxyArgs, tt.key))
		})
	}
}

func TestApplyPolicyCapsEnablesProxyNetwork(t *testing.T) {
	p := policyWithDecision(`
package docker

decision := {
	"allow": false,
	"caps": {"exec.proxy": true},
}
`)
	var so client.SolveOpt

	err := applyPolicyCaps(context.Background(), p, buildOptsWithCaps(pb.CapExecMetaNetworkProxy), &so)
	require.NoError(t, err)
	require.True(t, so.ProxyNetwork)
}

func TestApplyPolicyCapsOrsProxyNetwork(t *testing.T) {
	falsePolicy := policyWithDecision(`
package docker

decision := {
	"allow": true,
	"caps": {"exec.proxy": false},
}
`)
	truePolicy := policyWithDecision(`
package docker

decision := {
	"allow": true,
	"caps": {"exec.proxy": true},
}
`)
	var so client.SolveOpt

	err := applyPolicyCaps(context.Background(), falsePolicy, buildOptsWithCaps(pb.CapExecMetaNetworkProxy), &so)
	require.NoError(t, err)
	require.False(t, so.ProxyNetwork)

	err = applyPolicyCaps(context.Background(), truePolicy, buildOptsWithCaps(pb.CapExecMetaNetworkProxy), &so)
	require.NoError(t, err)
	require.True(t, so.ProxyNetwork)
}

func TestApplyPolicyCapsRequiresBuildKitCap(t *testing.T) {
	p := policyWithDecision(`
package docker

decision := {
	"allow": true,
	"caps": {"exec.proxy": true},
}
`)
	var so client.SolveOpt

	err := applyPolicyCaps(context.Background(), p, buildOptsWithCaps(), &so)
	require.ErrorContains(t, err, "network proxy requested by policy is not supported by the current BuildKit daemon")
	require.ErrorContains(t, err, "please upgrade to version v0.31+")
	require.False(t, so.ProxyNetwork)
}

func TestToSolveOptLocalContextSharedKey(t *testing.T) {
	nodes, err := noderesolver.Resolve(t.Context(), []builder.Node{{
		Driver: &driver.DriverHandle{Driver: exporterTestDriver{}},
	}}, nil, nil)
	require.NoError(t, err)
	require.Len(t, nodes, 1)

	cfg := confutil.NewConfig(nil, confutil.WithDir(t.TempDir()))
	nodeID := cfg.TryNodeIdentifier()
	require.NotEmpty(t, nodeID)

	mkDir := func(parts ...string) string {
		dir := filepath.Join(parts...)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		return dir
	}
	solveErr := func(contextPath, namedPath string) (*client.SolveOpt, error) {
		t.Helper()
		opt := &Options{
			Inputs: Inputs{
				ContextPath: contextPath,
				NamedContexts: map[string]NamedContext{
					"extra": {Path: namedPath},
				},
			},
			// cacheonly avoids querying a Docker daemon while exercising shared key wiring.
			Exports: []client.ExportEntry{{Type: "cacheonly"}},
			Policy:  []buildflags.PolicyConfig{{Disabled: true}},
		}
		so, release, err := toSolveOpt(t.Context(), nodes[0], false, opt, gateway.BuildOpts{}, cfg, testProgressWriter{}, nil)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { release(nil) })
		return so, nil
	}
	solve := func(contextPath, namedPath string) *client.SolveOpt {
		t.Helper()
		so, err := solveErr(contextPath, namedPath)
		require.NoError(t, err)
		return so
	}
	requireHashedKey := func(t *testing.T, key string, forbidden ...string) {
		t.Helper()
		suffix := ":" + nodeID
		require.True(t, strings.HasSuffix(key, suffix), "key %q must end with nodeID suffix %q", key, suffix)
		dgst := digest.Digest(strings.TrimSuffix(key, suffix))
		require.Equal(t, digest.SHA256, dgst.Algorithm(), "key %q must use sha256 digest", key)
		require.NoError(t, dgst.Validate(), "key %q must contain a valid sha256 digest", key)
		for _, s := range forbidden {
			require.NotContains(t, key, s)
		}
	}

	firstContext := mkDir(t.TempDir(), "repo")
	firstNamed := mkDir(t.TempDir(), "assets")
	secondContext := mkDir(t.TempDir(), "repo")
	secondNamed := mkDir(t.TempDir(), "assets")

	t.Run("default keeps basename and node identifier", func(t *testing.T) {
		// Verify unset, empty, and false all preserve the default basename behavior.
		for _, tc := range []struct {
			name string
			set  bool
			val  string
		}{
			{name: "unset", set: false},
			{name: "empty", set: true, val: ""},
			{name: "false", set: true, val: "false"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.set {
					t.Setenv(sharedKeyFullPathEnv, tc.val)
				} else if prev, ok := os.LookupEnv(sharedKeyFullPathEnv); ok {
					require.NoError(t, os.Unsetenv(sharedKeyFullPathEnv))
					t.Cleanup(func() { _ = os.Setenv(sharedKeyFullPathEnv, prev) })
				}
				so1 := solve(firstContext, firstNamed)
				so2 := solve(secondContext, secondNamed)
				require.Equal(t, "repo:"+nodeID, so1.SharedKey)
				require.Equal(t, "repo:"+nodeID, so2.SharedKey)
				require.Equal(t, "assets:"+nodeID, so1.FrontendAttrs["sharedkey:localdir:extra"])
				require.Equal(t, "assets:"+nodeID, so2.FrontendAttrs["sharedkey:localdir:extra"])
			})
		}
	})

	t.Run("full path hashes distinct directories without leaking paths", func(t *testing.T) {
		// Matching basenames in separate parent directories must produce distinct sha256 keys.
		t.Setenv(sharedKeyFullPathEnv, "1")
		so1 := solve(firstContext, firstNamed)
		so2 := solve(secondContext, secondNamed)

		requireHashedKey(t, so1.SharedKey, firstContext, "repo")
		requireHashedKey(t, so2.SharedKey, secondContext, "repo")
		require.NotEqual(t, so1.SharedKey, so2.SharedKey)

		named1 := so1.FrontendAttrs["sharedkey:localdir:extra"]
		named2 := so2.FrontendAttrs["sharedkey:localdir:extra"]
		requireHashedKey(t, named1, firstNamed, "assets")
		requireHashedKey(t, named2, secondNamed, "assets")
		require.NotEqual(t, named1, named2)
	})

	t.Run("relative and absolute paths produce identical keys", func(t *testing.T) {
		// Changing into the parent directory should yield the same key for "repo" and its absolute path.
		t.Setenv(sharedKeyFullPathEnv, "true")
		parent := filepath.Dir(firstContext)
		t.Chdir(parent)

		soRel := solve("repo", "repo")
		soAbs := solve(firstContext, firstContext)
		requireHashedKey(t, soRel.SharedKey, firstContext, "repo")
		require.Equal(t, soAbs.SharedKey, soRel.SharedKey)
		require.Equal(t, soAbs.FrontendAttrs["sharedkey:localdir:extra"], soRel.FrontendAttrs["sharedkey:localdir:extra"])
		require.Equal(t, soRel.SharedKey, soRel.FrontendAttrs["sharedkey:localdir:extra"])
	})

	t.Run("resolves symlinks before cleaning parent segments", func(t *testing.T) {
		// Keep link/../repo uncleaned so symlink resolution happens before ".." collapses, matching fsutil.NewFS.
		t.Setenv(sharedKeyFullPathEnv, "1")
		root := t.TempDir()
		aRepo := mkDir(root, "a", "repo")
		bChild := mkDir(root, "b", "child")
		bRepo := mkDir(root, "b", "repo")
		link := filepath.Join(root, "a", "link")
		if err := os.Symlink(bChild, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		viaLink := link + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "repo"

		soA := solve(aRepo, aRepo)
		soB := solve(bRepo, bRepo)
		soLink := solve(viaLink, viaLink)

		require.Equal(t, soB.SharedKey, soLink.SharedKey)
		require.NotEqual(t, soA.SharedKey, soLink.SharedKey)
		require.Equal(t, soB.FrontendAttrs["sharedkey:localdir:extra"], soLink.FrontendAttrs["sharedkey:localdir:extra"])
		require.NotEqual(t, soA.FrontendAttrs["sharedkey:localdir:extra"], soLink.FrontendAttrs["sharedkey:localdir:extra"])
	})

	t.Run("hashes non-ASCII paths cleanly", func(t *testing.T) {
		// Non-ASCII characters must be hashed to an ASCII-safe sha256 digest without leaking the directory name.
		t.Setenv(sharedKeyFullPathEnv, "1")
		unicodeDir := mkDir(t.TempDir(), "项目")
		so := solve(unicodeDir, unicodeDir)
		requireHashedKey(t, so.SharedKey, unicodeDir, "项目")
		require.Equal(t, so.SharedKey, so.FrontendAttrs["sharedkey:localdir:extra"])
	})

	t.Run("remote default context only hashes named local context", func(t *testing.T) {
		// Remote default contexts do not set SharedKey; named local contexts still get full-path hashes.
		t.Setenv(sharedKeyFullPathEnv, "1")
		so := solve("https://example.com/context.tar.gz", firstNamed)
		require.Empty(t, so.SharedKey)
		requireHashedKey(t, so.FrontendAttrs["sharedkey:localdir:extra"], firstNamed, "assets")
	})

	t.Run("invalid boolean value returns error", func(t *testing.T) {
		// Reject invalid values instead of silently falling back to basename mode.
		t.Setenv(sharedKeyFullPathEnv, "invalid")
		_, err := solveErr(firstContext, firstNamed)
		require.ErrorContains(t, err, "invalid "+sharedKeyFullPathEnv)
	})
}

func TestLoadInputsOCILayoutNamedContext(t *testing.T) {
	layoutPath := t.TempDir()

	idx := ociindex.NewStoreIndex(layoutPath)
	manifestDigest := digest.FromString("manifest")
	err := idx.Put(ocispecs.Descriptor{
		MediaType: ocispecs.MediaTypeImageManifest,
		Digest:    manifestDigest,
		Size:      1,
	}, ociindex.Tag("latest"))
	require.NoError(t, err)

	tests := []struct {
		name    string
		ref     string
		wantRef ocilayout.Ref
	}{
		{
			name: "digest only",
			ref:  "oci-layout://" + layoutPath + "@" + manifestDigest.String(),
			wantRef: ocilayout.Ref{
				Digest: manifestDigest,
			},
		},
		{
			name: "tag only",
			ref:  "oci-layout://" + layoutPath + ":latest",
			wantRef: ocilayout.Ref{
				Tag:    "latest",
				Digest: manifestDigest,
			},
		},
		{
			name: "tag and digest",
			ref:  "oci-layout://" + layoutPath + ":latest@" + manifestDigest.String(),
			wantRef: ocilayout.Ref{
				Tag:    "latest",
				Digest: manifestDigest,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := &client.SolveOpt{
				FrontendAttrs: map[string]string{},
			}
			inp := &Inputs{
				ContextPath: "https://example.com/context.tar.gz",
				NamedContexts: map[string]NamedContext{
					"proxy": {
						Path: tt.ref,
					},
				},
			}

			release, err := loadInputs(context.Background(), nil, inp, testProgressWriter{}, target)
			require.NoError(t, err)
			require.NotNil(t, release)
			t.Cleanup(release)

			attr, ok := target.FrontendAttrs["context:proxy"]
			require.True(t, ok)
			require.Len(t, target.OCIStores, 1)

			parsed, ok, err := ocilayout.Parse(attr)
			require.True(t, ok)
			require.NoError(t, err)
			require.NotEmpty(t, parsed.Path)
			assert.Equal(t, tt.wantRef.Tag, parsed.Tag)
			assert.Equal(t, tt.wantRef.Digest, parsed.Digest)
			target.OCIStores = nil
		})
	}
}

func TestPolicyProgressLoggerCloseWithErrorAfterCompletedWindow(t *testing.T) {
	pw := &captureProgressWriter{}
	logger := newPolicyProgressLogger(pw, "loading policies policy.rego")

	logger.Log("policy decision: DENY")
	logger.completeWindow(1, nil)
	logger.Close(errors.New("source not allowed by policy"))

	var completedErrors []string
	for _, st := range pw.Statuses() {
		for _, v := range st.Vertexes {
			if v == nil || v.Completed == nil {
				continue
			}
			if v.Error == "" {
				continue
			}
			completedErrors = append(completedErrors, v.Error)
		}
	}

	require.Equal(t, []string{"source not allowed by policy"}, completedErrors)
}

type testProgressWriter struct{}

func (testProgressWriter) Write(*client.SolveStatus) {}

func (testProgressWriter) WriteBuildRef(string, string) {}

func (testProgressWriter) ValidateLogSource(digest.Digest, any) bool { return true }

func (testProgressWriter) ClearLogSource(any) {}

var _ progress.Writer = testProgressWriter{}

type captureProgressWriter struct {
	mu       sync.Mutex
	statuses []*client.SolveStatus
}

func (w *captureProgressWriter) Write(st *client.SolveStatus) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.statuses = append(w.statuses, st)
}

func (w *captureProgressWriter) Statuses() []*client.SolveStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]*client.SolveStatus(nil), w.statuses...)
}

func (w *captureProgressWriter) WriteBuildRef(string, string) {}

func (w *captureProgressWriter) ValidateLogSource(digest.Digest, any) bool { return true }

func (w *captureProgressWriter) ClearLogSource(any) {}

var _ progress.Writer = (*captureProgressWriter)(nil)

func policyWithDecision(decision string) *policy.Policy {
	return policy.NewPolicy(policy.Opt{
		Files: []policy.File{{
			Filename: "policy.rego",
			Data:     []byte(decision),
		}},
	})
}

func buildOptsWithCaps(caps ...apicaps.CapID) gateway.BuildOpts {
	out := make([]*apicaps.PBCap, 0, len(caps))
	for _, c := range caps {
		out = append(out, &apicaps.PBCap{
			ID:      string(c),
			Enabled: true,
		})
	}
	return gateway.BuildOpts{
		LLBCaps: pb.Caps.CapSet(out),
	}
}
