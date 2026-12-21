#!/usr/bin/env bash
# Tests for lightsail-publish.sh with fake `aws` and `ssh` on PATH; no network is used.
# Run: bash deploy/packer/lightsail-publish.test.sh
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PUBLISH="${SCRIPT_DIR}/lightsail-publish.sh"
FAILED=0
TMP_DIRS=()
cleanup() {
  local d
  for d in "${TMP_DIRS[@]:-}"; do [ -n "$d" ] && rm -rf "$d"; done
}
trap cleanup EXIT

# make_fakes prints a dir holding fake aws and ssh. Each logs one line per call to
# $FAKE_DIR/calls, and ssh appends what it was sent to $FAKE_DIR/stdin. Like AWS,
# the fakes reject resource names outside [A-Za-z0-9_-], non-RSA keys, a snapshot
# of an instance that is not stopped, and a copy of a snapshot not yet available;
# the instance is pending for one poll after create (and refuses SSH until a poll
# has seen it running) and stopping for one after stop-instance, and every snapshot is pending for its first poll. The trust
# upload fails unless prepare-trust.sh (`sudo sh -s`) ran first.
# Instance and key-pair names share one name space per region, as in Lightsail.
# Knobs: FAKE_CREATE_FAIL=1 fails create-instances; FAKE_SSH_HANG=1 hangs the
# provision.sh ssh call and FAKE_SSH_PROBE_HANG=1 every SSH readiness probe; FAKE_PROVISION_FAIL=1 fails the
# provision.sh ssh call; FAKE_COPY_FAIL=<region> fails copy-snapshot there;
# FAKE_COPY_DELAY=<secs> slows each copy-snapshot; FAKE_NEVER_AVAILABLE=<region> keeps that region's snapshot pending and
# FAKE_SNAP_ERROR=<region> fails it; FAKE_SNAPS_JSON, FAKE_INSTANCES_JSON and
# FAKE_KEYPAIRS_JSON feed prune's listings in every region; FAKE_REGIONS
# (space-separated) is what get-regions lists and FAKE_REGIONS_FAIL=1 fails it;
# every call in a FAKE_UNUSABLE region fails as in an opt-in region the account
# hasn't enabled, and in a FAKE_SETTING_UP region as in one still being set up;
# deleting the snapshot FAKE_GONE answers NotFoundException.
make_fakes() {
  local dir
  dir=$(mktemp -d)
  cat >"$dir/aws" <<'FAKE'
#!/usr/bin/env bash
d="$FAKE_DIR"
echo "aws $*" >>"$d/calls"
region=""; args=("$@"); cmd=""
for ((i = 1; i < ${#args[@]}; i++)); do
  case "${args[$i]}" in
    --output | --cli-connect-timeout | --cli-read-timeout) i=$((i + 1)) ;;
    -*) ;;
    *) cmd="${args[$i]}"; break ;;
  esac
done
for ((i = 0; i < ${#args[@]}; i++)); do
  case "${args[$i]}" in
    --region) region="${args[$((i + 1))]}" ;;
    --key-pair-name | --instance-names | --instance-name | --instance-snapshot-name | --target-snapshot-name)
      [[ "${args[$((i + 1))]}" =~ ^[A-Za-z0-9][A-Za-z0-9_-]*$ ]] ||
        { echo "InvalidInputException: bad name ${args[$((i + 1))]}" >&2; exit 254; } ;;
  esac
done
if [[ " ${FAKE_UNUSABLE:-} " == *" $region "* ]]; then
  echo "An error occurred (UnrecognizedClientException) when calling the $cmd operation: The security token included in the request is invalid." >&2
  exit 254
fi
if [[ " ${FAKE_SETTING_UP:-} " == *" $region "* ]]; then
  echo "An error occurred (RegionSetupInProgressException) when calling the $cmd operation: Lightsail is setting up this region for your account." >&2
  exit 254
fi
arg() { local j; for ((j = 0; j < ${#args[@]}; j++)); do [ "${args[$j]}" = "$1" ] && echo "${args[$((j + 1))]}"; done; }
# claim <region> <name>: Lightsail names are unique across resource types in a region.
claim() {
  if grep -qxF -- "$2" "$d/names-$1" 2>/dev/null; then
    echo "InvalidInputException: Some names are already in use: $2" >&2
    exit 254
  fi
  echo "$2" >>"$d/names-$1"
}
case "$cmd" in
  get-instance)
    if [[ "$*" == *publicIpAddress* ]]; then echo 203.0.113.5
    elif [ -f "$d/stopped" ]; then echo stopped
    elif [ -f "$d/stopping" ]; then echo stopping; mv "$d/stopping" "$d/stopped"
    elif [ -f "$d/boot-polled" ]; then echo running; touch "$d/booted"
    else echo pending; touch "$d/boot-polled"; fi ;;
  create-instances)
    [ -z "${FAKE_CREATE_FAIL:-}" ] || { echo "ServiceException" >&2; exit 254; }
    claim "$region" "$(arg --instance-names)" ;;
  stop-instance) touch "$d/stopping" ;;
  import-key-pair)
    [[ "$*" == *"--public-key-base64 ssh-rsa "* ]] || { echo "InvalidInputException: key type" >&2; exit 254; }
    claim "$region" "$(arg --key-pair-name)" ;;
  create-instance-snapshot) [ -f "$d/stopped" ] || { echo "InvalidInputException: instance is not stopped" >&2; exit 254; } ;;
  delete-instance-snapshot)
    [[ -n "${FAKE_GONE:-}" && "$*" == *"--instance-snapshot-name $FAKE_GONE"* ]] &&
      { echo "An error occurred (NotFoundException) when calling DeleteInstanceSnapshot" >&2; exit 254; } ;;
  get-instance-snapshot)
    if [ "$region" = "${FAKE_SNAP_ERROR:-}" ]; then echo error
    elif [ "$region" = "${FAKE_NEVER_AVAILABLE:-}" ] || [ ! -f "$d/polled-$region" ]; then
      echo pending; touch "$d/polled-$region"
    else echo available; touch "$d/available-$region"; fi ;;
  copy-snapshot)
    sleep "${FAKE_COPY_DELAY:-0}"
    [ "$region" = "${FAKE_COPY_FAIL:-}" ] && exit 1
    src=""; for ((i = 0; i < ${#args[@]}; i++)); do [ "${args[$i]}" = --source-region ] && src="${args[$((i + 1))]}"; done
    [ -f "$d/available-$src" ] || { echo "InvalidInputException: source snapshot is not available" >&2; exit 254; } ;;
  get-instance-snapshots) echo "${FAKE_SNAPS_JSON:-{\"instanceSnapshots\":[]\}}" ;;
  get-instances) echo "${FAKE_INSTANCES_JSON:-{\"instances\":[]\}}" ;;
  get-regions) [ -z "${FAKE_REGIONS_FAIL:-}" ] || exit 254
    printf '{"regions":[%s]}' "$(printf '{"name":"%s"},' ${FAKE_REGIONS:-us-east-1 eu-central-1 ap-southeast-1} | sed 's/,$//')" ;;
  get-key-pairs) echo "${FAKE_KEYPAIRS_JSON:-{\"keyPairs\":[]\}}" ;;
