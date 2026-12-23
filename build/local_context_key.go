package build

import (
	"fmt"
	"path/filepath"
)

func localContextSharedKey(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve local build context path %q: %w", path, err)
	}
	// Keep path-based keys separate from the earlier basename keys. The
	// session transport handles escaping values that go into headers.
	return "local-v2:" + abs, nil
}
