package bake

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/docker/buildx/util/buildflags"
	"github.com/moby/buildkit/util/entitlements"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadTargets(t *testing.T) {
	fp := File{
		Name: "config.hcl",
		Data: []byte(`
target "webDEP" {
	args = {
		VAR_INHERITED = "webDEP"
		VAR_BOTH = "webDEP"
	}
	no-cache = true
	shm-size = "128m"
	ulimits = ["nofile=1024:1024"]
	resources = {
		memory = "2g"
		memory-swap = "4g"
		cpu-shares = 1024
		cpu-period = 100000
		cpu-quota = 50000
		cpuset-cpus = "0-3"
		cpuset-mems = "0,1"
	}
	extra-hosts = {
		my_hostname = "8.8.8.8"
	}
}

target "webapp" {
	dockerfile = "Dockerfile.webapp"
	args = {
		VAR_BOTH = "webapp"
	}
	annotations = [
		"index,manifest:org.opencontainers.image.authors=dvdksn"
	]
	attest = [
		"type=provenance,mode=max"
	]
	platforms = [
		"linux/amd64"
	]
	secret = [
		"id=FOO,env=FOO"
	]
	inherits = ["webDEP"]
}`),
	}

	ctx := context.TODO()

	t.Run("NoOverrides", func(t *testing.T) {
		t.Parallel()
		m, g, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, nil, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 1, len(m))

		require.Equal(t, "Dockerfile.webapp", *m["webapp"].Dockerfile)
		require.Equal(t, ".", *m["webapp"].Context)
		require.Equal(t, ptrstr("webDEP"), m["webapp"].Args["VAR_INHERITED"])
		require.Equal(t, true, *m["webapp"].NoCache)
		require.Equal(t, "128m", *m["webapp"].ShmSize)
		require.Equal(t, []string{"nofile=1024:1024"}, m["webapp"].Ulimits)
		require.NotNil(t, m["webapp"].Resources)
		require.Equal(t, ptrstr("2g"), m["webapp"].Resources.Memory)
		require.Equal(t, ptrstr("4g"), m["webapp"].Resources.MemorySwap)
		require.Equal(t, int64(1024), *m["webapp"].Resources.CPUShares)
		require.Equal(t, int64(100000), *m["webapp"].Resources.CPUPeriod)
		require.Equal(t, int64(50000), *m["webapp"].Resources.CPUQuota)
		require.Equal(t, ptrstr("0-3"), m["webapp"].Resources.CPUSetCPUs)
		require.Equal(t, ptrstr("0,1"), m["webapp"].Resources.CPUSetMems)
		require.Equal(t, map[string]*string{"my_hostname": ptrstr("8.8.8.8")}, m["webapp"].ExtraHosts)
		require.Nil(t, m["webapp"].Pull)

		require.Equal(t, 1, len(g))
		require.Equal(t, []string{"webapp"}, g["default"].Targets)
	})

	t.Run("InvalidTargetOverrides", func(t *testing.T) {
		t.Parallel()
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"nosuchtarget.context=foo"}, nil, nil, &EntitlementConf{})
		require.Error(t, err)
		require.Equal(t, "could not find any target matching 'nosuchtarget'", err.Error())
	})

	t.Run("ArgsOverrides", func(t *testing.T) {
		t.Run("leaf", func(t *testing.T) {
			t.Setenv("VAR_FROMENV"+t.Name(), "fromEnv")

			m, g, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{
				"webapp.args.VAR_UNSET",
				"webapp.args.VAR_EMPTY=",
				"webapp.args.VAR_SET=bananas",
				"webapp.args.VAR_FROMENV" + t.Name(),
				"webapp.args.VAR_INHERITED=override",
				// not overriding VAR_BOTH on purpose
			}, nil, nil, &EntitlementConf{})
			require.NoError(t, err)

			require.Equal(t, "Dockerfile.webapp", *m["webapp"].Dockerfile)
			require.Equal(t, ".", *m["webapp"].Context)

			_, isSet := m["webapp"].Args["VAR_UNSET"]
			require.False(t, isSet, m["webapp"].Args["VAR_UNSET"])

			_, isSet = m["webapp"].Args["VAR_EMPTY"]
			require.True(t, isSet, m["webapp"].Args["VAR_EMPTY"])

			require.Equal(t, ptrstr("bananas"), m["webapp"].Args["VAR_SET"])

			require.Equal(t, ptrstr("fromEnv"), m["webapp"].Args["VAR_FROMENV"+t.Name()])

			require.Equal(t, ptrstr("webapp"), m["webapp"].Args["VAR_BOTH"])
			require.Equal(t, ptrstr("override"), m["webapp"].Args["VAR_INHERITED"])

			require.Equal(t, 1, len(g))
			require.Equal(t, []string{"webapp"}, g["default"].Targets)
		})

		// building leaf but overriding parent fields
		t.Run("parent", func(t *testing.T) {
			t.Parallel()
			m, g, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{
				"webDEP.args.VAR_INHERITED=override",
				"webDEP.args.VAR_BOTH=override",
			}, nil, nil, &EntitlementConf{})

			require.NoError(t, err)
			require.Equal(t, ptrstr("override"), m["webapp"].Args["VAR_INHERITED"])
			require.Equal(t, ptrstr("webapp"), m["webapp"].Args["VAR_BOTH"])
			require.Equal(t, 1, len(g))
			require.Equal(t, []string{"webapp"}, g["default"].Targets)
		})
	})

	t.Run("AnnotationsOverrides", func(t *testing.T) {
		t.Parallel()
		m, g, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.annotations=index,manifest:org.opencontainers.image.vendor=docker"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"index,manifest:org.opencontainers.image.authors=dvdksn", "index,manifest:org.opencontainers.image.vendor=docker"}, m["webapp"].Annotations)
		require.Equal(t, 1, len(g))
		require.Equal(t, []string{"webapp"}, g["default"].Targets)
	})

	t.Run("AnnotationAlias", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.annotation=index,manifest:org.opencontainers.image.vendor=docker"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"index,manifest:org.opencontainers.image.authors=dvdksn", "index,manifest:org.opencontainers.image.vendor=docker"}, m["webapp"].Annotations)
	})

	t.Run("ArgAlias", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.arg.MY_VAR=value"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, ptrstr("value"), m["webapp"].Args["MY_VAR"])
	})

	t.Run("ArgAliasFromEnv", func(t *testing.T) {
		key := "VAR_FROM_ENV" + t.Name()
		t.Setenv(key, "value")
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.arg." + key}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, ptrstr("value"), m["webapp"].Args[key])
	})

	t.Run("ArgNameRequired", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.arg=value"}, nil, nil, &EntitlementConf{})
		require.EqualError(t, err, "invalid key webapp.arg, arg requires name")
	})

	t.Run("EntitlementAlias", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.entitlements=security.insecure", "webapp.entitlement=network.host"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"security.insecure", "network.host"}, m["webapp"].Entitlements)
	})

	t.Run("ExtraHostAlias", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.extra-hosts.legacy.example.com=127.0.0.2", "webapp.extra-host.example.com=127.0.0.1"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, ptrstr("127.0.0.2"), m["webapp"].ExtraHosts["legacy.example.com"])
		require.Equal(t, ptrstr("127.0.0.1"), m["webapp"].ExtraHosts["example.com"])
	})

	t.Run("LabelAlias", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.labels.com.example.legacy=old", "webapp.label.com.example.foo=bar"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, ptrstr("old"), m["webapp"].Labels["com.example.legacy"])
		require.Equal(t, ptrstr("bar"), m["webapp"].Labels["com.example.foo"])
	})

	t.Run("AttestOverride", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.attest=type=sbom"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Len(t, m["webapp"].Attest, 2)
		require.Equal(t, "provenance", m["webapp"].Attest[0].Type)
		require.Equal(t, "sbom", m["webapp"].Attest[1].Type)
	})

	t.Run("AttestAppend", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.attest+=type=sbom"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Len(t, m["webapp"].Attest, 2)
		require.Equal(t, "provenance", m["webapp"].Attest[0].Type)
		require.Equal(t, "sbom", m["webapp"].Attest[1].Type)
	})

	t.Run("ContextOverride", func(t *testing.T) {
		t.Parallel()
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.context"}, nil, nil, &EntitlementConf{})
		require.Error(t, err)

		m, g, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.context=foo"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, "foo", *m["webapp"].Context)
		require.Equal(t, 1, len(g))
		require.Equal(t, []string{"webapp"}, g["default"].Targets)
	})

	t.Run("ContextSubkeyInvalid", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.context.foo=bar"}, nil, nil, &EntitlementConf{})
		require.EqualError(t, err, "invalid key webapp.context.foo, context does not support subkeys")
	})

	t.Run("UnknownSubkey", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.bogus.foo=bar"}, nil, nil, &EntitlementConf{})
		require.EqualError(t, err, "unknown key: bogus")
	})

	t.Run("NoCacheOverride", func(t *testing.T) {
		t.Parallel()
		m, g, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.no-cache=false"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, false, *m["webapp"].NoCache)
		require.Equal(t, 1, len(g))
		require.Equal(t, []string{"webapp"}, g["default"].Targets)
	})

	t.Run("NoCacheFilterOverride", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.no-cache-filter=stage"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"stage"}, m["webapp"].NoCacheFilter)
	})

	t.Run("PlatformOverride", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.platform=linux/arm64"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"linux/arm64"}, m["webapp"].Platforms)
	})

	t.Run("PlatformAppend", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.platform+=linux/arm64"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"linux/amd64", "linux/arm64"}, m["webapp"].Platforms)
	})

	t.Run("PlatformAppendMulti", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.platform+=linux/arm64", "webapp.platform+=linux/riscv64"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"linux/amd64", "linux/arm64", "linux/riscv64"}, m["webapp"].Platforms)
	})

	t.Run("PlatformAppendMultiLastOverride", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.platform+=linux/arm64", "webapp.platform=linux/riscv64"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"linux/arm64", "linux/riscv64"}, m["webapp"].Platforms)
	})

	t.Run("PlatformsAlias", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.platforms=linux/arm64", "webapp.platform=linux/riscv64"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"linux/arm64", "linux/riscv64"}, m["webapp"].Platforms)
	})

	t.Run("TagAlias", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.tags=example.com/foo", "webapp.tag+=example.com/bar"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"example.com/foo", "example.com/bar"}, m["webapp"].Tags)
	})

	t.Run("TagSubkeyInvalid", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.tag.foo=bar"}, nil, nil, &EntitlementConf{})
		require.EqualError(t, err, "invalid key webapp.tag.foo, tag does not support subkeys")
	})

	t.Run("TagAliasClear", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.tags=example.com/foo", "webapp.tag="}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Empty(t, m["webapp"].Tags)
	})

	t.Run("PlatformOverrideThenAppend", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.platform=linux/arm64", "webapp.platform+=linux/riscv64"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"linux/amd64", "linux/arm64", "linux/riscv64"}, m["webapp"].Platforms)
	})

	t.Run("PlatformOverrideClear", func(t *testing.T) {
		t.Run("empty", func(t *testing.T) {
			m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.platform="}, nil, nil, &EntitlementConf{})
			require.NoError(t, err)
			require.Empty(t, m["webapp"].Platforms)
		})

		t.Run("append then clear", func(t *testing.T) {
			m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.platform+=linux/arm64", "webapp.platform="}, nil, nil, &EntitlementConf{})
			require.NoError(t, err)
			require.Empty(t, m["webapp"].Platforms)
		})

		t.Run("clear then append", func(t *testing.T) {
			m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.platform=", "webapp.platform+=linux/riscv64"}, nil, nil, &EntitlementConf{})
			require.NoError(t, err)
			require.Equal(t, []string{"linux/riscv64"}, m["webapp"].Platforms)
		})
	})

	t.Run("ArrayOverrideSubkey", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.cache-from.x=type=registry,ref=example.com/cache"}, nil, nil, &EntitlementConf{})
		require.EqualError(t, err, "invalid key webapp.cache-from.x, cache-from does not support subkeys")
	})

	t.Run("CacheOverrideClear", func(t *testing.T) {
		cacheFile := File{
			Name: "cache.hcl",
			Data: []byte(`
target "webapp" {
	cache-from = ["type=registry,ref=example.com/original-cache"]
	cache-to = ["type=registry,ref=example.com/original-cache"]
}`),
		}
		m, _, err := ReadTargets(ctx, []File{cacheFile}, []string{"webapp"}, []string{
			"webapp.cache-from=type=registry,ref=example.com/cache",
			"webapp.cache-from=",
			"webapp.cache-to=type=registry,ref=example.com/cache",
			"webapp.cache-to=",
		}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Empty(t, m["webapp"].CacheFrom)
		require.Empty(t, m["webapp"].CacheTo)
	})

	t.Run("AppendByDefaultOverrideClear", func(t *testing.T) {
		appendFile := File{
			Name: "append.hcl",
			Data: []byte(`
target "webapp" {
	annotations = ["index,manifest:org.opencontainers.image.authors=dvdksn"]
	attest = ["type=provenance,mode=max"]
	entitlements = ["network.host"]
}`),
		}
		m, _, err := ReadTargets(ctx, []File{appendFile}, []string{"webapp"}, []string{
			"webapp.annotations=",
			"webapp.attest=",
			"webapp.entitlements=",
		}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Empty(t, m["webapp"].Annotations)
		require.Empty(t, m["webapp"].Attest)
		require.Empty(t, m["webapp"].Entitlements)
	})

	t.Run("AppendByDefaultOverrideClearThenAppend", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{
			"webapp.annotations=",
			"webapp.annotations+=index:org.opencontainers.image.vendor=docker",
			"webapp.attest=",
			"webapp.attest+=type=sbom",
		}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"index:org.opencontainers.image.vendor=docker"}, m["webapp"].Annotations)
		require.Len(t, m["webapp"].Attest, 1)
		require.Equal(t, "sbom", m["webapp"].Attest[0].Type)
	})

	t.Run("SecretsOverride", func(t *testing.T) {
		t.Setenv("FOO", "foo")
		t.Setenv("BAR", "bar")
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secrets=id=BAR,env=BAR"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Len(t, m["webapp"].Secrets, 1)
		require.Equal(t, "BAR", m["webapp"].Secrets[0].ID)
	})

	t.Run("SecretsAppend", func(t *testing.T) {
		t.Setenv("FOO", "foo")
		t.Setenv("BAR", "bar")
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secrets+=id=BAR,env=BAR"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Len(t, m["webapp"].Secrets, 2)
		require.Equal(t, "FOO", m["webapp"].Secrets[0].ID)
		require.Equal(t, "BAR", m["webapp"].Secrets[1].ID)
	})

	t.Run("SecretsOverrideClear", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secrets=id=BAR,env=BAR", "webapp.secret="}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Empty(t, m["webapp"].Secrets)
	})

	t.Run("SecretsOverrideClearThenAppend", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{
			"webapp.secret=",
			"webapp.secrets+=id=BAR,env=BAR",
		}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Len(t, m["webapp"].Secrets, 1)
		require.Equal(t, "BAR", m["webapp"].Secrets[0].ID)
	})

	t.Run("SecretAliasOverride", func(t *testing.T) {
		t.Setenv("BAR", "bar")
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secret=id=BAR,env=BAR"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Len(t, m["webapp"].Secrets, 1)
		require.Equal(t, "BAR", m["webapp"].Secrets[0].ID)
	})

	t.Run("SecretAliasAppend", func(t *testing.T) {
		t.Setenv("BAR", "bar")
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secret+=id=BAR,env=BAR"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Len(t, m["webapp"].Secrets, 2)
		require.Equal(t, "FOO", m["webapp"].Secrets[0].ID)
		require.Equal(t, "BAR", m["webapp"].Secrets[1].ID)
	})

	t.Run("SecretAliasWithSourceOverride", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secret=id=BAR,env=BAR", "webapp.secret.BAR=env=BAZ"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Len(t, m["webapp"].Secrets, 1)
		require.Equal(t, "BAR", m["webapp"].Secrets[0].ID)
		require.Equal(t, "BAZ", m["webapp"].Secrets[0].Env)
	})

	t.Run("SecretsSubkeyInvalid", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secrets.FOO=env=BAR"}, nil, nil, &EntitlementConf{})
		require.EqualError(t, err, "invalid key webapp.secrets.FOO, secret does not support subkeys")
	})

	t.Run("SecretSourceOverrideEnv", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secret.FOO=env=BAR"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Len(t, m["webapp"].Secrets, 1)
		require.Equal(t, "FOO", m["webapp"].Secrets[0].ID)
		require.Equal(t, "BAR", m["webapp"].Secrets[0].Env)
		require.Empty(t, m["webapp"].Secrets[0].FilePath)
	})

	t.Run("SecretSourceOverrideFile", func(t *testing.T) {
		ent := &EntitlementConf{}
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secret.FOO=src=/tmp/foo"}, nil, nil, ent)
		require.NoError(t, err)
		require.Len(t, m["webapp"].Secrets, 1)
		require.Equal(t, "FOO", m["webapp"].Secrets[0].ID)
		require.Equal(t, "/tmp/foo", m["webapp"].Secrets[0].FilePath)
		require.Empty(t, m["webapp"].Secrets[0].Env)
		require.Equal(t, []string{"/tmp/foo"}, ent.FSRead)
	})

	t.Run("SecretSourceOverrideUsesFinalSourceForEntitlements", func(t *testing.T) {
		ent := &EntitlementConf{}
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secrets=id=FOO,src=/tmp/foo", "webapp.secret.FOO=env=BAR"}, nil, nil, ent)
		require.NoError(t, err)
		require.Len(t, m["webapp"].Secrets, 1)
		require.Equal(t, "FOO", m["webapp"].Secrets[0].ID)
		require.Equal(t, "BAR", m["webapp"].Secrets[0].Env)
		require.Empty(t, m["webapp"].Secrets[0].FilePath)
		require.Empty(t, ent.FSRead)
	})

	t.Run("SecretSourceOverrideDuplicateID", func(t *testing.T) {
		ent := &EntitlementConf{}
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{
			"webapp.secret=id=FOO,env=FIRST",
			"webapp.secret=id=FOO,src=/tmp/foo",
			"webapp.secret.FOO=env=BAR",
		}, nil, nil, ent)
		require.NoError(t, err)
		require.Equal(t, []string{"id=FOO,env=BAR"}, stringify(m["webapp"].Secrets))
		require.Empty(t, ent.FSRead)
	})

	t.Run("SecretSourceOverrideUndeclared", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secret.BAR=env=BAR"}, nil, nil, &EntitlementConf{})
		require.Error(t, err)
		require.Equal(t, `secret "BAR" must be declared before it can be overridden`, err.Error())
	})

	t.Run("SecretSourceOverrideMismatchedID", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.secret.FOO=id=BAR,env=BAR"}, nil, nil, &EntitlementConf{})
		require.Error(t, err)
		require.Equal(t, `secret override id "BAR" does not match declared secret "FOO"`, err.Error())
	})

	t.Run("ShmSizeOverride", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.shm-size=256m"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, "256m", *m["webapp"].ShmSize)
	})

	t.Run("NetworkOverride", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.network=host"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, "host", *m["webapp"].NetworkMode)
	})

	t.Run("UlimitAlias", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.ulimits=nofile=2048:2048", "webapp.ulimit=nproc=1024:1024"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"nofile=2048:2048", "nproc=1024:1024"}, m["webapp"].Ulimits)
	})

	t.Run("ResourceLimitsOverride", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{
			"webapp.resources.memory=512m",
			"webapp.resources.cpu-quota=25000",
		}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, ptrstr("512m"), m["webapp"].Resources.Memory)
		require.Equal(t, int64(25000), *m["webapp"].Resources.CPUQuota)
	})

	t.Run("ResourceLimitsInvalidOverride", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.resources.cpu-quota=notanumber"}, nil, nil, &EntitlementConf{})
		require.Error(t, err)
	})

	t.Run("ResourceAlias", func(t *testing.T) {
		m, _, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.resource.memory=512m"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, ptrstr("512m"), m["webapp"].Resources.Memory)
	})

	t.Run("PullOverride", func(t *testing.T) {
		t.Parallel()
		m, g, err := ReadTargets(ctx, []File{fp}, []string{"webapp"}, []string{"webapp.pull=false"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, false, *m["webapp"].Pull)
		require.Equal(t, 1, len(g))
		require.Equal(t, []string{"webapp"}, g["default"].Targets)
	})

	t.Run("PatternOverride", func(t *testing.T) {
		t.Parallel()
		// same check for two cases
		multiTargetCheck := func(t *testing.T, m map[string]*Target, g map[string]*Group, err error) {
			require.NoError(t, err)
			require.Equal(t, 2, len(m))
			require.Equal(t, "foo", *m["webapp"].Dockerfile)
			require.Equal(t, ptrstr("webDEP"), m["webapp"].Args["VAR_INHERITED"])
			require.Equal(t, "foo", *m["webDEP"].Dockerfile)
			require.Equal(t, ptrstr("webDEP"), m["webDEP"].Args["VAR_INHERITED"])
			require.Equal(t, 1, len(g))
			sort.Strings(g["default"].Targets)
			require.Equal(t, []string{"webDEP", "webapp"}, g["default"].Targets)
		}

		cases := []struct {
			name      string
			targets   []string
			overrides []string
			check     func(*testing.T, map[string]*Target, map[string]*Group, error)
		}{
			{
				name:      "multi target single pattern",
				targets:   []string{"webapp", "webDEP"},
				overrides: []string{"web*.dockerfile=foo"},
				check:     multiTargetCheck,
			},
			{
				name:      "multi target multi pattern",
				targets:   []string{"webapp", "webDEP"},
				overrides: []string{"web*.dockerfile=foo", "*.args.VAR_BOTH=bar"},
				check:     multiTargetCheck,
			},
			{
				name:      "single target",
				targets:   []string{"webapp"},
				overrides: []string{"web*.dockerfile=foo"},
				check: func(t *testing.T, m map[string]*Target, g map[string]*Group, err error) {
					require.NoError(t, err)
					require.Equal(t, 1, len(m))
					require.Equal(t, "foo", *m["webapp"].Dockerfile)
					require.Equal(t, ptrstr("webDEP"), m["webapp"].Args["VAR_INHERITED"])
					require.Equal(t, 1, len(g))
					require.Equal(t, []string{"webapp"}, g["default"].Targets)
				},
			},
			{
				name:      "nomatch",
				targets:   []string{"webapp"},
				overrides: []string{"nomatch*.dockerfile=foo"},
				check: func(t *testing.T, m map[string]*Target, g map[string]*Group, err error) {
					// NOTE: I am unsure whether failing to match should always error out
					// instead of simply skipping that override.
					// Let's enforce the error and we can relax it later if users complain.
					require.Error(t, err)
					require.Equal(t, "could not find any target matching 'nomatch*'", err.Error())
				},
			},
		}
		for _, test := range cases {
			t.Run(test.name, func(t *testing.T) {
				m, g, err := ReadTargets(ctx, []File{fp}, test.targets, test.overrides, nil, nil, &EntitlementConf{})
				test.check(t, m, g, err)
			})
		}
	})
}

