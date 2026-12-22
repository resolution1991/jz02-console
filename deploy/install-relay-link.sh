#!/bin/sh
set -eu
[ "$(id -u)" = 0 ]
src=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
lib=/usr/local/libexec
test -x /usr/bin/nmcli
test -x /usr/sbin/iptables-restore
test -x /usr/sbin/ip6tables-restore
test -r "$lib/jz02-proxy-network.py"
test -r "$lib/jz02-relay-broker.py"
getent group jz02-frpc-egress >/dev/null || groupadd --system jz02-frpc-egress
getent group jz02-console >/dev/null
install -d -m 0700 /var/lib/jz02-relay
install -m 0644 "$src/relay_link.py" "$lib/jz02-relay-link.py.next"
mv -f "$lib/jz02-relay-link.py.next" "$lib/jz02-relay-link.py"
install -m 0644 "$src/proxy_lan.py" "$lib/jz02-proxy-lan.py.next"
mv -f "$lib/jz02-proxy-lan.py.next" "$lib/jz02-proxy-lan.py"
for unit in jz02-relay-link.socket jz02-relay-link@.service; do
    install -m 0644 "$src/$unit" "/etc/systemd/system/$unit"
done
install -d -m 0755 /etc/systemd/system/jz02-frpc.service.d
install -m 0644 "$src/jz02-frpc-egress.conf" /etc/systemd/system/jz02-frpc.service.d/50-uplink.conf
systemctl daemon-reload
systemctl enable --now jz02-relay-link.socket
# An already-running client needs the supplementary group before applying an egress choice.
pid=$(systemctl show --property=MainPID --value jz02-frpc.service)
gid=$(getent group jz02-frpc-egress | cut -d: -f3)
if [ "$pid" != 0 ] && ! awk -v gid="$gid" '$1=="Groups:" {for(i=2;i<=NF;i++) if($i==gid) ok=1} END {exit !ok}' "/proc/$pid/status"; then
    systemctl try-restart jz02-frpc.service
fi
