package tests

import (
	"os"
	"testing"

	"github.com/distribution/reference"
	"github.com/docker/buildx/tests/workers"
	"github.com/moby/buildkit/util/testutil/integration"
	bkworkers "github.com/moby/buildkit/util/testutil/workers"
)

func init() {
	if os.Getenv("TEST_KUBERNETES") == "1" {
		workers.InitKubernetesWorker(buildkitTag())
	} else if bkworkers.IsTestDockerd() {
		workers.InitDockerWorker()
		workers.InitDockerContainerWorker()
		workers.InitRemoteMultiNodeWorker()
	} else {
		workers.InitRemoteWorker()
	}
}

func TestIntegration(t *testing.T) {
	buildkitImage = "docker.io/moby/buildkit:" + buildkitTag()
	if os.Getenv("TEST_KUBERNETES") == "1" {
		// The integration mirror and test registries listen on the test
		// container's loopback interface, which is unreachable from pods.
		// Select self-contained tests before provisioning their builders.
		integration.Run(t, integration.TestFuncs(
			testInspect,
			testKubernetesBuildkitdConfig,
			testKubernetesRebootstrap,
			testLs,
			testDialStdio,
			testBuildNamedContextOCILayoutDigestOnly,
			testBakeLocalMulti,
			testBakeFileRelativePaths,
			testBakeDeferOutput,
			testBakeLocalExportDeleteMode,
			testBakeMetadataProvenance,
			testBakeCallCheckFlag,
			testPruneSummary,
		))
		return
	}

	var tests []func(t *testing.T, sb integration.Sandbox)
	tests = append(tests, commonTests...)
	tests = append(tests, buildTests...)
	tests = append(tests, debugTests...)
	tests = append(tests, policyBuildTests...)
	tests = append(tests, policyEvalTests...)
	tests = append(tests, policyBakeTests...)
	tests = append(tests, policyTestTests...)
	tests = append(tests, bakeTests...)
	tests = append(tests, historyTests...)
	tests = append(tests, replayTests...)
	tests = append(tests, inspectTests...)
	tests = append(tests, lsTests...)
	tests = append(tests, imagetoolsTests...)
	tests = append(tests, versionTests...)
	tests = append(tests, createTests...)
	tests = append(tests, rmTests...)
	tests = append(tests, dialstdioTests...)
	tests = append(tests, composeTests...)
	tests = append(tests, diskusageTests...)
	tests = append(tests, dapBuildTests...)
	testIntegration(t, tests...)
}

func testIntegration(t *testing.T, funcs ...func(t *testing.T, sb integration.Sandbox)) {
	mirroredImages := integration.OfficialImages("busybox:latest", "alpine:latest")
	if bkworkers.IsTestDockerd() {
		if img, ok := os.LookupEnv("TEST_BUILDKIT_IMAGE"); ok {
			ref, err := reference.ParseNormalizedNamed(img)
			if err == nil {
				buildkitImage = ref.String()
			}
		}
	}
	mirroredImages["moby/buildkit:buildx-stable-1"] = buildkitImage
	mirroredImages["docker/dockerfile-upstream:1.18.0"] = "docker.io/docker/dockerfile-upstream:1.18.0"
	mirrors := integration.WithMirroredImages(mirroredImages)

	tests := integration.TestFuncs(funcs...)
	integration.Run(t, tests, mirrors)
}
