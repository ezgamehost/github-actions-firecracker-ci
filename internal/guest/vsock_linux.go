package guest

import (
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// net.FileListener has no AF_VSOCK support. Use the runtime poller on a
// nonblocking file so a runner exit can interrupt a pending accept.
type vsock struct {
	*os.File
}

func listenVSock() (Listener, error) {
	flags := unix.SOCK_STREAM | unix.SOCK_CLOEXEC | unix.SOCK_NONBLOCK
	fd, err := unix.Socket(unix.AF_VSOCK, flags, 0)
	if err != nil {
		return nil, err
	}
	address := &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: Port}
	if err := unix.Bind(fd, address); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if err := unix.Listen(fd, 8); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &vsock{File: os.NewFile(uintptr(fd), "vsock")}, nil
}

func (sock *vsock) Accept() (Connection, error) {
	raw, err := sock.SyscallConn()
	if err != nil {
		return nil, err
	}
	for {
		var fd int
		var peer unix.Sockaddr
		var acceptErr error
		err := raw.Read(func(listener uintptr) bool {
			flags := unix.SOCK_CLOEXEC | unix.SOCK_NONBLOCK
			fd, peer, acceptErr = unix.Accept4(int(listener), flags)
			return !errors.Is(acceptErr, unix.EAGAIN)
		})
		if err != nil {
			return nil, err
		}
		if errors.Is(acceptErr, unix.EINTR) || errors.Is(acceptErr, unix.ECONNABORTED) {
			continue
		}
		if acceptErr != nil {
			return nil, acceptErr
		}
		if vm, ok := peer.(*unix.SockaddrVM); ok && vm.CID == unix.VMADDR_CID_HOST {
			return os.NewFile(uintptr(fd), "host"), nil
		}
		_ = unix.Close(fd)
	}
}

// Run starts the service under the unprivileged runner account in the runner root.
func Run() error {
	if os.Geteuid() == 0 {
		return errors.New("firecracker-guest requires an unprivileged runner account")
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return err
	}
	for _, arg := range strings.Fields(string(cmdline)) {
		if identity, ok := strings.CutPrefix(arg, IdentityArg); ok && identity != "" {
			listener, err := listenVSock()
			if err != nil {
				return err
			}
			return Serve(listener, identity, dir)
		}
	}
	return errors.New("missing guest identity on kernel command line")
}
