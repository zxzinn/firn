#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
OUT_DIR="${FIRN_HOME:-$HOME/.firn}/images"
STATE_DIR="${FIRN_HOME:-$HOME/.firn}"
mkdir -p "$OUT_DIR" "$STATE_DIR/run"

echo "[firn-rootfs] compiling firn-guestd (linux/arm64)..."
if go version >/dev/null 2>&1; then
  GO_CMD=(go)
else
  GO_CMD=(mise exec go@1.27.4 -- go)
fi
(
  cd "$SCRIPT_DIR/firn-guestd"
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 "${GO_CMD[@]}" \
    build -ldflags="-s -w" -o "$SCRIPT_DIR/firn-guestd-bin" .
)
chmod 755 "$SCRIPT_DIR/firn-guestd-bin"

# Pick an available Docker context to build the Alpine ext4 image without requiring privileged mode.
DOCKER_ARGS=()
if [ -n "${BUILD_DOCKER_CONTEXT:-}" ]; then
  DOCKER_ARGS=(--context "$BUILD_DOCKER_CONTEXT")
elif docker --context firn info >/dev/null 2>&1; then
  DOCKER_ARGS=(--context firn)
elif docker info >/dev/null 2>&1; then
  DOCKER_ARGS=()
else
  echo "[firn-rootfs] no running Docker builder context found" >&2
  exit 1
fi

echo "[firn-rootfs] building Alpine 3.21 rootfs, kernel Image, and initramfs via Docker (${DOCKER_ARGS[*]:-default})..."
# Large random writes through a shared host mount can leave truncated VM images.
# Build on Linux storage and publish only after the archive reaches the host.
stage="$(mktemp -d "$OUT_DIR/.build.XXXXXXXX")"
trap 'rm -rf "$stage"' EXIT
docker ${DOCKER_ARGS[@]+"${DOCKER_ARGS[@]}"} run --rm --platform linux/arm64 -i \
  -v "$SCRIPT_DIR:/work:ro" \
  alpine:3.21 sh -euxo pipefail -c '
    exec 3>&1 1>&2
    mkdir -p /rootfs /tmp/work /out
    apk add --no-cache -q e2fsprogs python3 >/dev/null

    mkdir -p /rootfs/etc/apk
    cp /etc/apk/repositories /rootfs/etc/apk/repositories
    cp -a /etc/apk/keys /rootfs/etc/apk/keys
    apk --root /rootfs --initdb --no-cache -q add \
      alpine-base linux-virt mkinitfs docker docker-cli-compose \
      e2fsprogs iptables ip6tables iptables-legacy ca-certificates iproute2 kmod \
      busybox-extras curl bash procps-ng util-linux-misc conntrack-tools socat

    python3 - <<'\''PYEOF'\''
import gzip, struct
from pathlib import Path
raw = Path("/rootfs/boot/vmlinuz-virt").read_bytes()
if raw[4:8] != b"zimg":
    Path("/out/vmlinux.Image").write_bytes(raw)
else:
    off, size = struct.unpack("<II", raw[8:16])
    comp = raw[24:28].rstrip(b"\x00")
    payload = raw[off:off + size]
    if comp != b"gzip":
        raise RuntimeError(f"Unsupported kernel zimg compression: {comp!r}")
    Path("/out/vmlinux.Image").write_bytes(gzip.decompress(payload))
print("kernel Image bytes:", Path("/out/vmlinux.Image").stat().st_size)
PYEOF

    KVER="$(basename /rootfs/lib/modules/*)"
    cat >/rootfs/etc/mkinitfs/mkinitfs.conf <<EOF
features="base virtio ext4"
EOF
    chroot /rootfs /sbin/mkinitfs -c /etc/mkinitfs/mkinitfs.conf -o /boot/initramfs-virt "$KVER"
    cp /rootfs/boot/initramfs-virt /out/initramfs.img

    install -m 0755 /work/init /rootfs/sbin/init
    install -m 0755 /work/firn-guestd-bin /rootfs/usr/local/bin/firn-guestd
    printf "user_allow_other\n" >/rootfs/etc/fuse.conf
    mkdir -p /rootfs/etc/docker /rootfs/etc/rancher/k3s /rootfs/var/lib/firn /rootfs/mnt/rosetta /rootfs/mnt/virtiofs-home /rootfs/run/firn /rootfs/etc/firn /rootfs/etc/udhcpc
    rm -rf /rootfs/var/lib/docker
    ln -s /var/lib/firn/docker /rootfs/var/lib/docker
    cat >/rootfs/etc/docker/daemon.json <<'\''EOF'\''
{
  "data-root": "/var/lib/firn/docker",
  "storage-driver": "overlay2",
  "userland-proxy": false,
  "bip": "10.87.0.1/24",
  "host-gateway-ip": "10.89.0.1",
  "dns": ["10.87.0.1"],
  "exec-opts": ["native.cgroupdriver=cgroupfs"],
  "registry-mirrors": ["http://127.0.0.1:5000"],
  "log-driver": "json-file",
  "log-opts": { "max-size": "10m", "max-file": "3" },
  "default-address-pools": [
    { "base": "10.88.0.0/16", "size": 24 }
  ]
}
EOF
    cat >/rootfs/etc/rancher/k3s/registries.yaml <<'\''EOF'\''
mirrors:
  "docker.io":
    endpoint:
      - "http://127.0.0.1:5000"
EOF

    rm -f /out/rootfs.ext4.tmp
    truncate -s 2G /out/rootfs.ext4.tmp
    mke2fs -t ext4 -d /rootfs -L firn-root /out/rootfs.ext4.tmp >/dev/null
    mv /out/rootfs.ext4.tmp /out/rootfs.ext4
    chmod 0644 /out/vmlinux.Image /out/initramfs.img /out/rootfs.ext4
    tar -C /out -czf - vmlinux.Image initramfs.img rootfs.ext4 >&3
  ' | tar -xzf - -C "$stage"
mv "$stage"/{vmlinux.Image,initramfs.img,rootfs.ext4} "$OUT_DIR/"

printf '%s\n' "${FIRN_IMAGE_VERSION:-local-build}" >"$OUT_DIR/version.txt"

DATA_DISK="$STATE_DIR/data.ext4"
if [ ! -f "$DATA_DISK" ]; then
  echo "[firn-rootfs] creating sparse 120 GiB data disk at $DATA_DISK..."
  truncate -s 120G "$DATA_DISK"
fi

echo "[firn-rootfs] done:"
ls -lh "$OUT_DIR/vmlinux.Image" "$OUT_DIR/initramfs.img" "$OUT_DIR/rootfs.ext4" "$OUT_DIR/version.txt" "$DATA_DISK"
