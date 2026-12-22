package docker

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/docker/buildx/driver"
	"github.com/docker/buildx/driver/bkimage"
	"github.com/docker/buildx/util/confutil"
	"github.com/docker/buildx/util/ghutil"
	"github.com/docker/buildx/util/imagetools"
	"github.com/docker/buildx/util/progress"
	"github.com/docker/buildx/util/sourcemeta"
	"github.com/docker/cli/cli/context/docker"
	contextstore "github.com/docker/cli/cli/context/store"
	"github.com/docker/cli/opts"
	"github.com/moby/buildkit/client"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	dockerclient "github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/security"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
)

const (
	volumeStateSuffix      = "_state"
	buildkitdConfigFile    = "buildkitd.toml"
	buildkitdStartupWindow = 20 * time.Second
	buildkitdReadyTimeout  = 20 * time.Second
)

type Driver struct {
	driver.InitConfig
	factory driver.Factory

	// if you add fields, remember to update docs:
	// https://github.com/docker/docs/blob/main/content/build/drivers/docker-container.md
	netMode             string
	image               string
	allowUntrustedImage bool
	memory              opts.MemBytes
	memorySwap          opts.MemSwapBytes
	cpuQuota            int64
	cpuPeriod           int64
	cpuShares           int64
	cpusetCpus          string
	cpusetMems          string
	cgroupParent        string
	restartPolicy       container.RestartPolicy
	env                 []string
	defaultLoad         bool
	gpus                []container.DeviceRequest
	writeProvenanceGHA  bool
}

func (d *Driver) IsMobyDriver() bool {
	return false
}

func (d *Driver) Config() driver.InitConfig {
	return d.InitConfig
}

func (d *Driver) Bootstrap(ctx context.Context, l progress.Logger) error {
	return progress.Wrap("[internal] booting buildkit", l, func(sub progress.SubLogger) error {
		_, err := d.DockerAPI.ContainerInspect(ctx, d.Name, dockerclient.ContainerInspectOptions{})
		if err != nil {
			if cerrdefs.IsNotFound(err) {
				return d.create(ctx, sub)
			}
			return err
		}
		return sub.Wrap("starting container "+d.Name, func() error {
			if err := d.start(ctx); err != nil {
				return err
			}
			return d.wait(ctx, sub)
		})
	})
}

