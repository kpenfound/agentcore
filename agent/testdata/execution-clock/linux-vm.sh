#!/bin/sh
set -eu

export DEBIAN_FRONTEND=noninteractive
case "$(uname -m)" in
x86_64) emulator=qemu-system-x86; kernel=linux-image-amd64; console=ttyS0 ;;
aarch64) emulator=qemu-system-arm; kernel=linux-image-arm64; console=ttyAMA0 ;;
*) echo "unsupported architecture $(uname -m)" >&2; exit 2 ;;
esac
apt-get update -qq >/dev/null
apt-get install -y -qq --no-install-recommends "$emulator" "$kernel" busybox-static cpio >/dev/null

temp=$(mktemp -d)
trap 'rm -rf "$temp"' EXIT
root=$temp/root
mkdir -p "$root/bin" "$root/dev" "$root/proc" "$root/sys" "$root/tmp"
cp /bin/busybox "$root/bin/"
cc -std=c11 -O2 -Wall -Wextra -Werror -static -pthread \
	/src/agent/testdata/execution-clock/linux.c -o "$root/bin/clock-probe"
cc -D_DEFAULT_SOURCE -std=c11 -Wall -Wextra -Werror -static -x c - -o "$root/bin/as-nobody" <<'C'
#include <grp.h>
#include <stdio.h>
#include <unistd.h>

int main(int argc, char **argv)
{
	if (argc < 2 || setgroups(0, NULL) || setgid(65534) || setuid(65534))
		return 1;
	execv(argv[1], argv + 1);
	perror("execv");
	return 1;
}
C
cat > "$root/init" <<'INIT'
#!/bin/busybox sh
set -e
/bin/busybox --install -s /bin
trap 'poweroff -f' EXIT
mount -t proc proc /proc
mount -t sysfs sys /sys
mount -t devtmpfs dev /dev
echo "kernel=$(uname -r) perf_event_paranoid=$(cat /proc/sys/kernel/perf_event_paranoid)"
as-nobody /bin/sh -c '
	/bin/clock-probe
	echo "default perf probe status=$?"
'
# This sets the policy only in this disposable VM. All probes run as UID 65534.
echo 2 > /proc/sys/kernel/perf_event_paranoid
echo "test perf_event_paranoid=$(cat /proc/sys/kernel/perf_event_paranoid)"
as-nobody /bin/sh -ec '
	id
	grep -E "^(CapEff|Seccomp|NoNewPrivs):" /proc/self/status
	/bin/clock-probe
	/bin/clock-probe --landlock
'
# Only the VM's init changes its clock. The unprivileged probe reads the timer.
mkfifo /tmp/clock-events
as-nobody /bin/clock-probe --clock-change >/tmp/clock-events &
probe=$!
{
	read -r ready
	[ "$ready" = "clock timer armed" ]
	date -s @1893456000 >/dev/null
	cat
} </tmp/clock-events
wait "$probe"
echo "execution clock probes passed"
INIT
chmod +x "$root/init"
(cd "$root" && find . | cpio --quiet -o -H newc | gzip -1 > "$temp/initrd")

case "$(uname -m)" in
x86_64) set -- qemu-system-x86_64 -cpu max ;;
aarch64) set -- qemu-system-aarch64 -M virt -cpu max ;;
esac
timeout 120 "$@" -smp 2 -m 512 -nographic -no-reboot -nic none \
	-kernel "$(find /boot -name 'vmlinuz-*' | head -1)" -initrd "$temp/initrd" \
	-append "console=$console panic=-1 quiet lsm=landlock" > "$temp/serial" 2>&1 || {
	cat "$temp/serial"
	exit 1
}
cat "$temp/serial"
grep -q '^execution clock probes passed' "$temp/serial"