func TestOutputModifiersAfterOutputOverride(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`target "app" {}`),
	}
	tests := []struct {
		name      string
		overrides []string
		want      []string
	}{
		{"push false last", []string{"app.output=type=registry", "app.push=false"}, []string{}},
		{"push false first", []string{"app.push=false", "app.output=type=registry"}, []string{}},
		{"push true last", []string{"app.output=type=image", "app.push=true"}, []string{"type=image,push=true"}},
		{"push true first", []string{"app.push=true", "app.output=type=image"}, []string{"type=image,push=true"}},
		{"load last", []string{"app.output=type=registry", "app.load=true"}, []string{"type=docker", "type=registry"}},
		{"load first", []string{"app.load=true", "app.output=type=registry"}, []string{"type=docker", "type=registry"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for range 20 {
				m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, test.overrides, nil, nil, &EntitlementConf{})
				require.NoError(t, err)
				require.Equal(t, test.want, stringify(m["app"].Outputs))
			}
		})
	}
}

func TestPushOverride(t *testing.T) {
	t.Run("empty output", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.push=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 1, len(m["app"].Outputs))
		require.Equal(t, "type=image,push=true", m["app"].Outputs[0].String())
	})

	t.Run("type image", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=image,compression=zstd"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.push=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 1, len(m["app"].Outputs))
		require.Equal(t, "type=image,compression=zstd,push=true", m["app"].Outputs[0].String())
	})

	t.Run("type image push false", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=image,compression=zstd"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.push=false"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 1, len(m["app"].Outputs))
		require.Equal(t, "type=image,compression=zstd,push=false", m["app"].Outputs[0].String())
	})

	t.Run("type registry", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=registry"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.push=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 1, len(m["app"].Outputs))
		require.Equal(t, "type=registry", m["app"].Outputs[0].String())
	})

	t.Run("type registry push false", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=registry"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.push=false"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 0, len(m["app"].Outputs))
	})

	t.Run("type local and empty target", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "foo" {
		  		output = [ "type=local,dest=out" ]
			}
			target "bar" {
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"foo", "bar"}, []string{"*.push=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 2, len(m))
		require.Equal(t, 1, len(m["foo"].Outputs))
		require.Equal(t, []string{"type=local,dest=out"}, stringify(m["foo"].Outputs))
		require.Equal(t, 1, len(m["bar"].Outputs))
		require.Equal(t, []string{"type=image,push=true"}, stringify(m["bar"].Outputs))
	})

	t.Run("duplicate images preserve output order", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(`target "app" {
				output = [
					"type=image,push=true",
					"type=image,push=false",
					"type=registry",
					"type=local,dest=first",
					"type=local,dest=second",
				]
			}`),
		}
		for _, push := range []string{"false", "true"} {
			t.Run(push, func(t *testing.T) {
				m, _, err := ReadTargets(t.Context(), []File{fp}, []string{"app"}, []string{"app.push=" + push}, nil, nil, &EntitlementConf{})
				require.NoError(t, err)

				want := []string{"type=image,push=" + push}
				if push == "true" {
					want = append(want, "type=registry")
				}
				want = append(want, "type=local,dest=first", "type=local,dest=second")
				require.Equal(t, want, stringifyInOrder(m["app"].Outputs))
			})
		}
	})

	t.Run("inherited outputs", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "_common" {
				output = ["type=registry", "type=image,name=foo", "type=local,dest=out"]
			}
			target "api" {
				inherits = ["_common"]
			}
			target "app" {
				inherits = ["_common"]
			}
			target "combined" {
				inherits = ["app", "api"]
			}`),
		}
		// In combined, both parents share _common and api supplies the final outputs.
		original := []string{"type=registry", "type=image,name=foo", "type=local,dest=out"}
		for _, targets := range [][]string{
			{
				"api",
				"app",
				"combined",
			},
			{
				"app",
				"api",
				"combined",
			},
		} {
			for _, tc := range []struct {
				override string
				want     []string
			}{
				{
					override: "app.push=true",
					want:     []string{"type=registry", "type=image,name=foo,push=true", "type=local,dest=out"},
				},
				{
					override: "app.push=false",
					want:     []string{"type=image,name=foo,push=false", "type=local,dest=out"},
				},
			} {
				t.Run(strings.Join(targets, ",")+"/"+tc.override, func(t *testing.T) {
					m, _, err := ReadTargets(t.Context(), []File{fp}, targets, []string{tc.override}, nil, nil, &EntitlementConf{})
					require.NoError(t, err)
					require.Equal(t, original, stringifyInOrder(m["api"].Outputs))
					require.Equal(t, original, stringifyInOrder(m["combined"].Outputs))
					require.Equal(t, tc.want, stringifyInOrder(m["app"].Outputs))
				})
			}
		}
	})
}

func TestSecretSourceOverrideInherited(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "_common" {
			secret = ["id=token,env=COMMON_TOKEN"]
		}
		target "api" {
			inherits = ["_common"]
		}
		target "app" {
			inherits = ["_common"]
		}
		target "combined" {
			inherits = ["app", "api"]
		}`),
	}
	overrides := []string{"app.secret.token=env=APP_TOKEN"}
	for _, targets := range [][]string{
		{
			"api",
			"app",
		},
		{
			"app",
			"api",
		},
	} {
		t.Run(strings.Join(targets, ","), func(t *testing.T) {
			m, _, err := ReadTargets(t.Context(), []File{fp}, targets, overrides, nil, nil, &EntitlementConf{})
			require.NoError(t, err)
			require.Equal(t, []string{"id=token,env=COMMON_TOKEN"}, stringify(m["api"].Secrets))
			require.Equal(t, []string{"id=token,env=APP_TOKEN"}, stringify(m["app"].Secrets))
		})
	}

	t.Run("shared ancestor", func(t *testing.T) {
		// Both parents reuse _common in one resolution. The last parent, api,
		// must still supply the original secret after overriding app.
		m, _, err := ReadTargets(t.Context(), []File{fp}, []string{"combined"}, overrides, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, []string{"id=token,env=COMMON_TOKEN"}, stringify(m["combined"].Secrets))
	})
}

