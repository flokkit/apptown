#!/bin/sh
# One-time offline copy for volumes made before apptown.volume.
set -eu
fail() { printf '%s\n' "$*" >&2; exit 1; }
[ "$#" = 2 ] || fail "Usage: $0 <project> <deployment> | --builtin <dataDir>"
for tool in docker python3; do command -v "$tool" >/dev/null || fail "Install $tool first."; done
work=$(mktemp -d)
trap 'rm -rf "$work"' 0
trap 'exit 1' HUP INT TERM
image=alpine:3.23
uuid() {
    python3 -c 'import secrets,time; n=(int(time.time()*1000)<<80)|(7<<76)|(secrets.randbits(12)<<64)|(2<<62)|secrets.randbits(62); import uuid; print(uuid.UUID(int=n))'
}
# JSON stays data, including labels containing spaces or shell characters.
field() { python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' "$1"; }
inspect() { docker volume inspect --format '{{json .}}' "$1"; }
# Count, total bytes, and one digest of every entry's owner, mode and type,
# every file's contents and every link's target; compared after each copy.
measure_script=$(cat <<'EOF'
set -o pipefail
cd /data
find . -type f | wc -l
find . -type f -exec stat -c %s {} + | awk '{t += $1} END {printf "%.0f\n", t}'
{
    find . -exec stat -c '%u:%g:%a %F %n' {} +
    find . -type f -exec sha256sum {} +
    find . -type l | while IFS= read -r l; do printf '%s -> %s\n' "$l" "$(readlink "$l")"; done
} | LC_ALL=C sort | sha256sum
EOF
)
measure() {
    docker run --rm -v "$1:/data:ro" "$image" sh -ec "$measure_script"
}
copy() {
    docker run --rm -v "$1:/from:ro" -v "$2:/to" "$image" sh -ec 'cp -a /from/. /to/'
}
stop_engine() {
    # An earlier run that stopped part-way has already removed the engine.
    [ -n "$engine" ] || return 0
    docker stop "$engine"
    [ "$(docker inspect -f '{{.State.Running}}' "$engine")" = false ] || fail "Engine $engine is still running; no files copied."
    docker rm "$engine"
}
label_copy() {
    volume=$1
    inspect "$volume" > "$work/volume.json"
    id=$(python3 -c 'import json,sys; print((json.load(sys.stdin).get("Labels") or {}).get("apptown.volume", ""))' < "$work/volume.json")
    [ -z "$id" ] || fail "Volume $volume is already labelled."
    python3 -c 'import json,sys
v=json.load(sys.stdin)
if v["Driver"]!="local" or v.get("Options"): sys.exit("Only native local Docker volumes can be copied by this step.")
if not (v.get("Labels") or {}).get("apptown.owner"): sys.exit("The volume has no apptown.owner label, so AppTown would refuse it after labelling; nothing was changed.")
for k,val in (v.get("Labels") or {}).items():
 s=k+"="+val
 if "\n" in s or "\r" in s: sys.exit("A volume label contains a newline.")
 print(s)' < "$work/volume.json" > "$work/labels"
    # Both copies use this daemon's volume filesystem. Check before stopping.
    bytes=$(measure "$volume" | sed -n 2p)
    case "$bytes" in ''|*[!0-9]*) fail "Could not read copy size.";; esac
    used=$(( (bytes + 1023) / 1024 ))
    free=$(docker run --rm -v "$volume:/data:ro" "$image" sh -ec 'df -Pk /data | awk "NR==2 {print \$4}"')
    case "$used:$free" in *[!0-9:]*|:*) fail "Could not read copy space.";; esac
    [ "$free" -gt "$used" ] || fail "Not enough free space to copy $volume ($used KiB needed, $free KiB free)."
    id=$(uuid)
    temporary="$volume-label-copy-$id"
    printf 'Keeping the copy in %s. If this step stops, preserve it and keep the app stopped.\n' "$temporary"
    stop_engine
    docker volume create "$temporary" >/dev/null
    before=$(measure "$volume")
    copy "$volume" "$temporary"
    [ "$(measure "$temporary")" = "$before" ] || fail "The temporary copy differs; the original volume is kept."
    docker volume rm "$volume"
    set -- docker volume create --driver local
    while IFS= read -r label; do set -- "$@" --label "$label"; done < "$work/labels"
    "$@" --label "apptown.volume=$id" "$volume" >/dev/null
    copy "$temporary" "$volume"
    [ "$(measure "$volume")" = "$before" ] || fail "The copied-back data differs; preserve $temporary."
    printf "After checking the app, remove the retained copy: docker volume rm '%s'\n" "$temporary"
}
if [ "$1" = --builtin ]; then
    data_dir=$2
    receipt="$data_dir/pgdata/.apptown-docker-volume"
    [ -f "$receipt" ] || fail "No native-volume receipt at $receipt; this step does not apply."
    # AppTown must be stopped by its service manager before this offline step.
    printf 'AppTown must be stopped. Run this offline before the new binary first boots.\n'
    python3 -c 'import json,sys
