package tests

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/continuity/fs/fstest"
	"github.com/docker/buildx/store"
	"github.com/docker/buildx/util/gitutil"
	"github.com/docker/buildx/util/gitutil/gittestutil"
	bkgitutil "github.com/moby/buildkit/util/gitutil"
	"github.com/moby/buildkit/util/testutil"
	"github.com/moby/buildkit/util/testutil/integration"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

var historyTests = []func(t *testing.T, sb integration.Sandbox){
	testHistoryExport,
	testHistoryExportFinalize,
	testHistoryExportFinalizeMultiNodeRef,
	testHistoryExportFinalizeMultiNodeAll,
	testHistoryMerge,
	testHistoryInspect,
	testHistoryLs,
	testHistoryRm,
	testHistoryLsStoppedBuilder,
	testHistoryBuildName,
}

func testHistoryExport(t *testing.T, sb integration.Sandbox) {
	ref := buildTestProject(t, sb)
	require.NotEmpty(t, ref.Ref)
	requireHistoryRef(t, sb, ref.Ref)

	outFile := path.Join(t.TempDir(), "export.dockerbuild")
	cmd := buildxCmd(sb, withArgs("history", "export", ref.Ref, "--output", outFile))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.FileExists(t, outFile)
}

func testHistoryExportFinalize(t *testing.T, sb integration.Sandbox) {
	ref := buildTestProject(t, sb)
	require.NotEmpty(t, ref.Ref)
	requireHistoryRef(t, sb, ref.Ref)

	outFile := path.Join(t.TempDir(), "export.dockerbuild")
	cmd := buildxCmd(sb, withArgs("history", "export", ref.Ref, "--finalize", "--output", outFile))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.FileExists(t, outFile)
}

func testHistoryExportFinalizeMultiNodeRef(t *testing.T, sb integration.Sandbox) {
	if !isRemoteMultiNodeWorker(sb) {
		t.Skip("only testing with remote multi-node worker")
	}

	// Both nodes can advertise both platforms. Force a solve on each node
	// so this export contains two records with the same build ref.
	updateStoredBuilder(t, sb, sb.Address(), func(ng *store.NodeGroup) {
		require.Len(t, ng.Nodes, 2)
		ng.Nodes[0].Platforms = []ocispecs.Platform{{OS: "linux", Architecture: "amd64"}}
		ng.Nodes[1].Platforms = []ocispecs.Platform{{OS: "linux", Architecture: "arm64"}}
	})

	dockerfile := filepath.Join(t.TempDir(), "Dockerfile")
	require.NoError(t, os.WriteFile(dockerfile, []byte("FROM scratch\nCOPY foo /foo\n"), 0600))
	ref := buildTestProject(t, sb, withArgs("-f", dockerfile, "--platform=linux/amd64,linux/arm64", "--output=type=cacheonly"))
	require.NotEmpty(t, ref.Ref)
	requireHistoryRef(t, sb, ref.Ref)

	outFile := path.Join(t.TempDir(), "export.dockerbuild")
	cmd := buildxCmd(sb, withArgs("history", "export", ref.Ref, "--finalize", "--output", outFile))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	out, err = buildxCmd(sb, withArgs("history", "merge", "-o", outFile, outFile, outFile)).CombinedOutput()
	require.NoError(t, err, string(out))
	out, err = os.ReadFile(outFile)
	require.NoError(t, err)
	requireMergedRecords(t, out, ref.Ref, ref.Ref)
}

func testHistoryExportFinalizeMultiNodeAll(t *testing.T, sb integration.Sandbox) {
	if !isRemoteMultiNodeWorker(sb) {
		t.Skip("only testing with remote multi-node worker")
	}

	ref := buildTestProject(t, sb, withArgs("--platform=linux/amd64,linux/arm64", "--output=type=cacheonly"))
	require.NotEmpty(t, ref.Ref)
	requireHistoryRef(t, sb, ref.Ref)

	outFile := path.Join(t.TempDir(), "export.dockerbuild")
	cmd := buildxCmd(sb, withArgs("history", "export", "--finalize", "--all", "--output", outFile))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.FileExists(t, outFile)
}

