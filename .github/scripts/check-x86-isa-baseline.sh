#!/usr/bin/env bash
# Fails when an x86-64 ELF binary declares that it needs more than the
# baseline x86-64 ISA (v2, v3 or v4). glibc's loader refuses to start such a
# binary on a CPU without those extensions ("CPU ISA level is lower than
# required"), and part of the proxy fleet runs on CPUs without AVX2.
set -euo pipefail

bin="${1:?usage: check-x86-isa-baseline.sh <binary>}"

notes=$(readelf -n "$bin")
needed=$(grep 'x86 ISA needed' <<<"$notes" || true)
echo "$bin: ${needed:-no x86 ISA needed note}"
if grep -qE 'x86-64-v[234]' <<<"$needed"; then
  echo "::error::$bin requires more than baseline x86-64; it will not start on older CPUs" >&2
  exit 1
fi