esac
exit 0
FAKE
  cat >"$dir/ssh" <<'FAKE'
#!/usr/bin/env bash
echo "ssh ${*: -1}" >>"$FAKE_DIR/calls"
[ -f "$FAKE_DIR/booted" ] || exit 255
{ echo "### ${*: -1}"; cat; } >>"$FAKE_DIR/stdin"
[ "${*: -1}" = "sudo sh -s" ] && touch "$FAKE_DIR/trust-prepared"
[[ "$*" == *VERSION=* && -n "${FAKE_SSH_HANG:-}" ]] && exec sleep 600
[[ "${*: -1}" == true && -n "${FAKE_SSH_PROBE_HANG:-}" ]] && exec sleep 600
[[ "${*: -1}" == *"tar -C /tmp/lantern-trust"* && ! -f "$FAKE_DIR/trust-prepared" ]] && exit 2
[[ "$*" == *VERSION=* && -n "${FAKE_PROVISION_FAIL:-}" ]] && exit 1
exit 0
FAKE
  chmod +x "$dir/aws" "$dir/ssh"
  echo "$dir"
}

run() {
  local dir
  dir=$(make_fakes)
  TMP_DIRS+=("$dir")
  export FAKE_DIR="$dir"
  OUT=$(PATH="$dir:$PATH" POLL_SECS=0 COPY_SECS=${COPY_SECS:-10} GITHUB_STEP_SUMMARY="$dir/summary" "$@" 2>&1)
  RC=$?
  CALLS=$(cat "$dir/calls" 2>/dev/null)
  SUMMARY=$(cat "$dir/summary" 2>/dev/null)
  SENT=$( [ -f "$dir/stdin" ] && LC_ALL=C tr -d '\000' <"$dir/stdin")
}