func (d *Driver) create(ctx context.Context, l progress.SubLogger) error {
	imageName := bkimage.DefaultImage
	if d.image != "" {
		imageName = d.image
	}

	imageRef := imageName
	pullErr := l.Wrap("pulling image "+imageRef, func() error {
		ra, err := imagetools.RegistryAuthForRef(imageRef, d.Auth)
		if err != nil {
			return err
		}
		resp, err := d.DockerAPI.ImagePull(ctx, imageRef, dockerclient.ImagePullOptions{
			RegistryAuth: ra,
		})
		if err != nil {
			return err
		}
		return resp.Wait(ctx)
	})
	image, inspectErr := d.DockerAPI.ImageInspect(ctx, imageRef)
	if inspectErr != nil {
		if pullErr != nil {
			return pullErr
		}
		return errors.Wrapf(inspectErr, "failed to inspect pulled image %s", imageRef)
	}

	imageName = imageRef
	if image.Descriptor != nil && d.ImageVerifier != nil && !d.allowUntrustedImage {
		named, err := reference.ParseNormalizedNamed(imageRef)
		if err != nil {
			return errors.Wrapf(err, "failed to parse image reference %s", imageRef)
		}
		if named.Name() == bkimage.TrustedRepo {
			if _, canonical := named.(reference.Canonical); !canonical {
				named = reference.TagNameOnly(named)
			}
			pinned, err := reference.WithDigest(named, image.Descriptor.Digest)
			if err != nil {
				return errors.Wrapf(err, "failed to construct image reference for %s", imageRef)
			}
			imageName = pinned.String()
		}
	}

	// Policy verification requires the immutable descriptor exposed by the
	// containerd image store. Classic-store images are allowed without it.
	if image.Descriptor != nil {
		var err error
		imageName, err = d.verifiedImageRef(ctx, l, imageName)
		if err != nil {
			return err
		}
	}
	if pullErr != nil {
		if err := l.Wrap("using local image "+imageName, func() error { return nil }); err != nil {
			return err
		}
	}

	cfg := &container.Config{
		Image: imageName,
		Env:   d.env,
	}
	cfg.Cmd = getBuildkitFlags(d.InitConfig)

	useInit := true // let it cleanup exited processes created by BuildKit's container API
	return l.Wrap("creating container "+d.Name, func() error {
		hc := &container.HostConfig{
			Privileged:    true,
			RestartPolicy: d.restartPolicy,
			Init:          &useInit,
		}

		mounts := []mount.Mount{
			{
				Type:   mount.TypeVolume,
				Source: d.Name + volumeStateSuffix,
				Target: confutil.DefaultBuildKitStateDir,
			},
		}

		if d.writeProvenanceGHA {
			if ghactx, err := ghutil.GithubActionsContext(); err != nil {
				return err
			} else if ghactx != nil {
				if d.Files == nil {
					d.Files = make(map[string][]byte)
				}
				d.Files["provenance.d/github_actions_context.json"] = ghactx
			}
		}

		// Mount WSL libaries if running in WSL environment and Docker context
		// is a local socket as requesting GPU on container builder creation
		// is not enough when generating the CDI specification for GPU devices.
		// https://github.com/docker/buildx/pull/3320
		if os.Getenv("WSL_DISTRO_NAME") != "" && hasLocalSocketEndpoint(d.EndpointAddr, d.ContextStore) {
			wslLibPath := "/usr/lib/wsl"
			if st, err := os.Stat(wslLibPath); err == nil && st.IsDir() {
				mounts = append(mounts, mount.Mount{
					Type:     mount.TypeBind,
					Source:   wslLibPath,
					Target:   wslLibPath,
					ReadOnly: true,
				})
			}
		}
		hc.Mounts = mounts

		if d.netMode != "" {
			hc.NetworkMode = container.NetworkMode(d.netMode)
		}
		if d.memory != 0 {
			hc.Memory = int64(d.memory)
		}
		if d.memorySwap != 0 {
			hc.MemorySwap = int64(d.memorySwap)
		}
		if d.cpuQuota != 0 {
			hc.CPUQuota = d.cpuQuota
		}
		if d.cpuPeriod != 0 {
			hc.CPUPeriod = d.cpuPeriod
		}
		if d.cpuShares != 0 {
			hc.CPUShares = d.cpuShares
		}
		if d.cpusetCpus != "" {
			hc.CpusetCpus = d.cpusetCpus
		}
		if d.cpusetMems != "" {
			hc.CpusetMems = d.cpusetMems
		}
		if len(d.gpus) > 0 && d.hasGPUCapability(ctx, cfg.Image, d.gpus) {
			hc.DeviceRequests = d.gpus
		}
		if resp, err := d.DockerAPI.Info(ctx, dockerclient.InfoOptions{}); err == nil {
			if resp.Info.CgroupDriver == "cgroupfs" {
				// Place all buildkit containers inside this cgroup by default so limits can be attached
				// to all build activity on the host.
				hc.CgroupParent = "/docker/buildx"
				if d.cgroupParent != "" {
					hc.CgroupParent = d.cgroupParent
				}
			}

			for _, f := range security.DecodeOptions(resp.Info.SecurityOptions) {
				if f.Name == "userns" {
					hc.UsernsMode = "host"
					break
				}
			}
		}
		_, err := d.DockerAPI.ContainerCreate(ctx, dockerclient.ContainerCreateOptions{
			Config:     cfg,
			HostConfig: hc,
			Name:       d.Name,
		})
		if err != nil && !cerrdefs.IsConflict(err) {
			return err
		}
		if err == nil {
			if err := d.copyToContainer(ctx, d.Files); err != nil {
				return err
			}
			if err := d.start(ctx); err != nil {
				return err
			}
		}
		return d.wait(ctx, l)
	})
}

// verifiedImageRef evaluates ref against the builtin default policy and
// returns the canonical reference carrying the digest that verification
// resolved. Source metadata is resolved through the BuildKit embedded in the
// Docker daemon that hosts the builder, so registry access follows the
// daemon configuration. The reference is returned unchanged when the policy
// does not apply to it: policy disabled, allow-untrusted-image set, the
// image pinned by digest without a tag, or an image outside the managed
// moby/buildkit repository (which the default policy passes through).
func (d *Driver) verifiedImageRef(ctx context.Context, l progress.SubLogger, ref string) (string, error) {
	if d.ImageVerifier == nil || d.allowUntrustedImage {
		return ref, nil
	}

	c, err := d.buildkitClient(ctx)
	if err != nil {
		return "", errors.Wrap(err, "failed to connect to BuildKit for image verification")
	}
	defer c.Close()
	mr := sourcemeta.NewResolver(c)
	defer mr.Close()

	pinned, applied, err := driver.VerifyImageRef(ctx, l, ref, d.daemonPlatform(ctx), mr, d.ImageVerifier)
	if err != nil {
		if !applied {
			return "", err
		}
		return "", errors.Wrapf(err, "failed to verify image %s", ref)
	}
	if !applied {
		return ref, nil
	}
	return pinned, nil
}

