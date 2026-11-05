#!/bin/sh
# Usage: test-install-loop.sh [N] [evidence-directory]; Linux user namespaces required.
set -eu
exec python3 "$(dirname "$0")/install-loop.py" loop "$@"
