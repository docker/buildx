package workers

import (
	"context"
	"crypto/tls"
	stderrors "errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	bkconfig "github.com/moby/buildkit/cmd/buildkitd/config"
	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/util/testutil/integration"
	"github.com/pkg/errors"
)

func InitKubernetesWorker(tag string) {
	integration.Register(kubernetesWorker{tag: tag})
	integration.Register(kubernetesWorker{tag: tag, rootless: true})
}

type kubernetesWorker struct {
	tag      string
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

// KubernetesTest gives the test client and BuildKit pods the same registry
// reference while keeping the integration harness's per-test registries.
type KubernetesTest struct {
	integration.Test
}

func (test KubernetesTest) Run(t *testing.T, sb integration.Sandbox) {
	test.Test.Run(t, kubernetesSandbox{Sandbox: sb, t: t})
}

type kubernetesSandbox struct {
	integration.Sandbox
	t *testing.T
}

func (sb kubernetesSandbox) NewRegistry() (string, error) {
	host, err := sb.Sandbox.NewRegistry()
	if err != nil {
		return "", err
	}
	addr, closeRegistry, err := exposeRegistry(sb.Context(), host)
	if err != nil {
		return "", err
	}
	sb.t.Cleanup(func() { _ = closeRegistry() })
	return addr, nil
}

// BuildKit's integration registries only listen on loopback. Forward each one
// on a separate port of the disposable node, using TLS for non-local clients.
func exposeRegistry(ctx context.Context, registry string) (string, func() error, error) {
	ip := os.Getenv("TEST_HTTP_HOST")
	if ip == "" {
		return "", nil, errors.New("TEST_HTTP_HOST must be set")
	}
	cert, err := tls.LoadX509KeyPair("/kube/registry.crt", "/kube/registry.key")
	if err != nil {
		return "", nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{
		Handler: &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
			// Preserve the request Host so upload URLs point back to the node.
			r.Out.URL.Scheme = "http"
			r.Out.URL.Host = registry
			r.SetXForwarded()
		}},
		ReadHeaderTimeout: 10 * time.Second,
	}
	go srv.Serve(tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}))
	return ln.Addr().String(), srv.Close, nil
}

func (w kubernetesWorker) New(ctx context.Context, cfg *integration.BackendConfig) (integration.Backend, func() error, error) {
	if os.Getenv("KUBECONFIG") == "" {
		return nil, nil, errors.New("KUBECONFIG must point to a disposable test cluster")
	}
	cfgfile, release, err := integration.WriteConfig(cfg.DaemonConfig)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	defer os.RemoveAll(filepath.Dir(cfgfile))
	conf, err := bkconfig.LoadFile(cfgfile)
	if err != nil {
		return nil, nil, err
	}
	mirrors := conf.Registries["docker.io"].Mirrors
	if len(mirrors) != 1 {
		return nil, nil, errors.New("expected one integration mirror for docker.io")
	}
	mirror, closeMirror, err := exposeRegistry(ctx, mirrors[0])
	if err != nil {
		return nil, nil, err
	}
	name := "integration-kubernetes-" + identity.NewID()
	dir := "/tmp/buildx-" + name
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, nil, stderrors.Join(err, closeMirror())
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
		return stderrors.Join(run(ctx, "rm", "-f", name), closeMirror(), os.RemoveAll(dir))
	}

	// Use a worker label to verify the daemon actually read the mounted config.
	config := filepath.Join(dir, "buildkitd.toml")
	data := fmt.Sprintf(`[worker.oci.labels]
  buildx_test = %q
[registry."docker.io"]
  mirrors = [%q]
  ca = ["/kube/registry.crt"]
`, name, mirror)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		return nil, nil, stderrors.Join(err, closeMirror(), os.RemoveAll(dir))
	}
	args := append([]string{"create", "--bootstrap"}, KubernetesBuilderArgs(name, name, config, w.tag, w.rootless)...)
	if err := run(ctx, args...); err != nil {
		return nil, nil, stderrors.Join(err, cleanup())
	}
	return &backend{builder: name, rootless: w.rootless}, cleanup, nil
}

// KubernetesBuilderArgs keeps additional builders on the same image and mirror
// configuration as the sandbox builder.
func KubernetesBuilderArgs(name, node, config, tag string, rootless bool) []string {
	switch {
	case rootless && tag == "latest":
		tag = "rootless"
	case rootless:
		tag += "-rootless"
	}
	args := []string{
		"--name=" + name,
		"--driver=kubernetes",
		"--driver-opt=image=moby/buildkit:" + tag,
		// Also trust the mounted registry certificate on ephemeral push ports.
		"--driver-opt=env.SSL_CERT_DIR=/etc/ssl/certs:/etc/buildkit/certs/docker.io",
		"--buildkitd-config=" + config,
	}
	if node != "" {
		args = append(args, "--node="+node)
	}
	if rootless {
		args = append(args, "--driver-opt=rootless=true")
	}
	return args
}

func (w kubernetesWorker) Close() error {
	return nil
}
