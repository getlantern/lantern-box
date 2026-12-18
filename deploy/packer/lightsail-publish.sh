#!/usr/bin/env bash
# Builds the lantern-box image for AWS Lightsail and prunes old ones.
#
# Lightsail can't import images, so the image is an instance snapshot of a
# provisioned build instance, copied to every region in REGIONS. lantern-cloud
# launches from the newest available lantern-box-* snapshot in a region.
#
# Usage:
#   VERSION=1.2.3 REGIONS=eu-central-1,ap-northeast-1 lightsail-publish.sh build
#   REGIONS=eu-central-1,ap-northeast-1 lightsail-publish.sh prune
#
# build: the first region in REGIONS is the build region.
# prune: in each region, keeps the newest KEEP (default 3) lantern-box snapshots and
#        deletes build instances and key pairs a killed run left (older than 6 hours).
#
# Needs aws, jq, ssh and ssh-keygen; the IAM policy is in README.md.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SNAPSHOT_PREFIX="lantern-box-"
BUILD_PREFIX="build-lantern-box-"
BLUEPRINT="${LIGHTSAIL_BLUEPRINT:-ubuntu_24_04}"
# The smallest dual-stack bundle: a snapshot only launches into a bundle of the
# same size or larger, so building small keeps every bundle lantern-cloud uses open.
BUNDLE="${LIGHTSAIL_BUILD_BUNDLE:-nano_3_0}"
KEEP="${KEEP:-3}"
POLL_SECS="${POLL_SECS:-10}"
# Poll counts; at POLL_SECS=10, not counting each poll's own time: boot and SSH
# 10min each, stop 10min, snapshot and each copy 60min.
BOOT_POLLS="${BOOT_POLLS:-60}"
STOP_POLLS="${STOP_POLLS:-60}"
SNAPSHOT_POLLS="${SNAPSHOT_POLLS:-360}"
SSH_USER="ubuntu"

log() { echo "==> $*" >&2; }
die() { echo "::error::$*" >&2; exit 1; }

regions_list() {
  [ -n "${REGIONS:-}" ] || die "REGIONS is required (comma-separated Lightsail regions)"
  tr ',' '\n' <<<"$REGIONS" | sed 's/[[:space:]]//g' | grep -v '^$'
}

# TZ=UTC: the CLI prints timestamps in the local zone, and prune parses them.
ls_aws() { TZ=UTC aws lightsail --output json "$@"; }

instance_state() {
  ls_aws get-instance --region "$1" --instance-name "$2" --query 'instance.state.name' --output text
}

snapshot_state() {
  ls_aws get-instance-snapshot --region "$1" --instance-snapshot-name "$2" \
    --query 'instanceSnapshot.state' --output text 2>/dev/null || echo missing
}

# wait_for <polls> <description> <command...>: retries the command POLL_SECS
# apart, up to <polls> times; exits the script on timeout.
wait_for() {
  local polls=$1 what=$2 i
  shift 2
  for ((i = 1; i <= polls; i++)); do
    if "$@"; then return 0; fi
    sleep "$POLL_SECS"
  done
  die "timed out waiting for ${what}"
}

ssh_opts() {
  echo -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
    -o ConnectTimeout=10 -o BatchMode=yes -i "$KEY"
}

remote() {
  # shellcheck disable=SC2046
  ssh $(ssh_opts) "${SSH_USER}@${IP}" "$@"
}

BUILD_REGION=""
INSTANCE=""
KEYPAIR=""
WORKDIR=""

cleanup_build() {
  local rc=$?
  if [ -n "$INSTANCE" ]; then
    log "deleting build instance ${INSTANCE}"
    ls_aws delete-instance --region "$BUILD_REGION" --instance-name "$INSTANCE" --force-delete-add-ons >/dev/null 2>&1 ||
      echo "::warning::could not delete build instance ${INSTANCE} in ${BUILD_REGION}; prune removes it after 6 hours" >&2
  fi
  if [ -n "$KEYPAIR" ]; then
    ls_aws delete-key-pair --region "$BUILD_REGION" --key-pair-name "$KEYPAIR" >/dev/null 2>&1 || true
  fi
  [ -n "$WORKDIR" ] && rm -rf "$WORKDIR"
  exit "$rc"
}

