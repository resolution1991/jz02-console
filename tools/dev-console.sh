#!/bin/sh
# Ephemeral local HTTPS preview. Never use the generated identity on a device.
set -eu
umask 077
cd "$(dirname "$0")/.."
work=$(mktemp -d)
pid=
cleanup() {
    if [ -n "$pid" ]; then
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    fi
    rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP
go build -o "$work/console" .
cat > "$work/tls.cnf" <<'CONFIG'
[req]
distinguished_name = dn
prompt = no
x509_extensions = ext
[dn]
CN = 127.0.0.1
[ext]
subjectAltName = IP:127.0.0.1
CONFIG
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -config "$work/tls.cnf" \
    -keyout "$work/server.key" -out "$work/server.crt"
python3 -c 'import secrets; print(secrets.token_urlsafe(32))' > "$work/setup-token"
"$work/console" -listen 127.0.0.1:18443 -admin-state "$work/admin.json" \
    -setup-token-file "$work/setup-token" -tls-cert "$work/server.crt" \
    -tls-key "$work/server.key" -config-socket "$work/unused.sock" &
pid=$!
sleep 1
kill -0 "$pid" 2>/dev/null || { wait "$pid"; exit 1; }
printf 'https://127.0.0.1:18443/setup\n'
openssl x509 -in "$work/server.crt" -noout -fingerprint -sha256
printf '临时初始化令牌（仅供本机预览） '
cat "$work/setup-token"
wait "$pid"
