#!/bin/bash
# Cross-compile only the Linux LED helper. No compiler or SDK is needed on the stick.
set -euo pipefail
out=${1:-/tmp/jz02-led}
clang=${CLANG:-/opt/homebrew/opt/llvm/bin/clang}
ndk=${ANDROID_NDK_HOME:-"$HOME/Library/Android/sdk/ndk/27.0.12077973"}
llvm="$ndk/toolchains/llvm/prebuilt/darwin-x86_64"
builtins="$llvm/lib/clang/18/lib/baremetal/libclang_rt.builtins-aarch64.a"
src=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
deb=${MUSL_DEB:-$work/musl.deb}
if [[ ! -f "$deb" ]]; then
    curl -fsSL --max-time 60 --retry 2 \
        https://snapshot.debian.org/file/cf27ab474624b5692b9abef9fcad1a2c7bc19300 -o "$work/musl.deb"
    deb=$work/musl.deb
fi
echo "0a169a57bb055830fe398aa2b04bed5541cc1736361e670192f0b3235a7b3662  $deb" | shasum -a 256 -c -
ar -p "$deb" data.tar.xz | tar -C "$work" -xf -
lib="$work/usr/lib/aarch64-linux-musl"
for name in main board render state; do
    "$clang" -target aarch64-linux-musl -mcpu=cortex-a53 \
        -isystem "$work/usr/include/aarch64-linux-musl" -std=c11 -fstack-protector-strong \
        -O2 -Wall -Wextra -Werror -ffunction-sections -fdata-sections \
        -c "$src/$name.c" -o "$work/$name.o"
done
"$llvm/bin/ld.lld" -static -s -z noexecstack --gc-sections -o "$out" \
    "$lib/crt1.o" "$lib/crti.o" "$work"/{main,board,render,state}.o \
    "$lib/libc.a" "$builtins" "$lib/crtn.o"
shasum -a 256 "$out"
