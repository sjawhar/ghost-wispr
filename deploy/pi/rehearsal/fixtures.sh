# shellcheck shell=bash disable=SC2034,SC2154 # rehearse.sh sources this file; they share the run's globals
# The fixtures of the Pi update rehearsal (deploy/pi/rehearse.sh): the fixture release sets and the
# copied script variants it installs, the deliberately wrong backend on port 8090, and the real
# faults on the endpoint record's file. Each fixture set is the head release's own set with named
# files replaced, packed by a byte-equal copy of the checkout's build-deploy-tarball.sh, so its
# manifest.json names every file it holds and update.sh's and provision.sh's release checks pass as
# they pass for a release. The binary of every set is the head build's own binary, which answers
# the head commit. No fixture changes deploy/pi/files or any file a release carries.

# The manifest.json SHA-256 of each fixture set (build_fixture_set); the staging directory a
# run made (wait_for_new_stage); why the host refused a bind mount (bind_record).
declare -A set_manifest_sha=()
new_stage='' bind_error=''

# fetch_old70 copies update.sh, provision.sh and pi-lib.sh of commit OLD70_COMMIT, the scripts
# before the provisioning window's and the endpoint record's fixes, into $work/old70: from the
# checkout's history where it holds the commit, else from the public repository's files at that
# commit, since the job's checkout is shallow. Each copy must have its pinned SHA-256.
fetch_old70() {
  step "the scripts of commit $OLD70_COMMIT (old70), for the negative controls"
  local name have want url source dir=$work/old70
  mkdir -p -- "$dir"
  for name in update.sh provision.sh pi-lib.sh; do
    want=${OLD70_SHA256[$name]}
    if git -C "$repo_root" cat-file -e "$OLD70_COMMIT:deploy/pi/$name" 2>/dev/null; then
      git -C "$repo_root" show "$OLD70_COMMIT:deploy/pi/$name" >"$dir/$name"
      source="git show $OLD70_COMMIT:deploy/pi/$name"
    else
      url=https://raw.githubusercontent.com/sjawhar/ghost-wispr/$OLD70_COMMIT/deploy/pi/$name
      curl -fsSL --retry 5 --retry-all-errors --max-time 60 -o "$dir/$name" "$url" \
        || die "could not download $url"
      source=$url
    fi
    have=$(sha256 "$dir/$name")
    [[ $have == "$want" ]] || die "deploy/pi/$name of $OLD70_COMMIT has SHA-256 $have, not the pinned $want"
    chmod 0755 "$dir/$name"
    report "- old70 \`deploy/pi/$name\`: from \`$source\`, SHA-256 \`$have\` (the pinned value)"
  done
  ok "update.sh, provision.sh and pi-lib.sh, each with its pinned SHA-256"
}

# make_variant OUT SOURCE LINE NEW: OUT is SOURCE with its one line LINE replaced by NEW, a
# deliberately wrong copy for a negative control. Neither the checkout's script nor a release's
# changes.
make_variant() {
  local out=$1 source=$2 line=$3 new=$4 count changed
  count=$(grep -cxF -- "$line" "$source" || true)
  ((count == 1)) || die "$source holds the line [$line] $count times, not once, so the variant cannot be made"
  awk -v line="$line" -v new="$new" '$0 == line { print new; next } { print }' "$source" >"$out"
  changed=$(diff -- "$source" "$out" | grep -c '^[<>]' || true)
  ((changed == 2)) || die "the variant $out differs from $source in $changed lines, not one"
  chmod 0755 "$out"
}

# builder_sources prints, for each file of the deploy set, its name and the path the checkout's
# build-deploy-tarball.sh copies it from, as that script's own table lists them.
builder_sources() {
  sed -n "s/^  '\([A-Za-z0-9._-]*\) \([A-Za-z0-9._/-]*\) 0[0-7]*'\$/\1 \2/p" "$pi_dir/build-deploy-tarball.sh"
}