// buildkitClient returns a client to the BuildKit embedded in the Docker
// daemon that hosts the builder container.
func (d *Driver) buildkitClient(ctx context.Context) (*client.Client, error) {
	return client.New(ctx, "",
		client.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return d.DockerAPI.DialHijack(ctx, "/grpc", "h2c", d.DialMeta)
		}),
		client.WithSessionDialer(func(ctx context.Context, proto string, meta map[string][]string) (net.Conn, error) {
			return d.DockerAPI.DialHijack(ctx, "/session", proto, meta)
		}),
	)
}

// daemonPlatform returns the platform of the images the daemon pulls,
// falling back to the client platform when daemon info is unavailable.
func (d *Driver) daemonPlatform(ctx context.Context) *ocispecs.Platform {
	if resp, err := d.DockerAPI.Info(ctx, dockerclient.InfoOptions{}); err == nil {
		if p, err := platforms.Parse(resp.Info.OSType + "/" + resp.Info.Architecture); err == nil {
			return &p
		}
	}
	p := platforms.Normalize(platforms.DefaultSpec())
	return &p
}

func (d *Driver) wait(ctx context.Context, l progress.SubLogger) error {
	try := 1
	for {
		bufStdout := &bytes.Buffer{}
		bufStderr := &bytes.Buffer{}
		if err := d.run(ctx, []string{"buildctl", "debug", "workers"}, bufStdout, bufStderr); err != nil {
			if try > 15 {
				d.copyLogs(context.TODO(), l)
				if bufStdout.Len() != 0 {
					l.Log(1, bufStdout.Bytes())
				}
				if bufStderr.Len() != 0 {
					l.Log(2, bufStderr.Bytes())
				}
				return err
			}
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(time.Duration(try*120) * time.Millisecond):
				try++
				continue
			}
		}
		return nil
	}
}

func (d *Driver) copyLogs(ctx context.Context, l progress.SubLogger) error {
	rc, err := d.DockerAPI.ContainerLogs(ctx, d.Name, dockerclient.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true,
	})
	if err != nil {
		return err
	}
	stdout := &logWriter{logger: l, stream: 1}
	stderr := &logWriter{logger: l, stream: 2}
	if _, err := stdcopy.StdCopy(stdout, stderr, rc); err != nil {
		return err
	}
	return rc.Close()
}

func (d *Driver) copyToContainer(ctx context.Context, files map[string][]byte) error {
	srcArchive, err := tarConfigFiles(files)
	if err != nil {
		return err
	}
	defer srcArchive.Close()

	_, err = d.DockerAPI.CopyToContainer(ctx, d.Name, dockerclient.CopyToContainerOptions{
		DestinationPath: path.Dir(confutil.DefaultBuildKitConfigDir),
		Content:         srcArchive,
	})
	return err
}

func (d *Driver) exec(ctx context.Context, cmd []string) (string, net.Conn, error) {
	response, err := d.DockerAPI.ExecCreate(ctx, d.Name, dockerclient.ExecCreateOptions{
		Cmd:          cmd,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return "", nil, err
	}

	execID := response.ID
	if execID == "" {
		return "", nil, errors.New("exec ID empty")
	}

	resp, err := d.DockerAPI.ExecAttach(ctx, execID, dockerclient.ExecAttachOptions{})
	if err != nil {
		return "", nil, err
	}
	return execID, resp.Conn, nil
}

func (d *Driver) run(ctx context.Context, cmd []string, stdout, stderr io.Writer) (err error) {
	id, conn, err := d.exec(ctx, cmd)
	if err != nil {
		return err
	}
	if _, err := stdcopy.StdCopy(stdout, stderr, conn); err != nil {
		return err
	}
	conn.Close()
	resp, err := d.DockerAPI.ExecInspect(ctx, id, dockerclient.ExecInspectOptions{})
	if err != nil {
		return err
	}
	if resp.ExitCode != 0 {
		return errors.Errorf("exit code %d", resp.ExitCode)
	}
	return nil
}

func (d *Driver) start(ctx context.Context) error {
	_, err := d.DockerAPI.ContainerStart(ctx, d.Name, dockerclient.ContainerStartOptions{})
	return err
}

func (d *Driver) Info(ctx context.Context) (*driver.Info, error) {
	res, err := d.DockerAPI.ContainerInspect(ctx, d.Name, dockerclient.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return &driver.Info{
				Status: driver.Inactive,
			}, nil
		}
		return nil, err
	}

	if res.Container.State.Running {
		return &driver.Info{
			Status: driver.Running,
		}, nil
	}

	return &driver.Info{
		Status: driver.Stopped,
	}, nil
}

