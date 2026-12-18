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
# $FAKE_DIR/calls, and ssh appends what it was sent to $FAKE_DIR/stdin. The fake
# instance reports stopping for one poll after stop-instance, and a snapshot of an
# instance that is not stopped, or an import of a non-RSA key, fails as AWS would.
# Knobs: FAKE_PROVISION_FAIL=1 fails the provision.sh ssh call; FAKE_COPY_FAIL=<region>
# fails copy-snapshot there; FAKE_NEVER_AVAILABLE=<region> keeps that region's snapshot
# pending; FAKE_SNAPS_JSON, FAKE_INSTANCES_JSON and FAKE_KEYPAIRS_JSON feed prune's
# listings; deleting the snapshot FAKE_GONE answers NotFoundException.
make_fakes() {
  local dir
  dir=$(mktemp -d)
  cat >"$dir/aws" <<'FAKE'
#!/usr/bin/env bash
d="$FAKE_DIR"
echo "aws $*" >>"$d/calls"
region=""; args=("$@"); cmd=""
for a in "${args[@]:1}"; do case "$a" in -*|json) ;; *) cmd="$a"; break ;; esac; done
for ((i = 0; i < ${#args[@]}; i++)); do [ "${args[$i]}" = --region ] && region="${args[$((i + 1))]}"; done
case "$cmd" in
  get-instance)
    if [[ "$*" == *publicIpAddress* ]]; then echo 203.0.113.5
    elif [ -f "$d/stopped" ]; then echo stopped
    elif [ -f "$d/stopping" ]; then echo stopping; mv "$d/stopping" "$d/stopped"
    else echo running; fi ;;
  stop-instance) touch "$d/stopping" ;;
  import-key-pair) [[ "$*" == *"--public-key-base64 ssh-rsa "* ]] || { echo "InvalidInputException: key type" >&2; exit 254; } ;;
  create-instance-snapshot) [ -f "$d/stopped" ] || { echo "InvalidInputException: instance is not stopped" >&2; exit 254; } ;;
  delete-instance-snapshot)
    [[ -n "${FAKE_GONE:-}" && "$*" == *"--instance-snapshot-name $FAKE_GONE"* ]] &&
      { echo "An error occurred (NotFoundException) when calling DeleteInstanceSnapshot" >&2; exit 254; } ;;
  get-instance-snapshot)
    if [ "$region" = "${FAKE_NEVER_AVAILABLE:-}" ]; then echo pending; else echo available; fi ;;
  copy-snapshot) [ "$region" = "${FAKE_COPY_FAIL:-}" ] && exit 1 ;;
  get-instance-snapshots) echo "${FAKE_SNAPS_JSON:-{\"instanceSnapshots\":[]\}}" ;;
  get-instances) echo "${FAKE_INSTANCES_JSON:-{\"instances\":[]\}}" ;;
  get-key-pairs) echo "${FAKE_KEYPAIRS_JSON:-{\"keyPairs\":[]\}}" ;;
esac
exit 0
FAKE
  cat >"$dir/ssh" <<'FAKE'
#!/usr/bin/env bash
echo "ssh ${*: -1}" >>"$FAKE_DIR/calls"
{ echo "### ${*: -1}"; cat; } >>"$FAKE_DIR/stdin"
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
  OUT=$(PATH="$dir:$PATH" POLL_SECS=0 SNAPSHOT_POLLS=3 COPY_SECS=1 GITHUB_STEP_SUMMARY="$dir/summary" "$@" 2>&1)
  RC=$?
  CALLS=$(cat "$dir/calls" 2>/dev/null)
  SUMMARY=$(cat "$dir/summary" 2>/dev/null)
  SENT=$(LC_ALL=C tr -d '\000' <"$dir/stdin" 2>/dev/null)
}

expect() { # expect <name> <condition-result> <detail>
  if [ "$2" = 0 ]; then echo "ok   $1"; else echo "FAIL $1: $3"; FAILED=1; fi
}
has() { grep -qF -- "$2" <<<"$1"; }
lacks() { ! grep -qF -- "$2" <<<"$1"; }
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
has "$CALLS" "delete-instance --region eu-central-1 --instance-name build-lantern-box-1.2.3-"; expect "deletes the build instance" $? "$CALLS"
has "$CALLS" "delete-key-pair --region eu-central-1 --key-pair-name build-lantern-box-1.2.3-"; expect "deletes the key pair" $? "$CALLS"
has "$CALLS" "--instance-snapshot-name lantern-box-1.2.3-"; expect "snapshot named lantern-box-<version>-<time>" $? "$CALLS"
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

