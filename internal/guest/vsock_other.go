//go:build !linux

package guest

import "errors"

// Run requires the guest kernel's virtio-vsock device.
func Run() error {
	return errors.New("guest requires Linux AF_VSOCK")
}