func testHistoryMerge(t *testing.T, sb integration.Sandbox) {
	dir := t.TempDir()
	var refs, inputs []string
	for range 2 {
		ref := buildTestProject(t, sb)
		require.NotEmpty(t, ref.Ref)
		file := filepath.Join(dir, ref.Ref+".dockerbuild")
		out, err := buildxCmd(sb, withArgs("history", "export", "--finalize", "-o", file, ref.Ref)).CombinedOutput()
		require.NoError(t, err, string(out))
		refs = append(refs, ref.Ref)
		inputs = append(inputs, file)
	}
	require.NotEqual(t, refs[0], refs[1])

	// Merge must work from the files alone, even with no usable builder.
	// Replacing the first input also exercises the atomic output path.
	require.NoError(t, os.Chmod(inputs[0], 0664))
	cmd := buildxCmd(sb, withArgs("history", "merge", "--builder=missing-builder", "-o", inputs[0]), withArgs(inputs...))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	info, err := os.Stat(inputs[0])
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0664), info.Mode().Perm())
	out, err = os.ReadFile(inputs[0])
	require.NoError(t, err)
	requireMergedRecords(t, out, refs[0], refs[1])
}

func requireMergedRecords(t *testing.T, out []byte, firstRef, secondRef string) {
	t.Helper()
	files, err := testutil.ReadTarToMap(out, true)
	require.NoError(t, err)
	readJSON := func(name string, dst any) {
		t.Helper()
		require.Contains(t, files, name)
		require.NoError(t, json.Unmarshal(files[name].Data, dst))
	}
	blobPath := func(desc ocispecs.Descriptor) string {
		return path.Join(ocispecs.ImageBlobsDir, desc.Digest.Algorithm().String(), desc.Digest.Encoded())
	}
	var root, records ocispecs.Index
	readJSON(ocispecs.ImageIndexFile, &root)
	require.Len(t, root.Manifests, 1)
	readJSON(blobPath(root.Manifests[0]), &records)
	require.Len(t, records.Manifests, 2)
	require.NotEqual(t, records.Manifests[0].Digest, records.Manifests[1].Digest)
	for i, ref := range []string{firstRef, secondRef} {
		desc := records.Manifests[i]
		var manifest ocispecs.Manifest
		readJSON(blobPath(desc), &manifest)
		for _, layer := range manifest.Layers {
			require.Contains(t, files, blobPath(layer))
		}
		var record struct{ Ref string }
		readJSON(blobPath(manifest.Config), &record)
		require.Equal(t, ref, record.Ref)
		require.Equal(t, record.Ref, desc.Annotations["vnd.buildkit.history.reference"])
	}
}

func testHistoryInspect(t *testing.T, sb integration.Sandbox) {
	ref := buildTestProject(t, sb)
	require.NotEmpty(t, ref.Ref)

	cmd := buildxCmd(sb, withArgs("history", "inspect", ref.Ref, "--format=json"))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	type recT struct {
		Name              string
		Ref               string
		Context           string
		Dockerfile        string
		StartedAt         *time.Time
		CompletedAt       *time.Time
		Duration          time.Duration
		Status            string
		NumCompletedSteps int32
		NumTotalSteps     int32
		NumCachedSteps    int32
	}
	var rec recT
	err = json.Unmarshal(out, &rec)
	require.NoError(t, err)
	require.Equal(t, ref.Ref, rec.Ref)
	require.NotEmpty(t, rec.Name)
}

func testHistoryLs(t *testing.T, sb integration.Sandbox) {
	ref := buildTestProject(t, sb)
	require.NotEmpty(t, ref.Ref)

	rec := requireHistoryRecord(t, sb, ref.String())
	require.Equal(t, ref.String(), rec.Ref)
	require.NotEmpty(t, rec.Name)
}

