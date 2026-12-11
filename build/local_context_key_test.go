package build

import (
	"path/filepath"
	"testing"
)

func TestLocalContextSharedKey(t *testing.T) {
	a, err := localContextSharedKey(filepath.Join("project-a", "repo"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := localContextSharedKey(filepath.Join("project-b", "repo"))
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("different directories must have distinct sync keys")
	}

	// The same directory should keep its key across relative and absolute forms.
	abs, err := filepath.Abs(filepath.Join("project-a", "repo"))
	if err != nil {
		t.Fatal(err)
	}
	same, err := localContextSharedKey(abs)
	if err != nil {
		t.Fatal(err)
	}
	if a != same {
		t.Fatal("relative and absolute forms must identify the same directory")
	}

	// Keep the original path in the key, including non-ASCII characters.
	unicodePath := filepath.Join(t.TempDir(), "项目")
	unicodeKey, err := localContextSharedKey(unicodePath)
	if err != nil {
		t.Fatal(err)
	}
	if unicodeKey != "local-v2:"+unicodePath {
		t.Fatalf("unexpected key for a non-ASCII path: %q", unicodeKey)
	}
}