func (d *Driver) Version(ctx context.Context) (string, error) {
	bufStdout := &bytes.Buffer{}
	bufStderr := &bytes.Buffer{}
	if err := d.run(ctx, []string{"buildkitd", "--version"}, bufStdout, bufStderr); err != nil {
		if bufStderr.Len() > 0 {
			return "", errors.Wrap(err, bufStderr.String())
		}
		return "", err
	}
	version := strings.Fields(bufStdout.String())
	if len(version) != 4 {
		return "", errors.Errorf("unexpected version format: %s", bufStdout.String())
	}
	return version[2], nil
}

func (d *Driver) Stop(ctx context.Context, force bool) error {
	info, err := d.Info(ctx)
	if err != nil {
		return err
	}
	if info.Status == driver.Running {
		_, err = d.DockerAPI.ContainerStop(ctx, d.Name, dockerclient.ContainerStopOptions{})
		return err
	}
	return nil
}

func (d *Driver) Rm(ctx context.Context, force, rmVolume, rmDaemon bool) error {
	info, err := d.Info(ctx)
	if err != nil {
		return err
	}
	if info.Status != driver.Inactive {
		res, err := d.DockerAPI.ContainerInspect(ctx, d.Name, dockerclient.ContainerInspectOptions{})
		if err != nil {
			return err
		}
		if rmDaemon {
			if _, err := d.DockerAPI.ContainerRemove(ctx, d.Name, dockerclient.ContainerRemoveOptions{
				RemoveVolumes: true,
				Force:         force,
			}); err != nil {
				return err
			}
			if rmVolume {
				for _, v := range res.Container.Mounts {
					if v.Name == d.Name+volumeStateSuffix {
						_, err = d.DockerAPI.VolumeRemove(ctx, v.Name, dockerclient.VolumeRemoveOptions{})
						return err
					}
				}
			}
		}
	}
	return nil
}

func (d *Driver) Dial(ctx context.Context) (net.Conn, error) {
	_, conn, err := d.exec(ctx, []string{"buildctl", "dial-stdio"})
	if err != nil {
		return nil, err
	}
	conn = demuxConn(conn)
	return conn, nil
}

func (d *Driver) Client(ctx context.Context, opts ...client.ClientOpt) (*client.Client, error) {
	res, err := d.DockerAPI.ContainerInspect(ctx, d.Name, dockerclient.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil, driver.ErrNotRunning{}
		}
		return nil, errors.WithStack(err)
	}
	waitReady, err := clientWaitReady(res.Container.State, time.Now())
	if err != nil {
		return nil, err
	}

	conn, err := d.Dial(ctx)
	if err != nil {
		return nil, err
	}

	var counter atomic.Int64
	opts = append([]client.ClientOpt{
		client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			if counter.Add(1) != 1 {
				return d.Dial(ctx)
			}
			if !waitReady {
				return conn, nil
			}
			// A silent dial-stdio can consume all 20s before gRPC retries.
			// Reserve half the readiness budget for a fresh exec.
			return &startupConn{
				Conn: conn,
				timer: time.AfterFunc(buildkitdReadyTimeout/2, func() {
					_ = conn.Close()
				}),
			}, nil
		}),
	}, opts...)
	c, err := client.New(ctx, "", opts...)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if !waitReady {
		return c, nil
	}

	waitCtx, cancel := context.WithTimeoutCause(ctx, buildkitdReadyTimeout, errors.WithStack(context.DeadlineExceeded))
	defer cancel()
	if err := c.Wait(waitCtx); err != nil {
		_ = c.Close()
		return nil, errors.Wrap(err, "waiting for BuildKit")
	}
	return c, nil
}

// startupConn stops the timer on the first response so a slow Info
// RPC or a later idle period can't time out an established connection.
type startupConn struct {
	net.Conn
	timer *time.Timer
	once  sync.Once
}

