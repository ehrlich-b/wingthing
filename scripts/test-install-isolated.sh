#!/bin/sh
# One real install/start/detach/reconnect/stop journey in disposable namespaces.
set -eu
exec python3 "$(dirname "$0")/install-loop.py" isolated "$@"