func testHistoryRm(t *testing.T, sb integration.Sandbox) {
	ref := buildTestProject(t, sb)
	require.NotEmpty(t, ref.Ref)

	cmd := buildxCmd(sb, withArgs("history", "rm", ref.Ref))
	out, err := cmd.Output()
	require.NoError(t, err, string(out))
}

func testHistoryLsStoppedBuilder(t *testing.T, sb integration.Sandbox) {
	if !isDockerContainerWorker(sb) {
		t.Skip("only testing with docker-container worker")
	}

	var builderName string
	t.Cleanup(func() {
		if builderName == "" {
			return
		}
		out, err := rmCmd(sb, withArgs(builderName))
		require.NoError(t, err, out)
	})

	out, err := createCmd(sb, withArgs("--driver", "docker-container"))
	require.NoError(t, err, out)
	builderName = strings.TrimSpace(out)

	ref := buildTestProject(t, sb)
	require.NotEmpty(t, ref.Ref)

	cmd := buildxCmd(sb, withArgs("stop", builderName))
	bout, err := cmd.CombinedOutput()
	require.NoError(t, err, string(bout))

	cmd = buildxCmd(sb, withArgs("history", "ls", "--builder="+builderName, "--filter=ref="+ref.Ref, "--format=json"))
	bout, err = cmd.CombinedOutput()
	require.NoError(t, err, string(bout))
}

func testHistoryBuildName(t *testing.T, sb integration.Sandbox) {
	t.Run("override", func(t *testing.T) {
		dir := createTestProject(t)
		out, err := buildCmd(sb, withArgs("--build-arg=BUILDKIT_BUILD_NAME=foobar", "--metadata-file", filepath.Join(dir, "md.json"), dir))
		require.NoError(t, err, out)

		dt, err := os.ReadFile(filepath.Join(dir, "md.json"))
		require.NoError(t, err)

		type mdT struct {
			BuildRef string `json:"buildx.build.ref"`
		}
		var md mdT
		err = json.Unmarshal(dt, &md)
		require.NoError(t, err)

		refParts := strings.Split(md.BuildRef, "/")
		require.Len(t, refParts, 3)

		rec := requireHistoryRecord(t, sb, md.BuildRef)
		require.Equal(t, md.BuildRef, rec.Ref)
		require.Equal(t, "foobar", rec.Name)
	})

	t.Run("git query", func(t *testing.T) {
		dockerfile := []byte(`
FROM busybox:latest
COPY foo /foo
`)
		dir := tmpdir(
			t,
			fstest.CreateFile("Dockerfile", dockerfile, 0600),
			fstest.CreateFile("foo", []byte("foo"), 0600),
		)
		dirDest := t.TempDir()

		git, err := gitutil.New(bkgitutil.WithDir(dir))
		require.NoError(t, err)

		gittestutil.GitInit(git, t)
		gittestutil.GitAdd(git, t, "Dockerfile", "foo")
		gittestutil.GitCommit(git, t, "initial commit")
		addr := gittestutil.GitServeHTTP(git, t)

		out, err := buildCmd(sb, withDir(dir),
			withArgs("--output=type=local,dest="+dirDest, "--metadata-file", filepath.Join(dir, "md.json"), addr+"?ref=main"),
			withEnv("BUILDX_SEND_GIT_QUERY_AS_INPUT=true"),
		)
		require.NoError(t, err, out)
		require.FileExists(t, filepath.Join(dirDest, "foo"))

		dt, err := os.ReadFile(filepath.Join(dir, "md.json"))
		require.NoError(t, err)

		type mdT struct {
			BuildRef string `json:"buildx.build.ref"`
		}
		var md mdT
		err = json.Unmarshal(dt, &md)
		require.NoError(t, err)

		refParts := strings.Split(md.BuildRef, "/")
		require.Len(t, refParts, 3)

		rec := requireHistoryRecord(t, sb, md.BuildRef)
		require.Equal(t, md.BuildRef, rec.Ref)
		require.Equal(t, addr+"#main", rec.Name)
	})

	t.Run("bake git", func(t *testing.T) {
		bakefile := []byte(`
target "default" {
	dockerfile-inline = <<EOT
FROM scratch
COPY foo /foo
EOT
}
`)
		dir := tmpdir(
			t,
			fstest.CreateFile("docker-bake.hcl", bakefile, 0600),
			fstest.CreateFile("foo", []byte("foo"), 0600),
		)
		dirDest := t.TempDir()

		git, err := gitutil.New(bkgitutil.WithDir(dir))
		require.NoError(t, err)

		gittestutil.GitInit(git, t)
		gittestutil.GitAdd(git, t, "docker-bake.hcl", "foo")
		gittestutil.GitCommit(git, t, "initial commit")
		addr := gittestutil.GitServeHTTP(git, t)

		out, err := bakeCmd(sb, withDir(dir),
			withArgs(addr, "--set", "*.output=type=local,dest="+dirDest, "--metadata-file", filepath.Join(dir, "md.json")),
		)
		require.NoError(t, err, out)
		require.FileExists(t, filepath.Join(dirDest, "foo"))

		dt, err := os.ReadFile(filepath.Join(dir, "md.json"))
		require.NoError(t, err)

		type mdT struct {
			Default struct {
				BuildRef string `json:"buildx.build.ref"`
			} `json:"default"`
		}
		var md mdT
		err = json.Unmarshal(dt, &md)
		require.NoError(t, err)

		refParts := strings.Split(md.Default.BuildRef, "/")
		require.Len(t, refParts, 3)

		rec := requireHistoryRecord(t, sb, md.Default.BuildRef)
		require.Equal(t, md.Default.BuildRef, rec.Ref)
		require.Equal(t, addr, rec.Name)
	})
}

