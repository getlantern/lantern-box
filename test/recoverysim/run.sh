#!/usr/bin/env bash
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
out=${RECOVERYSIM_OUT:-"$root/build/recoverysim"}
mkdir -p "$out"
out=$(cd "$out" && pwd)
export GOWORK=off
# The simulator's heap is so small that the default target spends much of the run collecting.
export GOGC=${GOGC:-400}
unset RECOVERYSIM_BASELINE
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cp "$here"/*_test.go "$tmp/"

resolve() {
    if [[ -d "$1" ]]; then
        tree=$(cd "$1" && pwd)
    else
        local commit
        commit=$(git -C "$root" rev-parse --verify --end-of-options "$1^{commit}")
        tree="$tmp/base"
        mkdir "$tree"
        git -C "$root" archive "$commit" | tar -x -C "$tree"
        echo "Revision $commit"
    fi
    if [[ ! -f "$tree/go.mod" ]] || ! grep -q '^module github.com/getlantern/lantern-box$' "$tree/go.mod"; then
        echo "Expected a lantern-box checkout: $1" >&2
        exit 2
    fi
}

simulate() (
    cd "$1" || exit 1
    export RECOVERYSIM_OUT="$2" RECOVERYSIM_RUN="$3" RECOVERYSIM_BASELINE="${4:-}"
    mkdir -p "$RECOVERYSIM_OUT" || exit 1
    # Named files keep the simulator fixed while Go resolves dependencies in the selected checkout.
    go test -mod=readonly -count=1 -timeout=1h -run '^TestRecoverySim$' "$tmp"/*_test.go || exit $?
    test -s "$RECOVERYSIM_OUT/trials.jsonl"
)

compare() {
    local dir=$1 status=0
    echo "Comparing seeds ${RECOVERYSIM_SEEDS:-1-10}, scenarios ${RECOVERYSIM_SCENARIOS:-all} in $dir"
    simulate "$tree" "$dir/base" record || return 1
    simulate "$root" "$dir/candidate" record "$dir/base/trials.jsonl" || status=$?
    local report="$dir/candidate/comparison.txt"
    if [[ ! -s "$report" ]]; then
        echo "No comparison report produced" >&2
        return 1
    fi
    head -n 12 "$report"
    return "$status"
}

# affected lists files that may affect recovery and differ from a revision,
# including uncommitted and untracked ones.
affected() (
    cd "$root"
    local base dirs hooks pattern current previous paths path
    base=$(git rev-parse --verify --end-of-options "$1^{commit}")
    dirs=$(go list -deps -test -f '{{if .Module}}{{if .Module.Main}}{{.Dir}}{{end}}{{end}}' ./test/recoverysim)
    pattern='MutableAutoSelect|ProbeTimeoutHint|IsProbe|IsUntimedDial'
    hooks=(-lE "$pattern")
    current=$(git grep --untracked "${hooks[@]}" -- '*.go' ':!*_test.go')
    # A hook the change removes appears only in the base.
    previous=$(git grep "${hooks[@]}" "$base" -- '*.go' ':!*_test.go')
    paths=(Makefile go.mod go.sum .github/workflows/recoverysim.yaml)
    while IFS= read -r path; do
        paths+=("$path")
    done <<< "$dirs"
    while IFS= read -r path; do
        path=${path#"$base:"}
        # Other files in a hook's package can decide what the hook returns.
        paths+=(":(glob)$(dirname "$path")/*.go")
    done <<< "$current"$'\n'"$previous"
    git diff --name-only "$base" -- "${paths[@]}"
    git ls-files --others --exclude-standard -- "${paths[@]}"
)

case ${1:-run} in
    affected)
        affected "${2:-${BASE:-main}}"
        ;;
    run)
        resolve "${2:-$root}"
        echo "Writing results to $out"
        status=0
        simulate "$tree" "$out" 1 || status=$?
        if [[ $status == 0 ]]; then tail -n 2 "$out/summary.txt"; fi
        exit "$status"
        ;;
    compare|full)
        resolve "${2:-${BASE:-main}}"
        export RECOVERYSIM_NO_LOGS=1
        dir=$(mktemp -d "$out/compare.XXXXXXXX")
        if [[ $1 == compare ]]; then
            compare "$dir"
        else
            unset RECOVERYSIM_SET RECOVERYSIM_SCENARIOS
            status=0
            RECOVERYSIM_SEEDS=1-80 compare "$dir/all" || status=1
            RECOVERYSIM_SEEDS=81-240 RECOVERYSIM_SCENARIOS=L compare "$dir/landing" || status=1
            exit "$status"
        fi
        ;;
    *)
        echo "Usage: $0 {run|compare|full} [checkout-or-ref] | affected [ref]" >&2
        exit 2
        ;;
esac