func TestLoadOverride(t *testing.T) {
	t.Run("empty output", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.load=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 1, len(m["app"].Outputs))
		require.Equal(t, "type=docker", m["app"].Outputs[0].String())
	})

	t.Run("type docker", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=docker"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.load=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 1, len(m["app"].Outputs))
		require.Equal(t, []string{"type=docker"}, stringify(m["app"].Outputs))
	})

	t.Run("type image", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=image"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.load=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 2, len(m["app"].Outputs))
		require.Equal(t, []string{"type=docker", "type=image"}, stringify(m["app"].Outputs))
	})

	t.Run("type image load false", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=image"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.load=false"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 1, len(m["app"].Outputs))
		require.Equal(t, []string{"type=image"}, stringify(m["app"].Outputs))
	})

	t.Run("type registry", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=registry"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.load=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 2, len(m["app"].Outputs))
		require.Equal(t, []string{"type=docker", "type=registry"}, stringify(m["app"].Outputs))
	})

	t.Run("type oci", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=oci,dest=out"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.load=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 2, len(m["app"].Outputs))
		require.Equal(t, []string{"type=docker", "type=oci,dest=out"}, stringify(m["app"].Outputs))
	})

	t.Run("type docker with dest", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "app" {
				output = ["type=docker,dest=out"]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{"*.load=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 2, len(m["app"].Outputs))
		require.Equal(t, []string{"type=docker", "type=docker,dest=out"}, stringify(m["app"].Outputs))
	})

	t.Run("type local and empty target", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "foo" {
		  		output = [ "type=local,dest=out" ]
			}
			target "bar" {
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"foo", "bar"}, []string{"*.load=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 2, len(m))
		require.Equal(t, 1, len(m["foo"].Outputs))
		require.Equal(t, []string{"type=local,dest=out"}, stringify(m["foo"].Outputs))
		require.Equal(t, 1, len(m["bar"].Outputs))
		require.Equal(t, []string{"type=docker"}, stringify(m["bar"].Outputs))
	})
}

func TestLoadAndPushOverride(t *testing.T) {
	t.Run("type local and empty target", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "foo" {
		  		output = [ "type=local,dest=out" ]
			}
			target "bar" {
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"foo", "bar"}, []string{"*.load=true", "*.push=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 2, len(m))

		require.Equal(t, 1, len(m["foo"].Outputs))
		require.Equal(t, []string{"type=local,dest=out"}, stringify(m["foo"].Outputs))

		require.Equal(t, 2, len(m["bar"].Outputs))
		require.Equal(t, []string{"type=docker", "type=image,push=true"}, stringify(m["bar"].Outputs))
	})

	t.Run("type registry", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "foo" {
		  		output = [ "type=registry" ]
			}`),
		}
		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"foo"}, []string{"*.load=true", "*.push=true"}, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
		require.Equal(t, 1, len(m))

		require.Equal(t, 2, len(m["foo"].Outputs))
		require.Equal(t, []string{"type=docker", "type=registry"}, stringify(m["foo"].Outputs))
	})
}

func TestReadTargetsCompose(t *testing.T) {
	t.Parallel()

	fp := File{
		Name: "docker-compose.yml",
		Data: []byte(
			`version: "3"
services:
  db:
    build: .
    command: ./entrypoint.sh
    image: docker.io/tonistiigi/db
  webapp:
    build:
      dockerfile: Dockerfile.webapp
      args:
        buildno: 1
`),
	}

	fp2 := File{
		Name: "docker-compose2.yml",
		Data: []byte(
			`version: "3"
services:
  newservice:
    build: .
  webapp:
    build:
      args:
        buildno2: 12
`),
	}

	fp3 := File{
		Name: "docker-compose3.yml",
		Data: []byte(
			`version: "3"
services:
  webapp:
    entrypoint: echo 1
`),
	}

	ctx := context.TODO()

	m, g, err := ReadTargets(ctx, []File{fp, fp2, fp3}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Equal(t, 3, len(m))
	_, ok := m["newservice"]

	require.True(t, ok)
	require.Equal(t, "Dockerfile.webapp", *m["webapp"].Dockerfile)
	require.Equal(t, ".", *m["webapp"].Context)
	require.Equal(t, ptrstr("1"), m["webapp"].Args["buildno"])
	require.Equal(t, ptrstr("12"), m["webapp"].Args["buildno2"])

	require.Equal(t, 1, len(g))
	sort.Strings(g["default"].Targets)
	require.Equal(t, []string{"db", "newservice", "webapp"}, g["default"].Targets)
}

func TestReadTargetsWithDotCompose(t *testing.T) {
	t.Parallel()

	fp := File{
		Name: "docker-compose.yml",
		Data: []byte(
			`version: "3"
services:
  web.app:
    build:
      dockerfile: Dockerfile.webapp
      args:
        buildno: 1
`),
	}

	fp2 := File{
		Name: "docker-compose2.yml",
		Data: []byte(
			`version: "3"
services:
  web_app:
    build:
      args:
        buildno2: 12
`),
	}

	ctx := context.TODO()

	m, _, err := ReadTargets(ctx, []File{fp}, []string{"web.app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(m))
	_, ok := m["web_app"]
	require.True(t, ok)
	require.Equal(t, "Dockerfile.webapp", *m["web_app"].Dockerfile)
	require.Equal(t, ptrstr("1"), m["web_app"].Args["buildno"])

	m, _, err = ReadTargets(ctx, []File{fp2}, []string{"web_app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(m))
	_, ok = m["web_app"]
	require.True(t, ok)
	require.Equal(t, "Dockerfile", *m["web_app"].Dockerfile)
	require.Equal(t, ptrstr("12"), m["web_app"].Args["buildno2"])

	m, g, err := ReadTargets(ctx, []File{fp, fp2}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(m))
	_, ok = m["web_app"]
	require.True(t, ok)
	require.Equal(t, "Dockerfile.webapp", *m["web_app"].Dockerfile)
	require.Equal(t, ".", *m["web_app"].Context)
	require.Equal(t, ptrstr("1"), m["web_app"].Args["buildno"])
	require.Equal(t, ptrstr("12"), m["web_app"].Args["buildno2"])

	require.Equal(t, 1, len(g))
	sort.Strings(g["default"].Targets)
	require.Equal(t, []string{"web_app"}, g["default"].Targets)
}

func TestHCLContextCwdPrefix(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "app" {
				context = "cwd://foo"
				dockerfile = "test"
			}`),
	}
	ctx := context.TODO()
	m, g, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"app"}, g["default"].Targets)

	require.Equal(t, 1, len(m))
	require.Contains(t, m, "app")
	assert.Equal(t, "test", *m["app"].Dockerfile)
	assert.Equal(t, "foo", *m["app"].Context)
	assert.Equal(t, filepath.Clean("foo/test"), bo["app"].Inputs.DockerfilePath)
	assert.Equal(t, "foo", bo["app"].Inputs.ContextPath)
}

