package buildflags

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestCacheOptions(t *testing.T) {
	t.Run("Normalize", func(t *testing.T) {
		opts := CacheOptions{
			{Type: "registry", Attrs: map[string]string{"ref": "first"}},
			{Type: "registry", Attrs: map[string]string{"ref": "second"}},
			{Type: "registry", Attrs: map[string]string{"ref": "first"}},
			{Type: "local", Attrs: map[string]string{"src": "cache"}},
			{Type: "registry", Attrs: map[string]string{"ref": "second"}},
			{Type: "gha"},
		}
		want := CacheOptions{opts[0], opts[1], opts[3], opts[5]}
		require.Equal(t, want, opts.Normalize())
		require.Equal(t, opts[0], opts[2])
	})

	t.Run("Merge after Normalize", func(t *testing.T) {
		opts := CacheOptions{
			{Type: "registry"},
			{Type: "local"},
			{Type: "gha"},
		}
		inline := &CacheOptionsEntry{Type: "inline"}
		inherited := opts[:2].Normalize()
		merged := inherited.Merge(CacheOptions{inline})
		require.Equal(t, CacheOptions{opts[0], opts[1], inline}, merged)
		require.Equal(t, "gha", opts[2].Type)
	})

	t.Run("Sibling merges after deduplication", func(t *testing.T) {
		registry := &CacheOptionsEntry{Type: "registry"}
		local := &CacheOptionsEntry{Type: "local"}
		gha := &CacheOptionsEntry{Type: "gha"}
		inherited := CacheOptions{registry, registry, registry}.Normalize()

		first := inherited.Merge(CacheOptions{local})
		second := inherited.Merge(CacheOptions{gha})
		require.Equal(t, CacheOptions{registry, local}, first)
		require.Equal(t, CacheOptions{registry, gha}, second)
	})

	t.Run("MarshalJSON", func(t *testing.T) {
		cache := CacheOptions{
			{Type: "registry", Attrs: map[string]string{"ref": "user/app:cache"}},
			{Type: "local", Attrs: map[string]string{"src": "path/to/cache"}},
		}

		expected := `[{"type":"registry","ref":"user/app:cache"},{"type":"local","src":"path/to/cache"}]`
		actual, err := json.Marshal(cache)
		require.NoError(t, err)
		require.JSONEq(t, expected, string(actual))
	})

	t.Run("UnmarshalJSON", func(t *testing.T) {
		in := `[{"type":"registry","ref":"user/app:cache"},{"type":"local","src":"path/to/cache"}]`

		var actual CacheOptions
		err := json.Unmarshal([]byte(in), &actual)
		require.NoError(t, err)

		expected := CacheOptions{
			{Type: "registry", Attrs: map[string]string{"ref": "user/app:cache"}},
			{Type: "local", Attrs: map[string]string{"src": "path/to/cache"}},
		}
		require.Equal(t, expected, actual)
	})

	t.Run("FromCtyValue", func(t *testing.T) {
		in := cty.TupleVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{
				"type": cty.StringVal("registry"),
				"ref":  cty.StringVal("user/app:cache"),
			}),
			cty.StringVal("type=local,src=path/to/cache"),
		})

		var actual CacheOptions
		err := actual.FromCtyValue(in, nil)
		require.NoError(t, err)

		expected := CacheOptions{
			{Type: "registry", Attrs: map[string]string{"ref": "user/app:cache"}},
			{Type: "local", Attrs: map[string]string{"src": "path/to/cache"}},
		}
		require.Equal(t, expected, actual)
	})

	t.Run("ToCtyValue", func(t *testing.T) {
		attests := CacheOptions{
			{Type: "registry", Attrs: map[string]string{"ref": "user/app:cache"}},
			{Type: "local", Attrs: map[string]string{"src": "path/to/cache"}},
		}

		actual := attests.ToCtyValue()
		expected := cty.ListVal([]cty.Value{
			cty.MapVal(map[string]cty.Value{
				"type": cty.StringVal("registry"),
				"ref":  cty.StringVal("user/app:cache"),
			}),
			cty.MapVal(map[string]cty.Value{
				"type": cty.StringVal("local"),
				"src":  cty.StringVal("path/to/cache"),
			}),
		})

		result := actual.Equals(expected)
		require.True(t, result.True())
	})
}

func TestCacheOptions_RefOnlyFormat(t *testing.T) {
	opts, err := ParseCacheEntry([]string{"ref1", "ref2"})
	require.NoError(t, err)
	require.Equal(t, CacheOptions{
		{Type: "registry", Attrs: map[string]string{"ref": "ref1"}},
		{Type: "registry", Attrs: map[string]string{"ref": "ref2"}},
	}, opts)
}

func TestCacheOptions_MissingTypeError(t *testing.T) {
	t.Run("ParseCacheEntry", func(t *testing.T) {
		_, err := ParseCacheEntry([]string{"test=test"})
		require.EqualError(t, err, `type required for "test=test"`)
	})

	t.Run("UnmarshalJSON", func(t *testing.T) {
		var actual CacheOptionsEntry
		err := json.Unmarshal([]byte(`{"ref":"user/app:cache"}`), &actual)
		require.EqualError(t, err, `type required for "{\"ref\":\"user/app:cache\"}"`)
	})
}