expect() { # expect <name> <condition-result> <detail>
  if [ "$2" = 0 ]; then echo "ok   $1"; else echo "FAIL $1: $3"; FAILED=1; fi
}
has() { grep -qF -- "$2" <<<"$1"; }
lacks() { ! grep -qF -- "$2" <<<"$1"; }
count() { grep -cF -- "$2" <<<"$1"; }
polled_once() { [ "$(count "$1" "$2")" -eq 1 ]; }
polled_more() { [ "$(count "$1" "$2")" -gt 2 ]; }
failed() { if [ "$RC" -ne 0 ]; then echo 0; else echo 1; fi; }
before() { # before <haystack> <first> <second>: first appears on an earlier line
  local a b
  a=$(grep -nF -- "$2" <<<"$1" | head -1 | cut -d: -f1)
  b=$(grep -nF -- "$3" <<<"$1" | head -1 | cut -d: -f1)
  [ -n "$a" ] && [ -n "$b" ] && [ "$a" -lt "$b" ]
}

# 1. A full build: snapshot in the build region, copies to the rest, build
#    instance and key pair removed.
run env VERSION=1.2.3 REGIONS=eu-central-1,ap-northeast-1,ap-southeast-1 bash "$PUBLISH" build
expect "build succeeds" "$RC" "$OUT"
has "$CALLS" "create-instances --region eu-central-1"; expect "builds in the first region" $? "$CALLS"
has "$CALLS" "--blueprint-id ubuntu_24_04 --bundle-id nano_3_0"; expect "stock blueprint, smallest bundle" $? "$CALLS"
before "$CALLS" "VERSION=" "stop-instance"; expect "provisions before stopping" $? "$CALLS"
before "$CALLS" "stop-instance" "create-instance-snapshot"; expect "snapshots a stopped instance" $? "$CALLS"
has "$CALLS" "copy-snapshot --region ap-northeast-1 --source-region eu-central-1"; expect "copies to ap-northeast-1" $? "$CALLS"
has "$CALLS" "copy-snapshot --region ap-southeast-1 --source-region eu-central-1"; expect "copies to ap-southeast-1" $? "$CALLS"
lacks "$CALLS" "copy-snapshot --region eu-central-1"; expect "no copy into the build region" $? "$CALLS"
has "$CALLS" "delete-instance --region eu-central-1 --instance-name build-lantern-box-1-2-3-"; expect "deletes the build instance" $? "$CALLS"
has "$CALLS" "delete-key-pair --region eu-central-1 --key-pair-name build-lantern-box-1-2-3-"; expect "deletes the key pair" $? "$CALLS"
grep -qE -- "--key-pair-name build-lantern-box-1-2-3-[0-9]+-[0-9a-f]+-key" <<<"$CALLS"; expect "the key pair is named apart from the instance" $? "$CALLS"
has "$CALLS" "--instance-snapshot-name lantern-box-1-2-3-"; expect "snapshot named lantern-box-<version with - for .>-<time>" $? "$CALLS"
has "$SUMMARY" "ap-southeast-1: available"; expect "summary lists regions" $? "$SUMMARY"
has "$SENT" "blocked-roots.sha256"; expect "uploads the trust bundle" $? "(ssh input)"
has "$SENT" "$(head -1 "${SCRIPT_DIR}/otelcol.yaml")"; expect "uploads otelcol.yaml" $? "(ssh input)"
for want in "cloud-init clean --logs --seed" "truncate -s 0 /etc/machine-id" "rm -f /etc/ssh/ssh_host_*" \
  ": > /home/ubuntu/.ssh/authorized_keys" "passwd -l ubuntu"; do
  has "$SENT" "$want"; expect "generalizes: $want" $? "(ssh input)"
