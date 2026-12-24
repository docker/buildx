package build

import (
	"bytes"
	"context"
	stderrors "errors"
	"testing"

	"github.com/docker/buildx/builder"
	"github.com/docker/buildx/driver"
	"github.com/moby/buildkit/client"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHandlerCompleted(t *testing.T) {
	failure := stderrors.New("failed")
	for _, tt := range []struct {
		name     string
		err      error
		canceled bool
		aborted  bool
	}{
		{name: "success"},
		{name: "failure", err: failure},
		{name: "dependency", err: targetAbortError{failure}, aborted: true},
		{name: "wrapped dependency", err: errors.Wrap(targetAbortError{failure}, "target"), aborted: true},
		{name: "canceled", err: context.Canceled, aborted: true},
		{name: "deadline", err: context.DeadlineExceeded, aborted: true},
		{name: "canceled with cause", err: failure, canceled: true, aborted: true},
		{name: "canceled RPC", err: status.Error(codes.Canceled, "canceled"), canceled: true, aborted: true},
		{name: "success before cancellation", canceled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if tt.canceled {
				cancel(failure)
			}
			calls := 0
			h := &Handler{Completed: func(name string, result TargetResult) {
				calls++
				require.Equal(t, "target", name)
				require.Equal(t, tt.err, result.Err)
				require.Equal(t, tt.aborted, result.Aborted)
			}}
			h.completed(ctx, "target", tt.err)
			require.Equal(t, 1, calls)
		})
	}
}

type warnOutputFactory struct {
	driver.Factory
	name string
}

func (f warnOutputFactory) Name() string {
	return f.name
}

type warnOutputDriver struct {
	driver.Driver
	factory driver.Factory
	moby    bool
}

func (d warnOutputDriver) Factory() driver.Factory {
	return d.factory
}

func (d warnOutputDriver) IsMobyDriver() bool {
	return d.moby
}

func TestPrepareMultiDriverExportsForEveryNode(t *testing.T) {
	const taggedName = "registry.example.com/user/app:latest"
	const secondaryName = "registry.example.com/user/secondary:latest"
	newSolveOpt := func() *client.SolveOpt {
		return &client.SolveOpt{
			Exports: []client.ExportEntry{
				{
					Type: "image",
					Attrs: map[string]string{
						"name":              taggedName,
						"push":              "true",
						"registry.insecure": "true",
					},
				},
				{
					Type: "image",
					Attrs: map[string]string{
						"name": secondaryName,
						"push": "true",
					},
				},
			},
		}
	}
	solveOpts := []*client.SolveOpt{newSolveOpt(), newSolveOpt()}

	var push multiDriverPush
	for _, so := range solveOpts {
		require.NoError(t, prepareMultiDriverExports(so, &push))
	}

	require.Equal(t, taggedName, push.names)
	require.True(t, push.insecure)
	require.False(t, push.byDigest)
	for _, so := range solveOpts {
		require.Equal(t, "registry.example.com/user/app", so.Exports[0].Attrs["name"])
		require.Equal(t, "true", so.Exports[0].Attrs["push-by-digest"])
		require.Equal(t, secondaryName, so.Exports[1].Attrs["name"])
		require.NotContains(t, so.Exports[1].Attrs, "push-by-digest")
	}
}

func TestPrepareMultiDriverExportsPushByDigest(t *testing.T) {
	const repo = "registry.example.com:5000/user/app"
	for _, tt := range []struct {
		name     string
		ref      string
		value    string
		byDigest bool
		wantErr  string
	}{
		{
			name:     "enabled",
			ref:      repo,
			value:    "true",
			byDigest: true,
		},
		{
			name:     "empty",
			ref:      repo,
			value:    "",
			byDigest: true,
		},
		{
			name:  "disabled",
			ref:   repo + ":latest",
			value: "false",
		},
		{
			name:    "tagged",
			ref:     repo + "," + repo + ":test",
			value:   "true",
			wantErr: "can't push tagged ref " + repo + ":test by digest",
		},
		{
			name:    "invalid",
			ref:     repo,
			value:   "invalid",
			wantErr: "non-bool value specified for push-by-digest",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			attrs := map[string]string{"name": tt.ref, "push": "true", "push-by-digest": tt.value}
			so := &client.SolveOpt{Exports: []client.ExportEntry{{Type: "image", Attrs: attrs}}}
			var push multiDriverPush
			err := prepareMultiDriverExports(so, &push)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.byDigest, push.byDigest)
			require.Equal(t, tt.ref, push.names)
			require.Equal(t, repo, attrs["name"])
			require.Equal(t, "true", attrs["push-by-digest"])
		})
	}
}

