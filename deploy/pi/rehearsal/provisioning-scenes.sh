# shellcheck shell=bash disable=SC2034,SC2154 # rehearse.sh sources this file; they share the run's globals
# The real provisioning scenes of the Pi update rehearsal (deploy/pi/rehearse.sh): the release's
# own provision.sh, run as ghost-wispr, the account it is written for, on a baseline of its own,
# with the real user manager, the real update unit and timer, the recorder, tailscaled and the
# tailscale CLI. The runner's update-only deployment steps aside for them and comes back after
# them (end_provisioning, and teardown_provisioning on a failed exit).
#
# What stands in for what the runner cannot reach: the loopback Google fixture
# (deploy/pi/rehearsal/control/fixture google) for Google's OAuth token endpoint and Secret
# Manager, which the release's own pi-secrets reads with the Google SDK and a synthetic
# service-account credential; and the neutral provisioning-pi.env in the fixture sets. The node is
# joined to the test control server as tag:ghost-wispr already, so provision.sh completes as
# already joined. apt-get update and install run for real with the runner's source lists set aside
# and the packages installed already, so no download holds a run; groups, linger and the user
# manager are in place first, so no run restarts user@.
#
# The timer scenes (P2 old and new, P6 with old70) start the update by a real timer. A schedule
# drop-in first leaves only one far-future event, then names one missed event after timer start.
# provision.sh's own first daemon-reload loads that drop-in and starts the missed run at once
# (systemd#16732). The release's installed timer file and its manifest stay unchanged.
# A real iptables REJECT of ghost-wispr's connections to 127.0.0.1:8090 holds that
# run inside its 60 s backend check until provision.sh's synchronous `systemctl --user start` is
# seen waiting inside the provisioning unit's cgroup while the timer's invocation is still
# activating; then the hold ends. The evidence is systemd's own: the invocation's ID and the
# TRIGGER_UNIT the launcher prints, the timer's LastTriggerUSec, one invocation in the run, and the
# start's process; never a line a test wrote.

readonly SERVICE_USER=ghost-wispr
readonly GW_HOME=/home/ghost-wispr
readonly UPDATE_ONLY_BACKUP=/opt/ghost-wispr.rehearsal-update-only
readonly BASELINE_MARK=.rehearsal-provisioning-baseline
readonly SUDOERS_FILE=/etc/sudoers.d/90-ghost-wispr-rehearsal
readonly APT_BACKUP=/etc/apt/rehearsal-sources-backup
readonly GOOGLE_UNIT=ghost-wispr-rehearsal-google
readonly OAUTH_URL=http://127.0.0.1:18091
readonly SECRET_MANAGER_HOST=secretmanager.googleapis.com
readonly JOIN_DIR=/run/ghost-wispr-join
readonly HOSTS_LINE="127.0.0.1 $SECRET_MANAGER_HOST # the Pi update rehearsal's loopback Secret Manager fixture"
readonly TIMER_STAMP=$GW_HOME/.local/share/systemd/timers/stamp-ghost-wispr-update.timer
readonly GW_UNIT_DIR=$GW_HOME/.config/systemd/user
# The commands that provision.sh, update.sh and serve-apply's callers run with sudo as ghost-wispr
# (deploy/pi/provision.sh, deploy/pi/update.sh): the ephemeral account gets these alone.
readonly SUDO_COMMANDS=(systemd-run systemctl apt-get install usermod loginctl tailscale rm journalctl mkdir sync mv udevadm)
# The lines of provision.sh and update.sh that the validations read.
readonly PROVISIONING_LINE='left the read-only endpoint Serve step to the live provisioning run; no endpoint read through Serve ran'
readonly PROV_UPDATE_OK='ghost-wispr provision: ghost-wispr-update.service, the nightly update, succeeded (exit 0)'
readonly PROV_UPDATE_FAILED='the nightly update failed (systemctl --user start ghost-wispr-update.service exited'
readonly PROV_JOINED="ghost-wispr provision: already joined as $PI_TAG at $DOMAIN."
readonly OCCUPIED_LINE="Serve's port 8443 holds another handler (text)"

provisioning_started='' gw_uid='' gw_runtime='' gw_marker='' gw_inv_before='' join_i1_fixed=''
created_groups=() hosts_changed=false apt_moved=false google_started=false update_only_serve=''
prov_pid='' prov_exit='' prov_out='' prov_log='' prov_started=0 gw_update_lines=''

# gw COMMAND... runs COMMAND as ghost-wispr with its user manager's runtime directory.
gw() {
  sudo -u "$SERVICE_USER" -H env "XDG_RUNTIME_DIR=$gw_runtime" "DBUS_SESSION_BUS_ADDRESS=unix:path=$gw_runtime/bus" "$@"
}
gw_systemctl() { gw systemctl --user "$@"; }
# gw_prop UNIT PROPERTY [OPTION...] prints one property of ghost-wispr's user unit UNIT.
gw_prop() { gw_systemctl show -p "$2" --value "${@:3}" "$1" 2>/dev/null || true; }
# gw_state UNIT sets unit_active and unit_invocation, UNIT's ActiveState and InvocationID.
gw_state() {
  local key value
  unit_active='' unit_invocation=''
  while IFS='=' read -r key value; do
    case $key in
      ActiveState) unit_active=$value ;;
      InvocationID) unit_invocation=$value ;;
    esac
  done < <(gw_systemctl show -p ActiveState -p InvocationID "$1" 2>/dev/null || true)
}
gw_update_journal() {
  sudo journalctl -q --no-pager -o cat --since "@$1" _SYSTEMD_USER_UNIT=ghost-wispr-update.service "_UID=$gw_uid" 2>/dev/null || true
}
gw_release() {
  note_cmd sudo -u "$SERVICE_USER" systemctl --user set-environment "GHOST_WISPR_RELEASE_API=$RELEASES_URL/$1/release.json"
  gw_systemctl set-environment "GHOST_WISPR_RELEASE_API=$RELEASES_URL/$1/release.json"
}
gw_sha256() { sudo sha256sum -- "$1" 2>/dev/null | cut -c1-64 || true; }
# pi_env_value NAME prints NAME of the provisioning scenes' pi.env.
pi_env_value() { bash -c 'source "$1" && printf "%s" "${!2}"' _ "$PROVISIONING_PI_ENV" "$1"; }
marker_state() { if sudo test -e "$gw_marker"; then printf present; else printf absent; fi; }
# ts_us TIMESTAMP prints a time that systemctl --timestamp=us+utc printed in microseconds since the
# epoch, or 0.
ts_us() {
  local day fraction seconds
  if [[ $1 =~ ^[A-Za-z]{3}\ ([0-9]{4}-[0-9]{2}-[0-9]{2}\ [0-9]{2}:[0-9]{2}:[0-9]{2})\.([0-9]{6})\ UTC$ ]]; then
    day=${BASH_REMATCH[1]} fraction=${BASH_REMATCH[2]}
    seconds=$(date -u -d "$day UTC" +%s) || seconds=0
    printf '%s' "$((seconds * 1000000 + 10#$fraction))"
  else
    printf '0'
  fi
}
launcher_lines() { grep -E '^ghost-wispr launcher: invocation [0-9a-f]{32} trigger ' <<<"$1" || true; }
prov_reached_apply() {
  grep -qE "^ghost-wispr provision: Tailscale Serve (for .*, not serve\.conf's|is serve\.conf's already for )" <<<"$prov_out"
}
serve_is_conf() {
  local json
  json=$(serve_json) || return 1
  [[ $(serve_lines_from_status "$json" "$DOMAIN" || true) == "$(serve_conf_lines "$work/$1-set/serve.conf")" ]]
}

