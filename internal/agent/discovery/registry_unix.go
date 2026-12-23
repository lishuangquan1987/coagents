//go:build !windows

package discovery

import "errors"

func readRegistryPath(subkey string, currentUser bool) (string, error) {
	return "", errors.New("registry only exists on Windows")
}
