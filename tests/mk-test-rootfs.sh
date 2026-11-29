#!/bin/sh
# Builds a tiny root filesystem for the integration tests out of programs already on this
# computer: a shell, a few tools, the Xvfb X server and the test window. No downloads.
# Usage: mk-test-rootfs.sh OUTPUT.tar XCLIENT_BINARY
set -eu
out=$1
xclient=$2
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
command -v Xvfb >/dev/null || { echo "Xvfb is needed for the tests (package xvfb)" >&2; exit 1; }

mkdir -p "$root"/bin "$root"/etc/bunshin "$root"/tmp "$root"/root "$root"/var/log "$root"/run "$root"/usr/bin
copy() { # a program and every library it needs, at the same paths
	for f in "$@"; do
		p=$(command -v "$f")
		p=$(readlink -f "$p")
		cp "$p" "$root/bin/$(basename "$f")"
		ldd "$p" 2>/dev/null | grep -o '/[^ ]*' | while read -r lib; do
			mkdir -p "$root$(dirname "$lib")"
			[ -e "$root$lib" ] || cp -L "$lib" "$root$lib"
		done
	done
}
copy sh ls cat grep sleep mkdir rm sync id uname env head wc date hostname ps mount sha256sum od curl Xvfb xkbcomp
ln -s ../../bin/xkbcomp "$root/usr/bin/xkbcomp"
cp "$xclient" "$root/bin/xclient"
mkdir -p "$root/usr/share/X11" "$root/usr/lib/xorg"
cp -r /usr/share/X11/xkb "$root/usr/share/X11/xkb"
[ -e /usr/lib/xorg/protocol.txt ] && cp /usr/lib/xorg/protocol.txt "$root/usr/lib/xorg/"
mkdir -p "$root/var/lib/xkb"
printf 'root:x:0:0:root:/root:/bin/sh\nagent:x:1000:1000:agent:/tmp:/bin/sh\n' > "$root/etc/passwd"
printf 'root:x:0:\nagent:x:1000:\n' > "$root/etc/group"
echo bunshin > "$root/etc/hostname"
: > "$root/etc/machine-id"
cat > "$root/etc/bunshin/boot" <<'BOOT'
#!/bin/sh
Xvfb :1 -screen 0 1280x800x24 -nolisten tcp -ac +extension XTEST >/var/log/xvfb.log 2>&1 &
i=0
while [ ! -S /tmp/.X11-unix/X1 ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i + 1)); done
xclient 1 &
BOOT
chmod +x "$root/etc/bunshin/boot"
tar -C "$root" --owner=0 --group=0 -cf "$out" .
echo "wrote $out ($(du -sh "$out" | cut -f1))"