# --- The baseline and its fixtures.

setup_provisioning_baseline() {
  step 'the real provisioning baseline: the ghost-wispr account, its own deploy directory, and the dependency fixtures'
  local path name group tries commands=() joined sm=$work/google project email key_id seeded installed moved=0
  for path in "$GW_HOME" "$UPDATE_ONLY_BACKUP" "$SUDOERS_FILE" "$APT_BACKUP" "$JOIN_DIR"; do
    [[ ! -e $path ]] || die "$path exists, and the rehearsal did not make it: it refuses to overwrite it"
  done
  ! getent passwd "$SERVICE_USER" >/dev/null || die "the account $SERVICE_USER exists, and the rehearsal did not make it"
  installed=$(dpkg-query -W -f='${Status}\n' libportaudio2 ffmpeg lame jq curl 2>/dev/null | grep -cx 'install ok installed' || true)
  ((installed == 5)) || die "the packages provision.sh installs are not all installed ($installed of 5)"
  provisioning_started=yes

  # The runner's update-only deployment steps aside, whole; end_provisioning puts it back.
  update_only_serve=$(serve_json) || die 'tailscale serve status --json failed'
  run_cmd systemctl --user stop ghost-wispr.service
  run_cmd sudo mv -- "$DEPLOY_DIR" "$UPDATE_ONLY_BACKUP"
  deploy_sudo=(sudo)

  # The account provision.sh requires, its groups, its sudo commands, linger and its user manager.
  run_cmd sudo useradd --create-home --home-dir "$GW_HOME" --shell /bin/bash --user-group "$SERVICE_USER"
  gw_uid=$(id -u "$SERVICE_USER") gw_runtime=/run/user/$(id -u "$SERVICE_USER")
  gw_marker=$gw_runtime/$PI_LIB_PROVISION_UPDATE_MARKER
  for group in plugdev input audio; do
    if ! getent group "$group" >/dev/null; then
      run_cmd sudo groupadd --system "$group"
      created_groups+=("$group")
    fi
  done
  run_cmd sudo usermod -aG plugdev,input,audio "$SERVICE_USER"
  for name in "${SUDO_COMMANDS[@]}"; do
    path=$(PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin command -v "$name") || die "the runner has no $name"
    commands+=("$path")
  done
  joined=$(printf '%s, ' "${commands[@]}")
  printf '%s\n' "# The Pi update rehearsal (deploy/pi/rehearse.sh): the commands provision.sh and update.sh run" \
    "# with sudo as $SERVICE_USER, for this run's ephemeral account alone." \
    "Cmnd_Alias GHOST_WISPR_REHEARSAL = ${joined%, }" \
    "$SERVICE_USER ALL=(root) NOPASSWD: GHOST_WISPR_REHEARSAL" >"$work/sudoers"
  sudo visudo -cf "$work/sudoers" >/dev/null || die 'visudo refuses the rehearsal sudoers file'
  run_cmd sudo install -m 0440 -o root -g root -- "$work/sudoers" "$SUDOERS_FILE"
  run_cmd sudo loginctl enable-linger "$SERVICE_USER"
  run_cmd sudo systemctl start "user@$gw_uid.service"
  for ((tries = 0; tries < 30; tries++)); do
    gw_systemctl show-environment >/dev/null 2>&1 && break
    sleep 1
  done
  ((tries < 30)) || die "$SERVICE_USER's user manager does not answer"
  gw install -d -m 0755 -- "$GW_UNIT_DIR/ghost-wispr-update.timer.d"
  write_timer '2099-01-01 00:00:00 UTC'

  # The deploy directory, the fixture releases as the runbook downloads them, the local settings,
  # an .env operator line, and the database seeded as paused, so capture never starts.
  run_cmd sudo install -d -o "$SERVICE_USER" -g "$SERVICE_USER" -m 0750 "$DEPLOY_DIR" "$DEPLOY_DIR/data"
  run_cmd sudo touch -- "$DEPLOY_DIR/$BASELINE_MARK"
  for name in phead pold70 pbroken; do
    path=$GW_HOME/release-$name
    sudo install -d -m 0755 -- "$path"
    sudo tar -xzf "$work/releases/$name/ghost-wispr-pi-deploy.tar.gz" -C "$path" --no-same-owner
    sudo install -m 0755 -- "$work/head-binary" "$path/ghost-wispr-linux-arm64"
    sudo chown -R "$SERVICE_USER:$SERVICE_USER" -- "$path"
  done
  printf '%s\n' '# The Pi update rehearsal (deploy/pi/rehearse.sh): no Envoy event, Drive sync or meeting voice' \
    '# leaves the runner.' 'envoy_enabled: false' 'gdrive_sync_enabled: false' 'voice:' '  enabled: false' \
    | gw install -m 0600 /dev/stdin "$DEPLOY_DIR/ghost-wispr.local.yaml"
  printf '%s\n' "$OPERATOR_LINE" | gw install -m 0600 /dev/stdin "$DEPLOY_DIR/.env"
  # shellcheck disable=SC2016 # The inner bash expands its own arguments.
  seeded=$(gw bash -c 'cd "$1" && GHOST_WISPR_CONFIG="$2" exec "$3" seed-paused-state' _ "$DEPLOY_DIR" \
    "$GW_HOME/release-phead/ghost-wispr-pi-deploy/ghost-wispr.yaml" "$GW_HOME/release-phead/ghost-wispr-linux-arm64" \
    2>"$work/seed-paused.err") || die "seed-paused-state failed: $(tail -n 3 "$work/seed-paused.err" | tr '\n' ' ')"
  [[ $seeded == *"written to $DEPLOY_DIR/data/ghost-wispr.db"* ]] || die "seed-paused-state wrote another database: $seeded"

  # The Pi's key and its first certificate, by the release's own provision.sh --key and
  # --certificate. The certificate is the rehearsal CA's; the Google fixture serves it back as the
  # certificate secret's latest version.
  path=$GW_HOME/release-phead/ghost-wispr-pi-deploy
  note "in $path, as $SERVICE_USER:"
  note_cmd sudo -u "$SERVICE_USER" ./provision.sh --key
  # shellcheck disable=SC2016 # The inner bash expands its own arguments.
  gw bash -c 'cd "$1" && exec ./provision.sh --key' _ "$path" </dev/null >"$work/device.csr" 2>"$work/provision-key.log" \
    || die "provision.sh --key failed: $(tail -n 3 "$work/provision-key.log" | tr '\n' ' ')"
  printf 'extendedKeyUsage=clientAuth\nkeyUsage=critical,digitalSignature\nbasicConstraints=critical,CA:FALSE\n' >"$work/device.ext"
  openssl x509 -req -in "$work/device.csr" -CA "$work/pki/ca.crt" -CAkey "$work/pki/ca.key" -CAcreateserial \
    -out "$work/device.crt" -days 365 -extfile "$work/device.ext" 2>/dev/null || die 'the test CA could not sign the certificate request of provision.sh --key'
  sudo install -o "$SERVICE_USER" -g "$SERVICE_USER" -m 0644 -- "$work/device.crt" "$GW_HOME/rehearsal-device.crt"
  note_cmd sudo -u "$SERVICE_USER" ./provision.sh --certificate "$GW_HOME/rehearsal-device.crt"
  # shellcheck disable=SC2016 # The inner bash expands its own arguments.
  gw bash -c 'cd "$1" && exec ./provision.sh --certificate "$2"' _ "$path" "$GW_HOME/rehearsal-device.crt" </dev/null \
    >"$work/provision-certificate.log" 2>&1 || die "provision.sh --certificate failed: $(tail -n 3 "$work/provision-certificate.log" | tr '\n' ' ')"
  sudo test -f "$DEPLOY_DIR/device.crt" || die 'provision.sh --certificate installed no device.crt'

  # The synthetic service-account credential provision.sh keeps, the secrets, and Secret
  # Manager's certificate by the test CA, which the system store trusts.
  mkdir -m 0700 -- "$sm"
  project=$(pi_env_value PI_GCP_PROJECT) email=$(pi_env_value PI_SERVICE_ACCOUNT)
  openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$sm/sa.key" 2>/dev/null
  openssl pkey -in "$sm/sa.key" -pubout -out "$sm/sa.pub" 2>/dev/null
  key_id=$(openssl rand -hex 20)
  jq -n --rawfile key "$sm/sa.key" --arg id "$key_id" --arg email "$email" --arg project "$project" \
    --arg token "$OAUTH_URL/token" --arg auth "$OAUTH_URL/auth" \
    '{type: "service_account", project_id: $project, private_key_id: $id, private_key: $key, client_email: $email,
      client_id: "100000000000000000001", auth_uri: $auth, token_uri: $token, universe_domain: "googleapis.com"}' \
    >"$sm/credential.json"
  gw install -m 0600 /dev/stdin "$DEPLOY_DIR/google-credentials.json" <"$sm/credential.json"
  (umask 077 && printf 'rehearsal-deepgram-%s' "$(openssl rand -hex 16)" >"$sm/deepgram" \
    && printf 'rehearsal-dispatch-%s' "$(openssl rand -hex 16)" >"$sm/dispatch")
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$sm/tls.key" -out "$sm/tls.csr" \
    -subj "/CN=$SECRET_MANAGER_HOST" 2>/dev/null
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\nkeyUsage=critical,digitalSignature\nbasicConstraints=critical,CA:FALSE\n' \
    "$SECRET_MANAGER_HOST" >"$sm/tls.ext"
  openssl x509 -req -in "$sm/tls.csr" -CA "$work/pki/ca.crt" -CAkey "$work/pki/ca.key" -CAcreateserial \
    -out "$sm/tls.crt" -days 30 -extfile "$sm/tls.ext" 2>/dev/null
  run_cmd sudo cp -p -- /etc/hosts "$work/hosts.orig"
  hosts_changed=true
  note "append to /etc/hosts: $HOSTS_LINE"
  printf '%s\n' "$HOSTS_LINE" | sudo tee -a /etc/hosts >/dev/null
  [[ $(getent hosts "$SECRET_MANAGER_HOST" | awk '{ print $1; exit }') == 127.0.0.1 ]] \
    || die "$SECRET_MANAGER_HOST does not resolve to 127.0.0.1 after the hosts entry"
  run_cmd sudo systemd-run --unit="$GOOGLE_UNIT" --collect --quiet --property=Type=exec -- "$work/fixture" google \
    -oauth-listen 127.0.0.1:18091 -secret-manager-listen 127.0.0.1:443 -tls-cert "$sm/tls.crt" -tls-key "$sm/tls.key" \
    -client-email "$email" -key-id "$key_id" -public-key "$sm/sa.pub" -token-url "$OAUTH_URL/token" -project "$project" \
    -secret "$(pi_env_value PI_DEEPGRAM_SECRET)=$sm/deepgram" -secret "$(pi_env_value PI_DISPATCH_TOKEN_SECRET)=$sm/dispatch" \
    -certificate-secret "$(pi_env_value PI_CERTIFICATE_SECRET)" -certificate-file "$DEPLOY_DIR/device.crt" -state "$sm/state.json"
  google_started=true
  for ((tries = 0; tries < 30; tries++)); do
    curl -fsS --max-time 2 -o /dev/null "$OAUTH_URL/healthz" 2>/dev/null && break
    sleep 1
  done
  ((tries < 30)) || die "the Google fixture's OAuth endpoint does not answer: $(sudo journalctl -q -o cat -n 5 -u "$GOOGLE_UNIT" | tr '\n' ' ')"
  [[ $(curl -sS --max-time 10 -o /dev/null -w '%{http_code}' \
    "https://$SECRET_MANAGER_HOST/v1/projects/$project/secrets/none/versions/latest:access" 2>/dev/null) == 401 ]] \
    || die "https://$SECRET_MANAGER_HOST, verified by the system store, does not answer an unauthenticated access with 401"
  [[ $(jq -r '.["secret_manager:unauthenticated"] // 0' "$sm/state.json") == 1 ]] \
    || die 'the Google fixture did not count exactly one unauthenticated preflight refusal'
  [[ $(served_fingerprint 443) == "$leaf_fingerprint" ]] \
    || die "Serve's 443 on $ip4 no longer presents the placed leaf beside the fixture on 127.0.0.1:443"

  # apt-get's source lists aside: provision.sh's apt-get update and install run for real, with
  # nothing to download.
  run_cmd sudo install -d -m 0755 -- "$APT_BACKUP" "$APT_BACKUP/sources.list.d"
  apt_moved=true
  if [[ -e /etc/apt/sources.list ]]; then
    sudo mv -- /etc/apt/sources.list "$APT_BACKUP/sources.list"
    moved=$((moved + 1))
  fi
  for path in /etc/apt/sources.list.d/*; do
    if [[ -e $path ]]; then
      sudo mv -- "$path" "$APT_BACKUP/sources.list.d/"
      moved=$((moved + 1))
    fi
  done
  report "" "## Real provisioning baseline" "" \
    "- account $SERVICE_USER (uid $gw_uid), groups plugdev, input and audio${created_groups[*]:+ (made here: ${created_groups[*]})}, linger and its user manager; sudo for \`${joined%, }\` alone, in $SUDOERS_FILE" \
    "- $DEPLOY_DIR of $SERVICE_USER, separate from the update-only deployment (moved to $UPDATE_ONLY_BACKUP until end_provisioning); its database seeded paused (seed-paused-state), its local settings with Envoy, Drive sync and the voice off" \
    "- key and first certificate by the phead release's provision.sh --key and --certificate; the certificate by the rehearsal's test CA" \
    "- Google: a synthetic service-account credential (RSA 2048, made here, never printed) with token_uri $OAUTH_URL/token; $SECRET_MANAGER_HOST mapped to 127.0.0.1 in /etc/hosts, served by the fixture over TLS with a test-CA certificate that the system store verifies; secrets synthetic, made here, never printed; the certificate secret is the installed device.crt" \
    "- Google fixture: \`$work/fixture google\` as the root unit $GOOGLE_UNIT, binary SHA-256 \`$(sha256 "$work/fixture")\`; Serve's 443 on $ip4 still presents the placed leaf beside it" \
    "- apt: $moved source lists set aside in $APT_BACKUP; libportaudio2, ffmpeg, lame, jq and curl installed already"
  ok "uid $gw_uid, the Google fixture on 127.0.0.1:443 and $OAUTH_URL, $moved apt source lists set aside"
}

restore_apt_sources() {
  local path
  [[ -d $APT_BACKUP ]] || return 0
  if [[ -e $APT_BACKUP/sources.list ]]; then sudo mv -- "$APT_BACKUP/sources.list" /etc/apt/sources.list; fi
  for path in "$APT_BACKUP/sources.list.d"/*; do
    if [[ -e $path ]]; then sudo mv -- "$path" /etc/apt/sources.list.d/; fi
  done
  sudo rmdir -- "$APT_BACKUP/sources.list.d" "$APT_BACKUP"
}

# teardown_provisioning undoes what setup_provisioning_baseline and the scenes changed, each step
# only when it was done, and goes on past a step that fails: it runs at the end of the scenes and
# on a failed exit.
teardown_provisioning() {
  [[ -n $provisioning_started ]] || return 0
  local tries group
  halt_backend
  if [[ -n $gw_uid ]]; then
    # The account was absent before this baseline. Stop only its user units and a provisioning
    # unit that actually runs as this account. systemctl stop waits for each unit's cgroup.
    gw_systemctl stop ghost-wispr-update.timer >/dev/null 2>&1 || true
    case $(systemctl show -p User --value "$PI_LIB_PROVISION_UNIT.service" 2>/dev/null || true) in
      "$SERVICE_USER" | "$gw_uid") sudo systemctl stop "$PI_LIB_PROVISION_UNIT.service" >/dev/null 2>&1 || true ;;
    esac
    gw_systemctl stop ghost-wispr-update.service ghost-wispr.service >/dev/null 2>&1 || true
    if [[ -n $prov_pid ]]; then
      wait "$prov_pid" 2>/dev/null || true
      prov_pid=''
    fi
    sudo loginctl disable-linger "$SERVICE_USER" >/dev/null 2>&1 || true
    sudo systemctl stop "user@$gw_uid.service" >/dev/null 2>&1 || true
  fi
  if $google_started; then
    sudo systemctl stop "$GOOGLE_UNIT.service" >/dev/null 2>&1 || true
    google_started=false
  fi
  if $hosts_changed && sudo cp -- "$work/hosts.orig" /etc/hosts; then hosts_changed=false; fi
  if $apt_moved && restore_apt_sources; then apt_moved=false; fi
  sudo rm -f -- "$SUDOERS_FILE" || true
  if [[ -d $JOIN_DIR ]]; then sudo rmdir -- "$JOIN_DIR" 2>/dev/null || true; fi
  if [[ -e $UPDATE_ONLY_BACKUP ]]; then
    if sudo test -e "$DEPLOY_DIR/$BASELINE_MARK"; then sudo rm -rf -- "$DEPLOY_DIR" || true; fi
    if [[ ! -e $DEPLOY_DIR ]]; then sudo mv -- "$UPDATE_ONLY_BACKUP" "$DEPLOY_DIR" || true; fi
  fi
  if [[ -n $gw_uid ]] && [[ $(id -u "$SERVICE_USER" 2>/dev/null || true) == "$gw_uid" ]]; then
    for ((tries = 0; tries < 10; tries++)); do
      if sudo userdel -r "$SERVICE_USER" >/dev/null 2>&1; then break; fi
      sleep 1
    done
  fi
  for group in "${created_groups[@]}"; do sudo groupdel "$group" >/dev/null 2>&1 || true; done
  created_groups=()
  deploy_sudo=()
  provisioning_started=''
}

# end_provisioning puts the update-only deployment back and proves it: the runner's own deploy
# directory, its recorder on 8080 and 8090, and Serve's 443 and 10443 as before the scenes.
end_provisioning() {
  step 'the update-only deployment back in place after the provisioning scenes'
  local json
  teardown_provisioning
  ! getent passwd "$SERVICE_USER" >/dev/null || die "the account $SERVICE_USER is still there"
  [[ ! -e $SUDOERS_FILE && ! -e $UPDATE_ONLY_BACKUP && ! -e $APT_BACKUP && ! -e $JOIN_DIR ]] \
    || die 'a path the provisioning scenes made is still there'
  ! grep -qF -- "$HOSTS_LINE" /etc/hosts || die '/etc/hosts still maps the Secret Manager fixture'
  [[ -f $seed_db && $(sha256 "$DEPLOY_DIR/ghost-wispr.local.yaml") == "$local_yaml_sha" ]] \
    || die "$DEPLOY_DIR is not the update-only deployment"
  run_cmd sudo tailscale serve reset >/dev/null
  run_cmd sudo tailscale serve --bg --https=443 "$SERVE_443_TARGET" >/dev/null
  run_cmd sudo tailscale serve --bg --https=10443 "text:$UNRELATED_TEXT" >/dev/null
  json=$(serve_json) || die 'tailscale serve status --json failed'
  [[ $(whole_hash "$json") == "$(whole_hash "$update_only_serve")" ]] \
    || die "Serve is [$(serve_shape "$json")], not the update-only Serve before the scenes [$(serve_shape "$update_only_serve")]"
  run_cmd systemctl --user start ghost-wispr.service
  require_recorder "$head_commit"
  ok "the ephemeral account, its sudoers file, the hosts entry and the fixture unit are gone; the apt source lists, $DEPLOY_DIR and Serve are as before"
}

# --- Provisioning runs.

# provision_run SET [async] runs the SET release's provision.sh as ghost-wispr from its extracted
# directory, standard input empty, its output in $work. Without async it waits (provision_wait).
provision_run() {
  local dir=$GW_HOME/release-$1/ghost-wispr-pi-deploy
  prov_log=$work/provision-$scenario.log
  sleep 1
  prov_started=$(date +%s)
  update_started=$prov_started
  fact "the $1 set's provision.sh and update.sh that run (SHA-256)" \
    "$(sha256 "$work/$1-set/provision.sh") $(sha256 "$work/$1-set/update.sh")"
  # shellcheck disable=SC2016 # The inner bash expands its own arguments.
  note_cmd sudo -u "$SERVICE_USER" -H env "XDG_RUNTIME_DIR=$gw_runtime" bash -c 'cd "$1" && exec ./provision.sh' _ "$dir"
  {
    sudo -u "$SERVICE_USER" -H env "XDG_RUNTIME_DIR=$gw_runtime" bash -c 'cd "$1" && exec ./provision.sh' _ "$dir"
  } </dev/null >"$prov_log" 2>&1 &
  prov_pid=$!
  if [[ ${2:-} != async ]]; then provision_wait; fi
}

provision_wait() {
  prov_exit=0
  wait "$prov_pid" || prov_exit=$?
  prov_pid=''
  prov_out=$(<"$prov_log")
  sudo journalctl --sync
  gw_update_lines=$(gw_update_journal "$prov_started")
  update_lines=$gw_update_lines
  fact 'provision.sh exit' "$prov_exit"
  fact 'provision.sh output lines (not copied here)' "$(grep -c '' <<<"$prov_out" || true)"
  fact 'update invocations since provision.sh started (launcher lines)' "$(launcher_lines "$gw_update_lines" | grep -c . || true)"
  fact 'update journal lines since provision.sh started' "$(grep -c '' <<<"$gw_update_lines" || true)"
}

quiet_timer() {
  gw_systemctl stop ghost-wispr-update.timer
  sudo rm -f -- "$TIMER_STAMP"
  write_timer '2099-01-01 00:00:00 UTC'
}

write_timer() {
  timer_schedule "$1" | gw install -m 0644 /dev/stdin "$GW_UNIT_DIR/ghost-wispr-update.timer.d/90-rehearsal.conf"
}

# arm_timer starts the update timer with one calendar event in the far future and no stamp, so no
# job starts, and checks that none did.
arm_timer() {
  local next last
  quiet_timer
  note "the update timer's schedule drop-in with OnCalendar=2099-01-01 00:00:00 UTC and Persistent=true from the genuine release timer, then, as $SERVICE_USER, daemon-reload and start of the timer"
  gw_systemctl daemon-reload
  gw_inv_before=$(gw_prop ghost-wispr-update.service InvocationID)
  timer_started_s=$(date +%s)
  gw_systemctl start ghost-wispr-update.timer
  sleep 1
  next=$(gw_prop ghost-wispr-update.timer NextElapseUSecRealtime --timestamp=us+utc)
  last=$(gw_prop ghost-wispr-update.timer LastTriggerUSec --timestamp=us+utc)
  fact "the armed timer's InactiveExitTimestamp, NextElapseUSecRealtime and LastTriggerUSec" \
    "$(gw_prop ghost-wispr-update.timer InactiveExitTimestamp --timestamp=us+utc); $next; ${last:-none}"
  expect 'the armed timer waits for 2099' "its next elapse is $next" grep -qF '2099-01-01' <<<"$next"
  expect 'the armed timer never triggered' "its last trigger is $last" test -z "$last" -o "$last" = n/a
  expect_eq 'arming the timer started no update (InvocationID unchanged)' "$gw_inv_before" "$(gw_prop ghost-wispr-update.service InvocationID)"
}

# miss_timer rewrites the timer's schedule drop-in, not loaded, with one calendar event after its
# start and already past: the next reload makes systemd start the missed run at once.
miss_timer() {
  local at=$((timer_started_s + 3)) spec
  while (($(date +%s) <= at + 1)); do sleep 0.5; done
  spec="$(date -u -d "@$at" '+%Y-%m-%d %H:%M:%S') UTC"
  write_timer "$spec"
  fact "the timer's drop-in now names one calendar event after its start, already past, not yet loaded" "OnCalendar=$spec"
}

explicit_start_is() {
  [[ $(tr '\0' ' ' <"/proc/$1/cmdline" 2>/dev/null || true) == 'systemctl --user start ghost-wispr-update.service ' ]]
}

# explicit_start_pid prints the PID of provision.sh's `systemctl --user start` when it runs in the
# provisioning unit's own cgroup.
explicit_start_pid() {
  local cg pid
  cg=$(systemctl show -p ControlGroup --value "$PI_LIB_PROVISION_UNIT.service" 2>/dev/null) || cg=''
  [[ -n $cg && -r /sys/fs/cgroup$cg/cgroup.procs ]] || return 0
  while read -r pid; do
    if explicit_start_is "$pid"; then
      printf '%s\n' "$pid"
      return 0
    fi
  done <"/sys/fs/cgroup$cg/cgroup.procs"
}

# prov_running: the background provisioning caller has not ended. /proc distinguishes a live
# caller from a zombie that wait has not reaped yet.
prov_running() {
  local stat
  stat=$(cat "/proc/$prov_pid/stat" 2>/dev/null) || return 1
  stat=${stat##*) }
  [[ ${stat:0:1} != Z ]]
}

release_hold() {
  join_hold_packets=$(rule_packets hold-8090)
  del_rule hold-8090
  join_released=$(date +%s%3N)
}

# monitor_join watches a timer scene's provisioning run: the first invocation of the update after
# the timer's arming (the timer's), whether the marker existed when it was first seen, the
# explicit start's process in the provisioning unit's cgroup, and then, with the timer's
# invocation still activating and the start still waiting, the end of the hold.
monitor_join() {
  local deadline now
  join_i1='' join_i1_seen=0 join_marker_at_i1='not seen' join_start_pid='' join_start_seen=0
  join_start_marker='not seen' join_waiting=no join_first_refusal=0 join_released=0 join_hold_packets=0
  join_start_returned=0
  deadline=$(($(date +%s) + 180))
  while prov_running && (($(date +%s) < deadline)); do
    now=$(date +%s%3N)
    gw_state ghost-wispr-update.service
    if [[ -z $join_i1 && -n $unit_invocation && $unit_invocation != "$gw_inv_before" \
      && $unit_active != inactive && $unit_active != failed ]]; then
      join_i1=$unit_invocation join_i1_seen=$now join_marker_at_i1=$(marker_state)
    fi
    if ((join_first_refusal == 0 && $(rule_packets hold-8090) > 0)); then join_first_refusal=$now; fi
    if [[ -n $join_i1 && -z $join_start_pid ]]; then
      join_start_pid=$(explicit_start_pid)
      if [[ -n $join_start_pid ]]; then join_start_seen=$now join_start_marker=$(marker_state); fi
    fi
    if ((join_released == 0 && join_first_refusal > 0)) && [[ -n $join_start_pid ]]; then
      # Time for the start's job request to reach the manager; then the run it waits on must
      # still be the timer's, activating.
      sleep 2
      gw_state ghost-wispr-update.service
      if [[ $unit_active == activating && $unit_invocation == "$join_i1" ]] && explicit_start_is "$join_start_pid"; then
        join_waiting=yes
      fi
      release_hold
    elif ((join_released == 0 && join_first_refusal > 0 && now - join_first_refusal > 50000)); then
      # No explicit start was seen within 50 s: the hold ends before the update's own 60 s bound.
      release_hold
    fi
    if ((join_released > 0 && join_start_returned == 0)) && [[ -n $join_start_pid ]] && ! explicit_start_is "$join_start_pid"; then
      join_start_returned=$(date +%s%3N)
    fi
    sleep 0.2
  done
  if ((join_released == 0)); then release_hold; fi
  # The provisioning caller can exit between loop iterations after its synchronous start ends.
  # Complete that observation without changing the invocation or exit-order checks.
  if ((join_released > 0 && join_start_returned == 0)) && [[ -n $join_start_pid ]] && ! explicit_start_is "$join_start_pid"; then
    join_start_returned=$(date +%s%3N)
  fi
}

poll_serve() {
  trap - ERR
  set +e
  while :; do
    printf '%s %s\n' "$(date +%s%6N)" "$(whole_hash "$(serve_json)")"
    sleep 0.1
  done >>"$1"
}

# expect_timer_trigger TRIGGER_UNIT: the timer started the update's last run. The timer's
# LastTriggerUSec is at most 5 s before that run's ExecMainStartTimestamp; and systemd 254 and
# later set TRIGGER_UNIT for a run it starts for a timer, which the launcher prints.
expect_timer_trigger() {
  local last start last_us start_us version
  last=$(gw_prop ghost-wispr-update.timer LastTriggerUSec --timestamp=us+utc)
  start=$(gw_prop ghost-wispr-update.service ExecMainStartTimestamp --timestamp=us+utc)
  last_us=$(ts_us "$last") start_us=$(ts_us "$start")
  fact "the timer's LastTriggerUSec and the run's ExecMainStartTimestamp" "${last:-none}; ${start:-none}"
  expect "the timer triggered at most 5 s before the run began" "it triggered at ${last:-no time}, the run began at ${start:-no time}" \
    test "$last_us" -gt 0 -a "$start_us" -ge "$last_us" -a $((start_us - last_us)) -le 5000000
  version=$(systemctl --version) || die 'could not read the systemd version for timer evidence'
  version=${version#systemd } version=${version%% *}
  [[ $version =~ ^[0-9]+$ ]] || die 'systemctl --version gave no systemd version number'
  if ((version >= 254)) || [[ $1 != none ]]; then
    expect_eq 'systemd started the run for the timer (TRIGGER_UNIT)' ghost-wispr-update.timer "$1"
  else
    fact 'TRIGGER_UNIT' "not set by systemd $version, before trigger metadata was added in 254"
  fi
}

# join_evidence prints and checks systemd's record of a timer scene: one update invocation in the
# provisioning run, started for the timer, seen before the explicit start, which waited on it and
# returned after it ended, and the hold within the backend check's bound.
join_evidence() {
  local lines count invocation trigger trigger_at exit_raw
  lines=$(launcher_lines "$gw_update_lines")
  count=$(grep -c . <<<"$lines" || true)
  invocation=$(sed -n '1s/^ghost-wispr launcher: invocation \([0-9a-f]*\) trigger .*$/\1/p' <<<"$lines")
  trigger=$(sed -n '1s/^ghost-wispr launcher: invocation [0-9a-f]* trigger \([^ ]*\) at .*$/\1/p' <<<"$lines")
  trigger_at=$(sed -n '1s/^.* at \([0-9a-z]*\)$/\1/p' <<<"$lines")
  exit_raw=$(gw_prop ghost-wispr-update.service ExecMainExitTimestamp --timestamp=us+utc)
  i1_exit_us=$(ts_us "$exit_raw")
  fact "the update's InvocationID, TRIGGER_UNIT and TRIGGER_TIMER_REALTIME_USEC (the launcher's line)" "$invocation ${trigger:-none} ${trigger_at:-none}"
  fact "the update's ExecMainExitTimestamp" "$exit_raw"
  fact 'the InvocationID the monitor first saw activating' "${join_i1:-none}"
  fact 'the provisioning marker when that invocation was first seen, and when the explicit start was seen' \
    "$join_marker_at_i1, $join_start_marker"
  fact "the explicit start's process in $PI_LIB_PROVISION_UNIT.service's cgroup" "${join_start_pid:-not seen}"
  fact 'times in ms after the invocation was first seen: first refused packet, explicit start seen, hold ended, start returned' \
    "$((join_first_refusal - join_i1_seen)), $((join_start_seen - join_i1_seen)), $((join_released - join_i1_seen)), $((join_start_returned - join_i1_seen))"
  fact "the hold's refused packets, and its length against the backend check's 60 s bound" \
    "$join_hold_packets packets, $((join_released - join_first_refusal)) ms"
  expect_eq 'the update ran once during provision.sh (launcher lines)' 1 "$count"
  expect_eq 'that run is the one the monitor saw the timer start (InvocationID)' "$join_i1" "$invocation"
  expect_timer_trigger "${trigger:-none}"
  expect 'the timer started the update before the explicit start existed' \
    "first seen at $join_i1_seen, the explicit start at $join_start_seen" test "$join_i1_seen" -gt 0 -a "$join_start_seen" -gt "$join_i1_seen"
  expect "the explicit start waited inside $PI_LIB_PROVISION_UNIT.service while the timer's invocation was activating" \
    'it was not seen waiting on that invocation' test "$join_waiting" = yes
  expect "the hold refused the update's backend check" 'it refused no packet' test "$join_hold_packets" -gt 0
  expect "the hold ended within the backend check's 60 s bound" "it lasted $((join_released - join_first_refusal)) ms" \
    test $((join_released - join_first_refusal)) -lt 60000
  expect 'the explicit start returned only after the joined invocation ended' \
    "it returned at $join_start_returned ms, the invocation ended at $((i1_exit_us / 1000)) ms" \
    test "$join_start_returned" -ge $((i1_exit_us / 1000)) -a "$i1_exit_us" -gt 0
}

# validate_google: the release's pi-secrets read both secrets and kept the certificate through the
# fixture, by the SDK's real sign-in, and .env holds the fixture's values (compared, never printed).
validate_google() {
  local state env deepgram dispatch match=unequal
  expect 'pi-secrets read the Deepgram key and the Dispatch token from the fixture' 'no update line names both' \
    test "$(grep -cE "^pi-secrets: GHOST_WISPR_(DEEPGRAM_API_KEY from $(pi_env_value PI_DEEPGRAM_SECRET)|DISPATCH_TOKEN from $(pi_env_value PI_DISPATCH_TOKEN_SECRET)) version 1$" <<<"$gw_update_lines" || true)" -ge 2
  expect 'pi-secrets kept the installed certificate as not newer' 'no update line says so' \
    grep -qF 'pi-secrets: certificate version 1 kept: not newer' <<<"$gw_update_lines"
  expect 'no update line says .env kept its secret lines' 'a line says so' \
    not grep -qE '\.env (keeps|kept) its secret lines' <<<"$gw_update_lines"
  state=$(jq -c . "$work/google/state.json" 2>/dev/null || printf '{}')
  fact "the Google fixture's answers so far (counts by kind)" "$state"
  expect 'the fixture issued access tokens to the SDK' 'it issued none' json_true '(.["oauth:token_issued"] // 0) > 0' "$state"
  expect 'the fixture refused no assertion or token beyond the one unauthenticated preflight request' 'an additional refusal was counted' \
    json_true '([to_entries[] | select(.key | startswith("oauth:refused_")) | .value] | add // 0) == 0
      and (.["secret_manager:unauthenticated"] // 0) == 1' "$state"
  env=$(sudo cat -- "$DEPLOY_DIR/.env" 2>/dev/null) || env=''
  deepgram=$(awk 'index($0, "GHOST_WISPR_DEEPGRAM_API_KEY=") == 1 { v = substr($0, 30) } END { print v }' <<<"$env")
  dispatch=$(awk 'index($0, "GHOST_WISPR_DISPATCH_TOKEN=") == 1 { v = substr($0, 28) } END { print v }' <<<"$env")
  if [[ -n $deepgram && $deepgram == "$(<"$work/google/deepgram")" && $dispatch == "$(<"$work/google/dispatch")" ]]; then
    match=equal
  fi
  expect_eq "the managed secret lines of .env equal the fixture's values (equal or unequal; the values are not printed)" equal "$match"
  expect 'the .env operator line is there' 'it is not' grep -qxF -- "$OPERATOR_LINE" <<<"$env"
}

expect_gw_installed() { # SET
  expect_eq 'deploy.verified names the head commit' "$head_commit" "$(verified_commit)"
  expect_eq "the installed update.sh is the $1 set's (SHA-256)" "$(sha256 "$work/$1-set/update.sh")" "$(gw_sha256 "$DEPLOY_DIR/update.sh")"
  expect_eq "the installed pi.env is the $1 set's (SHA-256)" "$(sha256 "$work/$1-set/pi.env")" "$(gw_sha256 "$DEPLOY_DIR/pi.env")"
  expect_eq "the installed timer is the $1 set's genuine file (SHA-256)" \
    "$(sha256 "$work/$1-set/ghost-wispr-update.timer")" "$(gw_sha256 "$GW_UNIT_DIR/ghost-wispr-update.timer")"
}

expect_provisioning_record() {
  local record
  record=$(record_json)
  expect_eq "the record's state" provisioning "$(jq -r '.state // empty' <<<"$record")"
  expect_eq "the record's release" "$head_commit" "$(jq -r '.release // empty' <<<"$record")"
  expect 'this provisioning run wrote the endpoint record' 'its modification time precedes this run' record_written_now
  expect 'the record holds no read result (commit, sessions_counted and write_refused null)' "the record is $record" \
    json_true '.commit == null and .sessions_counted == null and .write_refused == null' "$record"
}

# --- The scenes.

scenario_first_provisioning() {
  begin_scenario P1 "provision.sh's first run on the fixture baseline (phead): the set installs in the live window"
  gw_release phead
  provision_run phead
  expect_eq 'provision.sh exited 0' 0 "$prov_exit"
  expect 'provision.sh says the nightly update succeeded' 'no line says so' grep -qF -- "$PROV_UPDATE_OK" <<<"$prov_out"
  expect 'provision.sh kept the placed credential file and named the fields that differ' 'no line says so' \
    grep -qF 'the installed files were kept' <<<"$prov_out"
  expect 'the update installed the head commit' 'no update line says so' \
    grep -qF "ghost-wispr update: installed commit $head_commit" <<<"$gw_update_lines"
  expect 'the update left Serve to provision.sh (the provisioning mode)' 'no update line says so' \
    grep -qF -- "$PROVISIONING_LINE" <<<"$gw_update_lines"
  expect_provisioning_record
  expect 'provision.sh reached apply_serve' 'no line of apply_serve' prov_reached_apply
  expect "Serve is serve.conf's" "Serve is [$(serve_shape "$(serve_json || true)")]" serve_is_conf phead
  expect 'provision.sh completed as already joined as tag:ghost-wispr' 'no line says so' grep -qF -- "$PROV_JOINED" <<<"$prov_out"
  expect_gw_installed phead
  validate_google
  expect 'the recorder is paused, as seeded' 'its status says otherwise' \
    json_true '.paused == true and .active_session_id == ""' "$(curl -fsS --max-time 10 http://127.0.0.1:8080/api/status 2>/dev/null || true)"
  quiet_timer
}

validate_window_provisioning() {
  expect 'the joined update used the provisioning mode' 'no update line says so' grep -qF -- "$PROVISIONING_LINE" <<<"$gw_update_lines"
  expect_eq 'the joined update sent no packet to the endpoint on 8443 (no read through Serve)' 0 "$tls_packets"
  expect_provisioning_record
  # shellcheck disable=SC2016 # This is an awk program, not a shell expansion of $1 or $2.
  expect 'the update left Serve byte-equal while it ran' 'a reading before its end differs' \
    awk -v until="$i1_exit_us" -v want="$serve_before" '$1 <= until { n++; if ($2 != want) bad++ } END { exit !(n > 0 && bad == 0) }' "$serve_poll_file"
  expect 'provision.sh says the nightly update succeeded' 'no line says so' grep -qF -- "$PROV_UPDATE_OK" <<<"$prov_out"
  expect 'provision.sh reached apply_serve' 'no line of apply_serve' prov_reached_apply
  expect "Serve is serve.conf's after provision.sh" "Serve is [$(serve_shape "$(serve_json || true)")]" serve_is_conf "$1"
  expect 'provision.sh completed as already joined' 'no line says so' grep -qF -- "$PROV_JOINED" <<<"$prov_out"
  expect_eq 'provision.sh exited 0' 0 "$prov_exit"
}

validate_late_window_failure() {
  local json
  expect "the window opened after the timer's update began (no marker when it was first seen)" \
    "the marker was $join_marker_at_i1" test "$join_marker_at_i1" = absent
  expect 'the window was open at the explicit start' "the marker was $join_start_marker" test "$join_start_marker" = present
  expect "the joined update took the normal Serve step and found 8443 held by the text handler" 'no update line says so' \
    grep -qF -- "$OCCUPIED_LINE" <<<"$gw_update_lines"
  expect_eq "the record's state" occupied "$(jq -r '.state // empty' <<<"$(record_json)")"
  expect 'provision.sh says the nightly update failed' 'no line says so' grep -qF -- "$PROV_UPDATE_FAILED" <<<"$prov_out"
  expect 'provision.sh stopped before apply_serve' 'a line of apply_serve' not prov_reached_apply
  json=$(serve_json) || json='{}'
  expect_eq 'Serve is byte-equal, the text handler on 8443 with it (hash)' "$serve_before" "$(whole_hash "$json")"
  expect 'provision.sh exited non-zero' "it exited $prov_exit" test "$prov_exit" -ne 0
}

scenario_timer_join() { # SCENE SET fixed|old70
  local scene=$1 set=$2 variant=$3 json
  begin_scenario "$scene" "a real timer fires at provision.sh's first daemon-reload, and its explicit start joins that run ($set, $variant scripts)"
  remove_8443_by_hand
  run_cmd sudo tailscale serve --bg --https=8443 "text:$OCCUPYING_TEXT" >/dev/null
  json=$(serve_json) || json='{}'
  serve_before=$(whole_hash "$json")
  expect_eq "precondition: the installed update.sh is the $set set's, the one the early run must run" \
    "$(sha256 "$work/$set-set/update.sh")" "$(gw_sha256 "$DEPLOY_DIR/update.sh")"
  gw_release "$set"
  arm_timer
  miss_timer
  add_rule hold-8090 -o lo -p tcp -d 127.0.0.1 --dport 8090 -m owner --uid-owner "$gw_uid" -j REJECT --reject-with tcp-reset
  add_rule gw-8443 -p tcp -d "$ip4" --dport 8443 -m owner --uid-owner "$gw_uid" -j ACCEPT
  serve_poll_file=$work/$scene-serve.poll
  : >"$serve_poll_file"
  poll_serve "$serve_poll_file" &
  serve_poller=$!
  provision_run "$set" async
  monitor_join
  provision_wait
  kill "$serve_poller" 2>/dev/null || true
  wait "$serve_poller" 2>/dev/null || true
  tls_packets=$(rule_packets gw-8443)
  del_rule gw-8443
  join_evidence
  if [[ $variant == fixed ]]; then
    expect 'the window was open when the timer started the update' "the marker was $join_marker_at_i1" \
      test "$join_marker_at_i1" = present
    validate_window_provisioning "$set"
    join_i1_fixed=$join_i1
  else
    validate_late_window_failure
    begin_control "provision.sh and update.sh of $OLD70_COMMIT"
    validate_window_provisioning "$set"
    end_control 'the joined update used the provisioning mode' 'provision.sh reached apply_serve' 'provision.sh exited 0'
  fi
  validate_google
  quiet_timer
}

scenario_later_timer() {
  local deadline lines invocation trigger count
  begin_scenario P3 "the next timer run, with no provisioning window, checks the endpoint through Serve"
  expect 'no provisioning marker is left' 'the marker exists' test "$(marker_state)" = absent
  add_rule gw-8443 -p tcp -d "$ip4" --dport 8443 -m owner --uid-owner "$gw_uid" -j ACCEPT
  arm_timer
  miss_timer
  sleep 1
  update_started=$(date +%s)
  note 'the reload that loads the missed event:'
  note_cmd sudo -u "$SERVICE_USER" systemctl --user daemon-reload
  gw_systemctl daemon-reload
  deadline=$(($(date +%s) + 240))
  while :; do
    gw_state ghost-wispr-update.service
    if [[ -n $unit_invocation && $unit_invocation != "$gw_inv_before" && ($unit_active == inactive || $unit_active == failed) ]]; then
      break
    fi
    (($(date +%s) < deadline)) || break
    sleep 1
  done
  sudo journalctl --sync
  gw_update_lines=$(gw_update_journal "$update_started")
  update_lines=$gw_update_lines
  lines=$(launcher_lines "$gw_update_lines")
  count=$(grep -c . <<<"$lines" || true)
  invocation=$(sed -n '1s/^ghost-wispr launcher: invocation \([0-9a-f]*\) trigger .*$/\1/p' <<<"$lines")
  trigger=$(sed -n '1s/^ghost-wispr launcher: invocation [0-9a-f]* trigger \([^ ]*\) at .*$/\1/p' <<<"$lines")
  update_exit=$(gw_prop ghost-wispr-update.service ExecMainStatus)
  fact "the run's InvocationID and TRIGGER_UNIT, and the provisioning run's" "$invocation $trigger; $join_i1_fixed"
  expect_eq 'the reload started one update run (launcher lines)' 1 "$count"
  expect_timer_trigger "${trigger:-none}"
  expect "it is another invocation than the provisioning run's" "it is $invocation" \
    test -n "$invocation" -a "$invocation" != "$join_i1_fixed"
  expect 'it used no provisioning mode' 'an update line says so' not grep -qF -- "$PROVISIONING_LINE" <<<"$gw_update_lines"
  expect_eq 'the update exited 0' 0 "$update_exit"
  check_endpoint_live
  expect 'the run read the endpoint through Serve (packets to 8443)' 'none' test "$(rule_packets gw-8443)" -gt 0
  del_rule gw-8443
  validate_google
  quiet_timer
}

validate_bad_window() {
  local json
  json=$(serve_json) || json='{}'
  expect 'the owned 8443 mapping is gone' "Serve is [$(serve_shape "$json")]" not has_8443 "$json"
  expect 'the update confirmed the removal of the owned mapping' 'no update line says so' \
    grep -qF -- "$REMOVED_LINE" <<<"$gw_update_lines"
  expect 'the record is a non-live failure' "its state is $(jq -r '.state // empty' <<<"$(record_json)")" \
    test "$(jq -r '.state // empty' <<<"$(record_json)")" = backend-down
  expect_eq "the record's release" "$head_commit" "$(jq -r '.release // empty' <<<"$(record_json)")"
  expect 'this provisioning run wrote the endpoint record' 'its modification time precedes this run' record_written_now
  expect 'the update made no provisioning skip' 'an update line says it left Serve to provisioning' \
    not grep -qF -- "$PROVISIONING_LINE" <<<"$gw_update_lines"
  expect 'provision.sh says the nightly update failed' 'no line says so' grep -qF -- "$PROV_UPDATE_FAILED" <<<"$prov_out"
  expect 'provision.sh stopped before apply_serve' 'a line of apply_serve' not prov_reached_apply
  expect 'provision.sh exited non-zero' "it exited $prov_exit" test "$prov_exit" -ne 0
}

scenario_bad_window() { # SCENE SET [CONTROL]
  local scene=$1 set=$2 control=${3:-} json probes upstream_404 pid_gw
  begin_scenario "$scene" "a live provisioning window with an owned mapping and the writable fixture on 8090 ($set)${control:+ (negative control: $control)}"
  json=$(serve_json) || json='{}'
  expect "precondition: 8443 holds $RELEASE_LINE" "Serve is [$(serve_shape "$json")]" serves_release_line "$json"
  expect_eq 'precondition: serve-read-only.line names it, from a successful run' "$RELEASE_LINE" \
    "$(sudo cat -- "$DEPLOY_DIR/serve-read-only.line" 2>/dev/null || true)"
  note 'the fixture takes 8090 while the recorder is stopped, then the recorder starts again'
  note_cmd sudo -u "$SERVICE_USER" systemctl --user stop ghost-wispr.service
  gw_systemctl stop ghost-wispr.service
  launch_backend writable
  gw_systemctl start ghost-wispr.service
  require_recorder "$head_commit"
  pid_gw=$(gw_prop ghost-wispr.service MainPID)
  probes=$(backend_count writable:write_probe)
  upstream_404=$(backend_count writable:write_probe:upstream_404)
  gw_release "$set"
  quiet_timer
  provision_run "$set"
  fact "the write probes the writable fixture received in this run" "$(($(backend_count writable:write_probe) - probes))"
  upstream_404=$(($(backend_count writable:write_probe:upstream_404) - upstream_404))
  fact "the original writable API's HTTP 404 replies to PATCH in this run" "$upstream_404"
  # The skip-backend variant deliberately sends no PATCH. Its fault must fail validate_bad_window,
  # not a fixture precondition inside the negative-control validator.
  if [[ -z $control ]]; then
    expect 'the original writable API answered the harmless PATCH with HTTP 404' 'no upstream 404 reply was counted in this run' \
      test "$upstream_404" -gt 0
  fi
  expect_eq "the recorder's MainPID is the one before the run (no restart)" "$pid_gw" "$(gw_prop ghost-wispr.service MainPID)"
  begin_control "$control"
  validate_bad_window
  end_control 'the owned 8443 mapping is gone' 'the record is a non-live failure' 'provision.sh stopped before apply_serve'
  validate_google
  halt_backend
  note_cmd sudo -u "$SERVICE_USER" systemctl --user restart ghost-wispr.service
  gw_systemctl restart ghost-wispr.service
  require_recorder "$head_commit"
  quiet_timer
}

scenario_install_baseline() { # SCENE SET WHAT
  begin_scenario "$1" "provision.sh of the $2 set installs it as the next scene's baseline ($3)"
  gw_release "$2"
  quiet_timer
  provision_run "$2"
  expect_eq 'provision.sh exited 0' 0 "$prov_exit"
  expect 'the update installed the head commit' 'no update line says so' \
    grep -qF "ghost-wispr update: installed commit $head_commit" <<<"$gw_update_lines"
  expect_gw_installed "$2"
  expect_provisioning_record
  expect "Serve is serve.conf's" "Serve is [$(serve_shape "$(serve_json || true)")]" serve_is_conf "$2"
  validate_google
  quiet_timer
}

scenario_gw_live_run() { # SCENE SET
  begin_scenario "$1" "the installed update, started outside any window, publishes and verifies the endpoint, so the next scene starts from an owned mapping of a successful run"
  gw_release "$2"
  expect 'no provisioning marker is left' 'the marker exists' test "$(marker_state)" = absent
  sleep 1
  update_started=$(date +%s)
  note_cmd sudo -u "$SERVICE_USER" systemctl --user start ghost-wispr-update.service
  gw_systemctl start ghost-wispr-update.service || true
  update_exit=$(gw_prop ghost-wispr-update.service ExecMainStatus)
  sudo journalctl --sync
  gw_update_lines=$(gw_update_journal "$update_started")
  update_lines=$gw_update_lines
  expect_eq 'the update exited 0' 0 "$update_exit"
  check_endpoint_live
  expect_eq 'serve-read-only.line names the line' "$RELEASE_LINE" "$(sudo cat -- "$DEPLOY_DIR/serve-read-only.line" 2>/dev/null || true)"
  quiet_timer
}

scenario_s8() {
  begin_scenario S8 'the update-only deployment after the real provisioning scenes: the next run publishes and verifies again'
  run_update head
  require_recorder "$head_commit"
  check_head_kept
  check_endpoint_live
  state_facts "$head_manifest_sha"
  after_checks
}

provisioning_scenes() {
  setup_provisioning_baseline
  scenario_first_provisioning
  scenario_timer_join P2 phead fixed
  scenario_later_timer
  scenario_bad_window P4 phead
  scenario_install_baseline P5 pold70 "the scripts of $OLD70_COMMIT"
  scenario_timer_join P6 pold70 old70
  scenario_install_baseline P7 pbroken 'update-skips-backend.sh, deliberately broken'
  scenario_gw_live_run P8 pbroken
  scenario_bad_window P9 pbroken 'update-skips-backend.sh, a deliberately broken copy of update.sh'
  end_provisioning
  scenario_s8
}