func TestHCLDockerfileCwdPrefix(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "app" {
				context = "."
				dockerfile = "cwd://Dockerfile.app"
			}`),
	}
	ctx := context.TODO()

	cwd, err := os.Getwd()
	require.NoError(t, err)

	m, g, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"app"}, g["default"].Targets)

	require.Equal(t, 1, len(m))
	require.Contains(t, m, "app")
	assert.Equal(t, "cwd://Dockerfile.app", *m["app"].Dockerfile)
	assert.Equal(t, ".", *m["app"].Context)
	assert.Equal(t, filepath.Join(cwd, "Dockerfile.app"), bo["app"].Inputs.DockerfilePath)
	assert.Equal(t, ".", bo["app"].Inputs.ContextPath)
}

func TestContextPathRebase(t *testing.T) {
	fp := File{
		Name: filepath.Join("subdir", "docker-bake.hcl"),
		Data: []byte(`
target "base" {
  context = "base"
}

target "app" {
  context = "."
  dockerfile = "Dockerfile.app"
  contexts = {
    shared = "../shared"
    cwd = "cwd://local"
    linked = "target:base"
    image = "docker-image://alpine:latest"
    layout = "oci-layout://layout"
  }
}`),
	}

	m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{}, ParseOpt{
		FileRelativePaths: true,
	})
	require.NoError(t, err)

	require.Equal(t, filepath.ToSlash(filepath.Clean("subdir")), *m["app"].Context)
	require.Equal(t, "Dockerfile.app", *m["app"].Dockerfile)
	require.Equal(t, filepath.ToSlash(filepath.Clean("shared")), m["app"].Contexts["shared"])
	require.Equal(t, "cwd://local", m["app"].Contexts["cwd"])
	require.Equal(t, "target:base", m["app"].Contexts["linked"])
	require.Equal(t, "docker-image://alpine:latest", m["app"].Contexts["image"])
	require.Equal(t, "oci-layout://layout", m["app"].Contexts["layout"])
	require.Equal(t, filepath.ToSlash(filepath.Clean("subdir/base")), *m["base"].Context)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)
	require.Equal(t, filepath.ToSlash(filepath.Clean("subdir")), bo["app"].Inputs.ContextPath)
	require.Equal(t, filepath.Join("subdir", "Dockerfile.app"), bo["app"].Inputs.DockerfilePath)
	require.Equal(t, filepath.ToSlash(filepath.Clean("shared")), bo["app"].Inputs.NamedContexts["shared"].Path)
}

func TestDefaultContextRebase(t *testing.T) {
	fp := File{
		Name: filepath.Join("definitions", "docker-bake.hcl"),
		Data: []byte(`
target "app" {
  dockerfile-inline = <<EOT
FROM scratch
EOT
}`),
	}

	m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{}, ParseOpt{
		FileRelativePaths: true,
	})
	require.NoError(t, err)

	require.Equal(t, filepath.ToSlash(filepath.Clean("definitions")), *m["app"].Context)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)
	require.Equal(t, filepath.ToSlash(filepath.Clean("definitions")), bo["app"].Inputs.ContextPath)
}

func TestDefinitionPathBase(t *testing.T) {
	fp1 := File{
		Name: filepath.Join("one", "docker-bake.hcl"),
		Data: []byte(`
target "app" {
  context = "."
  contexts = {
    shared = "../shared"
  }
}

target "implicit" {
  dockerfile-inline = <<EOT
FROM scratch
EOT
}`),
	}
	fp2 := File{
		Name: filepath.Join("two", "docker-bake.hcl"),
		Data: []byte(`
target "app" {
  tags = ["app:latest"]
}

target "other" {
  context = "."
}`),
	}

	m, _, err := ReadTargets(context.TODO(), []File{fp1, fp2}, []string{"app", "implicit", "other"}, nil, nil, nil, &EntitlementConf{}, ParseOpt{
		FileRelativePaths: true,
	})
	require.NoError(t, err)

	require.Equal(t, filepath.ToSlash(filepath.Clean("one")), *m["app"].Context)
	require.Equal(t, filepath.ToSlash(filepath.Clean("shared")), m["app"].Contexts["shared"])
	require.Equal(t, []string{"app:latest"}, m["app"].Tags)
	require.Equal(t, filepath.ToSlash(filepath.Clean("one")), *m["implicit"].Context)
	require.Equal(t, filepath.ToSlash(filepath.Clean("two")), *m["other"].Context)
}

func TestInheritedContextRebase(t *testing.T) {
	t.Run("same file", func(t *testing.T) {
		fp := File{
			Name: filepath.Join("subdir", "docker-bake.hcl"),
			Data: []byte(`
target "base" {
  context = "basectx"
}

target "app" {
  inherits = ["base"]
  tags = ["app:latest"]
}`),
		}

		m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{}, ParseOpt{
			FileRelativePaths: true,
		})
		require.NoError(t, err)

		require.Equal(t, filepath.ToSlash(filepath.Clean("subdir/basectx")), *m["app"].Context)
	})

	t.Run("cross file", func(t *testing.T) {
		fp1 := File{
			Name: filepath.Join("one", "docker-bake.hcl"),
			Data: []byte(`
target "base" {
  context = "basectx"
}`),
		}
		fp2 := File{
			Name: filepath.Join("two", "docker-bake.hcl"),
			Data: []byte(`
target "app" {
  inherits = ["base"]
  tags = ["app:latest"]
}`),
		}

		m, _, err := ReadTargets(context.TODO(), []File{fp1, fp2}, []string{"app"}, nil, nil, nil, &EntitlementConf{}, ParseOpt{
			FileRelativePaths: true,
		})
		require.NoError(t, err)

		require.Equal(t, filepath.ToSlash(filepath.Clean("one/basectx")), *m["app"].Context)
	})
}

func TestTargetReferenceContextRebase(t *testing.T) {
	fp1 := File{
		Name: filepath.Join("one", "docker-bake.hcl"),
		Data: []byte(`
target "base" {
  context = "basectx"
}`),
	}
	fp2 := File{
		Name: filepath.Join("two", "docker-bake.hcl"),
		Data: []byte(`
target "app" {
  context = target.base.context
}`),
	}

	m, _, err := ReadTargets(context.TODO(), []File{fp1, fp2}, []string{"app"}, nil, nil, nil, &EntitlementConf{}, ParseOpt{
		FileRelativePaths: true,
	})
	require.NoError(t, err)

	require.Equal(t, filepath.ToSlash(filepath.Clean("one/basectx")), *m["app"].Context)
}

func TestOverridesNotRebased(t *testing.T) {
	fp := File{
		Name: filepath.Join("subdir", "docker-bake.hcl"),
		Data: []byte(`
target "app" {
  context = "."
  contexts = {
    shared = "../shared"
  }
}`),
	}

	m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, []string{
		"app.context=override",
		"app.contexts.shared=override-shared",
	}, nil, nil, &EntitlementConf{}, ParseOpt{
		FileRelativePaths: true,
	})
	require.NoError(t, err)

	require.Equal(t, "override", *m["app"].Context)
	require.Equal(t, "override-shared", m["app"].Contexts["shared"])
}

func TestComposePathRebase(t *testing.T) {
	fp := File{
		Name: filepath.Join("tests", "docker-compose.yml"),
		Data: []byte(`
services:
  debian:
    build:
      context: ./dockerfiles/debian
      additional_contexts:
        shared: ../shared
  implicit:
    build:
      dockerfile_inline: |
        FROM scratch
`),
	}

	m, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"debian", "implicit"}, nil, nil, nil, &EntitlementConf{}, ParseOpt{
		FileRelativePaths: true,
	})
	require.NoError(t, err)

	require.Equal(t, filepath.ToSlash(filepath.Clean("tests/dockerfiles/debian")), *m["debian"].Context)
	require.Equal(t, filepath.ToSlash(filepath.Clean("shared")), m["debian"].Contexts["shared"])
	require.Equal(t, filepath.ToSlash(filepath.Clean("tests")), *m["implicit"].Context)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)
	require.Equal(t, filepath.ToSlash(filepath.Clean("tests/dockerfiles/debian")), bo["debian"].Inputs.ContextPath)
	require.Equal(t, filepath.Join("tests", "dockerfiles", "debian", "Dockerfile"), bo["debian"].Inputs.DockerfilePath)
	require.Equal(t, filepath.ToSlash(filepath.Clean("tests")), bo["implicit"].Inputs.ContextPath)
}

func TestOverrideMerge(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "app" {
				platforms = ["linux/amd64"]
				output = ["foo"]
			}`),
	}
	ctx := context.TODO()
	m, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, []string{
		"app.platform=linux/arm",
		"app.platform=linux/ppc64le",
		"app.output=type=registry",
	}, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Equal(t, 1, len(m))
	_, ok := m["app"]
	require.True(t, ok)

	_, err = TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	require.Equal(t, []string{"linux/arm", "linux/ppc64le"}, m["app"].Platforms)
	require.Equal(t, 1, len(m["app"].Outputs))
	require.Equal(t, "type=registry", m["app"].Outputs[0].String())
}

