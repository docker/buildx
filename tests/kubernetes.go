package tests

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	ctxkube "github.com/docker/buildx/driver/kubernetes/context"
	"github.com/docker/buildx/driver/kubernetes/kubeclient"
	"github.com/docker/buildx/driver/kubernetes/podchooser"
	"github.com/docker/buildx/tests/workers"
	"github.com/moby/buildkit/util/testutil/integration"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

var kubernetesTests = []func(t *testing.T, sb integration.Sandbox){
	testKubernetesBuildkitdConfig,
	testKubernetesRebootstrap,
	testKubernetesPersistentStorage,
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

func testKubernetesPersistentStorage(t *testing.T, sb integration.Sandbox) {
	clients := kubernetesClients(t)
	name := sb.Address() + "-pvc"
	config := filepath.Join(buildxConfig(sb), "buildkitd.toml")
	args := workers.KubernetesBuilderArgs(name, config, buildkitTag(), sb.Rootless())
	args = append(args, "--driver-opt=persistent-volume-claim.requests.storage=1Gi")
	out, err := createCmd(sb, withArgs(args...))
	require.NoError(t, err, out)

	core := clients.Pods.RESTClient()
	var namespace, claim string
	defer func() {
		out, err := rmCmd(sb, withArgs(name))
		require.NoError(t, err, out)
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

	// Pull through the TLS mirror and run distinct commands so a layer cache
	// hit cannot mask a lost cache mount.
	build := func(run string) {
		t.Helper()
		cmd := buildxCmd(sb, withArgs("build", "--builder="+name, "--pull", "-"))
		cmd.Stdin = strings.NewReader("FROM busybox:buildx-test\nRUN --mount=type=cache,target=/cache " + run + "\n")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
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
