package tests

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/docker/buildx/driver"
	"github.com/docker/buildx/driver/bkimage"
	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/util/testutil/integration"
	"github.com/stretchr/testify/require"
)

func createCmd(sb integration.Sandbox, opts ...cmdOpt) (string, error) {
	opts = append([]cmdOpt{withArgs("create")}, opts...)
	cmd := buildxCmd(sb, opts...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

var createTests = []func(t *testing.T, sb integration.Sandbox){
	testCreateMemoryLimit,
	testCreateRestartAlways,
	testCreateCopiesBuildkitdConfigFiles,
	testCreateRemoteContainer,
	testCreateRemoteTCP,
	testCreateWithProvenanceGHA,
	testCreateCustomImageWithDefaultPolicy,
}

func testCreateMemoryLimit(t *testing.T, sb integration.Sandbox) {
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

	out, err := createCmd(sb, withArgs("--driver", "docker-container", "--driver-opt", "network=host", "--driver-opt", "memory=1g"))
	require.NoError(t, err, out)
	builderName = strings.TrimSpace(out)
}

func testCreateRestartAlways(t *testing.T, sb integration.Sandbox) {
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

	out, err := createCmd(sb, withArgs("--driver", "docker-container", "--driver-opt", "restart-policy=always"))
	require.NoError(t, err, out)
	builderName = strings.TrimSpace(out)
}

func testCreateCopiesBuildkitdConfigFiles(t *testing.T, sb integration.Sandbox) {
	if !isDockerContainerWorker(sb) {
		t.Skip("only testing with docker-container worker")
	}

	const caContent = "ca certificate\n"

	var builderName string
	t.Cleanup(func() {
		if builderName == "" {
			return
		}
		out, err := rmCmd(sb, withArgs(builderName))
		require.NoError(t, err, out)
	})

	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(caPath, []byte(caContent), 0o644))

	buildkitdConfPath := filepath.Join(dir, "buildkitd.toml")
	buildkitdConf := fmt.Sprintf(`[registry."example.com"]
ca=[%s]
`, strconv.Quote(caPath))
	require.NoError(t, os.WriteFile(buildkitdConfPath, []byte(buildkitdConf), 0o644))

	out, err := createCmd(sb, withArgs("--driver", "docker-container", "--buildkitd-config="+buildkitdConfPath))
	require.NoError(t, err, out)
	builderName = strings.TrimSpace(out)

	out, err = inspectCmd(sb, withArgs(builderName, "--bootstrap"))
	require.NoError(t, err, out)

	container := fmt.Sprintf("%s0", driver.BuilderName(builderName))
	require.Equal(t, []byte(caContent), dockerCpFile(t, sb, container, "/etc/buildkit/certs/example.com/ca.pem"))
	require.Contains(t, string(dockerCpFile(t, sb, container, "/etc/buildkit/buildkitd.toml")), "/etc/buildkit/certs/example.com/ca.pem")
}

func testCreateRemoteContainer(t *testing.T, sb integration.Sandbox) {
	if !isDockerWorker(sb) {
		t.Skip("only testing with docker workers")
	}

	ctnBuilderName := "ctn-builder-" + identity.NewID()
	remoteBuilderName := "remote-builder-" + identity.NewID()
	var hasCtnBuilder, hasRemoteBuilder bool
	t.Cleanup(func() {
		if hasCtnBuilder {
			out, err := rmCmd(sb, withArgs(ctnBuilderName))
			require.NoError(t, err, out)
		}
		if hasRemoteBuilder {
			out, err := rmCmd(sb, withArgs(remoteBuilderName))
			require.NoError(t, err, out)
		}
	})

	out, err := createCmd(sb, withArgs("--driver", "docker-container", "--name", ctnBuilderName))
	require.NoError(t, err, out)
	hasCtnBuilder = true

	out, err = inspectCmd(sb, withArgs("--bootstrap", ctnBuilderName))
	require.NoError(t, err, out)

	cmd := dockerCmd(sb, withArgs("container", "inspect", fmt.Sprintf("%s0", driver.BuilderName(ctnBuilderName))))
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run())

	out, err = createCmd(sb, withArgs("--driver", "remote", "--name", remoteBuilderName, fmt.Sprintf("docker-container://%s0", driver.BuilderName(ctnBuilderName))))
	require.NoError(t, err, out)
	hasRemoteBuilder = true

	out, err = inspectCmd(sb, withArgs(remoteBuilderName))
	require.NoError(t, err, out)

	for line := range strings.SplitSeq(out, "\n") {
		if v, ok := strings.CutPrefix(line, "Status:"); ok {
			require.Equal(t, "running", strings.TrimSpace(v))
			return
		}
	}
	require.Fail(t, "remote builder is not running")
}