func TestReadContexts(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
		target "base" {
			contexts = {
				foo: "bar"
				abc: "def"
			}
		}
		target "app" {
			inherits = ["base"]
			contexts = {
				foo: "baz"
			}
		}
		`),
	}

	ctx := context.TODO()
	m, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, []string{}, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Equal(t, 1, len(m))
	_, ok := m["app"]
	require.True(t, ok)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	ctxs := bo["app"].Inputs.NamedContexts
	require.Equal(t, 2, len(ctxs))

	require.Equal(t, "baz", ctxs["foo"].Path)
	require.Equal(t, "def", ctxs["abc"].Path)

	m, _, err = ReadTargets(ctx, []File{fp}, []string{"app"}, []string{"app.contexts.foo=bay", "base.contexts.ghi=jkl"}, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Equal(t, 1, len(m))
	_, ok = m["app"]
	require.True(t, ok)

	bo, err = TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	ctxs = bo["app"].Inputs.NamedContexts
	require.Equal(t, 3, len(ctxs))

	require.Equal(t, "bay", ctxs["foo"].Path)
	require.Equal(t, "def", ctxs["abc"].Path)
	require.Equal(t, "jkl", ctxs["ghi"].Path)

	// test resetting base values
	m, _, err = ReadTargets(ctx, []File{fp}, []string{"app"}, []string{"app.contexts.foo="}, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Equal(t, 1, len(m))
	_, ok = m["app"]
	require.True(t, ok)

	bo, err = TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	ctxs = bo["app"].Inputs.NamedContexts
	require.Equal(t, 1, len(ctxs))
	require.Equal(t, "def", ctxs["abc"].Path)
}

func TestReadContextFromTargetUnknown(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
		target "base" {
			contexts = {
				foo: "bar"
				abc: "def"
			}
		}
		target "app" {
			contexts = {
				foo: "baz"
				bar: "target:bar"
			}
		}
		`),
	}

	ctx := context.TODO()
	_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, []string{}, nil, nil, &EntitlementConf{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to find target bar")
}

func TestReadEmptyTargets(t *testing.T) {
	t.Parallel()

	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`target "app1" {}`),
	}

	fp2 := File{
		Name: "docker-compose.yml",
		Data: []byte(`
services:
  app2:
    build: {}
`),
	}

	ctx := context.TODO()

	m, _, err := ReadTargets(ctx, []File{fp, fp2}, []string{"app1", "app2"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Equal(t, 2, len(m))
	_, ok := m["app1"]
	require.True(t, ok)
	_, ok = m["app2"]
	require.True(t, ok)

	require.Equal(t, "Dockerfile", *m["app1"].Dockerfile)
	require.Equal(t, ".", *m["app1"].Context)
	require.Equal(t, "Dockerfile", *m["app2"].Dockerfile)
	require.Equal(t, ".", *m["app2"].Context)
}

func TestReadContextFromTargetChain(t *testing.T) {
	ctx := context.TODO()
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
		target "base" {
		}
		target "mid" {
			output = ["foo"]
			contexts = {
				parent: "target:base"
			}
		}
		target "app" {
			contexts = {
				foo: "baz"
				bar: "target:mid"
			}
		}
		target "unused" {}
		`),
	}

	m, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, []string{}, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Equal(t, 3, len(m))
	app, ok := m["app"]
	require.True(t, ok)

	require.Equal(t, 2, len(app.Contexts))

	mid, ok := m["mid"]
	require.True(t, ok)
	require.Equal(t, 1, len(mid.Outputs))
	require.Equal(t, "type=cacheonly", mid.Outputs[0].String())
	require.Equal(t, 1, len(mid.Contexts))

	base, ok := m["base"]
	require.True(t, ok)
	require.Equal(t, 0, len(base.Contexts))
}

func TestReadContextFromTargetInfiniteLoop(t *testing.T) {
	ctx := context.TODO()
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
		target "mid" {
			output = ["foo"]
			contexts = {
				parent: "target:app"
			}
		}
		target "app" {
			contexts = {
				foo: "baz"
				bar: "target:mid"
			}
		}
		`),
	}
	_, _, err := ReadTargets(ctx, []File{fp}, []string{"app", "mid"}, []string{}, nil, nil, &EntitlementConf{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "infinite loop from")
}

func TestReadContextFromTargetMultiPlatform(t *testing.T) {
	ctx := context.TODO()
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
		target "mid" {
			output = ["foo"]
			platforms = ["linux/amd64", "linux/arm64"]
		}
		target "app" {
			contexts = {
				bar: "target:mid"
			}
			platforms = ["linux/amd64", "linux/arm64"]
		}
		`),
	}
	_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, []string{}, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
}

func TestReadContextFromTargetInvalidPlatforms(t *testing.T) {
	ctx := context.TODO()
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
		target "mid" {
			output = ["foo"]
			platforms = ["linux/amd64", "linux/riscv64"]
		}
		target "app" {
			contexts = {
				bar: "target:mid"
			}
			platforms = ["linux/amd64", "linux/arm64"]
		}
		`),
	}
	_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, []string{}, nil, nil, &EntitlementConf{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "are not a subset of")
}

func TestReadContextFromTargetSubsetPlatforms(t *testing.T) {
	ctx := context.TODO()
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
		target "mid" {
			output = ["foo"]
			platforms = ["linux/amd64", "linux/riscv64", "linux/arm64"]
		}
		target "app" {
			contexts = {
				bar: "target:mid"
			}
			platforms = ["linux/amd64", "linux/arm64"]
		}
		`),
	}
	_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, []string{}, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
}

func TestReadTargetsDefault(t *testing.T) {
	t.Parallel()
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
target "default" {
  dockerfile = "test"
}`),
	}

	m, g, err := ReadTargets(ctx, []File{f}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	require.Equal(t, 1, len(m))
	require.Equal(t, "test", *m["default"].Dockerfile)
}

