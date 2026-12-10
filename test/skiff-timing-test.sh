#!/usr/bin/env bash
set -euo pipefail

repo_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir -p "$work/home" "$work/off"

env -i PATH="$PATH" HOME="$work/home" SKIFF_JOB_ID=42 SKIFF_TIMING=1 \
    bash -c 'source "$1"; skiff_timing_event supervisor process_started "nodes=20"' \
    _ "$repo_dir/scripts/skiff.sh" >/dev/null

shopt -s nullglob
files=("$work/home/.skiff/job-results/42.timings/"*.tsv)
[[ ${#files[@]} -eq 1 ]]
IFS= read -r header < "${files[0]}"
row=$(sed -n '2p' "${files[0]}")
schema=$(cut -f1 <<< "$row")
epoch_ns=$(cut -f2 <<< "$row")
utc=$(cut -f3 <<< "$row")
event=$(cut -f4 <<< "$row")
role=$(cut -f5 <<< "$row")
host=$(cut -f6 <<< "$row")
pid=$(cut -f7 <<< "$row")
job_id=$(cut -f8 <<< "$row")
bubble_id=$(cut -f9 <<< "$row")
detail=$(cut -f10 <<< "$row")
[[ $header == *$'event\trole\thost\tpid\tjob_id\tbubble_id\tdetail' ]]
[[ $schema == 1 && $epoch_ns =~ ^[0-9]+$ && $utc == *Z ]]
[[ $event == process_started && $role == supervisor && -n $host && $pid =~ ^[0-9]+$ ]]
[[ $job_id == 42 && -z $bubble_id && $detail == nodes=20 ]]

env -i PATH="$PATH" HOME="$work/off" SKIFF_JOB_ID=43 SKIFF_TIMING=0 \
    bash -c 'source "$1"; skiff_timing_event supervisor process_started' \
    _ "$repo_dir/scripts/skiff.sh"
[[ ! -e $work/off/.skiff/job-results/43.timings ]]

echo "skiff-timing-test: ok"