type buildRef struct {
	Builder string
	Node    string
	Ref     string
}

func (b buildRef) String() string {
	return b.Builder + "/" + b.Node + "/" + b.Ref
}

func buildTestProject(t *testing.T, sb integration.Sandbox, opts ...cmdOpt) buildRef {
	dir := createTestProject(t)
	opts = append(opts, withArgs("--metadata-file", filepath.Join(dir, "md.json"), dir))
	out, err := buildCmd(sb, opts...)
	require.NoError(t, err, out)

	dt, err := os.ReadFile(filepath.Join(dir, "md.json"))
	require.NoError(t, err)

	type mdT struct {
		BuildRef string `json:"buildx.build.ref"`
	}
	var md mdT
	err = json.Unmarshal(dt, &md)
	require.NoError(t, err)

	refParts := strings.Split(md.BuildRef, "/")
	require.Len(t, refParts, 3)

	return buildRef{
		Builder: refParts[0],
		Node:    refParts[1],
		Ref:     refParts[2],
	}
}

func requireHistoryRef(t *testing.T, sb integration.Sandbox, ref string) {
	cmd := buildxCmd(sb, withArgs("history", "ls", "--format={{.Ref}}"))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	var matches int
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == ref {
			matches++
		}
	}
	require.GreaterOrEqual(t, matches, 1)
}

type historyLsRecord struct {
	Ref            string     `json:"ref"`
	Name           string     `json:"name"`
	Status         string     `json:"status"`
	CreatedAt      *time.Time `json:"created_at"`
	CompletedAt    *time.Time `json:"completed_at"`
	TotalSteps     int32      `json:"total_steps"`
	CompletedSteps int32      `json:"completed_steps"`
	CachedSteps    int32      `json:"cached_steps"`
}

func requireHistoryRecord(t *testing.T, sb integration.Sandbox, ref string, opts ...cmdOpt) historyLsRecord {
	cmd := buildxCmd(sb, append(opts, withArgs("history", "ls", "--format=json"))...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var rec historyLsRecord
		err := json.Unmarshal([]byte(line), &rec)
		require.NoError(t, err)
		if rec.Ref == ref {
			return rec
		}
	}

	require.Failf(t, "history record not found", "ref %q was not found in history ls output:\n%s", ref, string(out))
	return historyLsRecord{}
}