func TestReadTargetsSpecified(t *testing.T) {
	t.Parallel()
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
target "image" {
  dockerfile = "test"
}`),
	}

	_, _, err := ReadTargets(ctx, []File{f}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.Error(t, err)

	m, g, err := ReadTargets(ctx, []File{f}, []string{"image"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"image"}, g["default"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, "test", *m["image"].Dockerfile)
}

func TestReadTargetsGroup(t *testing.T) {
	t.Parallel()
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
group "foo" {
  targets = ["image"]
}
target "image" {
  dockerfile = "test"
}`),
	}

	m, g, err := ReadTargets(ctx, []File{f}, []string{"foo"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 2, len(g))
	require.Equal(t, []string{"foo"}, g["default"].Targets)
	require.Equal(t, []string{"image"}, g["foo"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, "test", *m["image"].Dockerfile)
}

func TestReadTargetsGroupAndTarget(t *testing.T) {
	t.Parallel()
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
group "foo" {
  targets = ["image"]
}
target "foo" {
  dockerfile = "bar"
}
target "image" {
  dockerfile = "test"
}`),
	}

	m, g, err := ReadTargets(ctx, []File{f}, []string{"foo"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 2, len(g))
	require.Equal(t, []string{"foo"}, g["default"].Targets)
	require.Equal(t, []string{"image"}, g["foo"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, "test", *m["image"].Dockerfile)

	m, g, err = ReadTargets(ctx, []File{f}, []string{"foo", "foo"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 2, len(g))
	require.Equal(t, []string{"foo"}, g["default"].Targets)
	require.Equal(t, []string{"image"}, g["foo"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, "test", *m["image"].Dockerfile)
}

func TestReadTargetsMixed(t *testing.T) {
	t.Parallel()
	ctx := context.TODO()

	fhcl := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
group "default" {
  targets = ["image"]
}
target "nocache" {
  no-cache = true
}
group "release" {
  targets = ["image-release"]
}
target "image" {
  inherits = ["nocache"]
  output = ["type=docker"]
}
target "image-release" {
  inherits = ["image"]
  output = ["type=image,push=true"]
  tags = ["user/app:latest"]
}`),
	}

	fyml := File{
		Name: "docker-compose.yml",
		Data: []byte(`
services:
  addon:
    build:
      context: .
      dockerfile: ./Dockerfile
      args:
        CT_ECR: foo
        CT_TAG: bar
    image: ct-addon:bar
    environment:
      - NODE_ENV=test
      - AWS_ACCESS_KEY_ID=dummy
      - AWS_SECRET_ACCESS_KEY=dummy
  aws:
    build:
      dockerfile: ./aws.Dockerfile
      args:
        CT_ECR: foo
        CT_TAG: bar
    image: ct-fake-aws:bar`),
	}

	fjson := File{
		Name: "docker-bake.json",
		Data: []byte(`{
	 "group": {
	   "default": {
	     "targets": [
	       "image"
	     ]
	   }
	 },
	 "target": {
	   "image": {
	     "context": ".",
	     "dockerfile": "Dockerfile",
	     "output": [
	       "type=docker"
	     ]
	   }
	 }
	}`),
	}

	m, g, err := ReadTargets(ctx, []File{fhcl}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"image"}, g["default"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, 1, len(m["image"].Outputs))
	require.Equal(t, "type=docker", m["image"].Outputs[0].String())

	m, g, err = ReadTargets(ctx, []File{fhcl}, []string{"image-release"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"image-release"}, g["default"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, 1, len(m["image-release"].Outputs))
	require.Equal(t, "type=image,push=true", m["image-release"].Outputs[0].String())

	m, g, err = ReadTargets(ctx, []File{fhcl}, []string{"image", "image-release"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"image", "image-release"}, g["default"].Targets)
	require.Equal(t, 2, len(m))
	require.Equal(t, ".", *m["image"].Context)
	require.Equal(t, 1, len(m["image-release"].Outputs))
	require.Equal(t, "type=image,push=true", m["image-release"].Outputs[0].String())

	m, g, err = ReadTargets(ctx, []File{fyml, fhcl}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"image"}, g["default"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, ".", *m["image"].Context)

	m, g, err = ReadTargets(ctx, []File{fjson}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"image"}, g["default"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, ".", *m["image"].Context)

	m, g, err = ReadTargets(ctx, []File{fyml}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	sort.Strings(g["default"].Targets)
	require.Equal(t, []string{"addon", "aws"}, g["default"].Targets)
	require.Equal(t, 2, len(m))
	require.Equal(t, "./Dockerfile", *m["addon"].Dockerfile)
	require.Equal(t, "./aws.Dockerfile", *m["aws"].Dockerfile)

	m, g, err = ReadTargets(ctx, []File{fyml, fhcl}, []string{"addon", "aws"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	sort.Strings(g["default"].Targets)
	require.Equal(t, []string{"addon", "aws"}, g["default"].Targets)
	require.Equal(t, 2, len(m))
	require.Equal(t, "./Dockerfile", *m["addon"].Dockerfile)
	require.Equal(t, "./aws.Dockerfile", *m["aws"].Dockerfile)

	m, g, err = ReadTargets(ctx, []File{fyml, fhcl}, []string{"addon", "aws", "image"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 1, len(g))
	sort.Strings(g["default"].Targets)
	require.Equal(t, []string{"addon", "aws", "image"}, g["default"].Targets)
	require.Equal(t, 3, len(m))
	require.Equal(t, ".", *m["image"].Context)
	require.Equal(t, "./Dockerfile", *m["addon"].Dockerfile)
	require.Equal(t, "./aws.Dockerfile", *m["aws"].Dockerfile)
}

func TestReadTargetsSameGroupTarget(t *testing.T) {
	t.Parallel()
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
group "foo" {
  targets = ["foo"]
}
target "foo" {
  dockerfile = "bar"
}
target "image" {
  output = ["type=docker"]
}`),
	}

	m, g, err := ReadTargets(ctx, []File{f}, []string{"foo"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 2, len(g))
	require.Equal(t, []string{"foo"}, g["default"].Targets)
	require.Equal(t, []string{"foo"}, g["foo"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, "bar", *m["foo"].Dockerfile)

	m, g, err = ReadTargets(ctx, []File{f}, []string{"foo", "foo"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 2, len(g))
	require.Equal(t, []string{"foo"}, g["default"].Targets)
	require.Equal(t, []string{"foo"}, g["foo"].Targets)
	require.Equal(t, 1, len(m))
	require.Equal(t, "bar", *m["foo"].Dockerfile)
}

func TestReadTargetsSameGroupTargetMulti(t *testing.T) {
	t.Parallel()
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
group "foo" {
  targets = ["foo", "image"]
}
target "foo" {
  dockerfile = "bar"
}
target "image" {
  output = ["type=docker"]
}`),
	}

	m, g, err := ReadTargets(ctx, []File{f}, []string{"foo"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 2, len(g))
	require.Equal(t, []string{"foo"}, g["default"].Targets)
	require.Equal(t, []string{"foo", "image"}, g["foo"].Targets)
	require.Equal(t, 2, len(m))
	require.Equal(t, "bar", *m["foo"].Dockerfile)
	require.Equal(t, "type=docker", m["image"].Outputs[0].String())

	m, g, err = ReadTargets(ctx, []File{f}, []string{"foo", "image"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, 2, len(g))
	require.Equal(t, []string{"foo", "image"}, g["default"].Targets)
	require.Equal(t, []string{"foo", "image"}, g["foo"].Targets)
	require.Equal(t, 2, len(m))
	require.Equal(t, "bar", *m["foo"].Dockerfile)
	require.Equal(t, "type=docker", m["image"].Outputs[0].String())
}

func TestNestedInherits(t *testing.T) {
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
target "a" {
  args = {
    foo = "123"
    bar = "234"
  }
}
target "b" {
  inherits = ["a"]
  args = {
    bar = "567"
  }
}
target "c" {
  inherits = ["a"]
  args = {
    baz = "890"
  }
}
target "d" {
  inherits = ["b", "c"]
}`),
	}

	cases := []struct {
		name      string
		overrides []string
		want      map[string]*string
	}{
		{
			name:      "nested simple",
			overrides: nil,
			want:      map[string]*string{"bar": ptrstr("234"), "baz": ptrstr("890"), "foo": ptrstr("123")},
		},
		{
			name:      "nested with overrides first",
			overrides: []string{"a.args.foo=321", "b.args.bar=432"},
			want:      map[string]*string{"bar": ptrstr("234"), "baz": ptrstr("890"), "foo": ptrstr("321")},
		},
		{
			name:      "nested with overrides last",
			overrides: []string{"a.args.foo=321", "c.args.bar=432"},
			want:      map[string]*string{"bar": ptrstr("432"), "baz": ptrstr("890"), "foo": ptrstr("321")},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			m, g, err := ReadTargets(ctx, []File{f}, []string{"d"}, tt.overrides, nil, nil, &EntitlementConf{})
			require.NoError(t, err)
			require.Equal(t, 1, len(g))
			require.Equal(t, []string{"d"}, g["default"].Targets)
			require.Equal(t, 1, len(m))
			require.Equal(t, tt.want, m["d"].Args)
		})
	}
}

func TestNestedInheritsWithGroup(t *testing.T) {
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
target "grandparent" {
  output = ["type=docker"]
  args = {
    BAR = "fuu"
  }
}
target "parent" {
  inherits = ["grandparent"]
  args = {
    FOO = "bar"
  }
}
target "child1" {
  inherits = ["parent"]
}
target "child2" {
  inherits = ["parent"]
  args = {
    FOO2 = "bar2"
  }
}
group "default" {
  targets = [
    "child1",
    "child2"
  ]
}`),
	}

	cases := []struct {
		name      string
		overrides []string
		wantch1   map[string]*string
		wantch2   map[string]*string
	}{
		{
			name:      "nested simple",
			overrides: nil,
			wantch1:   map[string]*string{"BAR": ptrstr("fuu"), "FOO": ptrstr("bar")},
			wantch2:   map[string]*string{"BAR": ptrstr("fuu"), "FOO": ptrstr("bar"), "FOO2": ptrstr("bar2")},
		},
		{
			name:      "nested with overrides first",
			overrides: []string{"grandparent.args.BAR=fii", "child1.args.FOO=baaar"},
			wantch1:   map[string]*string{"BAR": ptrstr("fii"), "FOO": ptrstr("baaar")},
			wantch2:   map[string]*string{"BAR": ptrstr("fii"), "FOO": ptrstr("bar"), "FOO2": ptrstr("bar2")},
		},
		{
			name:      "nested with overrides last",
			overrides: []string{"grandparent.args.BAR=fii", "child2.args.FOO=baaar"},
			wantch1:   map[string]*string{"BAR": ptrstr("fii"), "FOO": ptrstr("bar")},
			wantch2:   map[string]*string{"BAR": ptrstr("fii"), "FOO": ptrstr("baaar"), "FOO2": ptrstr("bar2")},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			m, g, err := ReadTargets(ctx, []File{f}, []string{"default"}, tt.overrides, nil, nil, &EntitlementConf{})
			require.NoError(t, err)
			require.Equal(t, 1, len(g))
			require.Equal(t, []string{"child1", "child2"}, g["default"].Targets)
			require.Equal(t, 2, len(m))
			require.Equal(t, tt.wantch1, m["child1"].Args)
			require.Equal(t, []string{"type=docker"}, stringify(m["child1"].Outputs))
			require.Equal(t, tt.wantch2, m["child2"].Args)
			require.Equal(t, []string{"type=docker"}, stringify(m["child2"].Outputs))
		})
	}
}

func TestTargetName(t *testing.T) {
	ctx := context.TODO()
	cases := []struct {
		target  string
		wantErr bool
	}{
		{
			target:  "a",
			wantErr: false,
		},
		{
			target:  "abc",
			wantErr: false,
		},
		{
			target:  "a/b",
			wantErr: true,
		},
		{
			target:  "a.b",
			wantErr: true,
		},
		{
			target:  "_a",
			wantErr: false,
		},
		{
			target:  "a_b",
			wantErr: false,
		},
		{
			target:  "AbC",
			wantErr: false,
		},
		{
			target:  "AbC-0123",
			wantErr: false,
		},
	}
	for _, tt := range cases {
		t.Run(tt.target, func(t *testing.T) {
			_, _, err := ReadTargets(ctx, []File{{
				Name: "docker-bake.hcl",
				Data: []byte(`target "` + tt.target + `" {}`),
			}}, []string{tt.target}, nil, nil, nil, &EntitlementConf{})
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNestedGroupsWithSameTarget(t *testing.T) {
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
group "a" {
  targets = ["b", "c"]
}

group "b" {
  targets = ["d"]
}

group "c" {
  targets = ["b"]
}

target "d" {
  context = "."
  dockerfile = "./testdockerfile"
}

group "e" {
  targets = ["a", "f"]
}

target "f" {
  context = "./foo"
}`),
	}

	cases := []struct {
		names   []string
		targets []string
		groups  []string
		count   int
	}{
		{
			names:   []string{"a"},
			targets: []string{"a"},
			groups:  []string{"default", "a", "b", "c"},
			count:   1,
		},
		{
			names:   []string{"b"},
			targets: []string{"b"},
			groups:  []string{"default", "b"},
			count:   1,
		},
		{
			names:   []string{"c"},
			targets: []string{"c"},
			groups:  []string{"default", "b", "c"},
			count:   1,
		},
		{
			names:   []string{"d"},
			targets: []string{"d"},
			groups:  []string{"default"},
			count:   1,
		},
		{
			names:   []string{"e"},
			targets: []string{"e"},
			groups:  []string{"default", "a", "b", "c", "e"},
			count:   2,
		},
		{
			names:   []string{"a", "e"},
			targets: []string{"a", "e"},
			groups:  []string{"default", "a", "b", "c", "e"},
			count:   2,
		},
	}
	for _, tt := range cases {
		t.Run(strings.Join(tt.names, "+"), func(t *testing.T) {
			m, g, err := ReadTargets(ctx, []File{f}, tt.names, nil, nil, nil, &EntitlementConf{})
			require.NoError(t, err)

			var gnames []string
			for _, g := range g {
				gnames = append(gnames, g.Name)
			}
			sort.Strings(gnames)
			sort.Strings(tt.groups)
			require.Equal(t, tt.groups, gnames)

			sort.Strings(g["default"].Targets)
			sort.Strings(tt.targets)
			require.Equal(t, tt.targets, g["default"].Targets)

			require.Equal(t, tt.count, len(m))
			require.Equal(t, ".", *m["d"].Context)
			require.Equal(t, "./testdockerfile", *m["d"].Dockerfile)
		})
	}
}

func TestUnknownExt(t *testing.T) {
	dt := []byte(`
		target "app" {
			context = "dir"
			args = {
				v1 = "foo"
			}
		}
		`)
	dt2 := []byte(`
services:
  app:
    build:
      dockerfile: Dockerfile-alternate
      args:
        v2: "bar"
`)

	c, _, err := ParseFiles([]File{
		{Data: dt, Name: "c1.foo"},
		{Data: dt2, Name: "c2.bar"},
	}, nil, nil)
	require.NoError(t, err)

	require.Equal(t, 1, len(c.Targets))
	require.Equal(t, "app", c.Targets[0].Name)
	require.Equal(t, ptrstr("foo"), c.Targets[0].Args["v1"])
	require.Equal(t, ptrstr("bar"), c.Targets[0].Args["v2"])
	require.Equal(t, "dir", *c.Targets[0].Context)
	require.Equal(t, "Dockerfile-alternate", *c.Targets[0].Dockerfile)
}

func TestHCLNullVars(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`variable "FOO" {
				default = null
			}
			variable "BAR" {
				default = null
			}
			target "default" {
				args = {
					foo = FOO
					bar = "baz"
				}
				labels = {
					"com.docker.app.bar" = BAR
					"com.docker.app.baz" = "foo"
				}
			}`),
	}

	ctx := context.TODO()
	m, _, err := ReadTargets(ctx, []File{fp}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Equal(t, 1, len(m))
	_, ok := m["default"]
	require.True(t, ok)

	_, err = TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)
	require.Equal(t, map[string]*string{"bar": ptrstr("baz")}, m["default"].Args)
	require.Equal(t, map[string]*string{"com.docker.app.baz": ptrstr("foo")}, m["default"].Labels)
}

func TestJSONNullVars(t *testing.T) {
	fp := File{
		Name: "docker-bake.json",
		Data: []byte(
			`{
				"variable": {
					"FOO": {
						"default": null
					}
				},
				"target": {
					"default": {
						"args": {
							"foo": "${FOO}",
							"bar": "baz"
						}
					}
				}
			}`),
	}

	ctx := context.TODO()
	m, _, err := ReadTargets(ctx, []File{fp}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Equal(t, 1, len(m))
	_, ok := m["default"]
	require.True(t, ok)

	_, err = TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)
	require.Equal(t, map[string]*string{"bar": ptrstr("baz")}, m["default"].Args)
}

func TestReadLocalFilesDefault(t *testing.T) {
	tests := []struct {
		filenames []string
		expected  []string
	}{
		{
			filenames: []string{"abc.yml", "docker-compose.yml"},
			expected:  []string{"docker-compose.yml"},
		},
		{
			filenames: []string{"test.foo", "compose.yml", "docker-bake.hcl"},
			expected:  []string{"compose.yml", "docker-bake.hcl"},
		},
		{
			filenames: []string{"compose.yaml", "docker-compose.yml", "docker-bake.hcl"},
			expected:  []string{"compose.yaml", "docker-compose.yml", "docker-bake.hcl"},
		},
		{
			filenames: []string{"test.txt", "compsoe.yaml"}, // intentional misspell
			expected:  []string{},
		},
	}
	pwd, err := os.Getwd()
	require.NoError(t, err)

	for _, tt := range tests {
		t.Run(strings.Join(tt.filenames, "-"), func(t *testing.T) {
			dir := t.TempDir()
			t.Cleanup(func() { _ = os.Chdir(pwd) })
			require.NoError(t, os.Chdir(dir))
			for _, tf := range tt.filenames {
				require.NoError(t, os.WriteFile(tf, []byte(tf), 0644))
			}
			files, err := ReadLocalFiles(nil, nil, nil)
			require.NoError(t, err)
			if len(files) == 0 {
				require.Equal(t, len(tt.expected), len(files))
			} else {
				found := false
				for _, exp := range tt.expected {
					for _, f := range files {
						if f.Name == exp {
							found = true
							break
						}
					}
					require.True(t, found, exp)
				}
			}
		})
	}
}

func TestAttestDuplicates(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "default" {
                attest = ["type=sbom", "type=sbom,generator=custom", "type=sbom,foo=bar", "type=provenance,mode=max"]
            }`),
	}
	ctx := context.TODO()

	m, _, err := ReadTargets(ctx, []File{fp}, []string{"default"}, nil, nil, nil, &EntitlementConf{})
	require.Equal(t, []string{"type=provenance,mode=max", "type=sbom,foo=bar"}, stringify(m["default"].Attest))
	require.NoError(t, err)

	opts, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)
	require.Equal(t, map[string]*string{
		"sbom":       ptrstr("type=sbom,foo=bar"),
		"provenance": ptrstr("type=provenance,mode=max"),
	}, opts["default"].Attests)

	m, _, err = ReadTargets(ctx, []File{fp}, []string{"default"}, []string{"*.attest=type=sbom,disabled=true"}, nil, nil, &EntitlementConf{})
	require.Equal(t, []string{"type=provenance,mode=max", "type=sbom,disabled=true"}, stringify(m["default"].Attest))
	require.NoError(t, err)

	opts, err = TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)
	require.Equal(t, map[string]*string{
		"sbom":       nil,
		"provenance": ptrstr("type=provenance,mode=max"),
	}, opts["default"].Attests)
}

func TestExtraHostsDeterministicOrder(t *testing.T) {
	expected := []string{
		"alpha.example.com=1.1.1.1",
		"beta.example.com=2.2.2.2",
		"delta.example.com=4.4.4.4",
		"gamma.example.com=3.3.3.3",
	}
	for range 64 {
		bo, err := toBuildOpt(&Target{
			DockerfileInline: ptrstr("FROM scratch"),
			ExtraHosts: map[string]*string{
				"gamma.example.com": ptrstr("3.3.3.3"),
				"alpha.example.com": ptrstr("1.1.1.1"),
				"delta.example.com": ptrstr("4.4.4.4"),
				"beta.example.com":  ptrstr("2.2.2.2"),
			},
		}, &Input{})
		require.NoError(t, err)
		require.Equal(t, expected, bo.ExtraHosts)
	}
}

func TestResourceLimitsToBuildOpt(t *testing.T) {
	newInt64 := func(v int64) *int64 { return &v }
	bo, err := toBuildOpt(&Target{
		DockerfileInline: ptrstr("FROM scratch"),
		Resources: &buildflags.ResourcesConfig{
			Memory:     ptrstr("2g"),
			MemorySwap: ptrstr("4g"),
			CPUShares:  newInt64(1024),
			CPUPeriod:  newInt64(100000),
			CPUQuota:   newInt64(50000),
			CPUSetCPUs: ptrstr("0-3"),
			CPUSetMems: ptrstr("0,1"),
		},
	}, &Input{})
	require.NoError(t, err)
	require.Equal(t, int64(2*1024*1024*1024), bo.ResourceLimits.Memory.Value())
	require.Equal(t, int64(4*1024*1024*1024), bo.ResourceLimits.MemorySwap.Value())
	require.Equal(t, int64(1024), bo.ResourceLimits.CPUShares)
	require.Equal(t, int64(100000), bo.ResourceLimits.CPUPeriod)
	require.Equal(t, int64(50000), bo.ResourceLimits.CPUQuota)
	require.Equal(t, "0-3", bo.ResourceLimits.CPUSetCPUs)
	require.Equal(t, "0,1", bo.ResourceLimits.CPUSetMems)
}

func TestResourceLimitsUnlimitedSwap(t *testing.T) {
	bo, err := toBuildOpt(&Target{
		DockerfileInline: ptrstr("FROM scratch"),
		Resources:        &buildflags.ResourcesConfig{MemorySwap: ptrstr("-1")},
	}, &Input{})
	require.NoError(t, err)
	require.Equal(t, int64(-1), bo.ResourceLimits.MemorySwap.Value())
}

func TestResourceLimitsInvalid(t *testing.T) {
	_, err := toBuildOpt(&Target{
		DockerfileInline: ptrstr("FROM scratch"),
		Resources:        &buildflags.ResourcesConfig{Memory: ptrstr("notabyte")},
	}, &Input{})
	require.Error(t, err)
}

func TestResourcesObject(t *testing.T) {
	ctx := context.TODO()

	cpuShares, cpuQuota := int64(1024), int64(50000)
	want := &buildflags.ResourcesConfig{
		Memory:     ptrstr("2g"),
		MemorySwap: ptrstr("4g"),
		CPUShares:  &cpuShares,
		CPUQuota:   &cpuQuota,
		CPUSetCPUs: ptrstr("0-3"),
	}

	data := `target "app" {
		resources = {
			memory = "2g"
			memory-swap = "4g"
			cpu-shares = 1024
			cpu-quota = 50000
			cpuset-cpus = "0-3"
		}
	}`

	m, _, err := ReadTargets(ctx, []File{{Name: "docker-bake.hcl", Data: []byte(data)}}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, want, m["app"].Resources)
}

// TestResourcesInheritIsolation ensures merging resources from a shared base
// target doesn't leak a child's override into the base or a sibling.
func TestResourcesInheritIsolation(t *testing.T) {
	ctx := context.TODO()

	data := `target "base" {
		resources = {
			memory = "1g"
		}
	}
	target "child1" {
		inherits = ["base"]
		resources = {
			memory = "2g"
		}
	}
	target "child2" {
		inherits = ["base"]
	}`

	m, _, err := ReadTargets(ctx, []File{{Name: "docker-bake.hcl", Data: []byte(data)}}, []string{"child1", "child2"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Equal(t, ptrstr("2g"), m["child1"].Resources.Memory)
	require.Equal(t, ptrstr("1g"), m["child2"].Resources.Memory)
}

func TestAnnotations(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "app" {
				output = ["type=image,name=foo"]
				annotations = ["manifest[linux/amd64]:foo=bar"]
			}`),
	}
	ctx := context.TODO()
	m, g, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"app"}, g["default"].Targets)

	require.Equal(t, 1, len(m))
	require.Contains(t, m, "app")
	require.Equal(t, "type=image,name=foo", m["app"].Outputs[0].String())
	require.Equal(t, "manifest[linux/amd64]:foo=bar", m["app"].Annotations[0])

	require.Len(t, bo["app"].Exports, 1)
	require.Equal(t, "bar", bo["app"].Exports[0].Attrs["annotation-manifest[linux/amd64].foo"])
}

func TestRefOnlyCacheOptions(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "app" {
				output = ["type=image,name=foo"]
        cache-from = ["ref1,ref2"]
			}`),
	}
	ctx := context.TODO()
	m, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	require.Len(t, m, 1)
	require.Contains(t, m, "app")
	require.Equal(t, buildflags.CacheOptions{
		{Type: "registry", Attrs: map[string]string{"ref": "ref1"}},
		{Type: "registry", Attrs: map[string]string{"ref": "ref2"}},
	}, m["app"].CacheFrom)
}

func TestHCLEntitlements(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "app" {
				entitlements = ["security.insecure", "network.host"]
			}`),
	}
	ctx := context.TODO()
	m, g, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"app"}, g["default"].Targets)

	require.Equal(t, 1, len(m))
	require.Contains(t, m, "app")
	require.Len(t, m["app"].Entitlements, 2)
	require.Equal(t, "security.insecure", m["app"].Entitlements[0])
	require.Equal(t, "network.host", m["app"].Entitlements[1])

	require.Len(t, bo["app"].Allow, 2)
	require.Equal(t, entitlements.EntitlementSecurityInsecure.String(), bo["app"].Allow[0])
	require.Equal(t, entitlements.EntitlementNetworkHost.String(), bo["app"].Allow[1])
}

func TestEntitlementsForNetHostCompose(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "app" {
				dockerfile = "app.Dockerfile"
			}`),
	}

	fp2 := File{
		Name: "docker-compose.yml",
		Data: []byte(
			`services:
  app:
    build:
      network: "host"
`),
	}

	ctx := context.TODO()
	m, g, err := ReadTargets(ctx, []File{fp, fp2}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"app"}, g["default"].Targets)

	require.Equal(t, 1, len(m))
	require.Contains(t, m, "app")
	require.Len(t, m["app"].Entitlements, 1)
	require.Equal(t, "network.host", m["app"].Entitlements[0])
	require.Equal(t, "host", *m["app"].NetworkMode)

	require.Len(t, bo["app"].Allow, 1)
	require.Equal(t, entitlements.EntitlementNetworkHost.String(), bo["app"].Allow[0])
	require.Equal(t, "host", bo["app"].NetworkMode)
}

