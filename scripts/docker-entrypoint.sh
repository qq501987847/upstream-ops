#!/bin/sh
set -eu

# Compose mounts the same host directory at both paths.  The read-only mount is
# a guard against an overridden writable mount silently creating a new database.
data_dir="${UPSTREAM_OPS_DATA_DIR:-}"
verify_dir="${UPSTREAM_OPS_DATA_VERIFY_DIR:-}"

if [ -n "$data_dir" ] && [ -n "$verify_dir" ]; then
  data_identity="$(stat -c '%d:%i' "$data_dir")"
  verify_identity="$(stat -c '%d:%i' "$verify_dir")"
  filesystem_type="$(stat -f -c '%T' "$data_dir")"

  if [ "$data_identity" != "$verify_identity" ] || [ "$filesystem_type" = "tmpfs" ]; then
    echo "refusing to start: persistent data mount is not active" >&2
    echo "expected $data_dir and $verify_dir to reference the same non-tmpfs directory" >&2
    exit 78
  fi
fi

exec upstream-ops "$@"