func TestWarnOnNoOutput(t *testing.T) {
	cloudNodes := []builder.Node{{Driver: newWarnOutputDriver("cloud", false)}}
	mobyNodes := []builder.Node{{Driver: newWarnOutputDriver("docker", true)}}
	defaultOpts := map[string]Options{"default": {}}

	tests := []struct {
		name        string
		nodes       []builder.Node
		opts        map[string]Options
		reqForNodes map[string][]*reqForNode
		wantWarning string
	}{
		{
			name: "NoNonMobyDriver",
			opts: defaultOpts,
		},
		{
			name:  "MobyDriver",
			nodes: mobyNodes,
			opts:  defaultOpts,
		},
		{
			name:        "NoRequests",
			nodes:       cloudNodes,
			opts:        defaultOpts,
			wantWarning: "No output specified with cloud driver.",
		},
		{
			name:        "NoOutput",
			nodes:       cloudNodes,
			opts:        defaultOpts,
			reqForNodes: reqForDefaultTarget(&client.SolveOpt{}),
			wantWarning: "No output specified with cloud driver.",
		},
		{
			name:  "DefaultLoadPreparedExporter",
			nodes: cloudNodes,
			opts:  defaultOpts,
			reqForNodes: reqForDefaultTarget(&client.SolveOpt{
				Exports: []client.ExportEntry{{Type: "docker"}},
			}),
		},
		{
			name:  "SessionExporter",
			nodes: cloudNodes,
			opts:  defaultOpts,
			reqForNodes: reqForDefaultTarget(&client.SolveOpt{
				EnableSessionExporter: true,
			}),
		},
		{
			name:  "OutputOnOneNode",
			nodes: cloudNodes,
			opts:  defaultOpts,
			reqForNodes: reqForDefaultTarget(
				&client.SolveOpt{},
				&client.SolveOpt{Exports: []client.ExportEntry{{Type: "image"}}},
			),
		},
		{
			name:  "Linked",
			nodes: cloudNodes,
			opts:  map[string]Options{"default": {Linked: true}},
		},
		{
			name:  "ExplicitCacheOnly",
			nodes: cloudNodes,
			opts: map[string]Options{"default": {
				Exports: []client.ExportEntry{{Type: "cacheonly"}},
			}},
		},
		{
			name:  "CallFunc",
			nodes: cloudNodes,
			opts:  map[string]Options{"default": {CallFunc: &CallFunc{Name: "outline"}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("BUILDX_NO_DEFAULT_LOAD", "false")

			var buf bytes.Buffer
			restoreLogrus := captureLogrusWarnings(&buf)
			defer restoreLogrus()

			warnOnNoOutput(tt.nodes, tt.opts, tt.reqForNodes)

			if tt.wantWarning == "" {
				assert.Empty(t, buf.String())
				return
			}
			assert.Contains(t, buf.String(), tt.wantWarning)
			assert.Contains(t, buf.String(), "Build result will only remain in the build cache.")
		})
	}
}

func reqForDefaultTarget(solveOpts ...*client.SolveOpt) map[string][]*reqForNode {
	reqs := make([]*reqForNode, 0, len(solveOpts))
	for _, so := range solveOpts {
		reqs = append(reqs, &reqForNode{so: so})
	}
	return map[string][]*reqForNode{"default": reqs}
}

func newWarnOutputDriver(name string, moby bool) *driver.DriverHandle {
	return &driver.DriverHandle{
		Driver: warnOutputDriver{
			factory: warnOutputFactory{name: name},
			moby:    moby,
		},
	}
}

func captureLogrusWarnings(w *bytes.Buffer) func() {
	logger := logrus.StandardLogger()
	oldOut := logger.Out
	oldFormatter := logger.Formatter
	oldLevel := logger.Level

	logger.SetOutput(w)
	logger.SetFormatter(&logrus.TextFormatter{DisableTimestamp: true, DisableColors: true})
	logger.SetLevel(logrus.WarnLevel)

	return func() {
		logger.SetOutput(oldOut)
		logger.SetFormatter(oldFormatter)
		logger.SetLevel(oldLevel)
	}
}

func TestWarnOnNoOutputDisabledByEnv(t *testing.T) {
	t.Setenv("BUILDX_NO_DEFAULT_LOAD", "true")

	var buf bytes.Buffer
	restoreLogrus := captureLogrusWarnings(&buf)
	defer restoreLogrus()

	warnOnNoOutput([]builder.Node{{
		Driver: newWarnOutputDriver("cloud", false),
	}}, map[string]Options{
		"default": {},
	}, nil)

	require.Empty(t, buf.String())
}
