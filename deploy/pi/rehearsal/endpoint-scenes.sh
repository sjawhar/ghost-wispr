# shellcheck shell=bash disable=SC2034,SC2154 # rehearse.sh sources this file; they share the run's globals
# The update-only scenes of the Pi update rehearsal (deploy/pi/rehearse.sh) after S7: earlier-owned
# mapping failures, an unrelated replacement, uncertain cleanup, recovery, stale endpoint records
# and write failures of the record, each with real faults on the real host, and the negative
# controls: update.sh of old70 and a deliberately wrong copy of update.sh, each driven through the
# same validation function as the scene it controls (begin_control, end_control).

# The update's lines that the validations read (deploy/pi/update.sh).
readonly REMOVED_LINE='removed the updater-owned Serve port 8443 mapping and confirmed its absence'
readonly LIVE_LINE=' is live: through Serve it answers commit '
readonly KEPT_OTHER_LINE='now holds another handler (text); left it unchanged despite any earlier ownership record'
readonly UNREADABLE_CLEANUP_LINE='cannot establish ownership of Serve port 8443; no removal ran and an unverified mapping may remain'
readonly IN_PLACE_LINE='could not remove read-only-endpoint.json, so overwrote it in place with a failed record'
readonly REMOVED_RECORD_LINE='removed any earlier read-only-endpoint.json, so GET /api/status serves no endpoint record'
readonly NOT_AUTHORITATIVE_LINE='could not replace, remove or durably overwrite read-only-endpoint.json; its earlier result is not authoritative'

# What a scene reads before its run, for its validation: Serve outside 8443 and whole, the
# recorder's MainPID, the record file's inode.
outside_before='' serve_before='' pid_before='' inode_before=''

# --- States the scenes start from.

# ensure_owned_mapping: 8443 holds the release's line and serve-read-only.line names it. A line
# that a failed run removed is added again by hand, as update.sh adds it, beside the ownership
# record that an earlier successful run wrote; the fact says which.
ensure_owned_mapping() {
  local json
  json=$(serve_json) || json='{}'
  if serves_release_line "$json"; then
    fact 'the owned mapping' 'in Serve already when the scene began, as an earlier run left it'
  else
    if has_8443 "$json"; then run_cmd sudo tailscale serve --https=8443 off >/dev/null; fi
    run_cmd sudo tailscale serve --bg --https=8443 "${RELEASE_LINE#8443 }" >/dev/null
    fact 'the owned mapping' 'added by hand as update.sh adds it, beside the ownership record an earlier successful run wrote'
  fi
  json=$(serve_json) || json='{}'
  expect "precondition: 8443 holds $RELEASE_LINE" "Serve is [$(serve_shape "$json")]" serves_release_line "$json"
  expect 'precondition: serve-read-only.line names that line' "it is [$(cat "$DEPLOY_DIR/serve-read-only.line" 2>/dev/null || true)]" \
    grep -qxF -- "$RELEASE_LINE" "$DEPLOY_DIR/serve-read-only.line"
}

remove_8443_by_hand() {
  local json
  json=$(serve_json) || json='{}'
  if has_8443 "$json"; then run_cmd sudo tailscale serve --https=8443 off >/dev/null; fi
}

# expect_stale_live: the record of an earlier run says live, and 8443 is absent.
expect_stale_live() {
  local json
  expect_eq 'precondition: the earlier record is live' live "$(jq -r '.state // empty' <<<"$(record_json)")"
  json=$(serve_json) || json='{}'
  expect 'precondition: 8443 is absent' "Serve is [$(serve_shape "$json")]" not has_8443 "$json"
}

# backend_fault: the update's backend check, which runs as this user, is refused on 8090 with a
# TCP reset; the recorder and tailscaled's proxy are not.
backend_fault() {
  add_rule backend-8090 -o lo -p tcp -d 127.0.0.1 --dport 8090 -m owner --uid-owner "$(id -u)" -j REJECT --reject-with tcp-reset
}
end_backend_fault() {
  fact 'packets the backend fault refused' "$(rule_packets backend-8090)"
  expect "the backend fault refused the update's backend check" 'it refused no packet' test "$(rule_packets backend-8090)" -gt 0
  del_rule backend-8090
}

