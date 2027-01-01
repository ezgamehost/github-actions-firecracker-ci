# Firecracker host and guest setup

Each reservation gets a fresh writable copy of one Linux root image, one TAP
and one [vsock](https://github.com/firecracker-microvm/firecracker/blob/main/docs/vsock.md).
The guest accepts one GitHub Actions just-in-time (JIT) configuration. On
listener exit the guest requests a reboot, which [stops Firecracker][boot].
The controller removes the private disk and releases the slot after VM exit.

Use a dedicated Linux host and trusted private repositories. The driver runs
Firecracker directly with `--no-api --config-file` and its default seccomp
filters. It does **not** provision the jailer, network namespaces, cgroups
or a firewall. Review [Firecracker's production guidance][production] and
isolate the host before accepting any work. Do not run untrusted pull
requests or share the controller account with other services.

## Prepare the host

1. Install a verified [Firecracker release][releases] for the host architecture.
   Use a matching Linux guest kernel and runner architecture. For x86-64 use
   an uncompressed ELF `vmlinux`. See the [kernel and rootfs guide][image].
2. Create an unprivileged host account such as `fc-ci`. Grant it read/write
   access to `/dev/kvm` and `/dev/net/tun`, ownership of the TAPs and read
   access to the kernel and base image. Keep the binaries and base image
   read-only to this account. Set up the state directory on a private local
   filesystem with Unix sockets and `flock` support.

   ```sh
   sudo install -d -o fc-ci -g fc-ci -m 0700 /var/lib/firecracker-ci
   sudo -u fc-ci sh -ec 'test -r /dev/kvm && test -w /dev/kvm && test -w /dev/net/tun'
   sudo -u fc-ci /usr/local/bin/firecracker --version
   ```

3. Set the absolute paths, CPU count, guest RAM and TAPs in
   [the example YAML](../config.example.yaml). Leave room in the kernel command
   line for Firecracker's devices and the driver's reserved
   `firecracker_ci.vm=` argument. Never put secrets there. Keep
   `state_dir/vms/<vm-id>/vsock` below 108 bytes on Linux. Size storage for
   a full copy of the image per slot and memory for all guests plus the host.
4. Disable core dumps, unencrypted swap and backups or snapshots of live VM
   state. Use a process supervisor that leaves VMMs running on controller
   restart. A dedicated systemd service can use `KillMode=process` for this
   purpose. This deliberately leaves child processes alive on service stop.
   Drain all jobs before shutting down the host or changing TAP assignments.

## Configure TAPs and DHCP

Give each zero-based slot its own persistent TAP, in the exact order of
`firecracker.taps`. The driver uses MAC prefix `02:fc` plus the slot encoded
in four big-endian bytes. Slots 0 and 1 use `02:fc:00:00:00:00` and
`02:fc:00:00:00:01`. The guest CID starts at 3. Only the host initiates
control connections. No TCP port on the guest is needed.

For example, on an isolated test host with an unused subnet, create two
TAPs for `host_max_runners: 2` and `taps: [tap0, tap1]`. Adjust the pool
limits to fit. Keep the bridge separate from the physical LAN.

```sh
sudo ip link add fcbr0 type bridge
sudo ip addr add 172.30.240.1/24 dev fcbr0
sudo ip link set fcbr0 up
for tap in tap0 tap1; do
    sudo ip tuntap add dev "$tap" mode tap user fc-ci
    sudo ip link set "$tap" master fcbr0
    sudo bridge link set dev "$tap" isolated on
    sudo ip link set "$tap" up
done
bridge link show master fcbr0
```

Run DHCP on `fcbr0`. For example, this dedicated dnsmasq configuration
advertises the bridge as gateway and a public resolver. Choose a resolver
permitted by your network. Bind DHCP only on the isolated bridge.

```ini
interface=fcbr0
bind-dynamic
port=0
dhcp-range=172.30.240.10,172.30.240.200,255.255.255.0,1h
dhcp-option=option:router,172.30.240.1
dhcp-option=option:dns-server,1.1.1.1
```

Before enabling IPv4 forwarding, integrate the [Firecracker network
rules][network] with the host's existing firewall. Masquerade the guest
subnet on the uplink. Permit only return traffic into the bridge, DHCP to
the host and required outbound connections such as DNS and HTTPS to
[GitHub Actions endpoints][endpoints]. Block guest access to other guests,
the host's other services, internal networks and cloud metadata. Apply
equivalent IPv6 controls or disable guest IPv6. Keep the TAPs, firewall,
DHCP and forwarding configuration persistent across host restarts.

## Build a clean guest image

The following example targets x86-64 and a systemd Linux guest. Build a
static helper from this checkout and install it in the guest filesystem.
Use `GOARCH=arm64` for an aarch64 host and guest.

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/firecracker-guest ./cmd/firecracker-guest
```

Prepare a clean root tree using your distribution's image builder. Inside
the **guest image only**, make these changes.

- Enable virtio MMIO, block, net, ext4 and `CONFIG_VIRTIO_VSOCKETS=y` in
  the kernel. Include the drivers needed before mounting the root disk in
  the kernel. Use DHCP for the virtio NIC and start the helper after the
  network is online. Enable systemd-networkd and its wait-online service,
  configure DNS and leave the machine ID empty. The example's `ip=dhcp` is
  optional when user space configures networking. For example, install
  `/etc/systemd/network/10-virtio.network` with these settings.

  ```ini
  [Match]
  Driver=virtio_net

  [Network]
  DHCP=ipv4

  [DHCPv4]
  ClientIdentifier=mac
  ```
- Create a locked, unprivileged `runner` user with a writable home and no
  sudo, Docker socket, host mounts or login keys. This example uses UID and
  GID 1001. Install the helper at `/usr/local/bin/firecracker-guest` as
  root, mode 0755. Install CA roots, Git and the tools required by jobs.
- Verify and unpack a matching [Actions runner release][runner] into
  `/opt/actions-runner` and install its runtime dependencies. Keep this
  template root-owned and readable by `runner`. Include the original
  executable files `bin/Runner.Listener` and `bin/Runner.Worker`. Leave
  the runner unconfigured. Do not run `config.sh` or install a runner
  service. Exclude secrets, caches, swap, crash dumps and old job state.
- The [listener writes decoded credentials][jit-files] into its installation
  directory. Run it from a fresh **executable tmpfs** each boot. Create
  `/srv/runner` and add the following line to the guest's `/etc/fstab`.
  Adjust UID, GID, tmpfs limit and guest RAM together. Keep scratch space
  for large builds on the disposable disk at `/home/runner/_work`.

  ```fstab
  tmpfs /srv/runner tmpfs rw,nosuid,nodev,mode=0700,uid=1001,gid=1001,size=1536M 0 0
  ```

Install the following **guest-only** unit at
`/etc/systemd/system/firecracker-guest.service`. Its [exit actions][systemd]
reboot the machine. Never install or start this unit on the host.

```ini
[Unit]
Description=Single-use Actions guest
Wants=network-online.target
After=network-online.target
RequiresMountsFor=/srv/runner
SuccessAction=reboot-force
FailureAction=reboot-force

[Service]
Type=exec
User=runner
Group=runner
WorkingDirectory=/srv/runner
Environment=HOME=/home/runner
UMask=0077
LimitCORE=0
NoNewPrivileges=yes
ExecStartPre=/usr/bin/mountpoint -q /srv/runner
ExecStartPre=/usr/bin/cp -R /opt/actions-runner/. /srv/runner/
ExecStartPre=/usr/bin/mkdir -p /home/runner/_work
ExecStartPre=/usr/bin/ln -s /home/runner/_work /srv/runner/_work
ExecStart=/usr/local/bin/firecracker-guest
Restart=no

[Install]
WantedBy=multi-user.target
```

With `ROOT` set to the staged root tree, enable the unit offline, then
create a new raw ext4 image without a partition table. Choose a size for
your workload. Publish the image only after checking it.

```sh
set -eu
: "${ROOT:?set ROOT to the staged guest filesystem}"
test "$(realpath "$ROOT")" != /
sudo install -m 0755 bin/firecracker-guest "$ROOT/usr/local/bin/firecracker-guest"
sudo systemctl --root="$ROOT" enable firecracker-guest.service
image=$(mktemp)
truncate -s 12G "$image"
sudo mkfs.ext4 -d "$ROOT" -F "$image"
sudo e2fsck -fn "$image"
sudo install -o root -g fc-ci -m 0640 "$image" /opt/firecracker/runner.ext4
```

## Verify before enabling a pool

1. Run the portable process and socket tests on macOS or Linux.

   ```sh
   go test -race ./internal/firecracker ./internal/guest ./cmd/firecracker-guest
   ```

2. On the Linux host, use a separate smoke-test YAML with an unused first
   TAP and an existing private state directory. Run as the controller user
   from a checkout. The opt-in smoke test boots a real VM, verifies the
   guest identity and readiness and requests shutdown before registration.
   It does not contact GitHub or open credential files.

   ```sh
   ./bin/firecracker-ci --check --config /etc/firecracker-ci/smoke.yaml
   FIRECRACKER_CI_KVM_CONFIG=/etc/firecracker-ci/smoke.yaml \
       go test -count=1 -timeout=6m -run '^TestKVMGuest$' -v ./internal/firecracker
   ```

3. Limit a private sandbox pool to one slot and queue a matching job. Check
   the DHCP lease, HTTPS access, runner name, successful job and removal of
   the guest directory and GitHub registration. Repeat with a long-running
   job and restart only the controller while the worker is active. Check
   that the job finishes once and the next job sees a clean workspace.

## Recovery and shutdown

The host checks the guest's VM ID and slot over the private vsock before
any delivery. It consumes a one-use permit before writing the JIT payload.
The helper starts `Runner.Listener run` with the runner's [masked environment
input][input] `ACTIONS_RUNNER_INPUT_JITCONFIG`. It never passes the payload
as an argument or forwards runner output to host logs.

The [Actions dispatcher][dispatch] launches `bin/Runner.Worker`. The helper
interposes its own executable at that path in the temporary copy. Worker
startup and an idle-stop request compete for a single permission. Once
granted to a worker, the helper refuses retirement for the rest of the
listener's life. This protects running steps even if GitHub's busy signal
is delayed. The gate cannot arbitrate work still in transit from GitHub.
Test the dispatcher and JIT input contracts whenever upgrading the image.

Firecracker inherits a lock on the VM directory. Keep that descriptor open
and use the real Firecracker binary directly. The controller never signals
a stored PID on restart. A live lock with a failed handshake leaves the
reservation intact for investigation. Check the process, TAP, DHCP lease,
kernel, guest unit and socket path. Do not remove a live VM directory or
reuse its slot. Once the process exits the lock releases, and reconciliation
can remove the private disk even after a crash.

[boot]: https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md
[production]: https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md
[releases]: https://github.com/firecracker-microvm/firecracker/releases
[image]: https://github.com/firecracker-microvm/firecracker/blob/main/docs/rootfs-and-kernel-setup.md
[network]: https://github.com/firecracker-microvm/firecracker/blob/main/docs/network-setup.md
[endpoints]: https://docs.github.com/en/actions/reference/runners/self-hosted-runners#communication
[runner]: https://github.com/actions/runner/releases
[jit-files]: https://github.com/actions/runner/blob/main/src/Runner.Listener/Runner.cs
[systemd]: https://man7.org/linux/man-pages/man5/systemd.unit.5.html
[input]: https://github.com/actions/runner/blob/main/src/Runner.Listener/CommandSettings.cs
[dispatch]: https://github.com/actions/runner/blob/main/src/Runner.Listener/JobDispatcher.cs
