package imagetools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/buildx/util/resolver"
	"github.com/docker/cli/cli/config/types"
	"github.com/moby/buildkit/session/auth/authprovider"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

const testRegistryToken = "registry-token"

func staticAuthConfig(hosts ...string) authprovider.AuthConfigProvider {
	return func(_ context.Context, host string, _ []string, _ authprovider.ExpireCachedAuthCheck) (types.AuthConfig, error) {
		for _, h := range hosts {
			if host == h {
				return types.AuthConfig{RegistryToken: testRegistryToken}, nil
			}
		}
		return types.AuthConfig{}, nil
	}
}

type stubAuthorizer struct {
	calls int
}

func (a *stubAuthorizer) Authorize(_ context.Context, req *http.Request) error {
	a.calls++
	req.Header.Set("Authorization", "fallback")
	return nil
}

func (a *stubAuthorizer) AddResponses(context.Context, []*http.Response) error { return nil }

func TestWithBearerAuthorizerUsesRequestURLHost(t *testing.T) {
	t.Parallel()

	const trusted = "trusted.example.com"
	provider := staticAuthConfig(trusted)

	t.Run("does not send the Host header registry token to another URL host", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://untrusted.example.com/v2/", nil)
		require.NoError(t, err)
		req.Host = trusted

		wrapped := &stubAuthorizer{}
		a := &withBearerAuthorizer{Authorizer: wrapped, AuthConfig: provider}
		require.NoError(t, a.Authorize(t.Context(), req))
		require.Equal(t, "fallback", req.Header.Get("Authorization"))
		require.Equal(t, 1, wrapped.calls)
	})

	t.Run("sends the URL host registry token when the Host header is empty", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+trusted+"/v2/", nil)
		require.NoError(t, err)
		// http.Client leaves Host empty on a redirected request.
		req.Host = ""

		wrapped := &stubAuthorizer{}
		a := &withBearerAuthorizer{Authorizer: wrapped, AuthConfig: provider}
		require.NoError(t, a.Authorize(t.Context(), req))
		require.Equal(t, "Bearer "+testRegistryToken, req.Header.Get("Authorization"))
		require.Zero(t, wrapped.calls)
	})

	t.Run("sends the URL host registry token when the Host header names another host", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+trusted+"/v2/", nil)
		require.NoError(t, err)
		req.Host = "untrusted.example.com"

		wrapped := &stubAuthorizer{}
		a := &withBearerAuthorizer{Authorizer: wrapped, AuthConfig: provider}
		require.NoError(t, a.Authorize(t.Context(), req))
		require.Equal(t, "Bearer "+testRegistryToken, req.Header.Get("Authorization"))
		require.Zero(t, wrapped.calls)
	})
}

func TestResolverRegistryTokenAfterRedirect(t *testing.T) {
	t.Parallel()

	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`)
	var mu sync.Mutex
	var targetAuth []string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetAuth = append(targetAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", ocispecs.MediaTypeImageIndex)
		_, _ = w.Write(manifest)
	}))
	t.Cleanup(target.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	redirectHost := strings.TrimPrefix(redirect.URL, "http://")
	targetHost := strings.TrimPrefix(target.URL, "http://")
	plainHTTP := true
	r := New(Opt{
		Auth: staticAuthConfig(targetHost),
		RegistryConfig: map[string]resolver.RegistryConfig{
			redirectHost: {PlainHTTP: &plainHTTP},
		},
	})

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, _, err := r.Resolve(ctx, redirectHost+"/test:latest")
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, targetAuth)
	for _, auth := range targetAuth {
		require.Equal(t, "Bearer "+testRegistryToken, auth)
	}
}