done
before "$SENT" "set -euo pipefail" "cloud-init clean"; expect "generalizes after provisioning" $? "(ssh input)"

# 2. A failed provision never snapshots and still cleans up.
run env FAKE_PROVISION_FAIL=1 VERSION=1.2.3 REGIONS=eu-central-1 bash "$PUBLISH" build
expect "provision failure fails the build" "$(failed)" "rc=$RC"
lacks "$CALLS" "create-instance-snapshot"; expect "no snapshot after a failed provision" $? "$CALLS"
has "$CALLS" "delete-instance --region eu-central-1"; expect "cleans up after a failed provision" $? "$CALLS"
has "$CALLS" "delete-key-pair --region eu-central-1"; expect "deletes the key after a failed provision" $? "$CALLS"

# 2a. The build's overall deadline cuts a longer phase budget short, and the
#     run still cleans up; every AWS call carries a read timeout.
start=$(date +%s)
run timeout 40 env FAKE_NEVER_AVAILABLE=eu-central-1 SNAPSHOT_SECS=600 BUILD_SECS=10 VERSION=1.2.3 REGIONS=eu-central-1 bash "$PUBLISH" build
expect "the build deadline fails a stuck snapshot" "$(failed)" "rc=$RC"
has "$OUT" "timed out waiting for snapshot"; expect "it was the snapshot wait that timed out" $? "$OUT"
took=$(($(date +%s) - start))
expect "within the build deadline, not the phase budget" "$([ "$took" -lt 35 ] && echo 0 || echo 1)" "took ${took}s"
has "$CALLS" "delete-instance --region eu-central-1"; expect "cleans up after the deadline" $? "$CALLS"
lacks "$CALLS" "lightsail --output json get-instance-snapshot"; expect "every AWS call has a read timeout" $? "$CALLS"

# 2a'. A hung SSH command is killed at the build deadline, and the run cleans up.
start=$(date +%s)
run timeout 40 env FAKE_SSH_HANG=1 BUILD_SECS=10 VERSION=1.2.3 REGIONS=eu-central-1 bash "$PUBLISH" build
took=$(($(date +%s) - start))
expect "a hung ssh fails the build" "$(failed)" "rc=$RC"
expect "within the build deadline" "$([ "$took" -lt 35 ] && echo 0 || echo 1)" "took ${took}s"
has "$CALLS" "delete-instance --region eu-central-1"; expect "cleans up after a hung ssh" $? "$CALLS"

# 2a''. The copy phase stops at the build deadline, not its own budget.
start=$(date +%s)
run timeout 60 env FAKE_NEVER_AVAILABLE=ap-northeast-1 COPY_SECS=600 BUILD_SECS=25 VERSION=1.2.3 \
  REGIONS=eu-central-1,ap-northeast-1 bash "$PUBLISH" build
took=$(($(date +%s) - start))
has "$OUT" "copying"; expect "the copy phase was reached" $? "$OUT"
expect "the build deadline ends copy polling" "$([ "$took" -lt 55 ] && echo 0 || echo 1)" "took ${took}s"
has "$SUMMARY" "ap-northeast-1: FAILED"; expect "and reports the copy" $? "$SUMMARY"
has "$CALLS" "delete-instance --region eu-central-1"; expect "cleans up after the copy deadline" $? "$CALLS"

# 2a'''. Slow copy submissions stop at the build deadline: later regions are not
#       submitted and are reported failed.
run timeout 60 env FAKE_COPY_DELAY=6 BUILD_SECS=14 VERSION=1.2.3 \
  REGIONS=eu-central-1,ap-northeast-1,ap-northeast-2,ap-southeast-1,eu-west-1 bash "$PUBLISH" build
has "$CALLS" "copy-snapshot --region ap-northeast-1"; expect "submits copies before the deadline" $? "$CALLS"
lacks "$CALLS" "copy-snapshot --region eu-west-1"; expect "submits no copy after the deadline" $? "$CALLS"
has "$SUMMARY" "eu-west-1: FAILED"; expect "and reports it" $? "$SUMMARY"