# served_record_state prints the state of read_only_endpoint that GET /api/status serves on the
# original endpoint, port 443 through Serve with verified TLS: absent, a state, or read-failed.
served_record_state() {
  through_serve 443 /api/status
  if ((via_curl_exit != 0)) || [[ $via_status != 200 ]]; then
    printf 'read-failed (curl exit %s, HTTP %s)' "$via_curl_exit" "$via_status"
    return 0
  fi
  jq -r 'if (.read_only_endpoint // null) == null then "absent" else (.read_only_endpoint.state // "unreadable") end' \
    "$via_body" 2>/dev/null || printf 'read-failed (no JSON)'
}
non_live_state() { [[ -n $1 && $1 != live && $1 != read-failed* ]]; }

record_written_now() {
  test "$("${deploy_sudo[@]}" stat -c %Y "$(record_path)" 2>/dev/null || printf 0)" -ge "$update_started"
}

# verified_lists_installed: each installed file of the set has the SHA-256 deploy.verified lists
# (ghost-wispr.yaml, which update.sh renders, aside), as update.sh's installed_set_is_verified
# reads it.
verified_lists_installed() {
  local line name path
  [[ -f $DEPLOY_DIR/deploy.verified ]] || return 1
  while IFS= read -r line; do
    name=${line#*  }
    case $name in
      ghost-wispr.yaml) continue ;;
      ghost-wispr.service) path=$UNIT_DIR/$name ;;
      99-ghost-wispr.rules) path=/etc/udev/rules.d/$name ;;
      logind-power-key.conf) path=/etc/systemd/logind.conf.d/50-ghost-wispr-power-key.conf ;;
      journald-ghost-wispr.conf) path=/etc/systemd/journald.conf.d/90-ghost-wispr.conf ;;
      *) path=$DEPLOY_DIR/$name ;;
    esac
    [[ $(sha256 "$path" 2>/dev/null || true) == "${line%%  *}" ]] || return 1
  done < <(tail -n +2 "$DEPLOY_DIR/deploy.verified" 2>/dev/null)
}

# expect_installed_set SET: deploy.verified names the head commit, the installed files are the ones
# it lists, and the installed update.sh and pi.env are the set SET's.
expect_installed_set() {
  expect_eq 'deploy.verified names the head commit' "$head_commit" "$(verified_commit)"
  expect 'the installed files are the set deploy.verified lists' 'one differs' verified_lists_installed
  expect_eq "the installed update.sh is the $1 set's (SHA-256)" "$(sha256 "$work/$1-set/update.sh")" "$(sha256 "$DEPLOY_DIR/update.sh")"
  expect_eq "the installed pi.env is the $1 set's (SHA-256)" "$(sha256 "$work/$1-set/pi.env")" "$(sha256 "$DEPLOY_DIR/pi.env")"
}

# --- The shared validations. A scene and its negative control call the same one.

# validate_owned_removed STATE: a run that found the owned mapping and failed its backend or its
# read through Serve removed the mapping, confirmed its absence and kept everything outside 8443;
# it recorded STATE, never live, did not restart the recorder, and ended with exit 10.
validate_owned_removed() {
  local json record
  json=$(serve_json) || json='{}'
  expect 'the owned 8443 mapping is gone' "Serve is [$(serve_shape "$json")]" not has_8443 "$json"
  expect 'the run confirmed the removal of the owned mapping' 'no update line says so' grep -qF -- "$REMOVED_LINE" <<<"$update_lines"
  expect_eq 'everything outside 8443 is unchanged (hash)' "$outside_before" "$(outside_8443_hash "$json")"
  record=$(record_json)
  expect_eq "the record's state" "$1" "$(jq -r '.state // empty' <<<"$record")"
  expect 'this run wrote the endpoint record' 'its modification time precedes this update' record_written_now
  expect 'no update line claims live' 'a line says the endpoint is live' not grep -qF -- "$LIVE_LINE" <<<"$update_lines"
  expect_eq "the recorder's MainPID is the one before the run (no restart)" "$pid_before" "$(main_pid)"
  expect 'the recorder is active' 'ghost-wispr.service is not active' recorder_active
  expect_eq 'the update exited 10' 10 "$update_exit"
}