func testCreateRemoteTCP(t *testing.T, sb integration.Sandbox) {
	if !isDockerContainerWorker(sb) {
		t.Skip("requires the docker-container worker's BuildKit image and Docker daemon")
	}

	// Use the image already pulled by the worker. Only expose BuildKit to
	// the test client on the disposable daemon's loopback interface.
	cmd := dockerCmd(sb, withArgs("run", "-d", "--privileged", "-p", "127.0.0.1::1234",
		bkimage.DefaultImage, "--addr", "tcp://0.0.0.0:1234"))
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	require.NoError(t, err)
	id := strings.TrimSpace(string(out))
	defer func() {
		out, err := dockerCmd(sb, withArgs("rm", "-fv", id)).CombinedOutput()
		require.NoError(t, err, string(out))
	}()

	addr, err := dockerCmd(sb, withArgs("port", id, "1234/tcp")).Output()
	require.NoError(t, err)
	name := "remote-tcp-" + identity.NewID()
	result, err := createCmd(sb, withArgs("--driver=remote", "--name="+name, "--bootstrap", "tcp://"+strings.TrimSpace(string(addr))))
	require.NoError(t, err, result)
	defer func() {
		out, err := rmCmd(sb, withArgs(name))
		require.NoError(t, err, out)
	}()
	buildAndLoadImage(t, sb, name)
}

func testCreateCustomImageWithDefaultPolicy(t *testing.T, sb integration.Sandbox) {
	if !isDockerContainerWorker(sb) {
		t.Skip("only testing with docker-container worker")
	}

	customImage := "localhost:1/buildx-test/custom-buildkit:" + identity.NewID()
	var builderName string

	cmd := dockerCmd(sb, withArgs("image", "tag", bkimage.DefaultImage, customImage))
	dt, err := cmd.CombinedOutput()
	require.NoError(t, err, string(dt))

	t.Cleanup(func() {
		if builderName != "" {
			out, err := rmCmd(sb, withArgs(builderName))
			require.NoError(t, err, out)
		}
		cmd := dockerCmd(sb, withArgs("image", "rm", customImage))
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	})

	// images outside the managed moby/buildkit repository pass through the
	// default policy, so bootstrapping a builder from a custom local image
	// needs no opt-out or registry access.
	out, err := createCmd(sb,
		withArgs("--driver", "docker-container", "--driver-opt", "image="+customImage),
		withEnv("BUILDX_DEFAULT_POLICY=1"),
	)
	require.NoError(t, err, out)
	builderName = strings.TrimSpace(out)

	cmd = buildxCmd(sb, withArgs("inspect", builderName, "--bootstrap"), withEnv("BUILDX_DEFAULT_POLICY=1"))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), stderr.String())
	require.Contains(t, stderr.String(), "using local image "+customImage)
}

func testCreateWithProvenanceGHA(t *testing.T, sb integration.Sandbox) {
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

	ghep := filepath.Join(t.TempDir(), "event.json")
	require.NoError(t, os.WriteFile(ghep, []byte(`{"test":{"foo":"bar"}}`), 0644))

	out, err := createCmd(sb,
		withArgs("--driver", "docker-container"),
		withEnv("GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=push", "GITHUB_EVENT_PATH="+ghep),
	)
	require.NoError(t, err, out)
	builderName = strings.TrimSpace(out)

	out, err = inspectCmd(sb, withArgs(builderName, "--bootstrap"))
	require.NoError(t, err, out)
}

func dockerCpFile(t *testing.T, sb integration.Sandbox, container, src string) []byte {
	t.Helper()

	var stdout, stderr bytes.Buffer
	cmd := dockerCmd(sb, withArgs("cp", container+":"+src, "-"))
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), stderr.String())

	tr := tar.NewReader(&stdout)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if hdr.FileInfo().IsDir() {
			continue
		}
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		if path.Base(hdr.Name) == path.Base(src) {
			return body
		}
	}
	require.Failf(t, "file not found in docker cp output", "expected %s", src)
	return nil
}
