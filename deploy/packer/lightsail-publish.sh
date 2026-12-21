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
# REGIONS=all means every region get-regions lists that this account can use,
# with LIGHTSAIL_BUILD_REGION (default eu-central-1) first. get-regions also lists
# opt-in regions the account hasn't enabled and regions Lightsail is still setting
# up; those are skipped with a warning.
# build: the first region in REGIONS is the build region.
# prune: in each region, keeps the newest KEEP (default 3) lantern-box snapshots and
#        deletes build instances and key pairs a killed run left (older than 6 hours).
#
# Needs aws, jq, ssh, ssh-keygen and GNU timeout; the IAM policy is in README.md.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SNAPSHOT_PREFIX="lantern-box-"
BUILD_PREFIX="build-lantern-box-"
BLUEPRINT="${LIGHTSAIL_BLUEPRINT:-ubuntu_24_04}"
# The smallest dual-stack bundle, and not configurable: a snapshot only launches
# into a bundle of the same size or larger, and lantern-cloud launches every
# bundle it uses from these snapshots.
BUNDLE="nano_3_0"
KEEP="${KEEP:-3}"
POLL_SECS="${POLL_SECS:-10}"
# Wall-clock budgets, in seconds, each also cut short by BUILD_SECS from the
# start of the build. BUILD_SECS stays 20 minutes under the workflow job's
# timeout, which leaves time for the summary and cleanup.
BOOT_SECS="${BOOT_SECS:-600}"
STOP_SECS="${STOP_SECS:-600}"
SNAPSHOT_SECS="${SNAPSHOT_SECS:-2400}"
COPY_SECS="${COPY_SECS:-2400}"
BUILD_SECS="${BUILD_SECS:-9600}"
# Each SSH readiness probe gets this long, so a stalled connection can't hold
# the boot wait past its budget.
SSH_PROBE_SECS="${SSH_PROBE_SECS:-30}"
BUILD_END=""
SSH_USER="ubuntu"

log() { echo "==> $*" >&2; }
die() { echo "::error::$*" >&2; exit 1; }

REGION_LIST=()
# REGIONS_ALL is set by parse_regions: whether REGIONS selected discovery.
REGIONS_ALL=false
parse_regions() {
  local r
  IFS=',' read -ra REGION_LIST <<<"${REGIONS:-}"
  for r in "${!REGION_LIST[@]}"; do
    REGION_LIST[$r]="${REGION_LIST[$r]//[[:space:]]/}"
    [ -n "${REGION_LIST[$r]}" ] || unset 'REGION_LIST[r]'
  done
  REGION_LIST=("${REGION_LIST[@]}")
  [ "${#REGION_LIST[@]}" -gt 0 ] || die "REGIONS is required (comma-separated Lightsail regions, or all)"
  REGIONS_ALL=false
  [ "${REGION_LIST[*]}" = all ] || return 0
  REGIONS_ALL=true
  local first="${LIGHTSAIL_BUILD_REGION:-eu-central-1}" listed
  listed=$(ls_aws get-regions --region "$first" | jq -r '.regions[].name') ||
    die "could not list Lightsail regions"
  REGION_LIST=()
  grep -qxF -- "$first" <<<"$listed" && REGION_LIST=("$first")
  for r in $listed; do
    [ "$r" = "$first" ] && continue
    if region_usable "$r"; then REGION_LIST+=("$r"); fi
  done
}

# region_usable <region>: fails only when Lightsail answers that this account
# can't use the region; any other error keeps it, so a real failure surfaces later.
region_usable() {
  local err
  err=$(ls_aws get-key-pairs --region "$1" 2>&1 >/dev/null) && return 0
  case "$err" in
    *UnrecognizedClientException* | *RegionSetupInProgressException* | *OptInRequired*)
      echo "::warning::skipping Lightsail region $1: not usable by this account (${err##*: })" >&2
      return 1 ;;
  esac
  return 0
}

# TZ=UTC: the CLI prints timestamps in the local zone, and prune parses and
# sorts them as text.
# Each call is capped, so a slow API can't stall a wait past its budget.
ls_aws() { TZ=UTC aws lightsail --output json --cli-connect-timeout 15 --cli-read-timeout 60 "$@"; }

# ls_delete <aws args...>: a resource that is already gone counts as deleted,
# so overlapping prunes don't fail each other.
ls_delete() {
  local err
  if err=$(ls_aws "$@" 2>&1 >/dev/null); then return 0; fi
  [[ "$err" == *NotFoundException* || "$err" == *"does not exist"* ]] && return 0
  echo "$err" >&2
  return 1
}

instance_state() {
  ls_aws get-instance --region "$1" --instance-name "$2" --query 'instance.state.name' --output text
}

snapshot_state() {
  ls_aws get-instance-snapshot --region "$1" --instance-snapshot-name "$2" \
    --query 'instanceSnapshot.state' --output text 2>/dev/null || echo missing
}