# build_fixture_set NAME TAG [FILE=SOURCE...] packs the head set with each FILE replaced by SOURCE
# into $work/releases/NAME, with the head binary and its .sha256, and writes the set's release.json
# (TAG, the head commit). The build tree is the head set's own files at the paths the builder reads
# and a copy of the checkout's build-deploy-tarball.sh, byte for byte. It then checks the set as
# setup_head_release checks the head's, unpacked in $work/NAME-set, and that the manifest names
# each replaced file's SHA-256 and the head set's SHA-256 for every other file.
build_fixture_set() {
  local name=$1 tag=$2 tree=$work/build-$1 dir=$work/releases/$1 file source path replaced=() pair want manifest
  shift 2
  mkdir -p -- "$tree/deploy/pi" "$dir"
  install -m 0755 -- "$pi_dir/build-deploy-tarball.sh" "$tree/deploy/pi/build-deploy-tarball.sh"
  cmp -s -- "$pi_dir/build-deploy-tarball.sh" "$tree/deploy/pi/build-deploy-tarball.sh" \
    || die "the copy of build-deploy-tarball.sh is not the checkout's"
  while read -r file source; do
    [[ -f $work/head-set/$file ]] || die "the head set has no $file, which build-deploy-tarball.sh packs"
    install -D -m 0644 -- "$work/head-set/$file" "$tree/$source"
  done < <(builder_sources)
  for pair in "$@"; do
    file=${pair%%=*} path=${pair#*=}
    source=$(builder_sources | awk -v name="$file" '$1 == name { print $2 }')
    [[ -n $source && -f $path ]] || die "the fixture set $name replaces $file, which the set does not pack, or with $path, which does not exist"
    install -m 0644 -- "$path" "$tree/$source"
    replaced+=("$file")
  done
  bash "$tree/deploy/pi/build-deploy-tarball.sh" "$head_commit" "$work/head-binary" "$dir" >"$work/build-$name.log" 2>&1 \
    || die "build-deploy-tarball.sh of the fixture set $name failed: $(tail -n 3 "$work/build-$name.log" | tr '\n' ' ')"
  ln -sf -- "$head_dir/ghost-wispr-linux-arm64" "$dir/ghost-wispr-linux-arm64"
  ln -sf -- "$head_dir/ghost-wispr-linux-arm64.sha256" "$dir/ghost-wispr-linux-arm64.sha256"
  write_release_json "$name" "$tag" "$head_commit"
  check_release "$dir" "$name"
  [[ $release_commit == "$head_commit" ]] || die "the fixture set $name names commit $release_commit, not the head's"
  manifest=$work/$name-set/manifest.json
  set_manifest_sha[$name]=$release_manifest_sha
  while read -r file want; do
    if [[ " ${replaced[*]} " == *" $file "* ]]; then
      path=''
      for pair in "$@"; do
        if [[ ${pair%%=*} == "$file" ]]; then path=${pair#*=}; fi
      done
      [[ $want == "$(sha256 "$path")" ]] || die "the fixture set $name's manifest names another $file than the one it replaces"
    else
      [[ $want == "$(jq -r --arg f "$file" '.files[$f]' "$work/head-set/manifest.json")" ]] \
        || die "the fixture set $name's $file is not the head set's"
    fi
  done < <(jq -r '.files | to_entries[] | "\(.key) \(.value)"' "$manifest")
  report "- fixture set \`$name\` (tag $tag): the head set with ${replaced[*]:-no file} replaced, packed by a byte-equal copy of build-deploy-tarball.sh (SHA-256 \`$(sha256 "$pi_dir/build-deploy-tarball.sh")\`); commit \`$head_commit\`, the head binary; manifest.json SHA-256 \`$release_manifest_sha\`, tarball SHA-256 \`$(sha256 "$dir/ghost-wispr-pi-deploy.tar.gz")\`"
  for file in "${replaced[@]}"; do
    report "  - $file: SHA-256 \`$(jq -r --arg f "$file" '.files[$f]' "$manifest")\`"
  done
}

# setup_fixture_sets makes the script variants and packs the fixture sets:
# - fcfg: a benign change, a comment line added to pi.env, for a same-commit install
#   (update.sh's same-commit-different-set transition) whose rollback has a verified set to go to;
# - fold70u: update.sh of old70, for the update-only negative controls;
# - fdelete: a copy of update.sh that removes an unrelated handler on 8443 under a stale ownership
#   record, the negative control of the unrelated-replacement validation;
# - phead, pold70, pbroken: the provisioning scenes' sets, each with the neutral
#   deploy/pi/rehearsal/provisioning-pi.env; pold70 with old70's update.sh, provision.sh and
#   pi-lib.sh, pbroken with a copy of update.sh that skips the backend check while
#   provisioning_update_valid is true, the negative control of the bad-backend window.
setup_fixture_sets() {
  step 'fixture sets and script variants'
  local variants=$work/variants
  mkdir -p -- "$variants"
  # shellcheck disable=SC2016 # These literal shell lines become code in the copied updater.
  make_variant "$variants/update-skips-backend.sh" "$work/head-set/update.sh" \
    '  if ! read_only_backend "$target"; then' \
    '  if ! provisioning_update_valid && ! read_only_backend "$target"; then'
  make_variant "$variants/update-deletes-unrelated.sh" "$work/head-set/update.sh" \
    '    other*)' '    other-never-matches*)'
  report "" "## Fixture sets and deliberate variants" "" \
    "- variant \`update-skips-backend.sh\` (DELIBERATELY BROKEN): the head set's update.sh with its one line \`if ! read_only_backend \"\$target\"; then\` made \`if ! provisioning_update_valid && ! read_only_backend \"\$target\"; then\`, so a live provisioning window skips the backend check; SHA-256 \`$(sha256 "$variants/update-skips-backend.sh")\`" \
    "- variant \`update-deletes-unrelated.sh\` (DELIBERATELY BROKEN): the head set's update.sh with withdraw_read_only's one line \`other*)\` made \`other-never-matches*)\`, so an unrelated handler on 8443 falls through to the removal; SHA-256 \`$(sha256 "$variants/update-deletes-unrelated.sh")\`"
  { cat -- "$work/head-set/pi.env"
    printf '%s\n' "# The Pi update rehearsal's benign change (deploy/pi/rehearse.sh): the same commit, another set."
  } >"$variants/pi.env.benign"
  build_fixture_set fcfg rehearsal-benign-change "pi.env=$variants/pi.env.benign"
  build_fixture_set fold70u rehearsal-old70 "update.sh=$work/old70/update.sh" "pi-lib.sh=$work/old70/pi-lib.sh"
  build_fixture_set fdelete rehearsal-deletes-unrelated "update.sh=$variants/update-deletes-unrelated.sh"
  build_fixture_set phead rehearsal-provisioning "pi.env=$PROVISIONING_PI_ENV"
  build_fixture_set pold70 rehearsal-provisioning-old70 "pi.env=$PROVISIONING_PI_ENV" \
    "update.sh=$work/old70/update.sh" "provision.sh=$work/old70/provision.sh" "pi-lib.sh=$work/old70/pi-lib.sh"
  build_fixture_set pbroken rehearsal-provisioning-skips-backend "pi.env=$PROVISIONING_PI_ENV" \
    "update.sh=$variants/update-skips-backend.sh"
  ok "fcfg, fold70u, fdelete, phead, pold70 and pbroken, each on $RELEASES_URL/NAME/release.json"
}

# place_file FILE NAME MODE puts FILE in place as DEPLOY_DIR/NAME by a rename, as provision.sh's
# put_file places a release's update.sh, pi-lib.sh or pi.env before it starts the update: the
# installed set is then not the one deploy.verified lists, and the next update installs the
# release it reads again, the same-commit-different-set transition.
place_file() {
  run_cmd install -m "$3" -- "$1" "$DEPLOY_DIR/.$2.rehearsal"
  run_cmd mv -f -- "$DEPLOY_DIR/.$2.rehearsal" "$DEPLOY_DIR/$2"
}

# timer_schedule CALENDAR prints an isolated timer drop-in. Reset the release's whole calendar
# list so its natural nightly events cannot start extra invocations between scenes. The installed
# timer itself stays byte-equal to the release and its manifest.
timer_schedule() {
  printf '%s\n' '# The Pi update rehearsal schedule. The release timer itself is unchanged.' \
    '[Timer]' 'OnCalendar=' "OnCalendar=$1" 'AccuracySec=1s'
}

# --- The backend fixture on 8090, under a running recorder whose read-only listener could not
# bind the port: the recorder goes on recording (dispatch://INFRA-8157's bind-failure rule).

backend_pid=''
backend_mode=''

# backend_count KIND prints a fixture counter: mode:version and mode:write_probe count requests,
# while writable:write_probe:upstream_404 counts the original API's exact HTTP 404 replies.
backend_count() {
  jq -r --arg kind "$1" '.[$kind] // 0' "$work/backend-state.json" 2>/dev/null || printf '0'
}

# launch_backend MODE starts the fixture on 127.0.0.1:8090 and waits until it answers there.
launch_backend() {
  local tries header
  note_cmd "$work/fixture" backend -mode "$1" -commit "$head_commit" -state "$work/backend-state.json"
  "$work/fixture" backend -mode "$1" -commit "$head_commit" -state "$work/backend-state.json" \
    >>"$work/backend-fixture.log" 2>&1 &
  backend_pid=$! backend_mode=$1
  background+=("$backend_pid")
  for ((tries = 0; tries < 30; tries++)); do
    header=$(curl -sS --max-time 2 -D - -o /dev/null http://127.0.0.1:8090/rehearsal-fixture/ready 2>/dev/null \
      | tr -d '\r' | awk -F': ' 'tolower($1) == "x-ghost-wispr-rehearsal-fixture" { print $2 }') || header=''
    [[ $header == "backend $1" ]] && return 0
    sleep 1
  done
  die "the backend fixture in mode $1 does not answer on 127.0.0.1:8090"
}

halt_backend() {
  if [[ -n $backend_pid ]]; then
    kill "$backend_pid" 2>/dev/null || true
    wait "$backend_pid" 2>/dev/null || true
  fi
  backend_pid='' backend_mode=''
}

# use_backend_fixture MODE leaves the fixture in MODE on 8090: the first time, the recorder stops,
# the fixture starts, and the recorder starts again, so its read-only listener cannot bind 8090;
# later, the fixture alone restarts in the new mode, and the recorder runs on.
use_backend_fixture() {
  if [[ -n $backend_pid ]]; then
    [[ $backend_mode == "$1" ]] && return 0
    halt_backend
    launch_backend "$1"
    return 0
  fi
  run_cmd systemctl --user stop ghost-wispr.service
  launch_backend "$1"
  run_cmd systemctl --user start ghost-wispr.service
  require_recorder "$head_commit"
  fact 'warnings in /api/status that name 127.0.0.1:8090 (the read-only listener could not bind)' \
    "$(curl -fsS --max-time 10 http://127.0.0.1:8080/api/status 2>/dev/null \
      | jq '[.. | strings | select(contains("127.0.0.1:8090"))] | length' 2>/dev/null || true)"
}

# end_backend_fixture stops the fixture and restarts the recorder, whose read-only listener then
# binds 8090 again.
end_backend_fixture() {
  [[ -n $backend_pid ]] || return 0
  halt_backend
  run_cmd systemctl --user restart ghost-wispr.service
  require_recorder "$head_commit"
  local headers=$work/8090.headers
  curl -sS --max-time 10 -D "$headers" -o /dev/null http://127.0.0.1:8090/api/version 2>/dev/null || true
  [[ $(header_value "$headers" "$LISTENER_HEADER") == read-only ]] \
    || die "the recorder's read-only listener does not answer on 127.0.0.1:8090 after the backend fixture stopped"
}

# --- Real faults on read-only-endpoint.json: a bind mount of the file onto itself. A rename over a
# mount point and an unlink of one fail with EBUSY (rename(2), unlink(2)), so durable_rename and
# durable_remove fail; read-write, an overwrite in place still works, and read-only, it fails too.

record_path() { printf '%s/read-only-endpoint.json' "$DEPLOY_DIR"; }

# bind_record rw|ro bind-mounts the record file onto itself, read-only for ro. It fails, with
# bind_error set, when the host refuses: the fault was then not caused.
bind_record() {
  local record
  record=$(record_path)
  bind_error=''
  if [[ ! -f $record ]]; then
    bind_error="$record does not exist"
    return 1
  fi
  note_cmd sudo mount --bind "$record" "$record"
  if ! sudo mount --bind -- "$record" "$record" 2>"$work/mount.err"; then
    bind_error="mount --bind of the record file failed: $(tr '\n' ' ' <"$work/mount.err")"
    return 1
  fi
  if [[ $1 == ro ]]; then
    note_cmd sudo mount -o remount,bind,ro "$record"
    if ! sudo mount -o remount,bind,ro -- "$record" 2>"$work/mount.err"; then
      bind_error="the read-only remount failed: $(tr '\n' ' ' <"$work/mount.err")"
      unbind_record
      return 1
    fi
  fi
}

unbind_record() {
  local record tries
  record=$(record_path)
  for ((tries = 0; tries < 4; tries++)); do
    mountpoint -q -- "$record" 2>/dev/null || return 0
    note_cmd sudo umount "$record"
    sudo umount -- "$record" 2>/dev/null || sleep 1
  done
  mountpoint -q -- "$record" 2>/dev/null && die "$record is still a mount point"
  return 0
}

record_inode() { stat -c %i -- "$(record_path)" 2>/dev/null || printf 'absent'; }

# --- The update's staging directory, which a run makes early in DEPLOY_DIR.

# wait_for_new_stage SECONDS sets new_stage to the staging directory made after
# $work/update-started.stamp, or fails.
wait_for_new_stage() {
  local deadline=$(($(date +%s) + $1))
  new_stage=''
  while (($(date +%s) < deadline)); do
    new_stage=$(find "$DEPLOY_DIR" -mindepth 1 -maxdepth 1 -type d -name '.ghost-wispr-update.*' \
      -newer "$work/update-started.stamp" -print -quit 2>/dev/null) || new_stage=''
    [[ -n $new_stage ]] && return 0
    sleep 0.2
  done
  return 1
}

# wait_for_packets NAME SECONDS returns once the rule NAME has counted a packet.
wait_for_packets() {
  local deadline=$(($(date +%s) + $2))
  while (($(date +%s) < deadline)); do
    (($(rule_packets "$1") > 0)) && return 0
    sleep 0.2
  done
  return 1
}