# validate_no_read_result: the record of a failed backend holds no read result.
validate_no_read_result() {
  local record
  record=$(record_json)
  expect 'the record holds no read result (commit, sessions_counted and write_refused null)' "the record is $record" \
    json_true '.commit == null and .sessions_counted == null and .write_refused == null' "$record"
}

# validate_unrelated_kept: an unrelated handler on 8443, under a stale ownership record, stays
# byte-equal with all of Serve; the run says so and reports the failed backend.
validate_unrelated_kept() {
  local json
  json=$(serve_json) || json='{}'
  expect_eq 'Serve is byte-equal, the unrelated 8443 handler with it (hash)' "$serve_before" "$(whole_hash "$json")"
  expect 'the unrelated text handler still holds 8443' "Serve is [$(serve_shape "$json")]" \
    json_true ".Web[\"$DOMAIN:8443\"].Handlers[\"/\"].Text == \"$OCCUPYING_TEXT\"" "$json"
  expect 'the run says it left the other handler unchanged' 'no update line says so' grep -qF -- "$KEPT_OTHER_LINE" <<<"$update_lines"
  expect_eq "the record's state (the failure is reported)" backend-down "$(jq -r '.state // empty' <<<"$(record_json)")"
  expect 'no update line holds the handler'\''s text' 'a line holds it' not grep -qF -- "$OCCUPYING_TEXT" <<<"$update_lines"
  expect_eq 'the update exited 10' 10 "$update_exit"
}

# validate_stale_install [STATE]: a failed install rolled back and left the record non-live,
# served so on 443. STATE defaults to backend-down, including when 8443 was absent initially.
validate_stale_install() {
  local served json
  served=$(served_record_state)
  fact 'read_only_endpoint.state that GET /api/status serves on 443' "$served"
  expect 'GET /api/status on 443 serves no live record' "it serves $served" non_live_state "$served"
  expect_eq "the record's state" "${1:-backend-down}" "$(jq -r '.state // empty' <<<"$(record_json)")"
  expect 'this run wrote the endpoint record' 'its modification time precedes this update' record_written_now
  expect 'the run rolled the release back' 'no line says restored' \
    grep -qE 'restored the previous release|restored the last verified set' <<<"$update_lines"
  json=$(serve_json) || json='{}'
  expect 'Serve has no 8443' "Serve is [$(serve_shape "$json")]" not has_8443 "$json"
  expect 'no update line claims live' 'a line says the endpoint is live' not grep -qF -- "$LIVE_LINE" <<<"$update_lines"
  expect_eq 'the update exited 10' 10 "$update_exit"
}

# validate_write_in_place: a run whose record could be neither replaced nor removed overwrote the
# earlier live record in place with a failed one, served so on 443.
validate_write_in_place() {
  local served json
  served=$(served_record_state)
  fact 'read_only_endpoint.state that GET /api/status serves on 443' "$served"
  expect 'GET /api/status on 443 serves no live record' "it serves $served" non_live_state "$served"
  expect_eq 'it serves the failed record written in place' failed "$served"
  expect 'the run overwrote the record in place with a failed record' 'no update line says so' \
    grep -qF -- "$IN_PLACE_LINE" <<<"$update_lines"
  expect_eq 'the record is the same file, overwritten in place (inode)' "$inode_before" "$(record_inode)"
  json=$(serve_json) || json='{}'
  expect 'Serve has no 8443' "Serve is [$(serve_shape "$json")]" not has_8443 "$json"
  expect 'no update line claims live' 'a line says the endpoint is live' not grep -qF -- "$LIVE_LINE" <<<"$update_lines"
  expect_eq 'the update exited 10' 10 "$update_exit"
}

