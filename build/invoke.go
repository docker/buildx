package build

import (
	"context"
	_ "crypto/sha256" // ensure digests can be computed
	"io"
	"io/fs"
	"os"
	"path"
	"sync/atomic"
	"syscall"
	"time"

	gateway "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/tonistiigi/fsutil/types"
)

type InvokeConfig struct {
	Entrypoint []string  `json:"entrypoint,omitempty"`
	Cmd        []string  `json:"cmd,omitempty"`
	NoCmd      bool      `json:"noCmd,omitempty"`
	Env        []string  `json:"env,omitempty"`
	User       string    `json:"user,omitempty"`
	NoUser     bool      `json:"noUser,omitempty"`
	Cwd        string    `json:"cwd,omitempty"`
	NoCwd      bool      `json:"noCwd,omitempty"`
	Tty        bool      `json:"tty,omitempty"`
	Rollback   bool      `json:"rollback,omitempty"`
	Initial    bool      `json:"initial,omitempty"`
	SuspendOn  SuspendOn `json:"suspendOn,omitempty"`
}

func (cfg *InvokeConfig) NeedsDebug(err error) bool {
	return cfg.SuspendOn.DebugEnabled(err)
}

type SuspendOn int

const (
	SuspendError SuspendOn = iota
	SuspendAlways
)

func (s SuspendOn) DebugEnabled(err error) bool {
	return err != nil || s == SuspendAlways
}

func (s *SuspendOn) UnmarshalText(text []byte) error {
	switch string(text) {
	case "error":
		*s = SuspendError
	case "always":
		*s = SuspendAlways
	default:
		return errors.Errorf("unknown suspend name: %s", string(text))
	}
	return nil
}

type Container struct {
	containerCancel context.CancelCauseFunc
	isUnavailable   atomic.Bool
	initStarted     atomic.Bool
	container       gateway.Container
	resultCtx       *ResultHandle
}

func NewContainer(ctx context.Context, resultCtx *ResultHandle, cfg *InvokeConfig) (*Container, error) {
	containerCtx, cancel := context.WithCancelCause(ctx)
	ctr := &Container{containerCancel: cancel, resultCtx: resultCtx}

	// Register before starting the RPC so Done can cancel creation and
	// wait for a successful response to be released even if it arrives late.
	done := make(chan struct{})
	if !resultCtx.registerCleanup(func() {
		ctr.Cancel()
		<-done
	}) {
		cancel(context.Canceled)
		return nil, context.Canceled
	}

	ready := make(chan struct{})
	go func() {
		defer close(done)
		bkContainer, err := resultCtx.NewContainer(containerCtx, cfg)
		if err != nil {
			cancel(err)
			return
		}
		ctr.container = bkContainer
		close(ready)
		<-containerCtx.Done()
		ctr.markUnavailable()

		// The caller may have canceled ctx while creation was in flight.
		releaseCtx, cancelRelease := context.WithTimeoutCause(context.WithoutCancel(ctx), 30*time.Second, errors.WithStack(context.DeadlineExceeded))
		defer cancelRelease()
		if err := bkContainer.Release(releaseCtx); err != nil {
			logrus.Debugf("failed to release container: %v", err)
		}
	}()

	select {
	case <-ready:
	case <-containerCtx.Done():
	}
	if err := context.Cause(containerCtx); err != nil {
		return nil, err
	}
	return ctr, nil
}

func (c *Container) Cancel() {
	c.markUnavailable()
	c.containerCancel(errors.WithStack(context.Canceled))
}

func (c *Container) IsUnavailable() bool {
	return c.isUnavailable.Load()
}

func (c *Container) markUnavailable() {
	c.isUnavailable.Store(true)
}

func (c *Container) Exec(ctx context.Context, cfg *InvokeConfig, stdin io.ReadCloser, stdout io.WriteCloser, stderr io.WriteCloser) error {
	if isInit := c.initStarted.CompareAndSwap(false, true); isInit {
		defer func() {
			// container can't be used after init exits
			c.markUnavailable()
		}()
	}
	err := exec(ctx, c.resultCtx, cfg, c.container, stdin, stdout, stderr)
	if err != nil {
		// Container becomes unavailable if one of the processes fails in it.
		c.markUnavailable()
	}
	return err
}

func (c *Container) CanInvoke(ctx context.Context, cfg *InvokeConfig) error {
	var cmd string
	if len(cfg.Entrypoint) > 0 {
		cmd = cfg.Entrypoint[0]
	} else if len(cfg.Cmd) > 0 {
		cmd = cfg.Cmd[0]
	}

	if cmd == "" {
		return errors.New("no command specified")
	}

	const symlinkResolutionLimit = 40
	for range symlinkResolutionLimit {
		fpath, index, err := c.resultCtx.inferMountIndex(cmd, cfg)
		if err != nil {
			return err
		}

		st, err := c.container.StatFile(ctx, gateway.StatContainerRequest{
			StatRequest: gateway.StatRequest{
				Path: fpath,
			},
			MountIndex: index,
		})
		if err != nil {
			return errors.Wrapf(err, "stat error: %s", cmd)
		}

		mode := fs.FileMode(st.Mode)
		if mode&os.ModeSymlink != 0 {
			// Follow the link.
			if path.IsAbs(st.Linkname) {
				cmd = st.Linkname
			} else {
				cmd = path.Join(path.Dir(fpath), st.Linkname)
			}
			continue
		}

		if !mode.IsRegular() {
			return errors.Errorf("%s: not a file", cmd)
		}
		if mode&0o111 == 0 {
			return errors.Errorf("%s: not an executable", cmd)
		}
		return nil
	}
	return errors.Errorf("%s: reached symlink resolution limit", cmd)
}

func (c *Container) ReadFile(ctx context.Context, req gateway.ReadContainerRequest) ([]byte, error) {
	return c.container.ReadFile(ctx, req)
}

func (c *Container) ReadDir(ctx context.Context, req gateway.ReadDirContainerRequest) ([]*types.Stat, error) {
	return c.container.ReadDir(ctx, req)
}

func (c *Container) StatFile(ctx context.Context, req gateway.StatContainerRequest) (*types.Stat, error) {
	return c.container.StatFile(ctx, req)
}

func exec(ctx context.Context, resultCtx *ResultHandle, cfg *InvokeConfig, ctr gateway.Container, stdin io.ReadCloser, stdout io.WriteCloser, stderr io.WriteCloser) error {
	processCfg, err := resultCtx.getProcessConfig(cfg, stdin, stdout, stderr)
	if err != nil {
		return err
	}
	proc, err := ctr.Start(ctx, processCfg)
	if err != nil {
		return errors.Errorf("failed to start container: %v", err)
	}

	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		select {
		case <-ctx.Done():
			if err := proc.Signal(ctx, syscall.SIGKILL); err != nil {
				logrus.Warnf("failed to kill process: %v", err)
			}
		case <-doneCh:
		}
	}()

	return proc.Wait()
}