func (c *startupConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.once.Do(func() {
		if !c.timer.Stop() {
			n, err = 0, os.ErrDeadlineExceeded
		}
	})
	return n, err
}

func clientWaitReady(state *container.State, now time.Time) (bool, error) {
	if state == nil || !state.Running {
		return false, driver.ErrNotRunning{}
	}
	// Docker reports a container as running before buildkitd has bound its
	// socket. Use the startup window only to decide whether to wait so an
	// established but broken builder still returns its connection error promptly.
	startedAt, err := time.Parse(time.RFC3339Nano, state.StartedAt)
	if err != nil {
		return false, nil
	}
	return now.Before(startedAt.Add(buildkitdStartupWindow)), nil
}

func (d *Driver) Factory() driver.Factory {
	return d.factory
}

func (d *Driver) Features(ctx context.Context) (map[driver.Feature]bool, error) {
	return map[driver.Feature]bool{
		driver.OCIExporter:    true,
		driver.DockerExporter: true,
		driver.CacheExport:    true,
		driver.MultiPlatform:  true,
		driver.DirectPush:     true,
		driver.DefaultLoad:    d.defaultLoad,
	}, nil
}

func (d *Driver) HostGatewayIP(ctx context.Context) (net.IP, error) {
	return nil, errors.New("host-gateway is not supported by the docker-container driver")
}

// hasGPUCapability checks if docker daemon has GPU capability. We need to run
// a dummy container with GPU device to check if the daemon has this capability
// because there is no API to check it yet.
func (d *Driver) hasGPUCapability(ctx context.Context, image string, gpus []container.DeviceRequest) bool {
	resp, err := d.DockerAPI.ContainerCreate(ctx, dockerclient.ContainerCreateOptions{
		Config: &container.Config{
			Image:      image,
			Entrypoint: []string{"/bin/true"},
		},
		HostConfig: &container.HostConfig{
			NetworkMode: container.NetworkMode(container.IPCModeNone),
			AutoRemove:  true,
			Resources: container.Resources{
				DeviceRequests: gpus,
			},
		},
	})
	if err != nil {
		return false
	}
	if _, err := d.DockerAPI.ContainerStart(ctx, resp.ID, dockerclient.ContainerStartOptions{}); err != nil {
		return false
	}
	return true
}

func demuxConn(c net.Conn) net.Conn {
	pr, pw := io.Pipe()
	// TODO: rewrite parser with Reader() to avoid goroutine switch
	go func() {
		_, err := stdcopy.StdCopy(pw, os.Stderr, c)
		pw.CloseWithError(err)
	}()
	return &demux{
		Conn:   c,
		reader: pr,
	}
}

type demux struct {
	net.Conn
	reader *io.PipeReader
}

func (d *demux) Read(dt []byte) (int, error) {
	return d.reader.Read(dt)
}

func (d *demux) Close() error {
	// StdCopy may be blocked writing output that gRPC won't read.
	_ = d.reader.Close()
	return d.Conn.Close()
}

type logWriter struct {
	logger progress.SubLogger
	stream int
}

func (l *logWriter) Write(dt []byte) (int, error) {
	l.logger.Log(l.stream, dt)
	return len(dt), nil
}

func getBuildkitFlags(initConfig driver.InitConfig) []string {
	flags := initConfig.BuildkitdFlags
	if _, ok := initConfig.Files[buildkitdConfigFile]; ok {
		// There's no way for us to determine the appropriate default configuration
		// path and the default path can vary depending on if the image is normal
		// or rootless.
		//
		// In order to ensure that --config works, copy to a specific path and
		// specify the location.
		//
		// This should be appended before the user-specified arguments
		// so that this option could be overwritten by the user.
		newFlags := make([]string, 0, len(flags)+2)
		newFlags = append(newFlags, "--config", path.Join("/etc/buildkit", buildkitdConfigFile))
		flags = append(newFlags, flags...)
	}
	return flags
}

func hasLocalSocketEndpoint(endpoint string, contextStore contextstore.Reader) bool {
	if isSocket(endpoint) {
		return true
	}
	if contextStore == nil {
		return false
	}
	cm, err := contextStore.GetMetadata(endpoint)
	if err != nil {
		return false
	}
	epm, err := docker.EndpointFromContext(cm)
	if err != nil {
		return false
	}
	return isSocket(epm.Host)
}

func isSocket(addr string) bool {
	switch proto, _, _ := strings.Cut(addr, "://"); proto {
	case "unix", "npipe", "fd":
		return true
	default:
		return false
	}
}