is_running() { [ "$(instance_state "$BUILD_REGION" "$INSTANCE")" = running ]; }
is_stopped() { [ "$(instance_state "$BUILD_REGION" "$INSTANCE")" = stopped ]; }
ssh_ready() { remote true </dev/null 2>/dev/null; }
snapshot_available() { [ "$(snapshot_state "$1" "$2")" = available ]; }

build() {
  : "${VERSION:?VERSION is required (image label, e.g. 1.2.3)}"
  mapfile -t regions < <(regions_list)
  BUILD_REGION="${regions[0]}"
  local name
  name="${SNAPSHOT_PREFIX}${VERSION}-$(date -u +%Y%m%d%H%M%S)"
  INSTANCE="build-${name}"
  KEYPAIR="build-${name}"
  WORKDIR=$(mktemp -d)
  KEY="${WORKDIR}/key"
  trap cleanup_build EXIT

  log "building ${name} in ${BUILD_REGION} (${BLUEPRINT}, ${BUNDLE})"
  ssh-keygen -q -t ed25519 -N '' -C "$KEYPAIR" -f "$KEY"
  ls_aws import-key-pair --region "$BUILD_REGION" --key-pair-name "$KEYPAIR" \
    --public-key-base64 "$(cat "${KEY}.pub")" >/dev/null
  ls_aws create-instances --region "$BUILD_REGION" --instance-names "$INSTANCE" \
    --availability-zone "${BUILD_REGION}a" --blueprint-id "$BLUEPRINT" --bundle-id "$BUNDLE" \
    --key-pair-name "$KEYPAIR" --tags key=managed-by,value=lantern-box-image-build >/dev/null

  wait_for "$BOOT_POLLS" "build instance to run" is_running
  IP=$(ls_aws get-instance --region "$BUILD_REGION" --instance-name "$INSTANCE" \
    --query 'instance.publicIpAddress' --output text)
  [ -n "$IP" ] && [ "$IP" != None ] || die "build instance has no public IP"
  wait_for "$BOOT_POLLS" "SSH on the build instance" ssh_ready
  remote 'cloud-init status --wait >/dev/null 2>&1 || true' </dev/null

  log "provisioning"
  remote 'sudo sh -s' <"${SCRIPT_DIR}/prepare-trust.sh"
  tar -C "${SCRIPT_DIR}/../trust" -cf - . | remote 'sudo tar -C /tmp/lantern-trust -xf -'
  remote 'cat > /tmp/otelcol.yaml' <"${SCRIPT_DIR}/otelcol.yaml"
  remote "sudo env VERSION=$(printf '%q' "$VERSION") bash -s" <"${SCRIPT_DIR}/provision.sh"

  log "cleaning up and generalizing"
  # Every box launched from the snapshot must get fresh cloud-init state,
  # machine-id and SSH host keys, and none of this build's keys.
  remote 'sudo bash -s' <<'CLEAN'
set -eu
apt-get clean
rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*
find /var/log -type f -exec truncate -s 0 {} +
rm -f /root/.bash_history /home/*/.bash_history
passwd -l root
sed -i 's/^PermitRootLogin.*/PermitRootLogin prohibit-password/' /etc/ssh/sshd_config
cloud-init clean --logs --seed
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id
rm -f /etc/ssh/ssh_host_*
rm -f /etc/ssh/sshd_config.d/50-cloud-init.conf
passwd -l ubuntu
: > /root/.ssh/authorized_keys 2>/dev/null || true
: > /home/ubuntu/.ssh/authorized_keys
CLEAN

  log "stopping the build instance"
  ls_aws stop-instance --region "$BUILD_REGION" --instance-name "$INSTANCE" >/dev/null
  wait_for "$STOP_POLLS" "build instance to stop" is_stopped

  log "snapshotting ${name}"
  ls_aws create-instance-snapshot --region "$BUILD_REGION" --instance-name "$INSTANCE" \
    --instance-snapshot-name "$name" --tags key=managed-by,value=lantern-box-image-build >/dev/null
  wait_for "$SNAPSHOT_POLLS" "snapshot ${name} in ${BUILD_REGION}" snapshot_available "$BUILD_REGION" "$name"

  local r failed=()
  for r in "${regions[@]:1}"; do
    log "copying ${name} to ${r}"
    if ! ls_aws copy-snapshot --region "$r" --source-region "$BUILD_REGION" \
      --source-snapshot-name "$name" --target-snapshot-name "$name" >/dev/null; then
      failed+=("$r")
    fi
  done
  for r in "${regions[@]:1}"; do
    [[ " ${failed[*]:-} " == *" $r "* ]] && continue
    if ! (wait_for "$SNAPSHOT_POLLS" "snapshot ${name} in ${r}" snapshot_available "$r" "$name"); then
      failed+=("$r")
    fi
  done

  {
    echo "### Lightsail image \`${name}\`"
    for r in "${regions[@]}"; do
      if [[ " ${failed[*]:-} " == *" $r "* ]]; then echo "- ${r}: FAILED"; else echo "- ${r}: available"; fi
    done
  } >>"${GITHUB_STEP_SUMMARY:-/dev/stderr}"
  [ "${#failed[@]}" -eq 0 ] || die "snapshot ${name} is missing in: ${failed[*]}"
  log "done: ${name}"
}

