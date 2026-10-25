//go:build !linux

package firecracker

import "errors"

// renameLinkIn needs Linux network namespaces; elsewhere renameTAP falls back to ip.
func renameLinkIn(_, _, _ string) error {
	return errors.New("renaming inside a network namespace needs Linux")
}
