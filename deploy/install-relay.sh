#!/bin/sh
# Installs the dedicated loopback endpoint and enables the management socket.
set -eu
[ "$(id -u)" = 0 ]
src=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
state=/var/lib/jz02-relay
lib=/usr/local/libexec
test -x /usr/sbin/sshd
test -x /usr/bin/ssh-keyscan
test -x /usr/bin/ssh-keygen
getent passwd nobody >/dev/null
getent group jz02-console >/dev/null
# D-Bus resolves the LAN worker's Unix identity before allowing nmcli access.
for account in jz02-relay jz02-relay-lan; do
    if ! getent passwd "$account" >/dev/null; then
        useradd --system --no-create-home --user-group --home-dir /nonexistent --shell /usr/sbin/nologin --password '*' "$account"
    fi
    if ! getent passwd "$account" | awk -F: '$3 != 0 && $6 == "/nonexistent" && $7 == "/usr/sbin/nologin" {ok=1} END {exit !ok}'; then
        echo "Existing $account account does not match the dedicated forwarding account." >&2
        exit 1
    fi
done
install -d -m 0755 "$lib"
install -d -m 0700 "$state" "$state/current"
install -d -m 0755 /run/sshd
(
    flock -x 9
    if [ ! -s "$state/host_ed25519" ]; then
        keydir=$(mktemp -d "$state/.key.XXXXXXXX")
        trap 'rm -rf -- "$keydir"' EXIT
        ssh-keygen -q -N '' -C 'jz02-relay' -t ed25519 -f "$keydir/host_ed25519"
        mv -f "$keydir/host_ed25519" "$state/host_ed25519"
    fi
    # Recover the public half from the persistent private half on each install.
    ssh-keygen -y -f "$state/host_ed25519" > "$state/host_ed25519.pub.next"
    chmod 0644 "$state/host_ed25519.pub.next"
    mv -f "$state/host_ed25519.pub.next" "$state/host_ed25519.pub"
    install -m 0644 "$src/relay_broker.py" "$lib/jz02-relay-broker.py.next"
    mv -f "$lib/jz02-relay-broker.py.next" "$lib/jz02-relay-broker.py"
    install -m 0644 "$src/relay_lan.py" "$lib/jz02-relay-lan.py.next"
    mv -f "$lib/jz02-relay-lan.py.next" "$lib/jz02-relay-lan.py"
    for unit in jz02-relay-lan.service jz02-relay.service jz02-relay.socket jz02-relay@.service; do
        install -m 0644 "$src/$unit" "/etc/systemd/system/$unit"
    done
    systemctl daemon-reload
    systemctl enable --now jz02-relay.socket
) 9>"$state/.lock"