# phase_end <secs>: the epoch second a phase of that budget ends, no later than
# the build's own end.
phase_end() {
  local end=$(($(date +%s) + $1))
  [ "$end" -lt "$BUILD_END" ] || end=$BUILD_END
  echo "$end"
}

# remaining: seconds left in the build, at least 1.
remaining() {
  local left=$((BUILD_END - $(date +%s)))
  [ "$left" -gt 0 ] || left=1
  echo "$left"
}

# wait_for <secs> <description> <command...>: retries the command POLL_SECS
# apart until it succeeds or the phase ends; exits the script on timeout.
wait_for() {
  local end what=$2
  end=$(phase_end "$1")
  shift 2
  while :; do
    if "$@"; then return 0; fi
    [ "$(date +%s)" -lt "$end" ] || die "timed out waiting for ${what}"
    sleep "$POLL_SECS"
  done
}

ssh_opts() {
  echo -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
    -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -o BatchMode=yes -i "$KEY"
}

# remote runs a command on the build instance, killed when the build's time is up.
remote() {
  # shellcheck disable=SC2046
  timeout --foreground "$(remaining)" ssh $(ssh_opts) "${SSH_USER}@${IP}" "$@"
}

BUILD_REGION=""
INSTANCE=""
KEYPAIR=""
WORKDIR=""

cleanup_build() {
  local rc=$?
  if [ -n "$INSTANCE" ]; then
    log "deleting build instance ${INSTANCE}"
    ls_delete delete-instance --region "$BUILD_REGION" --instance-name "$INSTANCE" --force-delete-add-ons ||
      echo "::warning::could not delete build instance ${INSTANCE} in ${BUILD_REGION}; a prune run after 6 hours removes it" >&2
  fi
  if [ -n "$KEYPAIR" ]; then
    ls_delete delete-key-pair --region "$BUILD_REGION" --key-pair-name "$KEYPAIR" ||
      echo "::warning::could not delete key pair ${KEYPAIR} in ${BUILD_REGION}; a prune run after 6 hours removes it" >&2
  fi
  [ -n "$WORKDIR" ] && rm -rf "$WORKDIR"
  exit "$rc"
}

is_running() { [ "$(instance_state "$BUILD_REGION" "$INSTANCE")" = running ]; }
is_stopped() { [ "$(instance_state "$BUILD_REGION" "$INSTANCE")" = stopped ]; }
ssh_ready() {
  # shellcheck disable=SC2046
  timeout --foreground "$SSH_PROBE_SECS" ssh $(ssh_opts) "${SSH_USER}@${IP}" true </dev/null 2>/dev/null
}
# snapshot_available <region> <name>: 0 when available, 1 while pending, 2 once
# Lightsail reports it failed.
snapshot_available() {
  case "$(snapshot_state "$1" "$2")" in
    available) return 0 ;;
    error) return 2 ;;
    *) return 1 ;;
  esac
}
source_snapshot_ready() {
  local rc=0
  snapshot_available "$@" || rc=$?
  [ "$rc" -ne 2 ] || die "snapshot $2 failed in $1"
  return "$rc"
}