# 2e. A stalled SSH probe ends at its own cap, so the boot budget holds even
#     with the build deadline far away.
start=$(date +%s)
run timeout 40 env FAKE_SSH_PROBE_HANG=1 SSH_PROBE_SECS=2 BOOT_SECS=4 VERSION=1.2.3 REGIONS=eu-central-1 bash "$PUBLISH" build
took=$(($(date +%s) - start))
has "$OUT" "timed out waiting for SSH"; expect "a stalled probe fails the SSH wait" $? "$OUT"
expect "within the boot budget" "$([ "$took" -lt 30 ] && echo 0 || echo 1)" "took ${took}s"

# 2b. A failed create deletes the imported key and no instance it did not create.
run env FAKE_CREATE_FAIL=1 VERSION=1.2.3 REGIONS=eu-central-1 bash "$PUBLISH" build
expect "create failure fails the build" "$(failed)" "rc=$RC"
has "$CALLS" "delete-key-pair --region eu-central-1"; expect "deletes the key after a failed create" $? "$CALLS"
lacks "$CALLS" "delete-instance"; expect "deletes no instance it did not create" $? "$CALLS"

# 2c. A source snapshot Lightsail fails stops the build without copying.
run env FAKE_SNAP_ERROR=eu-central-1 VERSION=1.2.3 REGIONS=eu-central-1,ap-northeast-1 bash "$PUBLISH" build
expect "failed source snapshot fails the build" "$(failed)" "rc=$RC"
has "$OUT" "failed in eu-central-1"; expect "names the failed source snapshot" $? "$OUT"
polled_once "$CALLS" "get-instance-snapshot --region eu-central-1"; expect "a failed source snapshot is not polled again" $? "$CALLS"
lacks "$CALLS" "copy-snapshot"; expect "no copies of a failed snapshot" $? "$CALLS"

# 3. A failed copy and a copy that never lands fail the run and are named.
COPY_SECS=3 run env FAKE_COPY_FAIL=ap-northeast-1 FAKE_NEVER_AVAILABLE=ap-southeast-1 FAKE_SNAP_ERROR=eu-west-1 VERSION=1.2.3 \
  REGIONS=eu-central-1,ap-northeast-1,ap-southeast-1,eu-west-1,eu-west-2 bash "$PUBLISH" build
expect "copy failures fail the build" "$(failed)" "rc=$RC"
has "$SUMMARY" "ap-northeast-1: FAILED"; expect "failed copy named" $? "$SUMMARY"
has "$SUMMARY" "ap-southeast-1: FAILED"; expect "stuck copy named" $? "$SUMMARY"
has "$SUMMARY" "eu-west-1: FAILED"; expect "failed copy state named" $? "$SUMMARY"
polled_once "$CALLS" "get-instance-snapshot --region eu-west-1"; expect "a failed copy is not polled again" $? "$CALLS"
polled_more "$CALLS" "get-instance-snapshot --region ap-southeast-1"; expect "a pending copy keeps being polled" $? "$CALLS"
has "$SUMMARY" "eu-west-2: available"; expect "other regions still land" $? "$SUMMARY"
has "$CALLS" "delete-instance --region eu-central-1"; expect "cleans up after copy failures" $? "$CALLS"
has "$CALLS" "delete-key-pair --region eu-central-1"; expect "deletes the key after copy failures" $? "$CALLS"

