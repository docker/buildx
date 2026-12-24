package docker

import (
	"context"
	"errors"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/buildx/driver"
	"github.com/moby/buildkit/client"
	"github.com/moby/moby/api/types/container"
	dockerclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

type createTestAPI struct {
	dockerclient.APIClient
	cgroupDriver string
	infoErr      error
	hostConfig   *container.HostConfig
}

func (*createTestAPI) ContainerInspect(context.Context, string, dockerclient.ContainerInspectOptions) (dockerclient.ContainerInspectResult, error) {
	return dockerclient.ContainerInspectResult{}, cerrdefs.ErrNotFound
}

func (*createTestAPI) ImagePull(context.Context, string, dockerclient.ImagePullOptions) (dockerclient.ImagePullResponse, error) {
	return nil, errors.New("use local image")
}

func (*createTestAPI) ImageInspect(context.Context, string, ...dockerclient.ImageInspectOption) (dockerclient.ImageInspectResult, error) {
	return dockerclient.ImageInspectResult{}, nil
}

func (a *createTestAPI) Info(context.Context, dockerclient.InfoOptions) (dockerclient.SystemInfoResult, error) {
	var resp dockerclient.SystemInfoResult
	resp.Info.CgroupDriver = a.cgroupDriver
	return resp, a.infoErr
}

var errStopAfterCreate = errors.New("stop after container create")

func (a *createTestAPI) ContainerCreate(_ context.Context, opts dockerclient.ContainerCreateOptions) (dockerclient.ContainerCreateResult, error) {
	a.hostConfig = opts.HostConfig
	return dockerclient.ContainerCreateResult{}, errStopAfterCreate
}

func TestCreateCgroupParent(t *testing.T) {
	for _, tt := range []struct {
		name         string
		cgroupDriver string
		parent       string
		infoErr      error
		want         string
	}{
		{
			name:         "systemd explicit",
			cgroupDriver: "systemd",
			parent:       "my-buildkit.slice",
			want:         "my-buildkit.slice",
		},
		{
			name:         "systemd default",
			cgroupDriver: "systemd",
		},
		{
			name:         "cgroupfs explicit",
			cgroupDriver: "cgroupfs",
			parent:       "/custom",
			want:         "/custom",
		},
		{
			name:         "cgroupfs default",
			cgroupDriver: "cgroupfs",
			want:         "/docker/buildx",
		},
		{
			name:    "info unavailable explicit",
			parent:  "my-buildkit.slice",
			infoErr: errors.New("info unavailable"),
			want:    "my-buildkit.slice",
		},
		{
			name:    "info unavailable default",
			infoErr: errors.New("info unavailable"),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := &createTestAPI{cgroupDriver: tt.cgroupDriver, infoErr: tt.infoErr}
			d := &Driver{
				InitConfig:   driver.InitConfig{DockerAPI: api},
				cgroupParent: tt.parent,
			}
			err := d.Bootstrap(t.Context(), func(*client.SolveStatus) {})
			require.ErrorIs(t, err, errStopAfterCreate)
			require.Equal(t, tt.want, api.hostConfig.CgroupParent)
		})
	}
}

func TestClientWaitReady(t *testing.T) {
	now := time.Now()
	running := func(startedAt string) *container.State {
		return &container.State{Running: true, StartedAt: startedAt}
	}
	tests := []struct {
		name     string
		state    *container.State
		wantWait bool
		wantErr  error
	}{
		{name: "missing-state-fails-fast", wantErr: driver.ErrNotRunning{}},
		{name: "stopped-builder-fails-fast", state: &container.State{}, wantErr: driver.ErrNotRunning{}},
		{name: "established-builder-skips-wait", state: running(now.Add(-2 * buildkitdStartupWindow).Format(time.RFC3339Nano))},
		{name: "recent-start-builder-waits", state: running(now.Add(-time.Second).Format(time.RFC3339Nano)), wantWait: true},
		{name: "nearly-expired-startup-window-waits", state: running(now.Add(-buildkitdStartupWindow + time.Nanosecond).Format(time.RFC3339Nano)), wantWait: true},
		{name: "expired-startup-window-skips-wait", state: running(now.Add(-buildkitdStartupWindow).Format(time.RFC3339Nano))},
		{name: "invalid-start-time-skips-wait", state: running("invalid")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wait, err := clientWaitReady(tt.state, now)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantWait, wait)
		})
	}
}