func TestEntitlementsForNetHost(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "app" {
				dockerfile = "app.Dockerfile"
				network = "host"
			}`),
	}

	ctx := context.TODO()
	m, g, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"app"}, g["default"].Targets)

	require.Equal(t, 1, len(m))
	require.Contains(t, m, "app")
	require.Len(t, m["app"].Entitlements, 1)
	require.Equal(t, "network.host", m["app"].Entitlements[0])
	require.Equal(t, "host", *m["app"].NetworkMode)

	require.Len(t, bo["app"].Allow, 1)
	require.Equal(t, entitlements.EntitlementNetworkHost.String(), bo["app"].Allow[0])
	require.Equal(t, "host", bo["app"].NetworkMode)
}

func TestNetNone(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(
			`target "app" {
				dockerfile = "app.Dockerfile"
				network = "none"
			}`),
	}

	ctx := context.TODO()
	m, g, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)

	bo, err := TargetsToBuildOpt(m, &Input{})
	require.NoError(t, err)

	require.Equal(t, 1, len(g))
	require.Equal(t, []string{"app"}, g["default"].Targets)

	require.Equal(t, 1, len(m))
	require.Contains(t, m, "app")
	require.Len(t, m["app"].Entitlements, 0)
	require.Equal(t, "none", *m["app"].NetworkMode)

	require.Len(t, bo["app"].Allow, 0)
	require.Equal(t, "none", bo["app"].NetworkMode)
}

func TestVariableValidation(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
variable "FOO" {
  validation {
    condition = FOO != ""
    error_message = "FOO is required."
  }
}
target "app" {
  args = {
    FOO = FOO
  }
}
`),
	}

	ctx := context.TODO()

	t.Run("Valid", func(t *testing.T) {
		t.Setenv("FOO", "bar")
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
	})

	t.Run("Invalid", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "FOO is required.")
	})
}

