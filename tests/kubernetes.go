package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/containerd/continuity/fs/fstest"
	ctxkube "github.com/docker/buildx/driver/kubernetes/context"
	"github.com/docker/buildx/driver/kubernetes/kubeclient"
	"github.com/docker/buildx/driver/kubernetes/manifest"
	"github.com/docker/buildx/driver/kubernetes/podchooser"
	"github.com/docker/buildx/tests/workers"
	"github.com/moby/buildkit/util/testutil/integration"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

var kubernetesTests = []func(t *testing.T, sb integration.Sandbox){
	testKubernetesBuildkitdConfig,
	testKubernetesLoad,
	testKubernetesQEMU,
	testKubernetesRebootstrap,
	testKubernetesBootstrapFailure,
	testKubernetesPersistentStorage,
	testKubernetesMultiNode,
	testKubernetesMultiNodeBake,
	testKubernetesReplicas,
	testKubernetesStickyLoadBalance,
	testKubernetesRandomLoadBalance,
}

func testKubernetesBuildkitdConfig(t *testing.T, sb integration.Sandbox) {
	requireKubernetesWorkerLabel(t, sb)

	// This tag only exists in the test mirror. A fallback to Docker Hub
	// must not hide a missing or unreachable mirror.
	cmd := buildxCmd(sb, withArgs("build", "--pull", "-"))
	cmd.Stdin = strings.NewReader("FROM busybox:buildx-test\nRUN true\n")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

func testKubernetesLoad(t *testing.T, sb integration.Sandbox) {
	buildAndLoadImage(t, sb, sb.Address(), withEnv("DOCKER_HOST=unix:///dockerd/docker.sock"))
}

func testKubernetesQEMU(t *testing.T, sb integration.Sandbox) {
	if os.Getenv("TEST_KUBERNETES_QEMU") != "1" {
		t.Skip("set TEST_KUBERNETES_QEMU=1 to register emulators on a disposable host")
	}
	name, remove := createKubernetesBuilder(t, sb, "qemu", "--driver-opt=qemu.install=true")
	defer remove()
	requireKubernetesWorkerLabel(t, sb, withArgs(name, "--bootstrap"))
	clients := kubernetesClients(t)
	deployment, err := clients.Deployments.Get(sb.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	pods, err := podchooser.ListRunningPods(sb.Context(), clients.Pods, deployment, nil)
	require.NoError(t, err)
	require.Len(t, pods, 1)
	pod := pods[0]
	require.Len(t, pod.Spec.InitContainers, 1)
	init := pod.Spec.InitContainers[0]
	require.Equal(t, "qemu", init.Name)
	require.NotNil(t, init.SecurityContext)
	require.NotNil(t, init.SecurityContext.Privileged)
	require.True(t, *init.SecurityContext.Privileged)
	require.Len(t, pod.Status.InitContainerStatuses, 1)
	state := pod.Status.InitContainerStatuses[0].State.Terminated
	require.NotNil(t, state)
	require.Zero(t, state.ExitCode)

	// The integration mirror's busybox:latest is native-only. Use a
	// multi-platform tag and run uname inside the target architecture.
	platform, machine := "linux/arm64", "aarch64"
	if runtime.GOARCH == "arm64" {
		platform, machine = "linux/amd64", "x86_64"
	}
	dir := tmpdir(t, fstest.CreateFile("Dockerfile", []byte(`
FROM busybox:1.36 AS probe
RUN uname -m > /machine
FROM scratch
COPY --from=probe /machine /machine
`), 0o600))
	dest := t.TempDir()
	out, err := buildCmd(sb, withArgs("--builder="+name, "--platform="+platform, "--output=type=local,dest="+dest, dir))
	require.NoError(t, err, out)
	dt, err := os.ReadFile(filepath.Join(dest, "machine"))
	require.NoError(t, err)
	require.Equal(t, machine, strings.TrimSpace(string(dt)))
}

func testKubernetesRebootstrap(t *testing.T, sb integration.Sandbox) {
	clients := kubernetesClients(t)

	// Leave the ConfigMap in place, but wait for the old pods to disappear
	// so they cannot serve the next inspect.
	propagation := metav1.DeletePropagationForeground
	err := clients.Deployments.Delete(sb.Context(), sb.Address(), metav1.DeleteOptions{PropagationPolicy: &propagation})
	require.NoError(t, err)
	err = wait.PollUntilContextTimeout(sb.Context(), time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		_, err := clients.Deployments.Get(ctx, sb.Address(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	require.NoError(t, err)

	requireKubernetesWorkerLabel(t, sb, withArgs("--bootstrap"))
}

func testKubernetesBootstrapFailure(t *testing.T, sb integration.Sandbox) {
	clients := kubernetesClients(t)
	name, remove := createKubernetesBuilder(t, sb, "retry",
		"--driver-opt=nodeselector=kubernetes.io/hostname=missing",
		"--driver-opt=timeout=2s",
	)
	out, err := inspectCmd(sb, withArgs(name, "--bootstrap"))
	deployment, getErr := clients.Deployments.Get(sb.Context(), name, metav1.GetOptions{})
	remove()
	require.Error(t, err, out)
	require.Contains(t, out, "expected 1 replicas to be ready, got 0")
	require.NoError(t, getErr)
	require.Equal(t, "missing", deployment.Spec.Template.Spec.NodeSelector["kubernetes.io/hostname"])

	// Recreating the builder could mask a leaked ConfigMap by updating it.
	_, err = clients.Deployments.Get(sb.Context(), name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "expected deployment %s to be removed, got %v", name, err)
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.ConfigMap != nil {
			err := clients.Pods.RESTClient().Get().Namespace(deployment.Namespace).
				Resource("configmaps").Name(volume.ConfigMap.Name).Do(sb.Context()).Error()
			require.True(t, apierrors.IsNotFound(err), "expected configmap %s to be removed, got %v", volume.ConfigMap.Name, err)
		}
	}

	name, remove = createKubernetesBuilder(t, sb, "retry")
	defer remove()
	requireKubernetesWorkerLabel(t, sb, withArgs(name, "--bootstrap"))
}

func testKubernetesPersistentStorage(t *testing.T, sb integration.Sandbox) {
	clients := kubernetesClients(t)
	name, remove := createKubernetesBuilder(t, sb, "pvc", "--driver-opt=persistent-volume-claim.requests.storage=1Gi")
	core := clients.Pods.RESTClient()
	var namespace, claim string
	defer func() {
		remove()
		// StatefulSet removal retains the claim. Delete only this test's data.
		if claim != "" {
			err := core.Delete().Namespace(namespace).
				Resource("persistentvolumeclaims").Name(claim).Do(sb.Context()).Error()
			require.NoError(t, err)
		}
	}()

	requireKubernetesWorkerLabel(t, sb, withArgs(name, "--bootstrap"))
	set, err := clients.StatefulSets.Get(sb.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, set.Spec.VolumeClaimTemplates, 1)
	pods, err := podchooser.ListRunningPods(sb.Context(), clients.Pods, nil, set)
	require.NoError(t, err)
	require.Len(t, pods, 1)
	pod := pods[0]
	namespace = pod.Namespace
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == set.Spec.VolumeClaimTemplates[0].Name && volume.PersistentVolumeClaim != nil {
			claim = volume.PersistentVolumeClaim.ClaimName
			break
		}
	}
	require.NotEmpty(t, claim)

	build := kubernetesCacheBuild(t, sb, name, t.TempDir())
	build("touch /cache/marker")

	// StatefulSet pods keep their names across replacements.
	err = core.Delete().Namespace(namespace).Resource("pods").Name(pod.Name).Do(sb.Context()).Error()
	require.NoError(t, err)
	err = wait.PollUntilContextTimeout(sb.Context(), time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		pods, err := podchooser.ListRunningPods(ctx, clients.Pods, nil, set)
		if err != nil {
			return false, err
		}
		return len(pods) == 1 && pods[0].UID != pod.UID, nil
	})
	require.NoError(t, err)
	build("test -f /cache/marker")
}

func testKubernetesMultiNode(t *testing.T, sb integration.Sandbox) {
	name, remove := createKubernetesBuilder(t, sb, "multi", "--platform=linux/amd64")
	defer remove()
	config := filepath.Join(buildxConfig(sb), "buildkitd.toml")
	args := workers.KubernetesBuilderArgs(name, name+"-arm64", config, buildkitTag(), sb.Rootless())
	out, err := createCmd(sb, withArgs(args...), withArgs("--append", "--platform=linux/arm64"))
	require.NoError(t, err, out)
	requireKubernetesWorkerLabel(t, sb, withArgs(name, "--bootstrap"))

	buildMultiNodeMultiTagRegistryExport(t, sb, name)

	// A single daemon can produce both manifests. Verify both nodes
	// participated in the push before starting any other builds.
	refs, err := buildxCmd(sb, withArgs("--builder="+name, "history", "ls", "--format={{.FullRef}}")).Output()
	require.NoError(t, err)
	require.Contains(t, string(refs), name+"/"+name+"/")
	require.Contains(t, string(refs), name+"/"+name+"-arm64/")

	// The combined build shares a ref across nodes. Build each platform
	// separately to check routing without requiring emulation.
	dir := tmpdir(t, fstest.CreateFile("Dockerfile", []byte("FROM scratch\n"), 0o600))
	amd64 := buildProject(t, sb, dir, withArgs("--builder="+name, "--platform=linux/amd64"))
	require.Equal(t, name, amd64.Node)
	arm64 := buildProject(t, sb, dir, withArgs("--builder="+name, "--platform=linux/arm64"))
	require.Equal(t, name+"-arm64", arm64.Node)
}

func testKubernetesMultiNodeBake(t *testing.T, sb integration.Sandbox) {
	// Omit --node on both calls. The generated endpoints must be distinct
	// even though both nodes use the same kubeconfig.
	name := sb.Address() + "-bake"
	config := filepath.Join(buildxConfig(sb), "buildkitd.toml")
	args := workers.KubernetesBuilderArgs(name, "", config, buildkitTag(), sb.Rootless())
	out, err := createCmd(sb, withArgs(args...), withArgs("--bootstrap", "--platform=linux/amd64"))
	require.NoError(t, err, out)
	defer func() {
		out, err := rmCmd(sb, withArgs(name))
		require.NoError(t, err, out)
	}()
	out, err = createCmd(sb, withArgs(args...), withArgs("--append", "--bootstrap", "--platform=linux/arm64"))
	require.NoError(t, err, out)

	dir := tmpdir(t,
		fstest.CreateFile("docker-bake.hcl", []byte(`
group "default" {
  targets = ["one", "two"]
}
target "one" {}
target "two" {}
`), 0o600),
		fstest.CreateFile("Dockerfile", []byte("FROM scratch\nARG TARGETARCH\nLABEL arch=$TARGETARCH\n"), 0o600),
	)
	mdFile := filepath.Join(dir, "metadata.json")
	out, err = bakeCmd(sb, withDir(dir), withArgs("--builder="+name, "--metadata-file="+mdFile,
		"--set=*.platform=linux/amd64,linux/arm64", "--set=*.output=type=cacheonly"))
	require.NoError(t, err, out)
	dt, err := os.ReadFile(mdFile)
	require.NoError(t, err)
	var metadata map[string]struct {
		Ref string `json:"buildx.build.ref"`
	}
	require.NoError(t, json.Unmarshal(dt, &metadata))
	var ids []string
	for _, target := range []string{"one", "two"} {
		parts := strings.Split(metadata[target].Ref, "/")
		require.Len(t, parts, 3)
		require.Equal(t, name, parts[0])
		require.NotEmpty(t, parts[2])
		ids = append(ids, parts[2])
	}
	require.NotEqual(t, ids[0], ids[1])

	// Each target should have a history record on both Deployments.
	refs, err := buildxCmd(sb, withArgs("--builder="+name, "history", "ls", "--format={{.FullRef}}")).Output()
	require.NoError(t, err)
	nodes := map[string][]string{}
	for ref := range strings.FieldsSeq(string(refs)) {
		parts := strings.Split(ref, "/")
		require.Len(t, parts, 3)
		nodes[parts[1]] = append(nodes[parts[1]], parts[2])
	}
	require.Len(t, nodes, 2)
	clients := kubernetesClients(t)
	var platforms []string
	for node, records := range nodes {
		require.ElementsMatch(t, ids, records)
		deployment, err := clients.Deployments.Get(sb.Context(), node, metav1.GetOptions{})
		require.NoError(t, err)
		platforms = append(platforms, deployment.Annotations[manifest.AnnotationPlatform])
	}
	require.ElementsMatch(t, []string{"linux/amd64", "linux/arm64"}, platforms)
	requireMultiNodeHistoryExport(t, sb, name, ids[0], ids[:1])
	requireMultiNodeHistoryExport(t, sb, name, "--all", ids)
}

func testKubernetesReplicas(t *testing.T, sb integration.Sandbox) {
	name, remove := createKubernetesBuilder(t, sb, "lb", "--driver-opt=replicas=2")
	defer remove()
	requireKubernetesReplicas(t, sb, name)
	ref := buildTestProject(t, sb, withArgs("--builder="+name))
	require.Equal(t, name, ref.Builder)

	// A single configured node should expand into two running nodes.
	out, err := buildxCmd(sb, withArgs("ls", "--format=json")).Output()
	require.NoError(t, err)
	for line := range bytes.Lines(out) {
		var b struct {
			Name    string
			Dynamic bool
			Nodes   []struct{ Status string }
		}
		require.NoError(t, json.Unmarshal(line, &b))
		if b.Name != name {
			continue
		}
		require.True(t, b.Dynamic)
		require.Len(t, b.Nodes, 2)
		for _, node := range b.Nodes {
			require.Equal(t, "running", node.Status)
		}
		return
	}
	require.Failf(t, "builder not found", "%s missing from buildx ls output:\n%s", name, out)
}

func testKubernetesStickyLoadBalance(t *testing.T, sb integration.Sandbox) {
	name, remove := createKubernetesBuilder(t, sb, "lb", "--driver-opt=replicas=2", "--driver-opt=loadbalance=sticky")
	defer remove()
	clients, deployment := requireKubernetesReplicas(t, sb, name)

	// Buildx uses the absolute context path as the sticky key.
	dir := t.TempDir()
	chooser := podchooser.StickyPodChooser{Key: dir, PodClient: clients.Pods, Deployment: deployment}
	pod, err := chooser.ChoosePod(sb.Context())
	require.NoError(t, err)
	build := kubernetesCacheBuild(t, sb, name, dir)
	build("touch /cache/marker")
	build("test -f /cache/marker")

	err = clients.Pods.RESTClient().Delete().Namespace(pod.Namespace).
		Resource("pods").Name(pod.Name).Do(sb.Context()).Error()
	require.NoError(t, err)
	err = wait.PollUntilContextTimeout(sb.Context(), time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		pods, err := podchooser.ListRunningPods(ctx, clients.Pods, deployment, nil)
		if err != nil {
			return false, err
		}
		for _, ready := range pods {
			if ready.UID == pod.UID {
				return false, nil
			}
		}
		return len(pods) > 0, nil
	})
	require.NoError(t, err)
	// Neither the other replica nor a replacement has the old pod's cache.
	build("test ! -e /cache/marker")
}

func testKubernetesRandomLoadBalance(t *testing.T, sb integration.Sandbox) {
	name, remove := createKubernetesBuilder(t, sb, "lb", "--driver-opt=replicas=2", "--driver-opt=loadbalance=random")
	defer remove()
	requireKubernetesReplicas(t, sb, name)
	builder := "--builder=" + name
	dir := bakeExecutionSuccessDir(t)
	out, err := bakeCmd(sb, withDir(dir), withArgs(builder))
	require.NoError(t, err, out)
	for _, target := range []string{"a", "b"} {
		dt, err := os.ReadFile(filepath.Join(dir, "out", target, "foo"))
		require.NoError(t, err)
		require.Equal(t, "bar", string(dt))
	}

	// Independent targets may use different replicas. Linked targets must
	// share a BuildKit client so their secret sessions remain available.
	bakeRemoteLinkedTargetSecrets(t, sb, builder)
}

// Defer removal in the test. On failure the sandbox removes BUILDX_CONFIG
// before testing runs cleanup callbacks.
func createKubernetesBuilder(t *testing.T, sb integration.Sandbox, suffix string, opts ...string) (string, func()) {
	t.Helper()
	name := sb.Address() + "-" + suffix
	config := filepath.Join(buildxConfig(sb), "buildkitd.toml")
	args := workers.KubernetesBuilderArgs(name, name, config, buildkitTag(), sb.Rootless())
	out, err := createCmd(sb, withArgs(args...), withArgs(opts...))
	require.NoError(t, err, out)
	return name, func() {
		t.Helper()
		out, err := rmCmd(sb, withArgs(name))
		require.NoError(t, err, out)
	}
}

func requireKubernetesReplicas(t *testing.T, sb integration.Sandbox, name string) (*kubeclient.Clients, *appsv1.Deployment) {
	t.Helper()
	requireKubernetesWorkerLabel(t, sb, withArgs(name, "--bootstrap"))
	clients := kubernetesClients(t)
	deployment, err := clients.Deployments.Get(sb.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, int32(2), deployment.Status.ReadyReplicas)
	return clients, deployment
}

// Run distinct commands so a layer cache hit cannot mask a lost cache mount.
func kubernetesCacheBuild(t *testing.T, sb integration.Sandbox, name, dir string) func(string) {
	return func(run string) {
		t.Helper()
		cmd := buildxCmd(sb, withArgs("build", "--builder="+name, "--pull", "-f", "-", dir))
		cmd.Stdin = strings.NewReader("FROM busybox:buildx-test\nRUN --mount=type=cache,target=/cache " + run + "\n")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
}

func kubernetesClients(t *testing.T) *kubeclient.Clients {
	t.Helper()
	cfg := ctxkube.NewKubernetesConfig("")
	namespace, _, err := cfg.Namespace()
	require.NoError(t, err)
	restConfig, err := cfg.ClientConfig()
	require.NoError(t, err)
	clients, err := kubeclient.New(restConfig, namespace)
	require.NoError(t, err)
	return clients
}

func requireKubernetesWorkerLabel(t *testing.T, sb integration.Sandbox, opts ...cmdOpt) {
	t.Helper()
	out, err := inspectCmd(sb, opts...)
	require.NoError(t, err, out)
	require.Regexp(t, `(?m)^ buildx_test: +`+regexp.QuoteMeta(sb.Address())+`$`, out)
}