# --- The scenes.

scenario_owned_tls() { # SCENE RELEASE MANIFEST_SHA [CONTROL]
  local scene=$1 release=$2 manifest=$3 control=${4:-} json refused
  begin_scenario "$scene" "an owned mapping whose read through Serve fails: the run removes the mapping it did not add${control:+ (negative control: $control)}"
  ensure_owned_mapping
  json=$(serve_json) || json='{}'
  outside_before=$(outside_8443_hash "$json") pid_before=$(main_pid)
  # tailscaled runs as root: the rule refuses Serve's proxy to the backend alone.
  add_rule tls-8090 -o lo -p tcp -d 127.0.0.1 --dport 8090 -m owner --uid-owner 0 -j REJECT --reject-with tcp-reset
  start_poller
  run_update "$release"
  stop_poller
  refused=$(rule_packets tls-8090)
  del_rule tls-8090
  fact 'packets the rule refused' "$refused"
  expect "tailscaled's proxy tried 127.0.0.1:8090: the run read through Serve" "the rule refused $refused packets" test "$refused" -gt 0
  begin_control "$control"
  validate_owned_removed failed
  expect 'the run made no mapping change before the failure' 'an update line says it published 8443' \
    not grep -qF 'ghost-wispr update: published ' <<<"$update_lines"
  end_control 'the owned 8443 mapping is gone' 'the run confirmed the removal of the owned mapping'
  state_facts "$manifest"
  after_checks
}

scenario_recovery() { # SCENE TITLE
  local json
  begin_scenario "$1" "$2"
  json=$(serve_json) || json='{}'
  fact '8443 before the run' "$(if has_8443 "$json"; then printf present; else printf absent; fi)"
  run_update head
  require_recorder "$head_commit"
  check_head_kept
  check_endpoint_live
  state_facts "$head_manifest_sha"
  after_checks
}

scenario_owned_backend() { # SCENE MODE RELEASE MANIFEST_SHA [CONTROL]
  local scene=$1 mode=$2 release=$3 manifest=$4 control=${5:-} json versions probes upstream_404
  begin_scenario "$scene" "an owned mapping whose backend on 8090 is the $mode fixture: the run removes the mapping${control:+ (negative control: $control)}"
  use_backend_fixture "$mode"
  ensure_owned_mapping
  json=$(serve_json) || json='{}'
  outside_before=$(outside_8443_hash "$json") pid_before=$(main_pid)
  versions=$(backend_count "$mode:version") probes=$(backend_count "$mode:write_probe")
  upstream_404=$(backend_count writable:write_probe:upstream_404)
  run_update "$release"
  versions=$(($(backend_count "$mode:version") - versions)) probes=$(($(backend_count "$mode:write_probe") - probes))
  fact "the fixture's answers to /api/version and to the write probe in this run" "$versions and $probes"
  expect 'the update asked the fixture on 8090 for /api/version' 'the fixture counted no request' test "$versions" -gt 0
  case $mode in
    wrong-refusal | writable)
      expect "the update's write probe reached the fixture" 'the fixture counted no write probe' test "$probes" -gt 0
      ;;
  esac
  if [[ $mode == writable ]]; then
    upstream_404=$(($(backend_count writable:write_probe:upstream_404) - upstream_404))
    fact "the original writable API's HTTP 404 replies to PATCH in this run" "$upstream_404"
    expect 'the original writable API answered the harmless PATCH with HTTP 404' 'no upstream 404 reply was counted in this run' \
      test "$upstream_404" -gt 0
  fi
  begin_control "$control"
  validate_owned_removed backend-down
  validate_no_read_result
  end_control 'the owned 8443 mapping is gone' 'the run confirmed the removal of the owned mapping'
  state_facts "$manifest"
  after_checks
}

