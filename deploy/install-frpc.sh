#!/bin/sh
# Run on the target as root, with the verified vendor ARM64 binary as argument.
set -eu
if [ "$(id -u)" != 0 ] || [ "$(dpkg --print-architecture)" != arm64 ] || [ "$#" != 1 ]; then
    echo "Usage on ARM64 Debian as root: sh install-frpc.sh /path/to/frpc_linux_arm64" >&2
    exit 2
fi
src=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
lib=/usr/local/libexec
units=/etc/systemd/system
expected=1d93ec62b4fc46af3fc082b3f794bf09b5e1cbb41524ee5adb967b64236d9de0
install -d -m 0755 "$lib"
staging=$(mktemp -d "$lib/.jz02-frpc.XXXXXXXX")
trap 'rm -rf -- "$staging"' EXIT
install -m 0755 "$1" "$staging/jz02-frpc"
got=$(sha256sum "$staging/jz02-frpc" | cut -d ' ' -f 1)
if [ "$got" != "$expected" ]; then
    echo 'The ARM64 client digest does not match the pinned 0.51.0-sakura-15.1 release.' >&2
    exit 1
fi
"$staging/jz02-frpc" -v > "$staging/jz02-frpc.version"
grep -qF '0.51.0-sakura-15.1' "$staging/jz02-frpc.version"
chmod 0644 "$staging/jz02-frpc.version"
install -m 0644 "$src/frpc_broker.py" "$staging/jz02-frpc-broker.py"
install -m 0644 "$src/frpc_run.py" "$staging/jz02-frpc-run.py"
for unit in jz02-frpc.service jz02-frpc@.service jz02-frpc.socket; do
    test -r "$src/$unit"
done
getent group jz02-console >/dev/null
for file in "$staging"/*; do mv -f -- "$file" "$lib/"; done
for unit in jz02-frpc.service jz02-frpc@.service jz02-frpc.socket; do
    install -m 0644 "$src/$unit" "$units/$unit"
done
systemctl daemon-reload
systemctl enable --now jz02-frpc.socket
