#!/bin/sh
# Fake uv for the prefill tests: checks the environment and argv the runner
# passes, then echoes the spec (stdin) as the pinned list. A spec of "fail"
# exits non-zero.
[ "$UV_NO_CONFIG" = 1 ] || { echo "UV_NO_CONFIG is not 1" >&2; exit 3; }
[ -d "$HOME" ] || { echo "HOME is not a directory" >&2; exit 3; }
[ -n "$PATH" ] || { echo "PATH is empty" >&2; exit 3; }
[ -n "$UV_DEFAULT_INDEX" ] || { echo "UV_DEFAULT_INDEX is empty" >&2; exit 3; }
[ "$1 $2 $3" = "pip compile -" ] || { echo "unexpected argv: $*" >&2; exit 3; }
spec=$(cat)
[ "$spec" = fail ] && { echo "error: resolution failed" >&2; exit 1; }
printf '%s\n' "$spec"
