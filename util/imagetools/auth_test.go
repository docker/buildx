package imagetools

import (
	"context"
	"net/http"
	"testing"

	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/docker/cli/cli/config/types"
	"github.com/moby/buildkit/session/auth/authprovider"
	"github.com/stretchr/testify/require"
)

func TestBearerAuthorizerUsesRequestURLHost(t *testing.T) {
	a := &withBearerAuthorizer{
		Authorizer: docker.NewDockerAuthorizer(),
		AuthConfig: func(_ context.Context, host string, _ []string, _ authprovider.ExpireCachedAuthCheck) (types.AuthConfig, error) {
			if host == "registry.example.com" {
				return types.AuthConfig{RegistryToken: "token"}, nil
			}
			return types.AuthConfig{}, nil
		},
	}

	for _, tc := range []struct {
		name string
		url  string
		host string
		want string
	}{
		// net/http leaves Host empty on the requests it creates for redirects
		{name: "redirected request", url: "https://registry.example.com/v2/", host: "", want: "Bearer token"},
		{name: "host of another registry", url: "https://other.example.com/v2/", host: "registry.example.com", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, nil)
			require.NoError(t, err)
			req.Host = tc.host

			require.NoError(t, a.Authorize(t.Context(), req))
			require.Equal(t, tc.want, req.Header.Get("Authorization"))
		})
	}
}