# 4. Prune keeps the newest KEEP snapshots across the whole listing, and removes
#    stale build instances and key pairs only.
ago() { # ago <seconds>: an AWS CLI timestamp that long ago
  local t=$(($(date +%s) - $1))
  date -u -r "$t" +%Y-%m-%dT%H:%M:%S.000000+00:00 2>/dev/null || date -u -d "@$t" +%Y-%m-%dT%H:%M:%S.000000+00:00
}
old=$(ago $((6 * 3600 + 120)))
new=$(ago $((6 * 3600 - 120)))
snap() { printf '{"name":"%s","createdAt":"2026-12-%02dT00:00:00+00:00","state":"%s"}' "$1" "$2" "${3:-available}"; }
snaps="{\"instanceSnapshots\":[$(snap lantern-box-1-e 5),$(snap lantern-box-1-a 1),$(snap lantern-box-1-d 4),$(snap other-snap 1),$(snap lantern-box-1-c 3),$(snap lantern-box-1-f 6 pending),$(snap lantern-box-1-b 2),$(snap lantern-box-1-x 7 error)]}"
run env FAKE_SNAPS_JSON="$snaps" FAKE_GONE=lantern-box-1-a \
  FAKE_INSTANCES_JSON="{\"instances\":[{\"name\":\"build-lantern-box-old\",\"createdAt\":\"$old\"},{\"name\":\"build-lantern-box-new\",\"createdAt\":\"$new\"},{\"name\":\"lc-vps-x\",\"createdAt\":\"$old\"}]}" \
  FAKE_KEYPAIRS_JSON="{\"keyPairs\":[{\"name\":\"build-lantern-box-oldkey\",\"createdAt\":\"$old\"},{\"name\":\"build-lantern-box-newkey\",\"createdAt\":\"$new\"},{\"name\":\"someone-else\",\"createdAt\":\"$old\"}]}" \
  REGIONS=eu-central-1,ap-northeast-1 bash "$PUBLISH" prune
expect "prune succeeds, an already-deleted snapshot included" "$RC" "$OUT"
has "$CALLS" "--instance-snapshot-name lantern-box-1-a"; expect "deletes the oldest snapshot" $? "$CALLS"
has "$CALLS" "--instance-snapshot-name lantern-box-1-b"; expect "deletes the second oldest" $? "$CALLS"
lacks "$CALLS" "--instance-snapshot-name lantern-box-1-c"; expect "keeps the newest three" $? "$CALLS"
lacks "$CALLS" "--instance-snapshot-name lantern-box-1-f"; expect "never deletes a pending copy" $? "$CALLS"
has "$CALLS" "--instance-snapshot-name lantern-box-1-x"; expect "deletes a failed snapshot" $? "$CALLS"
has "$CALLS" "delete-instance-snapshot --region ap-northeast-1 --instance-snapshot-name lantern-box-1-b"; expect "prunes every region" $? "$CALLS"
lacks "$CALLS" "--instance-snapshot-name other-snap"; expect "never touches other snapshots" $? "$CALLS"
has "$CALLS" "--instance-name build-lantern-box-old"; expect "deletes a stale build instance" $? "$CALLS"
lacks "$CALLS" "--instance-name build-lantern-box-new"; expect "keeps a build under 6 hours old" $? "$CALLS"
lacks "$CALLS" "--instance-name lc-vps-x"; expect "never touches route boxes" $? "$CALLS"
has "$CALLS" "--key-pair-name build-lantern-box-oldkey"; expect "deletes a stale build key pair" $? "$CALLS"
lacks "$CALLS" "--key-pair-name build-lantern-box-newkey"; expect "keeps a running build's key pair" $? "$CALLS"
lacks "$CALLS" "--key-pair-name someone-else"; expect "never touches other key pairs" $? "$CALLS"

# 4b. REGIONS=all publishes to every region Lightsail lists, building in
#     LIGHTSAIL_BUILD_REGION, and prune visits them all.
run env REGIONS=all FAKE_REGIONS="us-east-1 eu-central-1 ap-southeast-5" VERSION=1.2.3 bash "$PUBLISH" build
expect "REGIONS=all build succeeds" "$RC" "$OUT"
has "$CALLS" "create-instances --region eu-central-1"; expect "builds in the default build region" $? "$CALLS"
has "$CALLS" "copy-snapshot --region us-east-1 --source-region eu-central-1"; expect "copies to a listed region" $? "$CALLS"
has "$CALLS" "copy-snapshot --region ap-southeast-5 --source-region eu-central-1"; expect "copies to every listed region" $? "$CALLS"
lacks "$CALLS" "copy-snapshot --region eu-central-1"; expect "no copy into the build region" $? "$CALLS"
run env REGIONS=all FAKE_REGIONS="us-east-1 eu-central-1 eu-south-2 ap-east-1 ap-southeast-5" \
  FAKE_UNUSABLE="eu-south-2 ap-southeast-5" FAKE_SETTING_UP=ap-east-1 VERSION=1.2.3 bash "$PUBLISH" build
