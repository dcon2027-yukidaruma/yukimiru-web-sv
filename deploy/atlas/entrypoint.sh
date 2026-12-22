#!/bin/sh
set -eu
# Atlas 1.4.6+ can execute unsupported instructions on the production x86 VM.
# User-mode QEMU supplies those instructions without changing the host CPU.
if [ "$(uname -m)" = x86_64 ]; then
    exec qemu-x86_64 -cpu max /usr/local/bin/atlas "$@"
fi
exec /usr/local/bin/atlas "$@"