scenario_unrelated() { # SCENE TITLE RELEASE MANIFEST_SHA [CONTROL]
  local scene=$1 title=$2 release=$3 manifest=$4 control=${5:-} json
  begin_scenario "$scene" "$title"
  use_backend_fixture writable
  remove_8443_by_hand
  run_cmd sudo tailscale serve --bg --https=8443 "text:$OCCUPYING_TEXT" >/dev/null
  expect 'precondition: serve-read-only.line still names the release line (a stale ownership record)' 'it does not' \
    grep -qxF -- "$RELEASE_LINE" "$DEPLOY_DIR/serve-read-only.line"
  json=$(serve_json) || json='{}'
  serve_before=$(whole_hash "$json") pid_before=$(main_pid)
  run_update "$release"
  expect_eq "the recorder's MainPID is the one before the run (no restart)" "$pid_before" "$(main_pid)"
  begin_control "$control"
  validate_unrelated_kept
  end_control 'Serve is byte-equal, the unrelated 8443 handler with it (hash)' 'the unrelated text handler still holds 8443'
  state_facts "$manifest"
  after_checks
}

# wait_for_tailscale: tailscaled runs again on the same address, Serve answers, and its listener
# serves the placed certificate again.
wait_for_tailscale() {
  local tries self deadline
  for ((tries = 0; tries < 60; tries++)); do
    self=$(tailscale status --self --json 2>/dev/null) || self=''
    if json_true '.BackendState == "Running"' "$self" && serve_json >/dev/null; then break; fi
    sleep 1
  done
  ((tries < 60)) || die 'tailscaled did not run again within 60 s of its start'
  [[ $(device_tailnet_ipv4 "$self" || true) == "$ip4" ]] || die "tailscaled came back with another address than $ip4"
  deadline=$(($(date +%s) + 60))
  while :; do
    through_serve 10443 /
    ((via_curl_exit == 0)) && break
    (($(date +%s) < deadline)) || die "Serve did not answer on 10443 within 60 s of tailscaled's start: curl exit $via_curl_exit"
    sleep 2
  done
}

scenario_cleanup_uncertain() { # SCENE
  local json versions record deadline
  begin_scenario "$1" 'cleanup uncertainty: the backend fails while tailscaled is down, so Serve cannot be read'
  use_backend_fixture writable
  ensure_owned_mapping
  json=$(serve_json) || json='{}'
  serve_before=$(whole_hash "$json") pid_before=$(main_pid)
  versions=$(backend_count writable:version)
  start_update head
  deadline=$(($(date +%s) + 40))
  while (($(backend_count writable:version) <= versions && $(date +%s) < deadline)); do sleep 0.5; done
  expect 'the update reached its backend check before tailscaled stopped' 'the fixture counted no request in 40 s' \
    test "$(backend_count writable:version)" -gt "$versions"
  run_cmd sudo systemctl stop tailscaled
  tailscaled_stopped=true
  finish_update
  run_cmd sudo systemctl start tailscaled
  tailscaled_stopped=false
  wait_for_tailscale
  record=$(record_json)
  expect_eq "the record's state" serve-unreadable "$(jq -r '.state // empty' <<<"$record")"
  expect 'this run wrote the endpoint record' 'its modification time precedes this update' record_written_now
  expect 'the run says it could not establish ownership and removed nothing' 'no update line says so' \
    grep -qF -- "$UNREADABLE_CLEANUP_LINE" <<<"$update_lines"
  expect 'the run claims no removal' 'a line says it removed the mapping' not grep -qF -- "$REMOVED_LINE" <<<"$update_lines"
  expect 'no update line claims live' 'a line says the endpoint is live' not grep -qF -- "$LIVE_LINE" <<<"$update_lines"
  expect_eq 'the update exited 10' 10 "$update_exit"
  json=$(serve_json) || json='{}'
  expect_eq "Serve after tailscaled's start is the one before the run: no blanket reset (hash)" "$serve_before" "$(whole_hash "$json")"
  expect_eq "the recorder's MainPID is the one before the run (no restart)" "$pid_before" "$(main_pid)"
  state_facts "$head_manifest_sha"
  after_checks
}

