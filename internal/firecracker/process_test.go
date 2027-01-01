package firecracker_test

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/guest"
)

// Run a separate VMM process so tests exercise the real CLI arguments, JSON,
// inherited lock, disk and socket lifetimes. Only KVM and vsock are simulated.
// The guest service and both Actions process boundaries are real.
func TestMain(tests *testing.M) {
	if filepath.Base(os.Args[0]) == "Runner.Worker" {
		if guest.Worker(os.Args) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "--no-api" {
		time.AfterFunc(time.Minute, func() { os.Exit(2) })
		if runVMM(os.Args[1:]) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(tests.Run())
}

type vmConfig struct {
	Boot struct {
		Kernel string `json:"kernel_image_path"`
		Args   string `json:"boot_args"`
	} `json:"boot-source"`
	Machine struct {
		VCPUs  int `json:"vcpu_count"`
		Memory int `json:"mem_size_mib"`
	} `json:"machine-config"`
	Drives []struct {
		Path     string `json:"path_on_host"`
		Root     bool   `json:"is_root_device"`
		ReadOnly bool   `json:"is_read_only"`
	} `json:"drives"`
	Network []struct {
		MAC string `json:"guest_mac"`
		Tap string `json:"host_dev_name"`
	} `json:"network-interfaces"`
	VSock struct {
		Path string `json:"uds_path"`
		CID  int    `json:"guest_cid"`
	} `json:"vsock"`
}

func runVMM(args []string) error {
	if len(args) != 5 || args[1] != "--config-file" || args[3] != "--id" ||
		os.Getenv("CONTROLLER_SECRET") != "" {
		return errors.New("unexpected VMM process arguments or environment")
	}
	// A real guest has a separate descriptor table.
	unix.CloseOnExec(3)
	var cfg vmConfig
	data, err := os.ReadFile(args[2])
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	id := args[4]
	if id == "unlocked" {
		_ = unix.Flock(3, unix.LOCK_UN)
	}
	identity := fmt.Sprintf("%s.%d", id, cfg.VSock.CID-3)
	if err := cfg.check(identity); err != nil {
		return err
	}
	if err := cfg.prepareGuest(id); err != nil {
		return err
	}
	socket, err := net.Listen("unix", cfg.VSock.Path)
	if err != nil {
		return err
	}
	dir := filepath.Dir(cfg.VSock.Path)
	return guest.Serve(bridge{socket}, identity, dir)
}

func (cfg vmConfig) check(identity string) error {
	if cfg.Machine.VCPUs != 2 || cfg.Machine.Memory != 1024 ||
		cfg.Boot.Args != "reboot=k firecracker_ci.vm="+identity {
		return errors.New("invalid boot source or machine")
	}
	slot := cfg.VSock.CID - 3
	if !slices.Contains([]int{0, 1}, slot) || len(cfg.Network) != 1 ||
		cfg.Network[0].Tap != fmt.Sprintf("tap%d", slot) ||
		cfg.Network[0].MAC != fmt.Sprintf("02:fc:00:00:00:%02x", slot) {
		return errors.New("invalid network device")
	}
	if len(cfg.Drives) != 1 || !cfg.Drives[0].Root || cfg.Drives[0].ReadOnly ||
		filepath.Dir(cfg.Drives[0].Path) != filepath.Dir(cfg.VSock.Path) {
		return errors.New("invalid disk")
	}
	return nil
}

func (cfg vmConfig) prepareGuest(id string) error {
	disk := cfg.Drives[0].Path
	data, err := os.ReadFile(disk)
	if err != nil || string(data) != "clean" {
		return errors.New("expected a fresh disk")
	}
	if err := os.WriteFile(disk, []byte(id), 0o600); err != nil {
		return err
	}
	if id == "slow" {
		time.Sleep(time.Minute)
	}
	if err := os.Mkdir("bin", 0o700); err != nil {
		return err
	}
	// The fixture kernel points to the same external runner counterparts
	// used by the guest protocol tests.
	fixtures, err := os.ReadFile(cfg.Boot.Kernel)
	if err != nil {
		return err
	}
	for _, name := range []string{"Runner.Listener", "Runner.Worker"} {
		script, err := os.ReadFile(filepath.Join(string(fixtures), name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join("bin", name), script, 0o700); err != nil {
			return err
		}
	}
	return nil
}

type bridge struct{ net.Listener }

func (b bridge) Accept() (guest.Connection, error) {
	conn, err := b.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	request, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || request != "CONNECT 10789\n" {
		_ = conn.Close()
		return nil, errors.New("expected Firecracker CONNECT")
	}
	fault, _ := os.ReadFile("fault")
	if string(fault) == "crash" {
		os.Exit(1)
	}
	if string(fault) == "bad-handshake" {
		_, _ = io.WriteString(conn, "ERROR\n")
	}
	_, _ = io.WriteString(conn, "OK 1073741824\n")
	return stream{Conn: conn, fault: string(fault)}, nil
}

type stream struct {
	net.Conn
	fault string
}

func (s stream) Read(data []byte) (int, error) {
	n, err := s.Conn.Read(data)
	if s.fault == "lost-request" && n > 0 {
		return 0, io.EOF
	}
	return n, err
}

func (s stream) Write(data []byte) (int, error) {
	line := string(data)
	switch {
	case s.fault == "wrong-guest" && strings.HasPrefix(line, "FC1 "):
		return io.WriteString(s.Conn, "FC1 unrelated.1 ready\n")
	case s.fault == "lost-ack" && line == "started\n":
		return 0, s.Close()
	case s.fault == "reject" && line == "started\n":
		return io.WriteString(s.Conn, "private-fixture\n")
	default:
		return s.Conn.Write(data)
	}
}
