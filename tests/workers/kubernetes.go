package workers

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/util/testutil/integration"
	"github.com/pkg/errors"
)

func InitKubernetesWorker(tag string) {
	rootlessTag := tag + "-rootless"
	if tag == "latest" {
		rootlessTag = "rootless"
	}
	integration.Register(kubernetesWorker{image: "moby/buildkit:" + tag})
	integration.Register(kubernetesWorker{image: "moby/buildkit:" + rootlessTag, rootless: true})
}

type kubernetesWorker struct {
	image    string
	rootless bool
}

func (w kubernetesWorker) Name() string {
	if w.rootless {
		return "kubernetes+rootless"
	}
	return "kubernetes"
}

func (w kubernetesWorker) Rootless() bool {
	return w.rootless
}

func (w kubernetesWorker) NetNSDetached() bool {
	return false
}

func (w kubernetesWorker) New(ctx context.Context, _ *integration.BackendConfig) (integration.Backend, func() error, error) {
	if os.Getenv("KUBECONFIG") == "" {
		return nil, nil, errors.New("KUBECONFIG must point to a disposable test cluster")
	}
	name := "integration-kubernetes-" + identity.NewID()
	dir := "/tmp/buildx-" + name
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, nil, err
	}
	env := append(os.Environ(), "BUILDX_CONFIG="+dir)
	if profile := os.Getenv("GO_TEST_COVERPROFILE"); profile != "" {
		env = append(env, "GOCOVERDIR="+filepath.Join(filepath.Dir(profile), "helpers"))
	}
	run := func(ctx context.Context, args ...string) error {
		cmd := exec.CommandContext(ctx, "buildx", args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			return errors.Wrapf(err, "%s: %s", cmd, out)
		}
		return nil
	}
	cleanup := func() error {
		ctx, cancel := context.WithTimeoutCause(context.WithoutCancel(ctx), 30*time.Second, errors.New("builder removal timed out"))
		defer cancel()
		return stderrors.Join(run(ctx, "rm", "-f", name), os.RemoveAll(dir))
	}

	// Use a worker label to verify the daemon actually read the mounted config.
	config := filepath.Join(dir, "buildkitd.toml")
	data := fmt.Sprintf("[worker.oci.labels]\nbuildx_test = %q\n", name)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		return nil, nil, stderrors.Join(err, os.RemoveAll(dir))
	}
	args := []string{
		"create", "--bootstrap",
		"--name=" + name,
		"--node=" + name,
		"--driver=kubernetes",
		"--driver-opt=image=" + w.image,
		"--buildkitd-config=" + config,
	}
	if w.rootless {
		args = append(args, "--driver-opt=rootless=true")
	}
	if err := run(ctx, args...); err != nil {
		return nil, nil, stderrors.Join(err, cleanup())
	}
	return &backend{builder: name, rootless: w.rootless}, cleanup, nil
}

func (w kubernetesWorker) Close() error {
	return nil
}