# The deliberately wrong copy of update.sh that removes an unrelated handler: installed as the Pi
# installs a same-commit set (V1), then driven through scenario_unrelated's validation (V2).
scenario_variant_install() {
  begin_scenario V1 'a deliberately wrong update.sh (update-deletes-unrelated.sh) installed as a same-commit set, for the negative control V2'
  end_backend_fixture
  place_file "$work/variants/update-deletes-unrelated.sh" update.sh 0755
  run_update fdelete
  require_recorder "$head_commit"
  expect_installed_set fdelete
  check_endpoint_live
  state_facts "${set_manifest_sha[fdelete]}"
  after_checks
}

scenario_old70_install() {
  begin_scenario O0 "update.sh of $OLD70_COMMIT installed as a same-commit set, for the negative controls O1 to O3"
  end_backend_fixture
  place_file "$work/old70/update.sh" update.sh 0755
  run_update fold70u
  require_recorder "$head_commit"
  expect_installed_set fold70u
  expect_eq "the installed update.sh is old70's pinned one" "${OLD70_SHA256[update.sh]}" "$(sha256 "$DEPLOY_DIR/update.sh")"
  check_endpoint_live
  state_facts "${set_manifest_sha[fold70u]}"
  after_checks
}

scenario_head_reinstall() {
  begin_scenario O4 "the head's update.sh back in place: the head set installs again"
  end_backend_fixture
  place_file "$work/head-set/update.sh" update.sh 0755
  run_update head
  require_recorder "$head_commit"
  expect_installed_set head
  check_endpoint_live
  state_facts "$head_manifest_sha"
  after_checks
}

# The stale record with a failed write (R3, and O1 for old70): an earlier live record, 8443
# absent, a failed backend, and the record file bind-mounted read-write onto itself, so it can be
# neither replaced nor removed, and only an overwrite in place works.
scenario_stale_write() { # SCENE RELEASE MANIFEST_SHA [CONTROL]
  local scene=$1 release=$2 manifest=$3 control=${4:-}
  begin_scenario "$scene" "an earlier live record, 8443 absent, a failed backend and a record that cannot be replaced or removed${control:+ (negative control: $control)}"
  remove_8443_by_hand
  expect_stale_live
  backend_fault
  if ! bind_record rw; then
    fail 'the host bind-mounts the record file read-write onto itself' "$bind_error: the fault was not caused, so the scene did not run"
    del_rule backend-8090
    after_checks
    return 0
  fi
  pass 'the host bind-mounts the record file read-write onto itself (the fault is in place)'
  inode_before=$(record_inode)
  run_update "$release"
  unbind_record
  end_backend_fault
  begin_control "$control"
  validate_write_in_place
  end_control 'GET /api/status on 443 serves no live record' 'the run overwrote the record in place with a failed record'
  state_facts "$manifest"
  after_checks
}

# The stale record on the install and rollback path (R2, and O5 for old70): an earlier live
# record, 8443 absent, and a same-commit install whose new backend fails, while 8080 answers the
# real commit; the fault stays through the restored set's checks.
scenario_stale_install() { # SCENE FILE NAME MODE [CONTROL]
  local scene=$1 file=$2 name=$3 mode=$4 control=${5:-}
  begin_scenario "$scene" "an earlier live record, 8443 absent, and a same-commit install (fcfg) whose new backend fails: the run rolls back${control:+ (negative control: $control)}"
  remove_8443_by_hand
  expect_stale_live
  backend_fault
  place_file "$file" "$name" "$mode"
  run_update fcfg
  require_recorder "$head_commit"
  end_backend_fault
  begin_control "$control"
  validate_stale_install
  end_control 'GET /api/status on 443 serves no live record' "the record's state" 'this run wrote the endpoint record'
  expect_installed_set head
  state_facts "${set_manifest_sha[fcfg]}"
  after_checks
}

