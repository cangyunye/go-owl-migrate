//go:build !windows

package dscrypto

import "os"

// secureKeyFile limits the key file to its owner on POSIX systems.
func secureKeyFile(path string) error {
	return os.Chmod(path, 0o600)
}