build() {
  : "${VERSION:?VERSION is required (image label, e.g. 1.2.3)}"
  timeout --version >/dev/null 2>&1 || die "needs GNU timeout (coreutils)"
  parse_regions
  ! $REGIONS_ALL || [ "${REGION_LIST[0]:-}" = "${LIGHTSAIL_BUILD_REGION:-eu-central-1}" ] ||
    die "build region ${LIGHTSAIL_BUILD_REGION:-eu-central-1} is not a Lightsail region for this account"
  local regions=("${REGION_LIST[@]}")
  BUILD_REGION="${regions[0]}"
  local name build
  # Lightsail names allow only letters, digits, _ and -, so 1.2.3 becomes 1-2-3.
  name="${SNAPSHOT_PREFIX}${VERSION//[^A-Za-z0-9_-]/-}-$(date -u +%Y%m%d%H%M%S)-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')"
  build="build-${name}"
  # Lightsail names are unique across resource types in a region, so the key
  # pair can't share the instance's name.
  local keypair="${build}-key"
  [ "${#keypair}" -le 255 ] || die "VERSION is too long: Lightsail names are at most 255 characters"
  BUILD_END=$(($(date +%s) + BUILD_SECS))
  WORKDIR=$(mktemp -d)
  KEY="${WORKDIR}/key"
  # Cleanup only touches what this run created: INSTANCE and KEYPAIR are set
  # once their create call succeeds.
  trap cleanup_build EXIT

  log "building ${name} in ${BUILD_REGION} (${BLUEPRINT}, ${BUNDLE})"
  # Lightsail imports RSA keys only.
  ssh-keygen -q -t rsa -b 4096 -N '' -C "$keypair" -f "$KEY"
  ls_aws import-key-pair --region "$BUILD_REGION" --key-pair-name "$keypair" \
    --public-key-base64 "$(cat "${KEY}.pub")" >/dev/null
  KEYPAIR="$keypair"
  ls_aws create-instances --region "$BUILD_REGION" --instance-names "$build" \
    --availability-zone "${BUILD_REGION}a" --blueprint-id "$BLUEPRINT" --bundle-id "$BUNDLE" \
    --key-pair-name "$keypair" --tags key=managed-by,value=lantern-box-image-build >/dev/null
  INSTANCE="$build"

  wait_for "$BOOT_SECS" "build instance to run" is_running
  IP=$(ls_aws get-instance --region "$BUILD_REGION" --instance-name "$INSTANCE" \
    --query 'instance.publicIpAddress' --output text)
  [ -n "$IP" ] && [ "$IP" != None ] || die "build instance has no public IP"
  wait_for "$BOOT_SECS" "SSH on the build instance" ssh_ready
  remote 'timeout 600 cloud-init status --wait >/dev/null 2>&1 || true' </dev/null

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
  wait_for "$STOP_SECS" "build instance to stop" is_stopped

  log "snapshotting ${name}"
  ls_aws create-instance-snapshot --region "$BUILD_REGION" --instance-name "$INSTANCE" \
    --instance-snapshot-name "$name" --tags key=managed-by,value=lantern-box-image-build >/dev/null
  wait_for "$SNAPSHOT_SECS" "snapshot ${name} in ${BUILD_REGION}" source_snapshot_ready "$BUILD_REGION" "$name"

  local r failed=() pending=() still deadline
  deadline=$(phase_end "$COPY_SECS")
  for r in "${regions[@]:1}"; do
    if [ "$(date +%s)" -ge "$deadline" ]; then
      failed+=("$r")
      continue
    fi
    log "copying ${name} to ${r}"
    if ls_aws copy-snapshot --region "$r" --source-region "$BUILD_REGION" \
      --source-snapshot-name "$name" --target-snapshot-name "$name" >/dev/null; then
      pending+=("$r")
    else
      failed+=("$r")
    fi
  done
  while [ "${#pending[@]}" -gt 0 ]; do
    still=()
    for r in "${pending[@]}"; do
      if [ "$(date +%s)" -ge "$deadline" ]; then
        still+=("$r")
        continue
      fi
      local rc=0
      snapshot_available "$r" "$name" || rc=$?
      case "$rc" in
        1) still+=("$r") ;;
        2) failed+=("$r") ;;
      esac
    done
    pending=("${still[@]:+${still[@]}}")
    [ "${#pending[@]}" -gt 0 ] && [ "$(date +%s)" -lt "$deadline" ] || break
    sleep "$POLL_SECS"
  done
  failed+=("${pending[@]:+${pending[@]}}")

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
    instance) ls_delete delete-instance --region "$1" --instance-name "$3" --force-delete-add-ons ;;
    key-pair) ls_delete delete-key-pair --region "$1" --key-pair-name "$3" ;;
  esac
}

prune() {
  [[ "$KEEP" =~ ^[1-9][0-9]*$ ]] || die "KEEP must be a positive integer, got '${KEEP}'"
  parse_regions
  local r s kind stale snaps errors=0 cutoff
  cutoff=$(($(date -u +%s) - 6 * 3600))
  for r in "${REGION_LIST[@]}"; do
    # Sorted after the CLI has merged every page. Only available snapshots count
    # toward KEEP, so an in-flight copy is never counted or deleted; failed ones
    # are always deleted.
    if ! snaps=$(ls_aws get-instance-snapshots --region "$r" | jq -r --arg p "$SNAPSHOT_PREFIX" --argjson keep "$KEEP" '
      [.instanceSnapshots[] | select(.name | startswith($p))] as $mine
      | ([$mine[] | select(.state == "available")] | sort_by(.createdAt) | .[: (length - $keep) | if . < 0 then 0 else . end][]),
        ($mine[] | select(.state == "error"))
      | .name'); then
      echo "::warning::could not list snapshots in ${r}" >&2
      errors=$((errors + 1))
      continue
    fi
    for s in $snaps; do
      log "deleting ${s} in ${r}"
      ls_delete delete-instance-snapshot --region "$r" --instance-snapshot-name "$s" ||
        { echo "::warning::could not delete ${s} in ${r}" >&2; errors=$((errors + 1)); }
    done
    for kind in instance key-pair; do
      if ! stale=$(stale_builds "$r" "$kind" "$cutoff"); then
        echo "::warning::could not list ${kind}s in ${r}" >&2
        errors=$((errors + 1))
        continue
      fi
      for s in $stale; do
        log "deleting leftover build ${kind} ${s} in ${r}"
        delete_build "$r" "$kind" "$s" ||
          { echo "::warning::could not delete ${kind} ${s} in ${r}" >&2; errors=$((errors + 1)); }
      done
    done
  done
  [ "$errors" -eq 0 ] || die "prune hit ${errors} error(s)"
}

case "${1:-}" in
  build) build ;;
  prune) prune ;;
  *) die "usage: $0 build|prune" ;;
esac