expect "unusable regions don't fail the build" "$RC" "$OUT"
lacks "$CALLS" "copy-snapshot --region eu-south-2"; expect "no copy to a region not enabled" $? "$CALLS"
lacks "$CALLS" "copy-snapshot --region ap-east-1"; expect "no copy to a region still being set up" $? "$CALLS"
has "$CALLS" "copy-snapshot --region us-east-1"; expect "usable regions still get the copy" $? "$CALLS"
has "$OUT" "skipping Lightsail region eu-south-2"; expect "a skipped region is named" $? "$OUT"
run env REGIONS=all FAKE_REGIONS="us-east-1 eu-central-1 eu-south-2" FAKE_UNUSABLE=eu-south-2 KEEP=3 bash "$PUBLISH" prune
expect "unusable regions don't fail prune" "$RC" "$OUT"
run env REGIONS=eu-central-1,eu-south-2 FAKE_UNUSABLE=eu-south-2 KEEP=3 bash "$PUBLISH" prune
expect "a named unusable region still fails prune" "$(failed)" "rc=$RC"
run env REGIONS=all LIGHTSAIL_BUILD_REGION=us-east-1 FAKE_REGIONS="us-east-1 eu-central-1" VERSION=1.2.3 bash "$PUBLISH" build
has "$CALLS" "create-instances --region us-east-1"; expect "LIGHTSAIL_BUILD_REGION picks the build region" $? "$CALLS"
run env REGIONS=all FAKE_REGIONS="us-east-1 eu-west-1" KEEP=3 bash "$PUBLISH" prune
expect "prune needs no build region" "$RC" "$OUT"
has "$CALLS" "get-instance-snapshots --region us-east-1"; expect "prune visits every listed region" $? "$CALLS"
has "$CALLS" "get-instance-snapshots --region eu-west-1"; expect "prune visits every listed region (2)" $? "$CALLS"
run env REGIONS=all FAKE_REGIONS="us-east-1 eu-west-1" VERSION=1.2.3 bash "$PUBLISH" build
expect "a build region Lightsail doesn't list fails" "$(failed)" "rc=$RC"
lacks "$CALLS" "import-key-pair"; expect "before creating anything" $? "$CALLS"
for sel in " all " "all," ",all"; do
  run env REGIONS="$sel" FAKE_REGIONS="us-east-1 eu-west-1" VERSION=1.2.3 bash "$PUBLISH" build
  expect "REGIONS='$sel' still requires the build region" "$(failed)" "rc=$RC"
  lacks "$CALLS" "import-key-pair"; expect "REGIONS='$sel' creates nothing" $? "$CALLS"
done
run env REGIONS=" all " FAKE_REGIONS="us-east-1 eu-central-1" VERSION=1.2.3 bash "$PUBLISH" build
has "$CALLS" "create-instances --region eu-central-1"; expect "REGIONS=' all ' builds in the build region" $? "$CALLS"
run env REGIONS=all FAKE_REGIONS_FAIL=1 VERSION=1.2.3 bash "$PUBLISH" build
expect "a failed region listing fails the build" "$(failed)" "rc=$RC"

# 5. Bad inputs fail fast.
run env VERSION="$(printf 'v%.0s' {1..220})" REGIONS=eu-central-1 bash "$PUBLISH" build
expect "an over-long VERSION is rejected" "$(failed)" "rc=$RC"
lacks "$CALLS" "import-key-pair"; expect "before any AWS call" $? "$CALLS"
run env REGIONS=eu-central-1 bash "$PUBLISH" build
expect "VERSION required" "$(failed)" "rc=$RC"
run env VERSION=1 bash "$PUBLISH" build
expect "REGIONS required" "$(failed)" "rc=$RC"
run env bash "$PUBLISH" prune
expect "REGIONS required for prune" "$(failed)" "rc=$RC"
for bad in -1 0 x; do
  run env FAKE_SNAPS_JSON="$snaps" KEEP=$bad REGIONS=eu-central-1 bash "$PUBLISH" prune
  expect "KEEP=$bad is rejected" "$(failed)" "rc=$RC"
  lacks "$CALLS" "delete-"; expect "KEEP=$bad deletes nothing" $? "$CALLS"
done
run env REGIONS=" , ," bash "$PUBLISH" prune
expect "an empty region list fails prune" "$(failed)" "rc=$RC"

exit "$FAILED"
