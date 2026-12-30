#!/usr/bin/env bash
# Run the same guest fixture under a real armhf Linux kernel, without a network or disk.
set -euo pipefail
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
root="$work/root"
mkdir "$root"
# Extract signed Debian packages without running foreign executables on the host.
# Only the kernel and a small userspace are needed in the disposable initramfs.
sudo mmdebstrap --mode=root --variant=extract --architectures=armhf \
  --keyring=/usr/share/keyrings/debian-archive-keyring.gpg \
  --include=linux-image-armmp,busybox-static,dash,coreutils,libc-bin,libc6-dev,mawk,tar,gzip,grep,diffutils,util-linux,iproute2,ncurses-base,libncurses-dev,libevent-dev,python3 \
  bookworm - https://deb.debian.org/debian | \
  tar -xf - -C "$root" --exclude='dev/*' --exclude='*/modules/*' --exclude='var/cache/*' --exclude='var/lib/apt/*'
# Link against the extracted guest libraries, not the runner's newer libc.
TMUX_ARMHF_ROOT="$root" sh scripts/ci-tmux.sh "$root/usr/local/bin"
cp -R vm-fixture "$root/mtci"
mv "$root"/boot/vmlinuz-*-armmp "$work/kernel"
mkdir -p "$root"/{proc,dev,sys,tmp,run,home/mtci}
chmod 0755 "$root" "$root/home" "$root/mtci"
ln -sf dash "$root/bin/sh"
ln -sf mawk "$root/usr/bin/awk"
printf '%s\n' 'root:x:0:0::/root:/bin/sh' 'mtci:x:1000:1000::/home/mtci:/bin/sh' > "$root/etc/passwd"
printf '%s\n' 'root:x:0:' 'mtci:x:1000:' > "$root/etc/group"
date +%s > "$root/clock"
cat > "$root/init" <<'GUEST'
#!/bin/sh
set -eu
export PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin
/bin/busybox mount -t devtmpfs devtmpfs /dev
exec </dev/console >/dev/console 2>&1
/bin/busybox mount -t proc proc /proc
/bin/busybox mount -t sysfs sysfs /sys
mkdir -p /dev/pts
/bin/busybox mount -t devpts devpts /dev/pts
ip link set lo up
date -s "@$(cat /clock)"
chmod 1777 /tmp
chown 1000:1000 /home/mtci
python3 -B /mtci/tests/ci_guest.py
echo MOBTERM_ARMV7_GUEST_PASSED
/bin/busybox reboot -f
GUEST
chmod +x "$root/init"
(cd "$root" && find . -print0 | cpio --null --owner=0:0 -o -H newc) | gzip -1 > "$work/root.cpio.gz"
# A kernel panic or early shutdown can also return exit code 0 from QEMU.
timeout 20m qemu-system-arm -machine virt -cpu cortex-a15 -m 1536 -smp 2 \
  -kernel "$work/kernel" -initrd "$work/root.cpio.gz" -append 'console=ttyAMA0 panic=1' \
  -nodefaults -nic none -no-reboot -display none -serial stdio | tee "$work/serial"
tr -d '\r' < "$work/serial" | grep -x MOBTERM_ARMV7_GUEST_PASSED