# stale_builds <region> instance|key-pair <cutoff>: names of build resources
# created before cutoff (epoch seconds).
stale_builds() {
  local list field
  case "$2" in
    instance) list=get-instances field=instances ;;
    key-pair) list=get-key-pairs field=keyPairs ;;
  esac
  ls_aws "$list" --region "$1" | jq -r --arg p "$BUILD_PREFIX" --argjson cutoff "$3" --arg f "$field" '
    .[$f][]
    | select((.name | startswith($p))
        and ((.createdAt | sub("\\.[0-9]+"; "") | sub("(\\+00:00|Z)$"; "Z") | fromdateiso8601) < $cutoff))
    | .name'
}

delete_build() {
  case "$2" in
    instance) ls_aws delete-instance --region "$1" --instance-name "$3" --force-delete-add-ons ;;
    key-pair) ls_aws delete-key-pair --region "$1" --key-pair-name "$3" ;;
  esac
}

prune() {
  local r errors=0 cutoff
  cutoff=$(($(date -u +%s) - 6 * 3600))
  while IFS= read -r r; do
    # Oldest first, available only, so an in-flight copy is never counted or deleted.
    local snaps i=0 s
    if ! snaps=$(ls_aws get-instance-snapshots --region "$r" --query \
      "sort_by(instanceSnapshots[?starts_with(name, '${SNAPSHOT_PREFIX}') && state=='available'], &createdAt)[].name" \
      --output text); then
      echo "::warning::could not list snapshots in ${r}" >&2
      errors=$((errors + 1))
      continue
    fi
    # shellcheck disable=SC2206
    local arr=($snaps)
    for ((i = ${#arr[@]} - 1 - KEEP; i >= 0; i--)); do
      s="${arr[$i]}"
      log "deleting ${s} in ${r}"
      ls_aws delete-instance-snapshot --region "$r" --instance-snapshot-name "$s" >/dev/null ||
        { echo "::warning::could not delete ${s} in ${r}" >&2; errors=$((errors + 1)); }
    done
    local stale kind
    for kind in instance key-pair; do
      if ! stale=$(stale_builds "$r" "$kind" "$cutoff"); then
        echo "::warning::could not list ${kind}s in ${r}" >&2
        errors=$((errors + 1))
        continue
      fi
      for s in $stale; do
        log "deleting leftover build ${kind} ${s} in ${r}"
        delete_build "$r" "$kind" "$s" >/dev/null ||
          { echo "::warning::could not delete ${kind} ${s} in ${r}" >&2; errors=$((errors + 1)); }
      done
    done
  done < <(regions_list)
  [ "$errors" -eq 0 ] || die "prune hit ${errors} error(s)"
}

case "${1:-}" in
  build) build ;;
  prune) prune ;;
  *) die "usage: $0 build|prune" ;;
esac