v=json.load(open(sys.argv[1]))
if v.get("version")!=1: sys.exit("This step requires a version-1 receipt.")
if not v.get("instance") or not v.get("volume"): sys.exit("Incomplete receipt.")' "$receipt"
    volume=$(field volume < "$receipt")
    instance=$(field instance < "$receipt")
    engine=$(sed -n 's/^APPTOWN_DB_CONTAINER=//p' "$data_dir/db.env")
    [ -n "$engine" ] || fail "No database container in db.env."
    running=$(docker inspect -f '{{.State.Running}}' "$engine" 2>/dev/null) || { running=false; engine=; }
    [ "$running" = false ] || fail "Stop AppTown and its database container before --builtin."
    inspect "$volume" > "$work/builtin.json"
    actual_instance=$(python3 -c 'import json,sys; print((json.load(sys.stdin).get("Labels") or {}).get("apptown.instance", ""))' < "$work/builtin.json")
    [ "$actual_instance" = "$instance" ] || fail "The volume belongs to a different installation."
    [ ! -e "$receipt.version-1" ] || fail "Preserve the existing version-1 receipt copy before continuing."
    cp -p "$receipt" "$receipt.version-1"
    label_copy "$volume"
    python3 -c 'import json,os,sys
p,instance,volume,identity=sys.argv[1:]
with open(p+".new","w") as f:
 os.chmod(p+".new",0o600); json.dump(dict(version=2,instance=instance,volume=volume,volumeID=identity),f); f.flush(); os.fsync(f.fileno())
os.replace(p+".new",p)
fd=os.open(os.path.dirname(p),os.O_RDONLY); os.fsync(fd); os.close(fd)' "$receipt" "$instance" "$volume" "$id"
    printf 'Start the new AppTown with its service manager. Check it boots and its database answers before deleting the retained copy.\n'
    exit 0
fi
for tool in apptown psql curl; do command -v "$tool" >/dev/null || fail "Install $tool first."; done
project=$1 deployment=$2
# psql uses the operator's PG* environment or service configuration.
psql -X -A -t -F '|' -v ON_ERROR_STOP=1 -v project="$project" -v deployment="$deployment" > "$work/bindings" <<'SQL'
SELECT b.id, b.volume, b.volume_id, r.number, d.id, r.id, d.url
FROM deployment_storage_bindings b JOIN deployments d ON d.id=b.deployment_id
JOIN projects p ON p.id=d.project_id JOIN releases r ON r.id=d.serving_release_id
WHERE p.slug=:'project' AND d.name=:'deployment' ORDER BY b.need, b.volume;
SQL
[ -s "$work/bindings" ] || fail "No bound volumes and serving release found for $project/$deployment."
changed=false
while IFS='|' read -r binding volume bound_id serving deployment_id serving_id app_url; do
    inspect "$volume" > "$work/current.json"
    current_id=$(python3 -c 'import json,sys; print((json.load(sys.stdin).get("Labels") or {}).get("apptown.volume", ""))' < "$work/current.json")
    if [ -n "$current_id" ]; then
        [ "$current_id" = "$bound_id" ] || fail "Volume $volume is labelled $current_id but its binding records '$bound_id'. An earlier run stopped after relabelling: compare the volume with its retained copy, then set the binding's volume_id by hand."
        printf 'Skipping labelled volume %s.\n' "$volume"; continue
    fi
    # The actual mount identifies the engine, including older container names.
    # None mounts it when an earlier run stopped part-way after removing it.
    engine=$(docker ps -aq --filter "volume=$volume")
    [ "$(printf '%s' "$engine" | grep -c .)" -le 1 ] || fail "More than one container mounts $volume."
    if [ "$changed" = false ]; then apptown deployment stop "$project" "$deployment" </dev/null; fi
    changed=true
    label_copy "$volume"
    updated=$(psql -X -A -t -v ON_ERROR_STOP=1 -v binding="$binding" -v identity="$id" <<'SQL'
WITH changed AS (UPDATE deployment_storage_bindings SET volume_id=:'identity' WHERE id=:'binding' AND volume_id='' RETURNING id) SELECT count(*) FROM changed;
SQL
)
    [ "$updated" = 1 ] || fail "The binding changed; preserve $temporary and inspect it before proceeding."
done < "$work/bindings"
[ "$changed" = true ] || exit 0
IFS='|' read -r binding volume bound_id serving deployment_id serving_id app_url < "$work/bindings"
printf 'The engines are absent, so AppTown cannot make its normal pre-release copy. Accepting uncopied data for this release; keep all copies named above, including %s.\n' "$temporary"
apptown release "$project" "$deployment" --release "$serving" --accept-uncopied-data
# A command can return while waiting for approval. Only a released record permits start.
state=$(psql -X -A -t -v ON_ERROR_STOP=1 -v deployment_id="$deployment_id" -v serving_id="$serving_id" <<'SQL'
SELECT r.state FROM deployments d JOIN releases r ON r.id=d.serving_release_id WHERE d.id=:'deployment_id' AND d.desired_generation=d.observed_generation AND d.readiness='reconciled' AND r.id<>:'serving_id';
SQL
)
[ "$state" = released ] || fail "Release has not succeeded; keep the app stopped and inspect the release."
while IFS='|' read -r binding volume rest; do
    engine=$(docker ps -aq --filter "volume=$volume")
    [ -n "$engine" ] || fail "The release did not recreate the engine."
    [ "$(docker inspect -f '{{.State.Health.Status}}' "$engine")" = healthy ] || fail "The recreated engine is not healthy."
done < "$work/bindings"
apptown deployment start "$project" "$deployment"
[ -n "$app_url" ] || fail "No app URL recorded; check the app manually."
curl --fail --silent --show-error --retry-all-errors --retry 60 --retry-delay 2 "$app_url" >/dev/null
printf 'The app answers. Retained copy: %s\n' "$temporary"
