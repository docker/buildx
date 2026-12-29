package bake

import (
	"context"
	"testing"

	"github.com/moby/buildkit/client/llb"
	"github.com/stretchr/testify/require"
)

func TestRemoteDefinitionKeepsOCILayout(t *testing.T) {
	st := llb.Scratch()
	for _, src := range []string{"docker-image://alpine", "oci-layout:///tmp/layout:latest"} {
		t.Run(src, func(t *testing.T) {
			f := File{Name: "docker-bake.hcl", Data: []byte(`target "app" { contexts = { base = "` + src + `" } }`)}
			m, _, err := ReadTargets(context.TODO(), []File{f}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
			require.NoError(t, err)

			opts, err := TargetsToBuildOpt(m, &Input{State: &st, URL: "https://github.com/org/repo.git"})
			require.NoError(t, err)
			require.Equal(t, src, opts["app"].Inputs.NamedContexts["base"].Path)
		})
	}
}