# 3. A failed copy and a copy that never lands fail the run and are named.
run env FAKE_COPY_FAIL=ap-northeast-1 FAKE_NEVER_AVAILABLE=ap-southeast-1 VERSION=1.2.3 \
  REGIONS=eu-central-1,ap-northeast-1,ap-southeast-1,eu-west-2 bash "$PUBLISH" build
expect "copy failures fail the build" "$(failed)" "rc=$RC"
has "$SUMMARY" "ap-northeast-1: FAILED"; expect "failed copy named" $? "$SUMMARY"
has "$SUMMARY" "ap-southeast-1: FAILED"; expect "stuck copy named" $? "$SUMMARY"
has "$SUMMARY" "eu-west-2: available"; expect "other regions still land" $? "$SUMMARY"
has "$CALLS" "delete-instance --region eu-central-1"; expect "cleans up after copy failures" $? "$CALLS"

# 4. Prune keeps the newest KEEP snapshots across the whole listing, and removes
#    stale build instances and key pairs only.
old=$(TZ=UTC date -u -r $(($(date +%s) - 8 * 3600)) +%Y-%m-%dT%H:%M:%S.000000+00:00 2>/dev/null ||
  date -u -d "-8 hours" +%Y-%m-%dT%H:%M:%S.000000+00:00)
new=$(TZ=UTC date -u +%Y-%m-%dT%H:%M:%S.000000+00:00)
snap() { printf '{"name":"%s","createdAt":"2026-12-%02dT00:00:00+00:00","state":"%s"}' "$1" "$2" "${3:-available}"; }
snaps="{\"instanceSnapshots\":[$(snap lantern-box-1-e 5),$(snap lantern-box-1-a 1),$(snap lantern-box-1-d 4),$(snap other-snap 1),$(snap lantern-box-1-c 3),$(snap lantern-box-1-f 6 pending),$(snap lantern-box-1-b 2)]}"
run env FAKE_SNAPS_JSON="$snaps" FAKE_GONE=lantern-box-1-a \
  FAKE_INSTANCES_JSON="{\"instances\":[{\"name\":\"build-lantern-box-old\",\"createdAt\":\"$old\"},{\"name\":\"build-lantern-box-new\",\"createdAt\":\"$new\"},{\"name\":\"lc-vps-x\",\"createdAt\":\"$old\"}]}" \
  FAKE_KEYPAIRS_JSON="{\"keyPairs\":[{\"name\":\"build-lantern-box-oldkey\",\"createdAt\":\"$old\"},{\"name\":\"build-lantern-box-newkey\",\"createdAt\":\"$new\"},{\"name\":\"someone-else\",\"createdAt\":\"$old\"}]}" \
  KEEP=3 REGIONS=eu-central-1 bash "$PUBLISH" prune
expect "prune succeeds, an already-deleted snapshot included" "$RC" "$OUT"
has "$CALLS" "--instance-snapshot-name lantern-box-1-a"; expect "deletes the oldest snapshot" $? "$CALLS"
has "$CALLS" "--instance-snapshot-name lantern-box-1-b"; expect "deletes the second oldest" $? "$CALLS"
lacks "$CALLS" "--instance-snapshot-name lantern-box-1-c"; expect "keeps the newest three" $? "$CALLS"
lacks "$CALLS" "--instance-snapshot-name lantern-box-1-f"; expect "never deletes a pending copy" $? "$CALLS"
lacks "$CALLS" "--instance-snapshot-name other-snap"; expect "never touches other snapshots" $? "$CALLS"
has "$CALLS" "--instance-name build-lantern-box-old"; expect "deletes a stale build instance" $? "$CALLS"
lacks "$CALLS" "--instance-name build-lantern-box-new"; expect "keeps a running build" $? "$CALLS"
lacks "$CALLS" "--instance-name lc-vps-x"; expect "never touches route boxes" $? "$CALLS"
has "$CALLS" "--key-pair-name build-lantern-box-oldkey"; expect "deletes a stale build key pair" $? "$CALLS"
lacks "$CALLS" "--key-pair-name build-lantern-box-newkey"; expect "keeps a running build's key pair" $? "$CALLS"
lacks "$CALLS" "--key-pair-name someone-else"; expect "never touches other key pairs" $? "$CALLS"

# 5. Missing inputs fail fast.
run env REGIONS=eu-central-1 bash "$PUBLISH" build
expect "VERSION required" "$(failed)" "rc=$RC"
run env VERSION=1 bash "$PUBLISH" build
expect "REGIONS required" "$(failed)" "rc=$RC"
run env bash "$PUBLISH" prune
expect "REGIONS required for prune" "$(failed)" "rc=$RC"
run env REGIONS=" , ," bash "$PUBLISH" prune
expect "an empty region list fails prune" "$(failed)" "rc=$RC"

exit "$FAILED"