func TestVariableValidationMulti(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
variable "FOO" {
  validation {
    condition = FOO != ""
    error_message = "FOO is required."
  }
  validation {
    condition = strlen(FOO) > 4
    error_message = "FOO must be longer than 4 characters."
  }
}
target "app" {
  args = {
    FOO = FOO
  }
}
`),
	}

	ctx := context.TODO()

	t.Run("Valid", func(t *testing.T) {
		t.Setenv("FOO", "barbar")
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
	})

	t.Run("InvalidLength", func(t *testing.T) {
		t.Setenv("FOO", "bar")
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "FOO must be longer than 4 characters.")
	})

	t.Run("InvalidEmpty", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "FOO is required.")
	})
}

func TestVariableValidationWithDeps(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
variable "FOO" {}
variable "BAR" {
  validation {
    condition = FOO != ""
    error_message = "BAR requires FOO to be set."
  }
}
target "app" {
  args = {
    BAR = BAR
  }
}
`),
	}

	ctx := context.TODO()

	t.Run("Valid", func(t *testing.T) {
		t.Setenv("FOO", "bar")
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
	})

	t.Run("SetBar", func(t *testing.T) {
		t.Setenv("FOO", "bar")
		t.Setenv("BAR", "baz")
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
	})

	t.Run("Invalid", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "BAR requires FOO to be set.")
	})
}

func TestVariableValidationTyped(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
variable "FOO" {
  default = 0
  validation {
    condition = FOO > 5
    error_message = "FOO must be greater than 5."
  }
}
target "app" {
  args = {
    FOO = FOO
  }
}
`),
	}

	ctx := context.TODO()

	t.Run("Valid", func(t *testing.T) {
		t.Setenv("FOO", "10")
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.NoError(t, err)
	})

	t.Run("Invalid", func(t *testing.T) {
		_, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "FOO must be greater than 5.")
	})
}

func TestVariableValidationConditionNull(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
variable "PORT" {
  default = 3000
  validation {}
}
target "app" {
  args = {
    PORT = PORT
  }
}
`),
	}

	_, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "Condition expression must return either true or false, not null")
}

func TestVariableValidationConditionUnknownValue(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
variable "PORT" {
  default = 3000
  validation {
    condition = "foo"
  }
}
target "app" {
  args = {
    PORT = PORT
  }
}
`),
	}

	_, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "Invalid condition result value: a bool is required")
}

func TestVariableValidationInvalidErrorMessage(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
variable "FOO" {
  default = 0
  validation {
    condition = FOO > 5
  }
}
target "app" {
  args = {
    FOO = FOO
  }
}
`),
	}

	_, _, err := ReadTargets(context.TODO(), []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "This check failed, but has an invalid error message")
}

// https://github.com/docker/buildx/issues/2822
func TestVariableEmpty(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
variable "FOO" {
  default = ""
}
target "app" {
  output = [FOO]
}
`),
	}

	ctx := context.TODO()
	m, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Contains(t, m, "app")
	require.Len(t, m["app"].Outputs, 0)
}

// https://github.com/docker/buildx/issues/2858
func TestOverrideEmpty(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
target "app" {
  output = ["./bin"]
}
`),
	}

	ctx := context.TODO()
	m, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, []string{"app.output="}, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Contains(t, m, "app")
	require.Len(t, m["app"].Outputs, 0)
}

func TestEmptyDockerfile(t *testing.T) {
	fp := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
target "app" {
  dockerfile = ""
}
`),
	}

	ctx := context.TODO()
	m, _, err := ReadTargets(ctx, []File{fp}, []string{"app"}, nil, nil, nil, &EntitlementConf{})
	require.NoError(t, err)
	require.Contains(t, m, "app")
	require.Equal(t, "Dockerfile", *m["app"].Dockerfile)
}

// https://github.com/docker/buildx/issues/2859
func TestGroupTargetsWithDefault(t *testing.T) {
	t.Run("OnTarget", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`target "default" {
					dockerfile = "Dockerfile"
					platforms = ["linux/amd64"]
				}
				target "multiarch" {
					dockerfile = "Dockerfile"
					platforms = ["linux/amd64","linux/arm64","linux/arm/v7","linux/arm/v6"]
				}`),
		}
		ctx := context.TODO()
		_, g, err := ReadTargets(ctx, []File{fp}, []string{"default", "multiarch"}, nil, nil, nil, &EntitlementConf{})
		require.NoError(t, err)

		require.Equal(t, 1, len(g))
		require.Equal(t, 2, len(g["default"].Targets))
		require.Equal(t, []string{"default", "multiarch"}, g["default"].Targets)
	})

	t.Run("OnGroup", func(t *testing.T) {
		fp := File{
			Name: "docker-bake.hcl",
			Data: []byte(
				`group "default" {
					targets = ["app", "multiarch"]
				}
				target "app" {
					dockerfile = "app.Dockerfile"
				}
				target "foo" {
					dockerfile = "foo.Dockerfile"
				}
				target "multiarch" {
					dockerfile = "Dockerfile"
					platforms = ["linux/amd64","linux/arm64","linux/arm/v7","linux/arm/v6"]
				}`),
		}
		ctx := context.TODO()
		_, g, err := ReadTargets(ctx, []File{fp}, []string{"default", "foo"}, nil, nil, nil, &EntitlementConf{})
		require.NoError(t, err)

		require.Equal(t, 1, len(g))
		require.Equal(t, 3, len(g["default"].Targets))
		require.Equal(t, []string{"app", "foo", "multiarch"}, g["default"].Targets)
	})
}

func TestMatchNames(t *testing.T) {
	ctx := context.TODO()

	f := File{
		Name: "docker-bake.hcl",
		Data: []byte(`
group "default" {
  targets = ["foo", "foo-bar"]
}
group "baz" {
  targets = ["baz-foo", "baz-bar", "baz-fuu"]
}
target "foo" {}
target "foo-bar" {}
target "foo-baz" {}
target "foo-fuu" {}
target "bar-foo" {}
target "bar-baz" {}
target "bar-fuu" {}
target "baz-foo" {}
target "baz-bar" {}
target "baz-fuu" {}
target "mtx" {
  name = "mtx-${foo}-${bar}-${baz}"
  matrix = {
    foo = ["a"]
    bar = ["b", "c"]
    baz = ["d", "e", "f"]
  }
}
`),
	}

	cases := []struct {
		name     string
		pattern  []string
		expected []string
		wantErr  bool
	}{
		{
			name:     "single",
			pattern:  []string{"foo"},
			expected: []string{"foo"},
		},
		{
			name:     "starts with",
			pattern:  []string{"foo-*"},
			expected: []string{"foo-bar", "foo-baz", "foo-fuu"},
		},
		{
			name:     "starts with group",
			pattern:  []string{"baz*"},
			expected: []string{"baz-bar", "baz-foo", "baz-fuu"},
		},
		{
			name:     "matrix",
			pattern:  []string{"mtx"},
			expected: []string{"mtx-a-b-d", "mtx-a-b-e", "mtx-a-b-f", "mtx-a-c-d", "mtx-a-c-e", "mtx-a-c-f"},
		},
		{
			name:     "matrix starts with",
			pattern:  []string{"mtx-a-b-*"},
			expected: []string{"mtx-a-b-d", "mtx-a-b-e", "mtx-a-b-f"},
		},
		{
			name:     "any",
			pattern:  []string{"*"},
			expected: []string{"bar-baz", "bar-foo", "bar-fuu", "baz-bar", "baz-foo", "baz-fuu", "foo", "foo-bar", "foo-baz", "foo-fuu", "mtx-a-b-d", "mtx-a-b-e", "mtx-a-b-f", "mtx-a-c-d", "mtx-a-c-e", "mtx-a-c-f"},
		},
		{
			name:     "any with group",
			pattern:  []string{"*", "default"},
			expected: []string{"bar-baz", "bar-foo", "bar-fuu", "baz-bar", "baz-foo", "baz-fuu", "foo", "foo-bar", "foo-baz", "foo-fuu", "mtx-a-b-d", "mtx-a-b-e", "mtx-a-b-f", "mtx-a-c-d", "mtx-a-c-e", "mtx-a-c-f"},
		},
		{
			name:    "not found",
			pattern: []string{"aaa-*"},
			wantErr: true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			m, _, err := ReadTargets(ctx, []File{f}, tt.pattern, nil, nil, nil, &EntitlementConf{})
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				keys := make([]string, 0, len(m))
				for k := range m {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				require.Equal(t, tt.expected, keys)
			}
		})
	}
}

func TestRemoteURLWithSubdir(t *testing.T) {
	tests := []struct {
		name   string
		remote string
		subdir string
		want   string
	}{
		{
			name:   "git no ref",
			remote: "https://github.com/docker/buildx.git",
			subdir: "components/interface",
			want:   "https://github.com/docker/buildx.git#:components/interface",
		},
		{
			name:   "git with ref",
			remote: "https://github.com/docker/buildx.git#main",
			subdir: "components/interface",
			want:   "https://github.com/docker/buildx.git#main:components/interface",
		},
		{
			name:   "git with existing subdir",
			remote: "https://github.com/docker/buildx.git#main:base",
			subdir: "components/interface",
			want:   "https://github.com/docker/buildx.git#main:base/components/interface",
		},
		{
			name:   "git query ref",
			remote: "https://github.com/docker/buildx.git?branch=main",
			subdir: "components/interface",
			want:   "https://github.com/docker/buildx.git?branch=main#:components/interface",
		},
		{
			name:   "non git",
			remote: "https://example.com/context.tar.gz",
			subdir: "components/interface",
			want:   "https://example.com/context.tar.gz",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := remoteURLWithSubdir(tt.remote, tt.subdir)
			assert.Equal(t, tt.want, got)
		})
	}
}

func stringify[V fmt.Stringer](values []V) []string {
	s := stringifyInOrder(values)
	sort.Strings(s)
	return s
}

func stringifyInOrder[V fmt.Stringer](values []V) []string {
	s := make([]string, len(values))
	for i, v := range values {
		s[i] = v.String()
	}
	return s
}