# The failed-start release withdraws an earlier-owned mapping before restoring the head set.
# Keep a real backend or TLS fault through that restore, unlike R2/O5 where 8443 starts absent.
# Both paths must leave the endpoint non-live. S4 separately proves a freshly verified restore.
scenario_owned_rollback() { # SCENE backend|tls
  local scene=$1 fault=$2 json state refused
  begin_scenario "$scene" "a failed-start release rolls back an earlier-owned mapping while its restored endpoint still fails $fault verification"
  ensure_owned_mapping
  expect_eq 'precondition: the earlier endpoint record is live' live "$(jq -r '.state // empty' <<<"$(record_json)")"
  json=$(serve_json) || json='{}'
  outside_before=$(outside_8443_hash "$json")
  case $fault in
    backend)
      backend_fault
      state=backend-down
      ;;
    tls)
      add_rule tls-8090 -o lo -p tcp -d 127.0.0.1 --dport 8090 -m owner --uid-owner 0 -j REJECT --reject-with tcp-reset
      state=failed
      ;;
  esac
  run_update failed-start
  require_recorder "$head_commit"
  validate_stale_install "$state"
  expect 'the run confirmed removal of the earlier-owned mapping' 'no update line says so' \
    grep -qF -- "$REMOVED_LINE" <<<"$update_lines"
  expect_eq "the failure record names the restored head release" "$head_commit" "$(jq -r '.release // empty' <<<"$(record_json)")"
  expect_installed_set head
  json=$(serve_json) || json='{}'
  expect_eq 'everything outside 8443 is unchanged (hash)' "$outside_before" "$(outside_8443_hash "$json")"
  if [[ $fault == backend ]]; then
    validate_no_read_result
    expect 'the failed backend authorized no republication' 'an update line says it published 8443' \
      not grep -qF 'ghost-wispr update: published ' <<<"$update_lines"
    end_backend_fault
  else
    refused=$(rule_packets tls-8090)
    fact "packets refused during the restored endpoint's TLS read" "$refused"
    expect 'the restored mapping received a fresh read through Serve' 'no proxy packet reached the TLS fault' test "$refused" -gt 0
    del_rule tls-8090
  fi
  state_facts "$failed_manifest_sha"
  after_checks
}

# R4: a healthy run whose new record cannot be written, while the earlier one can be removed: a
# directory at the record's name in this run's own staging directory, made once the staging
# directory exists and while a barrier holds the run in its backend check.
scenario_record_removed() {
  local served
  begin_scenario R4 "a healthy run whose record cannot be written while the earlier record can be removed"
  expect 'precondition: an earlier record file exists' 'there is none' test -f "$(record_path)"
  add_rule barrier-8090 -o lo -p tcp -d 127.0.0.1 --dport 8090 -m owner --uid-owner "$(id -u)" -j REJECT --reject-with tcp-reset
  start_update head
  if wait_for_new_stage 40 && wait_for_packets barrier-8090 40; then
    pass 'the run made its staging directory and reached its backend check'
    run_cmd mkdir -- "$new_stage/read-only-endpoint.json"
  else
    fail 'the run made its staging directory and reached its backend check' 'neither showed within 40 s: the fault was not caused'
  fi
  del_rule barrier-8090
  finish_update
  served=$(served_record_state)
  fact 'read_only_endpoint.state that GET /api/status serves on 443' "$served"
  expect_eq 'GET /api/status on 443 serves no endpoint record' absent "$served"
  expect 'the run removed the earlier record' 'no update line says so' grep -qF -- "$REMOVED_RECORD_LINE" <<<"$update_lines"
  expect 'the record file is gone' 'it is still there' test ! -e "$(record_path)"
  expect 'no update line claims live' 'a line says the endpoint is live' not grep -qF -- "$LIVE_LINE" <<<"$update_lines"
  expect_eq 'the update exited 10' 10 "$update_exit"
  state_facts "$head_manifest_sha"
  after_checks
}

# R5: every invalidation path fails: the record file bind-mounted read-only onto itself, so neither
# a rename over it, its removal nor a write into it works. Shown only where the host allows it.
scenario_record_unwritable() {
  local before served
  begin_scenario R5 'every invalidation path fails: the record file bind-mounted read-only onto itself'
  note 'a healthy run first, so the earlier record is live'
  run_update head
  require_recorder "$head_commit"
  expect_eq 'precondition: the earlier record is live' live "$(jq -r '.state // empty' <<<"$(record_json)")"
  if ! bind_record ro; then
    fact 'the every-path-fails branch' "not shown on this host: $bind_error"
    report '  The host refused the fault, so this branch was not observed here.'
    after_checks
    return 0
  fi
  pass 'the host bind-mounts the record file read-only onto itself (the fault is in place)'
  before=$(record_file_sha)
  run_update head
  unbind_record
  expect_eq 'the update exited 10' 10 "$update_exit"
  expect 'the run says the earlier record is not authoritative' 'no update line says so' \
    grep -qF -- "$NOT_AUTHORITATIVE_LINE" <<<"$update_lines"
  expect 'the run claims no invalidation' 'a line says it removed, overwrote or emptied the record' \
    not grep -qE 'removed any earlier read-only-endpoint.json|overwrote it in place|emptied it in place' <<<"$update_lines"
  expect 'no update line claims live' 'a line says the endpoint is live' not grep -qF -- "$LIVE_LINE" <<<"$update_lines"
  expect_eq 'the record file is byte-equal: nothing could write it (SHA-256)' "$before" "$(record_file_sha)"
  served=$(served_record_state)
  fact 'read_only_endpoint.state that GET /api/status serves on 443 (bytes no path could change)' "$served"
  state_facts "$head_manifest_sha"
  after_checks
}

# endpoint_scenes runs the scenes after S7, in an order where each starts from the state the one
# before leaves.
endpoint_scenes() {
  scenario_owned_rollback R1-backend backend
  scenario_recovery R1-backend-recovery 'recovery after rollback refused the restored backend'
  scenario_owned_rollback R1-tls tls
  scenario_recovery R1-tls-recovery 'recovery after rollback refused the restored TLS read'
  scenario_owned_tls E1 head "$head_manifest_sha"
  scenario_recovery E2 'recovery: after E1 removed the owned mapping, a healthy run publishes and verifies it again'
  scenario_owned_backend E3 bad-commit head "$head_manifest_sha"
  scenario_owned_backend E4 no-header head "$head_manifest_sha"
  scenario_owned_backend E5 wrong-refusal head "$head_manifest_sha"
  scenario_owned_backend E6 writable head "$head_manifest_sha"
  scenario_unrelated E7 'an unrelated handler on 8443 under a stale ownership record, and a failed backend: the handler stays' \
    head "$head_manifest_sha"
  scenario_cleanup_uncertain E8
  scenario_variant_install
  scenario_unrelated V2 'negative control: update-deletes-unrelated.sh against the unrelated-replacement validation of E7' \
    fdelete "${set_manifest_sha[fdelete]}" 'update-deletes-unrelated.sh, a deliberately wrong copy of update.sh'
  scenario_old70_install
  scenario_stale_write O1 fold70u "${set_manifest_sha[fold70u]}" "update.sh of $OLD70_COMMIT"
  scenario_owned_tls O2 fold70u "${set_manifest_sha[fold70u]}" "update.sh of $OLD70_COMMIT"
  scenario_owned_backend O3 writable fold70u "${set_manifest_sha[fold70u]}" "update.sh of $OLD70_COMMIT"
  scenario_head_reinstall
  scenario_stale_install O5 "$work/old70/update.sh" update.sh 0755 "update.sh of $OLD70_COMMIT"
  scenario_stale_install R2 "$work/variants/pi.env.benign" pi.env 0644
  scenario_recovery R3a 'a healthy run, so the next scene starts from an earlier live record'
  scenario_stale_write R3 head "$head_manifest_sha"
  scenario_record_removed
  scenario_record_unwritable
}
