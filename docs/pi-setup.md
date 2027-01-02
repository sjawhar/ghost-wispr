# Office recorder Pi runbook

This runbook installs the Ghost Wispr office recorder on the Raspberry Pi 5 named
`ghost-wispr`, and says how each release reaches it. The finished card has Raspberry Pi OS Lite,
Tailscale, the deploy set of a Ghost Wispr release, and its runtime packages. It does not keep a
source checkout, Go, or Node.js.

The recorder is reachable only through Tailscale Serve at
`https://ghost-wispr.tail12ec1c.ts.net`. Its application process listens on
`127.0.0.1:8080`.

## The release and its deploy set

Each Ghost Wispr release has the binary `ghost-wispr-linux-arm64` and the Pi's deploy set,
`ghost-wispr-pi-deploy.tar.gz`, each with its `.sha256`. The tarball has one directory,
`ghost-wispr-pi-deploy/`, the release directory. It holds these files and `manifest.json`, which
names the release's commit and the SHA-256 of the binary and of each other file:

| Files | Installed by | On the Pi |
| --- | --- | --- |
| `ghost-wispr.yaml`, `pi.env`, `update.sh`, `pi-lib.sh`, `wait-for-network.sh`, `wait-for-time-sync.sh` | the nightly update, with the binary | `/opt/ghost-wispr/` |
| `ghost-wispr.service` | the nightly update | `~/.config/systemd/user/` |
| `99-ghost-wispr.rules` | the nightly update | `/etc/udev/rules.d/99-ghost-wispr.rules` |
| `logind-power-key.conf` | the nightly update | `/etc/systemd/logind.conf.d/50-ghost-wispr-power-key.conf` |
| `journald-ghost-wispr.conf` | the nightly update | `/etc/systemd/journald.conf.d/90-ghost-wispr.conf` |
| `ghost-wispr-update-launcher.sh` | `provision.sh` only | `/opt/ghost-wispr/` |
| `ghost-wispr-update.service`, `ghost-wispr-update.timer` | `provision.sh` only | `~/.config/systemd/user/` |
| `serve.conf` | `provision.sh` only | Tailscale Serve's setting, one `<port> <proxy target>` line for each HTTPS port |
| `provision.sh` | a person runs it from the release directory | not installed |

The nightly update installs the first ten files and the binary as one unit ("Update and
inspect"); `provision.sh` also installs `update.sh`, `pi-lib.sh` and `pi.env`, so that its first
update can run. The launcher, the update unit and timer, and `serve.conf` reach the Pi only when a
person runs the release's `provision.sh`, so no release can break the path that installs the next
one.
`pi.env` holds the Pi's public deployment settings: its tailnet name, its Google project, service
account and workload identity provider, the names of its Secret Manager secrets, its Tailscale
client ID and the service account's unique ID, the Dispatch and Envoy hub addresses, and the
recordings that no deploy step may change. No file of the release holds a secret, and no release
holds the local settings file ("Settings saved on the page").

Each release also has `ghost-wispr-callfault-linux-arm64`, with its `.sha256`: the Pi's callfault
build of the same commit. No update installs it; a member runs it for one live check ("Run the
callfault build").

`update.sh` and `provision.sh` put each file they install in `/opt/ghost-wispr/` and
`~/.config/systemd/user/` in place the same way, with `pi-lib.sh`'s `durable_rename`: the file is
written in full beside its target, synced to the card, renamed over the target, and then the
directory is synced. So after a power cut each such file, `.env` and `device.crt` among them, is the
old file or the whole new one, never an empty one, and so is each `.prev` copy. The sync is
coreutils `sync FILE`, which syncs that one file or directory (Raspberry Pi OS Trixie has GNU
coreutils 9.7; `sync FILE` came in 8.24). The nightly update puts the three system files in place the
same way, each step with `sudo -n` under its 30 s bound: a copy beside the file under a dot name that
udev, logind and journald do not read, synced, renamed over the file, and the directory synced.

## Prerequisites

A new Pi needs these before `provision.sh` runs. Each is in place for the office Pi.

1. agent-infra's `bootstrap` program declares the Pi's Google identity: the service account
   `ghost-wispr@theorem-agent-infra.iam.gserviceaccount.com`, the workload identity provider
   `ghost-wispr`, which trusts the certificate authority `ghost-wispr-ca`, and the Pi's three
   Secret Manager secrets in `theorem-agent-infra`, with the account's read of each
   (`bootstrap/ghostwispridentity.go`): `operator-only-ghost-wispr-deepgram-key`,
   `operator-only-ghost-wispr-dispatch-token` ("The Pi's secrets") and
   `ghost-wispr-device-certificate` ("Renew the X.509 certificate").
2. Each `operator-only-` secret has a version ("The Pi's secrets").
3. agent-infra's `root` program declares the Tailscale identity `ghost-wispr-x509`, with which the
   Pi joins the tailnet as `tag:ghost-wispr`. `pi.env` holds its client ID, `PI_TAILNET_CLIENT_ID`,
   and the service account's unique ID, `PI_SERVICE_ACCOUNT_UNIQUE_ID`, which the join uses. When
   `root` makes the identity again, the `root` job of agent-infra's `seed` workflow prints the new
   client ID as `ghostWisprTailnetClientId` in its log; a pull request puts it in `pi.env`.
4. The tailnet policy gives `tag:ghost-wispr` the Envoy hub's 4222 and 9020
   (theorem-labs/agent-infra#4761, `seed`'s `root` job). Ghost Wispr publishes its events to the
   hub's listener, `envoy_hub_url` in `ghost-wispr.yaml`, over the tailnet, with a broker token once
   the Pi's `.env` names the secrets broker ("Give the recorder its broker") and with no credential
   until then; until the policy applies, the events wait on the Pi, and the publisher's five-minute
   sweep sends them once the hub takes them (README, "Envoy events").
5. The latest Ghost Wispr release has `ghost-wispr-pi-deploy.tar.gz` and its `.sha256`.
6. For the broker token, the broker lists the Pi's account and the tailnet policy gives
   `tag:ghost-wispr` the broker's 443 ("Give the recorder its broker").

The Pi's certificate is signed after the Pi makes its key ("Provision", steps 2 to 4).

## The Pi's secrets

The Pi reads two secrets from Secret Manager: its Deepgram key,
`operator-only-ghost-wispr-deepgram-key`, and its own Dispatch token,
`operator-only-ghost-wispr-dispatch-token`. `pi.env` names them as `PI_DEEPGRAM_SECRET` and
`PI_DISPATCH_TOKEN_SECRET`. No release and no file that a person keeps holds them. No box
identity, the Google identity that an agent's machine signs in with, can read them or add a
version: the box identities' Secret Manager access holds off each name that begins
`operator-only-`. The token is a no-scope agent token, never a person's; the meeting voice reads
and writes Dispatch with it ("Turn on the meeting voice").

`update.sh` writes the two values into `/opt/ghost-wispr/.env`, mode 0600, which
`ghost-wispr.service` reads. The first four lines of `.env` are the update's, in this order:
`GHOST_WISPR_ADDR=127.0.0.1:8080`, `GOOGLE_API_USE_CLIENT_CERTIFICATE=false`,
`GHOST_WISPR_DEEPGRAM_API_KEY` and `GHOST_WISPR_DISPATCH_TOKEN`. It keeps every other line of
`.env`, such as a person's `GHOST_WISPR_JABRA_MUTE_BUTTON` or `GHOST_WISPR_MIC_DEVICE` line, and
drops the variables Ghost Wispr no longer reads (README, "Removed settings"). It reads the values
with `ghost-wispr pi-secrets`, signed in as `PI_SERVICE_ACCOUNT` with the Pi's certificate, which
prints the name and version of each secret it read, never a value. It removes one final line feed
from a value, and then refuses a value that is empty, that holds a carriage return, a line feed or a
NUL, or a backslash, that starts with a quote, or that has white space at either end: systemd would
read such a value in `.env` otherwise than it was written. When a read fails or a value is refused,
`.env` keeps its secret lines, and the run exits 10.

The update reads the secrets at two times:

- before each start of the recorder: after its two waits, `ghost-wispr.service` runs
  `update.sh secrets`. It first puts right a certificate swap that a run cut short ("Renew the X.509
  certificate") and removes old staging directories ("Update and inspect"). Then it writes the four
  lines of `.env`; it installs no release and no certificate. When that read fails, the recorder
  still starts, on the lines that `.env` has;
- in each nightly run: when a value changed, it installs the new `.env` while the recorder is free,
  restarts the recorder, and prints `ghost-wispr update: installed secrets`. It refuses while an
  override or a drop-in is set ("Update and inspect", step 5).

So a new version reaches the Pi the next night, or at the next restart of the recorder. A restart
ends a conversation that is being recorded:

```bash
ssh ghost-wispr@ghost-wispr 'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user restart ghost-wispr.service'
```

Each secret's first version was copied once from the Pi's own `.env`, so it holds the value that
the Pi ran with before. To replace a value, add a new version on your own device, in a Ghost Wispr
checkout, with your own Google login (`gcloud auth login`). Run each block in bash: zsh, the default
shell of macOS, reads `read -p` another way, and the block then adds no version. The blocks read
the names from `deploy/pi/files/pi.env` (`GHOST_WISPR_PI_ENV` names another file, as the tests do).
Each block reads the value at a prompt without showing it, gives it to `gcloud` in a mode-0600 file
that it removes, never in a command argument, and adds no version for an empty value. It prints the
version that it added, never the value. The Deepgram key:

<!-- runbook_blocks_test.sh: deepgram-key -->
```bash
(source "${GHOST_WISPR_PI_ENV:-deploy/pi/files/pi.env}" && umask 077 &&
  f=$(mktemp) && trap 'rm -f -- "$f"' EXIT &&
  IFS= read -r -s -p 'Deepgram key: ' key && echo &&
  printf '%s' "$key" >"$f" && [ -s "$f" ] &&
  gcloud secrets versions add "$PI_DEEPGRAM_SECRET" --project="$PI_GCP_PROJECT" --data-file="$f")
```

The Dispatch token. A replacement is a no-scope agent token, never a person's: make one in Dispatch,
under Settings → Agent tokens. The form ticks two boxes for a new token, Act as you and Approve and
control credentials: clear both boxes, and leave Read only clear. A token made with the boxes as the
form sets them could approve and control credentials as the person who made it.

<!-- runbook_blocks_test.sh: dispatch-token -->
```bash
(source "${GHOST_WISPR_PI_ENV:-deploy/pi/files/pi.env}" && umask 077 &&
  f=$(mktemp) && trap 'rm -f -- "$f"' EXIT &&
  IFS= read -r -s -p 'Dispatch token: ' token && echo &&
  printf '%s' "$token" >"$f" && [ -s "$f" ] &&
  gcloud secrets versions add "$PI_DISPATCH_TOKEN_SECRET" --project="$PI_GCP_PROJECT" --data-file="$f")
```

Check that the Pi runs with the secret's latest Dispatch token, on your own device, in a checkout,
with your own Google login. The block prints two hashes: the SHA-256 of the Pi's token, read on the
Pi from its `.env`, and the SHA-256 of the secret's latest version. They must be equal, and neither
may be `e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`, the hash of nothing,
which an empty or unread value gives. After you add a version, they are equal once the version has
reached the Pi (above).

<!-- runbook_blocks_test.sh: token-check -->
```bash
(source "${GHOST_WISPR_PI_ENV:-deploy/pi/files/pi.env}" &&
  ssh "ghost-wispr@$PI_HOST" "sed -n 's/^GHOST_WISPR_DISPATCH_TOKEN[=]//p' /opt/ghost-wispr/.env" |
    tr -d '\n' | shasum -a 256 &&
  gcloud secrets versions access latest --secret="$PI_DISPATCH_TOKEN_SECRET" --project="$PI_GCP_PROJECT" |
    tr -d '\n' | shasum -a 256)
```

## Give the recorder its broker

Each call the recorder makes to the Envoy hub presents a broker token once its `.env` names the
secrets broker: an event's publish, the meeting voice's session, on HTTP and on its NATS connection,
and the agent functions' registry reads (README, "Envoy events"). With no broker named, each of
those calls reaches the hub with no credential, which lets a caller act as any session there; on
NATS the hub then makes the voice session its shared credential-free user.

The recorder trades its own Google identity, the service account
`ghost-wispr@theorem-agent-infra.iam.gserviceaccount.com` of its credential file, at the broker's
token endpoint, under its Envoy session id, the session the voice registers. Two changes in
agent-infra come first, in this order:

1. The broker lists the account. `shared/boxaccounts` holds a `Fleet` entry for it with
   `BrokerPrincipal: true` and `Service: "ghost-wispr"`, with no `Project` or `InstanceName` pin,
   since a token minted through the workload identity pool carries no Compute Engine claims, and
   with no `DispatchPerson` or `DispatchProject`, so its token names its service and no person. The
   broker renders the entry into `BROKER_VM_SERVICES`. Until then the broker refuses every trade.
2. The tailnet policy (`root/tailnetpolicy.go`) gives `tag:ghost-wispr` the broker's 443, as it
   gives it the hub's 9020.

Then the Pi names the broker itself; no step on the Pi is needed. Whenever `.env` is written, by the
nightly update or by `update.sh secrets` at each start of the recorder (its `ExecStartPre`), and
`.env` has no `GHOST_WISPR_ENVOY_BROKER_URL` entry as systemd reads it, the line
`GHOST_WISPR_ENVOY_BROKER_URL=https://<PI_ENVOY_BROKER_SERVICE>.<PI_HOST past its first label>` goes
in, from the installed `pi.env`, before the operator's lines: the broker's Tailscale Service,
`secrets`, at the name the Pi's tailnet gives it. That is the broker's own public `https` URL, the
one the hub's listener checks tokens with, and the broker checks each proof against it. The line's
address is put together on the Pi, so no file of this repository holds it.

No restart comes of it but those the update makes already: the recorder restarts on a new `.env`
only while it is free, no session recorded and no call held, read from `/api/status` when the run
starts, just before the swap and again just before the restart. A busy recorder keeps the `.env` it
has, and the timer's next run tries again (the timer runs every 15 minutes from 03:30 to 06:00, Pi
time). The first rollout needs no run of its own: the update of the release before installs the
release that brings this rule and restarts the recorder, while it is free, and that start's
`update.sh secrets`, of the new release, names the broker before the recorder reads `.env`. When
that step cannot read the secrets, a later run of the timer names it, once the recorder is free.

To check it, on the Pi as `ghost-wispr`:

1. `/opt/ghost-wispr/.env` holds the `GHOST_WISPR_ENVOY_BROKER_URL` line. The journal of the step
   that wrote it says `ghost-wispr update: .env names the secrets broker https://...`: the
   recorder's own (`journalctl --user -u ghost-wispr.service`) for a start's `update.sh secrets`,
   or the update's
   (`sudo -n journalctl _SYSTEMD_USER_UNIT=ghost-wispr-update.service --since yesterday -o cat`)
   for a nightly run.
2. The journal of the recorder's process then holds `envoy: traded the unit's Google identity for
   a broker token`, with the session id and the token's expiry, and `envoy: session is open`, which
   says the hub took the voice session's registration under that token; they can come in either
   order, and both say the broker and the hub took the token. A trade that fails is logged as
   `envoy: the broker token trade failed`, with the broker's error and its reason, and no call goes
   to the hub without the token: an event stays pending for the next sweep, and the voice session
   tries its open again, with a longer wait each time. A `GHOST_WISPR_ENVOY_BROKER_URL` that is not
   an `https` URL gives a start warning, and no call goes to the hub until it is fixed.

It is the one Envoy setting a line of `.env` gives. An operator's own entry stays the one entry:
the Pi adds none beside it, keeps it as it keeps every line it does not own, and neither the
update, `provision.sh` nor the models step refuses it, as they refuse `GHOST_WISPR_ENVOY_ENABLED`,
`GHOST_WISPR_ENVOY_HUB_URL` and `GHOST_WISPR_VOICE_ENVOY_URL` ("Turn on the meeting voice",
step 1). To stop presenting the token, set the entry empty, `GHOST_WISPR_ENVOY_BROKER_URL=`, and
restart `ghost-wispr.service` outside a meeting: a removed line comes back at the next write of
`.env`.

## Flash the card

Flash Raspberry Pi OS Lite (64-bit, Trixie) to the card. The image used for this recorder was
`2026-10-06-raspios-trixie-arm64-lite.img.xz`, SHA-256
`483db18a48da399b5b7022ffae9a07bc6d99daab30e593aedac09b69ff422843`.

Before the first boot, place the cloud-init files on the boot partition as
`/boot/firmware/user-data`, `/boot/firmware/meta-data`, and
`/boot/firmware/network-config`. These are the first-boot files on the recorder's card. Give
cloud-init the hostname `ghost-wispr`, a passwordless `ghost-wispr` user with passwordless
sudo, the approved operator SSH public keys, and the `Theorem` WPA2 network. Keep the Wi-Fi
password and private key material out of version control.

```yaml
# meta-data
instance-id: ghost-wispr
local-hostname: ghost-wispr
```

```yaml
# network-config
version: 2
wifis:
  wlan0:
    dhcp4: true
    access-points:
      Theorem:
        password: "<Theorem WPA2 password>"
```

The `user-data` file must create `ghost-wispr`, add it to `sudo`, set `lock_passwd: true`,
and contain the operator's public SSH keys. Boot the Pi, confirm it joins `Theorem`, and
connect as `ghost-wispr` over SSH.

Install Tailscale through its normal package route if it is not already installed. The
recorder's tested baseline has Tailscale 1.104.6. When this card replaces the card of a Pi that is
on the tailnet, first read that Pi's tagged device's IPv4 address on the Machines page of
Tailscale's admin console, and keep it for "Provision", step 8. Then remove that device there:
`deploy/pi/claim-tailnet-name.sh` refuses while a second tagged device has the hostname
`ghost-wispr`. Join the tailnet temporarily as the operator's own device with Tailscale SSH off
(`sudo tailscale up`) so the Pi remains reachable at `ghost-wispr.tail12ec1c.ts.net` off the
office network. Provisioning replaces this temporary join with `tag:ghost-wispr`.

## Provision

A person provisions the Pi in these steps. Each step runs on the Pi as `ghost-wispr`, over SSH,
unless it says where it runs. Provision outside meetings: step 5 starts the nightly update, which
restarts the recorder, and a restart ends a conversation that is being recorded.

1. On the Pi, download the latest release's deploy set and its binary, and check them:

   <!-- runbook_blocks_test.sh: download-latest -->
   ```bash
   d=$(mktemp -d) && cd "$d" &&
   u=https://github.com/sjawhar/ghost-wispr/releases/latest/download &&
   curl -fsSLO "$u/ghost-wispr-pi-deploy.tar.gz" &&
   curl -fsSLO "$u/ghost-wispr-pi-deploy.tar.gz.sha256" &&
   curl -fsSLO "$u/ghost-wispr-linux-arm64" &&
   curl -fsSLO "$u/ghost-wispr-linux-arm64.sha256" &&
   sha256sum -c ghost-wispr-pi-deploy.tar.gz.sha256 ghost-wispr-linux-arm64.sha256 &&
   chmod 0700 ghost-wispr-linux-arm64 &&
   tar -xzf ghost-wispr-pi-deploy.tar.gz &&
   cd ghost-wispr-pi-deploy
   ```

   `sha256sum` must print `ghost-wispr-pi-deploy.tar.gz: OK` and `ghost-wispr-linux-arm64: OK`. The
   shell is then in the release directory, where each later step on the Pi runs. The binary stays
   beside it, in the directory it was downloaded to, as the nightly update keeps a release's binary
   beside its deploy set: the release directory holds what the tarball holds and nothing else.
   `provision.sh --key` and `--certificate` run the binary's `pi-secrets check-key`, which reads the
   key with the reader `pi-secrets` uses, once its SHA-256 is the `binary_sha256` of the release's
   `manifest.json`; they refuse a missing binary, or another release's, and name this step. The
   directory is in `/tmp`, which a reboot empties: in a new SSH session, or after a reboot, run this
   block again.
2. On the Pi, make its key:

   <!-- runbook_blocks_test.sh: provision-key -->
   ```bash
   ./provision.sh --key
   ```

   It makes `~/.config/ghost-wispr-identity/key.pem`, mode 0600, and prints the key's certificate
   request, with the subject `CN=ghost-wispr`. The key never leaves the Pi. It writes the key under a
   temporary name beside `key.pem`, syncs it to the card, renames it, and syncs the directory, and
   the directory's parent when it made the directory, before it prints the request: a power cut
   leaves no `key.pem` or the whole key, never an empty one. A temporary that a run cut short left
   goes at the next `--key`. When the sync of the directory fails after the rename, it says that the
   key is in place and to run `--key` again. Run it again: while no certificate is installed
   (`/opt/ghost-wispr/device.crt`, step 4), `--key` keeps the key it finds, syncs it and its
   directory, and prints the request for that same key; it never makes a second key. The key was
   synced before its rename, so it is whole. Once `device.crt` is installed, `--key` refuses while
   the key exists, since a new key needs a new request in the infrastructure's bootstrap. It keeps
   only a key the Pi can use, and changes nothing otherwise:
   - `key.pem` of mode 0600 in a directory of mode 0700. A key that other users could read may have
     been copied: remove it, and run `--key` again for a new key. For the directory, run `chmod 700`
     on it, and `--key` again;
   - a key the release binary's `ghost-wispr pi-secrets check-key` keeps: the one unencrypted
     `PRIVATE KEY`, `EC PRIVATE KEY` or `RSA PRIVATE KEY` block that `pi-secrets` reads, in any layout
     its reader takes (text or `EC PARAMETERS` before it, spaces and tabs in its base64, CRLF line
     ends, white space after it), of a kind the Pi signs in with: ECDSA on P-256 or P-384, or RSA of
     2048 bits or more. The Pi signs in at Google's token service, `sts.mtls.googleapis.com`, with
     the key as its TLS client certificate's, and the service negotiates TLS 1.3: TLS 1.3 has no
     signature scheme for P-224, and the service offers none for P-521 or Ed25519. `check-key` names
     which. The Pi signs with RSA from 1024 bits, but `--key` never makes RSA, and a weak key has no
     place as the Pi's identity. Not secp256k1, a brainpool curve, Ed448, X25519 or RSA-PSS either;
   - a key from which `openssl` makes a certificate request whose signature verifies. A key in a
     layout `openssl`'s own PEM reader does not take, such as one with a header line, is refused
     here.

   Any other `key.pem` is refused with `does not read as a private key that ghost-wispr can use`,
   and why: remove it, and run `--key` again. `--key` makes a new key without the binary; it runs
   the binary only to check a key it finds.
3. Open a pull request in agent-infra that adds the request to `ghostWisprCSRs` in
   `bootstrap/ghostwispridentity.go`, as the value of its `ghost-wispr` entry: only that entry's
   certificate goes to `ghost-wispr-device-certificate`. When the pull request merges, the
   `bootstrap` apply signs the request with the certificate authority `ghost-wispr-ca` and adds the
   certificate as the latest version of that secret.
4. On your own device, in a checkout, with your own Google login, read the certificate and copy it
   to the Pi as `~/device.crt`. The certificate is not a secret.

   ```bash
   (source "${GHOST_WISPR_PI_ENV:-deploy/pi/files/pi.env}" && f=$(mktemp) && trap 'rm -f -- "$f"' EXIT &&
     gcloud secrets versions access latest --secret="$PI_CERTIFICATE_SECRET" --project="$PI_GCP_PROJECT" >"$f" &&
     openssl x509 -in "$f" -noout -subject -nameopt RFC2253 -enddate &&
     scp "$f" "ghost-wispr@$PI_HOST:device.crt")
   ```

   `openssl` must print `subject=CN=ghost-wispr` and an end date one year after the apply. Then,
   on the Pi, in the release directory, install it:

   <!-- runbook_blocks_test.sh: provision-certificate -->
   ```bash
   ./provision.sh --certificate ~/device.crt
   ```

   It installs `/opt/ghost-wispr/device.crt` only when the certificate's public key is the public
   key of `key.pem`, as the release binary's `pi-secrets check-key --public-key` reads it, and only
   for a key that check keeps. It refuses while `device.crt` exists: the nightly update installs each
   renewed certificate ("Renew the X.509 certificate").
5. On the Pi, in the release directory, provision:

   <!-- runbook_blocks_test.sh: provision -->
   ```bash
   ./provision.sh
   ```

   `provision.sh` runs as `ghost-wispr`, with passwordless sudo, and refuses data on standard
   input. Each run, of each mode, is the transient system unit `ghost-wispr-provision`, which
   `provision.sh` starts as root for `ghost-wispr` and waits for: its lines reach you as it runs,
   and its exit status is the run's. The unit gets `PATH` and the provisioning settings alone, never
   a credential that your shell exports, as any local user can read a unit's settings. One run at
   a time: while that unit or the join a run starts, `ghost-wispr-provision-join`, is active, a
   second run fails at once, names the unit, when it became active and its main PID, and changes
   nothing. The run checks the join again in its own unit, before it changes a file, as a join can
   become active in between; and a run whose start loses to another's gives the same refusal. That
   check is a snapshot: a `ghost-wispr-provision-join` that someone starts by hand with systemd,
   outside `provision.sh`, after it runs beside the run, so start the join only through
   `provision.sh`. A unit of either name that systemd keeps failed would take the name, so a run
   first prints why it failed, its `ActiveState`, `Result` and `ExecMainStatus`, and the command
   that shows its journal, `sudo journalctl -u <unit>.service -n 20`, but not the journal's lines:
   the join's hold the lines of `tailscale up`, its login URL among them. Then it resets the unit
   with `systemctl reset-failed`, which leaves its journal, and says so. A run copies no unit's
   lines into its own output: they can hold a login URL of Tailscale, such as the one
   `tailscale serve` prints when the device is logged out. It says how a unit ended and names the
   command that reads its lines. Of what tailscale answers it prints only the device's tailnet
   name and, of Serve's setting, the ports, paths and kinds of handler, never a handler's text,
   redirect, proxy target or file path: `sudo tailscale serve status` shows the whole setting. To
   end a run, and its join, run
   `sudo systemctl stop ghost-wispr-provision ghost-wispr-provision-join`, which ends every
   process in the run's unit, its control group, and makes the run fail (exit 143); a root process
   that moves itself to another unit leaves that boundary. An SSH session that ends does not
   end a run: over Tailscale SSH the session's processes and the unit stay until the run ends. It
   refuses a directory whose files do not match its `manifest.json`, such as a checkout's
   `deploy/pi/`. Before it changes anything, it refuses while the environment of `ghost-wispr`'s
   user manager sets `GHOST_WISPR_CONFIG` or an Envoy variable, which the recorder would inherit
   ("Turn on the meeting voice", step 1). Then it:

   - installs `libportaudio2`, `ffmpeg`, `lame`, `jq` and `curl`;
   - writes `/opt/ghost-wispr/google-credentials.json` and `/opt/ghost-wispr/certificate_config.json`
     from `pi.env`, where they are missing. Where they exist, it changes neither, and prints
     `credentials: same as pi.env renders` or the names of the fields that differ. Where
     `/opt/ghost-wispr/tailscale-client-id` exists, it prints whether that ID equals
     `PI_TAILNET_CLIENT_ID`;
   - adds `ghost-wispr` to the groups `plugdev`, `input` and `audio`, and installs the launcher,
     `ghost-wispr-update.service` and `ghost-wispr-update.timer`, and the release's `update.sh`,
     `pi-lib.sh` and `pi.env`. It turns on lingering for `ghost-wispr` and enables the timer;
   - starts the nightly update once, with `systemctl --user start ghost-wispr-update.service`. That
     run installs the release's whole deploy set and reads the Pi's secrets ("Update and inspect").
     `provision.sh` says whether the run succeeded, with its exit, and names the command that
     reads that run's lines,
     `sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr-update.service --since=@<start>`, and stops
     when the run failed;
   - enables `ghost-wispr.service`;
   - makes Tailscale Serve exactly the release's `serve.conf` for the device's tailnet name now, as
     `tailscale status --self --json` gives it. A Serve that is that already stays as it is. Any
     other it gives to `serve-apply`, which runs as root in a systemd unit of its own, apart from
     `provision.sh`, which waits for it, then says whether it succeeded, with its exit, and names
     the command that reads its lines, `sudo journalctl -u ghost-wispr-serve-<run id>.service`. The
     unit and its `serve-apply` are the run's own, named by its run id, and `serve-apply` removes
     itself when it ends, so no run removes another run's. `serve-apply` reads the recorder's
     `/api/status` immediately before the reset. While the recorder records a conversation (a
     non-empty `active_session_id`) or holds a call whose `state` is not `none`, it resets nothing,
     and `provision.sh` stops and says that nothing in Serve was changed, and the unit's journal
     says why: run it again after the meeting. With no status that it can
     read, it goes on only when `ghost-wispr`'s user manager confirms `inactive` for
     `ghost-wispr.service` within 30 s; a manager that does not answer, a read that fails, or any
     other state refuses the same way. The read is a snapshot: a session that starts after that
     read, in the fraction of a second before the reset, is not seen, so provision outside
     meetings. Otherwise
     it clears Serve with `tailscale serve reset`, Tailscale's documented way to clear Serve
     ([tailscale serve](https://tailscale.com/kb/1242/tailscale-serve), "Reset Tailscale Serve"),
     and then it applies each line of `serve.conf` with `tailscale serve --bg --https`. Each
     tailscale call ends after 30 s, so a call that hangs fails, and when a call fails, it applies
     `serve.conf` again, up to 4 tries 2 s apart. The unit's `RuntimeMaxSec` ends it when it runs
     longer than those steps can. The reset also clears the entry of a name the device had before
     a rename, which tailscaled keeps beside the entry of its name now and which no
     `tailscale serve --https=<port> off` reaches, and a port, a mount, a TCP forward or Funnel that
     `serve.conf` does not hold. From the reset until the last line is applied, the page and
     `/call` are not served. A kill of `provision.sh` or a lost SSH session does not stop the unit,
     so the apply still ends. When the unit fails or does not end in time, `provision.sh` prints
     `Serve is now [<port> "<path>" <kind>;...]`, or `[none]` when the page is not served, and the
     command to run.
     When every try failed, or the Pi lost power during the apply, Serve stays empty, and only
     another run of `./provision.sh` puts it back: the nightly update never changes Serve, and
     check 7 of `check-deploy.sh` fails with `have none` and names that command. Then
     `provision.sh` reads Serve again, and stops before the join when Serve is not `serve.conf`'s;
   - starts the tagged tailnet join as a detached unit, with `PI_TAILNET_CLIENT_ID` and
     `PI_SERVICE_ACCOUNT_UNIQUE_ID`, or stops after "already joined" on a Pi that is joined as
     `tag:ghost-wispr` already.

   It ends with `already joined as tag:ghost-wispr`, or with the lines that name the detached join
   unit it started and the command that shows its lines, a login URL of `tailscale up` among them:
   `sudo journalctl -u ghost-wispr-provision-join`. Its read of whether the Pi is joined ends after
   30 s too. The SSH session can end while Tailscale re-authenticates (exit 255). The join is the
   unit `ghost-wispr-provision-join`, apart from the run's, so the run's end does not stop it, and
   a later run refuses while it is active; its `RuntimeMaxSec` of 15 minutes keeps a join that
   hangs from refusing every later run for good. The join's token, route check and `serve-apply`
   are in the run's directory under `/run/ghost-wispr-join`, a tmpfs that a boot clears. The join
   removes the token as soon as `tailscale up` ends, and the unit's `ExecStopPost` removes the
   run's directory whatever stopped the join: its end, a failure, a kill or its `RuntimeMaxSec`.
   When the join unit does not start, `provision.sh` removes the directory itself and fails. The
   join unit's command line runs the run's `serve-apply` with each line of `serve.conf` as its
   arguments, so the join reads no file of the release directory. The join runs the same apply
   after the re-authentication, with the same status read: while the recorder is busy, it resets
   nothing in Serve, and the join unit ends failed with exit 75. The join runs `tailscale up`
   with `--accept-routes=false`, so the Pi joins with the tailnet's subnet routes off. Then it runs
   the route check of "Accept the tailnet's subnet routes", and accepts the routes
   (`tailscale set --accept-routes`) only when no peer's `PrimaryRoutes` overlaps a network of the
   Pi.
6. On your own device, in a Ghost Wispr checkout, give the tagged device its name. The tagged join
   makes a new Tailscale device. The temporary device you joined as your own still holds the name
   `ghost-wispr`, so Tailscale names the tagged one `ghost-wispr-1`, and
   `ghost-wispr.tail12ec1c.ts.net` does not reach the recorder. A new run of `provision.sh` does
   not change that. Give the tagged device its name with `deploy/pi/claim-tailnet-name.sh`, which
   needs `curl` and `jq`, and a Tailscale API access token. A tailnet admin makes the token on the
   [Keys](https://console.tailscale.com/admin/settings/keys) page of Tailscale's admin console,
   with an expiry of 1 day. Run the block in bash, as the blocks of "The Pi's secrets": zsh reads
   `read -p` another way. The block reads the token without showing it and gives it to that one
   command alone, in its environment:

   <!-- runbook_blocks_test.sh: claim-name -->
   ```bash
   (IFS= read -r -s -p 'Tailscale API access token: ' key && echo &&
     TAILSCALE_API_KEY=$key deploy/pi/claim-tailnet-name.sh)
   ```

   It removes the temporary device only when that device is the one device other than the tagged
   one that holds the name, has an id that is a string of digits, has the hostname `ghost-wispr`,
   has a user owner and no tag, and is offline. Then it renames the tagged device and reads the
   name back. It refuses any other holder, or more than one, before it changes anything. When the
   tagged device has the name already, it does nothing. The token reaches `curl` on stdin, never as
   an argument, and goes only to `https://api.tailscale.com`. Revoke the token on the Keys page
   afterwards.
7. From a tailnet member device, check the join and the name:

   ```bash
   ssh ghost-wispr@ghost-wispr 'tailscale status --self --json'
   ssh ghost-wispr@ghost-wispr 'sudo journalctl -u ghost-wispr-provision-join'
   ssh ghost-wispr@ghost-wispr 'tailscale debug prefs' | jq .RouteAll
   curl -fsS https://ghost-wispr.tail12ec1c.ts.net/api/version
   ```

   The status must show exactly `Tags: ["tag:ghost-wispr"]` and
   `DNSName: "ghost-wispr.tail12ec1c.ts.net."`, and `curl` must print the release's commit over a
   valid certificate. If the certificate check fails, run `./provision.sh` again ("Update and
   inspect", "Apply a provisioning change"), which applies `serve.conf` and stops after "already
   joined", and run `curl` again.

   `jq` prints `RouteAll`, the Pi's Tailscale setting that `--accept-routes` controls. It must read
   `true` after the join's route check accepted the routes, and `false` after the check refused
   them. After a refusal, the journal says why. "Accept the tailnet's subnet routes" says how to fix
   it.
8. When this card replaces the card of a Pi that was on the tailnet, give the tagged device that
   Pi's IPv4 address, which you read before the temporary join ("Flash the card"), so a client that
   reaches the Pi by its address still reaches it. A tailnet admin sets it on the Machines page of
   Tailscale's admin console, in the device's IPv4 edit dialog
   ([IP pool](https://tailscale.com/docs/reference/ip-pool)). Then reboot the Pi once, and wait until
   `curl` of step 7 answers again:

   ```bash
   ssh ghost-wispr@ghost-wispr 'sudo systemctl reboot'
   ```

   The reboot is needed because tailscaled keeps a Serve listener after the re-authentication. It
   keeps the listener it opened on the temporary device's tailnet address, `<old 100.x
   address>%tailscale0:443`, although that address is no longer on the interface. The listener
   check of slice 1's A5 fails on it, because it is a listener outside loopback and Tailscale.

`device.crt`, `google-credentials.json` and `certificate_config.json` are not secrets. The private
key stays at `/home/ghost-wispr/.config/ghost-wispr-identity/key.pem`. `google-credentials.json` is
an `external_account` credential for the workload identity provider `PI_WORKLOAD_PROVIDER`: it
exchanges the certificate at `https://sts.mtls.googleapis.com/v1/token` and impersonates
`PI_SERVICE_ACCOUNT`. `certificate_config.json` names `/opt/ghost-wispr/device.crt` and the key. Do
not set `GOOGLE_API_CERTIFICATE_CONFIG`: the certificate is for the Security Token Service exchange,
not Google API mTLS. Ghost Wispr reads this credential through
`google_credentials_file: /opt/ghost-wispr/google-credentials.json` in its YAML. The tailnet join
passes the same path with `ghost-wispr google-id-token --credentials`; it does not set
`GOOGLE_APPLICATION_CREDENTIALS`.

The Ghost Wispr user service starts only once the Pi's clock is synchronized. The Pi has no
battery-backed clock, so at boot its clock is behind until a time server sets it, and a session
started before then is named and stamped with the wrong time. A user service cannot be ordered
after the system's `time-sync.target`, so the service's start runs
`/opt/ghost-wispr/wait-for-time-sync.sh` after the network wait: it waits for the mark
`systemd-timesyncd` leaves once it synchronizes the clock, and after 120 s starts the service
anyway, so a Pi that reaches no time server still records, its times possibly wrong. It waits
those 120 s once per boot: once it gives up it leaves a mark in `/run/user/<uid>`, so a restart of
the service in the same boot starts at once. While it waits nothing records and the light is off.
A Pi with no network at all does not start: the network wait before it fails and systemd tries
again. The nightly update installs `ghost-wispr.service` and both waits with each release.

## Renew the X.509 certificate

The Pi's certificate, `/opt/ghost-wispr/device.crt`, lasts one year. A `bootstrap` apply in its last
60 days signs the Pi's request again and adds the new certificate as the latest version of
`ghost-wispr-device-certificate`; the Pi's key does not change. agent-infra's workflow
`.github/workflows/ghost-wispr-certificate.yaml` asks for that apply each Monday at 10:00 UTC. Then
it reads the newest version whose public key is the Pi's, and fails when that version has fewer
than 45 days left. A failed run posts one alert to `#fleet-alerts` that names the step that failed,
the days left and the end date.

The Pi installs a renewed certificate itself. Each nightly update runs `pi-secrets`, which reads
the latest version of the secret and up to nine versions under it, newest first, and skips a
version that is disabled, destroyed or absent. It takes the newest version that is one PEM
certificate, has the public key of the Pi's `key.pem`, ends later than the installed `device.crt`,
and signs in to Google. `update.sh` installs that version while the recorder is free, with its
version number in `/opt/ghost-wispr/device.crt.version`. It keeps `device.crt.prev`, and
`device.crt.version.prev` when the Pi has a version file, restarts the recorder, and prints
`ghost-wispr update: installed certificate version <n>, not after <date>`. When the recorder does
not answer after the restart, it puts `device.crt.prev` back and exits 10. It puts
`device.crt.version.prev` back with it, or, on a Pi that had no version file before, as before its
first renewal (`provision.sh --certificate` writes none), it removes the new `device.crt.version`.
A rollback of a later release install leaves this certificate in place ("Update and inspect",
step 6).

The certificate and its version file change as one. A run cut short between the two would leave a
certificate with another certificate's version. `pi-secrets` stages no certificate that does not end
later than the installed `device.crt`, so it would never stage the installed certificate again, and
no later run would put the pair right. So `update.sh` first writes the journal
`/opt/ghost-wispr/device.crt.version.new`, which holds the version the pair gets (or `none`, for no
version file) and the SHA-256 of the new certificate. Then it renames the certificate over
`device.crt`, then writes or removes `device.crt.version`, and then removes the journal. Each step
is on the card before the next starts: the journal, the certificate and the version file are each
synced before their rename, and the directory after each rename and removal ("The release and its
deploy set"). So a power cut at any step leaves what a run cut short there leaves, never an empty
journal or certificate, and no step's change is lost after a later one. A rollback puts the pair
back the same way, from `device.crt.prev` and the number in `device.crt.version.prev`. At its
start, each run, `update.sh secrets` too, reads a journal that a
run cut short left. When the installed `device.crt` has the journal's SHA-256, the run finishes the
pair, and prints
`ghost-wispr update: finished the certificate swap that a run cut short: device.crt.version is <version>`.
Otherwise the certificate never went in: the run removes the journal, a journal it cannot read too,
and prints
`ghost-wispr update: removed /opt/ghost-wispr/device.crt.version.new, of a run cut short before its certificate went in; device.crt and device.crt.version stay as they are`.

`update.sh` gives `pi-secrets` the installed version from `device.crt.version`, as
`--installed-certificate-version`. When `latest` cannot be read because it is disabled, destroyed
or absent, `pi-secrets` reads the versions above the installed one by number instead, oldest first
and at most ten: it skips a disabled or destroyed version, stops at the first version that does not
exist, and takes the newest version read that passes. So a renewal under a disabled `latest` still
reaches the Pi. Until the update installs its first certificate, the Pi has no
`device.crt.version`, and a `latest` that cannot be read keeps the installed certificate.

When no version passes, `pi-secrets` keeps the installed certificate, and a line that starts
`pi-secrets: certificate` says why. For one, the walk up that found no version prints
`pi-secrets: certificate kept: latest certificate cannot be read: <code>; no readable version above <n>`.
A certificate that is kept changes no exit code.

Ghost Wispr warns on its status page and in `/api/status` when the certificate has fewer than 30
days left, or when it cannot read the certificate. Then start the workflow by hand, and read the
`bootstrap` run that it started, whose id its log prints:

```bash
gh workflow run ghost-wispr-certificate.yaml -R theorem-labs/agent-infra --ref main
```

The next nightly update installs the new version. Read its line on the Pi:

```bash
ssh ghost-wispr@ghost-wispr 'sudo -n journalctl _SYSTEMD_USER_UNIT=ghost-wispr-update.service --since yesterday -o cat' | grep 'certificate'
```

Do not make a new Pi key or new Google credential files for a renewal.

## Accept the tailnet's subnet routes

A Linux device uses a subnet route only when Tailscale runs with `--accept-routes`
([Subnet routers](https://tailscale.com/docs/features/subnet-routers)). Legion pods reach the
recorder at their own addresses, through subnet routers. The Pi needs those subnet routes to send
its replies to the pods. But an accepted route takes the Pi's own traffic for that route's network.
So the Pi accepts the routes only when the route check finds no overlap.

The route check compares two lists:

- the Pi's IPv4 networks, from `ip -4 -o addr`, except the network of `tailscale0`
- the routes in each peer's `PrimaryRoutes`, from `tailscale status --json`

It does not compare IPv6 routes. A route overlaps a network when one of the two holds the other.
The check refuses when it cannot read one of its inputs. When it refuses, it prints one line for
each overlap, or one line that names the step that failed. Then it prints one more line, which
starts with `ghost-wispr routes: not accepting the tailnet's subnet routes:`.

The detached join of "Provision" uses the check:

1. It runs `tailscale up` with `--accept-routes=false`. This sets `RouteAll`, the Tailscale
   setting that `--accept-routes` controls, to false.
2. It runs the check.
3. It runs `tailscale set --accept-routes` only when the check passed. This sets `RouteAll` to
   true.

When the check refuses, the join unit ends failed. The Pi stays in the tailnet, with `RouteAll`
false. The check's lines are in the unit's journal. Read them on the Pi with
`sudo journalctl -u ghost-wispr-provision-join`. To fix an overlap, remove the route or change
the office network's range. Then run the block below.

A new run of `provision.sh` on a Pi already joined as `tag:ghost-wispr` exits before the join. So
it does not run the check, and it does not change `RouteAll`.

Run the block below in these cases:

- on a Pi that joined the tailnet before the join had the route check
- after you fix a refusal
- when someone adds a subnet route to the tailnet
- when the Pi's network changes

Run it on the Pi as `ghost-wispr`, in the release directory ("Provision", step 1):

<!-- runbook_blocks_test.sh: accept-routes -->
```bash
check=$(bash -c 'source ./provision.sh && route_overlap_check_script') &&
[ -n "$check" ] &&
verdict=$(printf '%s\n' "$check" | sh -s) &&
printf '%s\n' "$verdict" &&
case $verdict in "ghost-wispr routes: no route of a peer overlaps"*) ;; *) false ;; esac &&
sudo tailscale set --accept-routes &&
tailscale debug prefs | jq -e .RouteAll
```

The block runs the route check of the release's `provision.sh`. On success, it prints the check's
acceptance line, and then `true`. The acceptance line starts with
`ghost-wispr routes: no route of a peer overlaps a network of the Pi:`, and it names the networks
and the routes that the check compared. `true` is the value of `RouteAll` after `tailscale set`.

The block stops before `tailscale set` in each of these cases:

- the release's `provision.sh` has no `route_overlap_check_script`
- `route_overlap_check_script` prints nothing
- the check refuses
- the check prints no acceptance line, as when the program reaches `sh` incomplete

It exits non-zero when `tailscale set` fails, or when `RouteAll` then reads `false`.

To read `RouteAll` on the Pi:

```bash
tailscale debug prefs | jq .RouteAll
```

If the check finds an overlap while `RouteAll` reads `true`, disable the routes on the Pi:

```bash
sudo tailscale set --accept-routes=false
```

Then fix the overlap, as above. Run the block again after the fix.

## The API's authorization

Each request to the Pi's page and API passes one authorization before any route runs. Its table is
`auth` in `deploy/pi/files/ghost-wispr.yaml`; a pull request changes it, and the nightly update
installs it with its release. The settings page cannot change it (`PATCH /api/config` refuses the
field). Each request has one principal, the first of these that applies:

1. **The Pi itself**: a request to `127.0.0.1:8080` with no `X-Forwarded-For` header, such as
   `update.sh`'s reads of `/api/status`. Serve sets that header on each request it passes on.
2. **An account**: a request with `Authorization: Bearer <Google ID token>`. The token must be signed
   by Google with RS256, have the audience `https://ghost-wispr.tail12ec1c.ts.net` (`public_url`) and
   Google's issuer, be unexpired, and carry a verified `email`; the account's row must name that
   `email` exactly. A token that fails one of these makes the request `invalid`: it never falls back
   to another principal. With no `public_url`, every token is `invalid`.
3. **A member**: a request from a tailnet address that Serve passed with `Tailscale-User-Login`,
   which Serve sets only for a person's own device, whose part after the last `@` equals one of
   `member_domains` exactly (`theorem.dev`).
4. **Nobody**: anything else, such as a tagged device or a pod that sends no token. A request whose
   `X-Forwarded-For` holds more than one address, or one that is not an address, is nobody's.

A refusal is 401 for nobody, an `invalid` token or an account the table does not name, and 403 for a
principal whose row does not hold the route. The authorization fails closed: with no table it
refuses `/call` and every request from outside the tailnet's addresses but the Pi's own, and serves
the rest as before; with a table but no `public_url` it refuses the same, and the table judges the
rest.

A row's `routes` is `api`, every route but `/call`, or `call`, `/call` alone. The Pi, the members and
each developer box identity have `api`. The call pool's and the test pool's accounts have `call`, and
the call pool's row has `call_preference`: its bridge takes `/call` from the test pool's. The flag
belongs on an account's `call` row: on another row the Pi drops it, with a warning, and with the
flag on the rows of two accounts it leaves the whole table out, with a warning, and so refuses
`/call` and every request from outside the tailnet.

The release ships with `enforce: false`, the observe period. `/call`, each request from the call
pools' subnet `10.126.0.64/26`, and the two pool accounts on every route but `/call` are enforced from
the start: the pool accounts open `/call` and reach nothing else. Each other request that the table
would refuse is served as before and logged on the Pi as `AUTH-WOULD-REFUSE kind=<kind> principal=<name>
route=<pattern> source=<address>`; each refusal as `AUTH-REFUSED`, with its status; and each hour an
`AUTH-COUNT` line counts the requests served and refused by kind and by source range. No line holds a
query, a body or the `Authorization` header.

Read the observe period from a tailnet member device, in a Ghost Wispr checkout:

```bash
deploy/pi/auth-report.sh --since 2026-12-01
```

It reads the Pi's journal over SSH as `ghost-wispr`, and changes nothing. For each UTC day from
`--since` (default: 7 days ago) to `--until` (default: yesterday, the last whole day) it prints the
day's summed `AUTH-COUNT` lines, each caller the table would refuse with its count, and each
refusal. For a caller with no identity (`kind=nobody` or `kind=invalid`) it also prints its source
addresses, the first 10, so that the machine can be found.

An `AUTH-COUNT` line counts the requests since the line before it: the unit writes one each hour,
and one when it stops, so a restart such as the nightly update's loses no count. A day counts only
when its lines cover it whole: no two lines in a row, from the last line before the day to the
first line after it, are more than 65 minutes apart. Otherwise the day is `PARTIAL`, and the report
names the first stretch no line covers: the unit was down for more than 5 minutes, stopped without
its last line (a crash, a kill or a power cut), or has not yet written the line that counts the
day's last hour. The unit writes each `AUTH-` line whatever its `log_level`, so no level leaves a
gap or drops a would-refuse line. A day with no `AUTH-COUNT` line is `UNKNOWN`. The report cannot
tell a unit that was down from one that served requests it did not count, so neither kind of day
proves anything. An `AUTH-` line of a form the report does not read also makes it `UNKNOWN`, and
the report names the line: a change of the unit's lines must never read as a clean report. It exits
0 when each day is covered and no caller would be refused, 1 when a caller would be refused, and 3
when a day is `PARTIAL` or `UNKNOWN` or a line is unread.

The callfault build and a pull request's build (see "Run the callfault build" and "Run a pull
request's build") each serve the API as their own unit, `ghost-wispr-callfault.service` or
`ghost-wispr-branch.service`, for up to 2 hours, and the report reads the journal of
`ghost-wispr.service` alone. The report does not look for those runs: it looks for a stretch of
more than 65 minutes between two `AUTH-COUNT` lines. The release writes a line when it stops for a
run, and its next line an hour after it starts again. So a run that, with the release's restart,
takes more than about 5 minutes leaves such a stretch, and its day is `PARTIAL`. A shorter run, such
as a build that exits at once or one a member ends within minutes, leaves none: the report counts
that day as covered, though it never read the requests the run served, nor the callers the run's
table would refuse. So take the days of the runs out of the 7 days by hand. On your own device,
list the UTC days on which either unit ran since the `--since` you gave the report:

```bash
ssh ghost-wispr@ghost-wispr "sudo -n journalctl --utc --quiet -o short-iso \
  --since '2026-12-01 00:00:00 UTC' \
  _SYSTEMD_USER_UNIT=ghost-wispr-callfault.service _SYSTEMD_USER_UNIT=ghost-wispr-branch.service \
  + USER_UNIT=ghost-wispr-callfault.service USER_UNIT=ghost-wispr-branch.service" |
  cut -c1-10 | sort -u
```

It prints one day a line, and nothing when neither unit ran. The 7 days in which the report names
no caller start again on the day after the last day it prints. Plan live checks and runs of a pull
request's build before the 7 days start, or after `enforce` is true.

Each caller the report names either switches to an ID token, or gets a row by a pull request to
`deploy/pi/files/ghost-wispr.yaml`; the 7 days then start again for it. An agent on a `tag:devbox`
VM gets its token from the VM's metadata server:

```bash
curl -s -H 'Metadata-Flavor: Google' \
  'http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity?audience=https://ghost-wispr.tail12ec1c.ts.net&format=full'
```

or, for an account it impersonates, with `gcloud auth print-identity-token
--audiences=https://ghost-wispr.tail12ec1c.ts.net --include-email` (a token of an impersonated
account carries `email` only with `--include-email`). It sends the token as
`Authorization: Bearer <token>`. After at least 7 days in which the report names no caller that must
keep access, a pull request sets `enforce: true`.

## Run the callfault build

The callfault build is the Pi's binary of a release's commit, built with the tag `callfault`. A
member runs it on the Pi in place of the release, for a live check that links the call bridge's
test pool to the Pi; no agent runs it against the office Pi. It differs from the release in three
ways:

- Its `/call` admits the test pool's account alone. Its table is the release's `auth` table without
  the `call` rows of the account that has `call_preference`, the call pool's, so no real meeting's
  bridge reaches a test build, and that account is refused on every route from the start (401), as
  the release keeps it off every route but `/call`. Every `api` row stays.
- Its first message on the link, and `call.build` in `/api/status`, name `callfault`. The call pool's
  bridge makes no bot while the Pi names it, and the Pi's page says "A test build runs. Calls wait
  for the release."
- It takes `--fault NAME` for each fault the check needs, and refuses a name it does not know. It
  knows `skew_no_drift`: the Pi plays the call 300 ppm slower than the bridge sends it, with the drift
  control off, so the call's jitter buffer fills to its 300 ms bound within the hour. That is the
  control of the live check of the drift control (`c-rate-drift`).

It shares the release's data directory. A call it keeps in `call-state.json` names the callfault
build, and the release does not take it up when it starts again: a fault run that ends in a test
call holds neither the release's microphone nor the nightly update. The same holds the other way.

Run it from a tailnet member device, in a Ghost Wispr checkout. With no `--fault`, the build runs with
no fault.

```bash
deploy/pi/callfault-run.sh --fault skew_no_drift
```

Over SSH as `ghost-wispr`, the script reads the commit the Pi runs from `/api/version` on the Pi. It
downloads that commit's release's `ghost-wispr-callfault-linux-arm64`, checks it against the
release's `.sha256`, and copies it to a file of its own in
`$XDG_RUNTIME_DIR/ghost-wispr-callfault/` on the Pi, which a reboot clears; a copy that a run left
there over an hour ago is removed first. On the Pi it then takes the lock of the temporary units,
`$XDG_RUNTIME_DIR/ghost-wispr-temporary-unit.lock`, which `deploy/pi/branch-run.sh` takes too, and
holds it until its unit starts. Under the lock it checks the copy, moves it into place, and checks
that the binary takes each fault. Only then does it stop `ghost-wispr.service` and start the binary
as the transient user unit `ghost-wispr-callfault`. That unit is the one Ghost Wispr process, with
the release's config, data directory, environment and listener; nothing else on the Pi changes. It
stops after 2 hours (`RuntimeMaxSec=2h`). Whatever ends it, its `ExecStopPost` turns the light off
and starts `ghost-wispr.service` again. A start of `ghost-wispr.service`, such as the nightly
update's, ends the unit first (`Conflicts=`).

The script refuses, and changes nothing, when a fault run or a pull request's build (see "Run a pull
request's build") already runs, that is, when its unit is in any state but `inactive` or `failed`,
or the recorder is busy (it records a session, or holds a call whose `state` is not `none`, the
nightly update's rule), each read before anything is downloaded; when no release names the Pi's
commit or that release has no callfault build; when the binary or its copy does not match the
release's `.sha256`; or when the binary refuses a fault. On the Pi it refuses while another run
holds the lock, and under the lock it reads both units and the recorder's status again, just before
the stop, as a meeting or another run can start during the download, and refuses then too. A
refused run removes its own copy and no other. When the stop of `ghost-wispr.service` fails, it
starts `ghost-wispr.service` again, says its state, and starts no fault build; when the unit does
not start, it starts `ghost-wispr.service` again.

Read the run's unit, or end it before its 2 hours:

```bash
ssh ghost-wispr@ghost-wispr 'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user status ghost-wispr-callfault.service'
ssh ghost-wispr@ghost-wispr 'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user stop ghost-wispr-callfault.service'
```

After it ends, `ghost-wispr.service` is active again, and `/api/status` gives `call.build` `release`.

## Run a pull request's build

A pull request's build is the binary `ghost-wispr-linux-arm64` that the Release workflow
(`.github/workflows/release.yml`) builds for each push to a pull request. The run uploads it, with
its `.sha256`, in its artifact `ghost-wispr-linux-arm64`; no release publishes it. GitHub builds the
pull request merged into its base branch, so the build's `/api/version` answers that merge commit,
not the pull request's head commit. A member runs it on the Pi in place of the release, outside
meetings, to run a change's acceptance steps against it before it merges; no agent runs it against
the office Pi.

It uses the release's config, data directory and environment, and the settings given with `--env`
(below). A pull request that changes `deploy/pi/files/ghost-wispr.yaml` runs with the release's
`ghost-wispr.yaml`, and what the build writes to the data directory, such as a change to its
database, stays there when the release starts again.

Run it from a tailnet member device, in a Ghost Wispr checkout, with `gh` signed in to GitHub:
GitHub gives a run's artifacts only to a signed-in account. Find the Release run of the pull
request's latest push, where `BRANCH` is the pull request's branch; `databaseId` is the run's ID:

```bash
gh run list -R sjawhar/ghost-wispr --workflow release.yml --branch BRANCH --limit 1 \
  --json databaseId,conclusion,headSha,displayTitle
```

Then run the build of that run, where `RUN_ID` is its `databaseId`:

```bash
deploy/pi/branch-run.sh RUN_ID
```

A setting of the build alone, such as one an acceptance step needs, goes on the command line as
`--env KEY=VALUE`, once for each setting:

```bash
deploy/pi/branch-run.sh RUN_ID --env GHOST_WISPR_MIC_DEVICE=Loopback --env GHOST_WISPR_VOICE_ENABLED=true
```

On the Pi, under the lock, the script writes the `--env` settings to a file of their own beside the
binary, `$XDG_RUNTIME_DIR/ghost-wispr-branch/env` (mode 0600), and the unit reads that file after
`/opt/ghost-wispr/.env` (a second `EnvironmentFile=`), so a setting there wins over the same key in
`.env`. Neither `.env` nor `ghost-wispr.service` gets them. Each run writes the file again, empty
without `--env`, so no earlier run's setting reaches the build; a reboot clears it with the binary.
Before it reads the run, the script refuses, with exit status 2, a key that is not a plain name
(ASCII letters, digits and `_`, not first a digit, whatever the locale), a value with a line break,
and a value that is not UTF-8 text systemd's environment file holds (an invalid byte sequence or a
Unicode noncharacter). It prints the keys, never a value.

With `gh`, the script reads the run. It downloads the run's artifact and checks
`ghost-wispr-linux-arm64` against the artifact's `ghost-wispr-linux-arm64.sha256`. Over SSH as
`ghost-wispr`, it copies the binary to a file of its own in `$XDG_RUNTIME_DIR/ghost-wispr-branch/`
on the Pi, which a reboot clears; a copy that a run left there over an hour ago is removed first.
On the Pi it then takes the lock of the temporary units,
`$XDG_RUNTIME_DIR/ghost-wispr-temporary-unit.lock`, which `deploy/pi/callfault-run.sh` takes too,
and holds it until its unit starts. Under the lock it checks the copy, moves it into place, and
checks that the binary runs on the Pi (`help`). Only then does it stop `ghost-wispr.service` and
start the binary as the transient user unit `ghost-wispr-branch`. That unit is the one Ghost Wispr
process, with the release's config, data directory, environment and listener, and the `--env`
settings; nothing else on the Pi changes but their file. It stops after 2 hours
(`RuntimeMaxSec=2h`). Whatever ends it, its `ExecStopPost` turns the light off and starts
`ghost-wispr.service` again. A start of `ghost-wispr.service`, such as the nightly update's, ends
the unit first (`Conflicts=`). The script prints the run, its pull request, branch and head commit,
the keys of its `--env` settings, and the command that ends the unit.

The script refuses, and changes nothing, when the run is not a run of `release.yml` for a pull
request that ended in success, read before the Pi; when a pull request's build or the callfault
build already runs, that is, when its unit is in any state but `inactive` or `failed`, or the
recorder is busy (it records a session, or holds a call whose `state` is not `none`, the nightly
update's rule), each read before anything is downloaded; when the artifact has no binary and
`.sha256`, or the binary or its copy does not match the `.sha256`; or when the binary does not run
on the Pi. On the Pi it refuses while another run holds the lock, and under the lock it reads both
units and the recorder's status again, just before the stop, as a meeting or another run can start
during the download, and refuses then too. A refused run removes its own copy and no other. When the
stop of `ghost-wispr.service` fails, it starts `ghost-wispr.service` again, says its state, and
starts no build; when the unit does not start, it starts `ghost-wispr.service` again.
`deploy/pi/callfault-run.sh` refuses in the same way while a pull request's build runs: each takes
the release's place.

To run a step of `deploy/pi/accept-voice.sh` against the build, copy the driver to the Pi as
"Accept the meeting voice" says, start the build with every setting the step needs, and give the
step `--unit ghost-wispr-branch.service`:

```bash
bash accept-voice.sh --step states --phrase start.wav --speech stop.wav --unit ghost-wispr-branch.service
```

With `--unit`, the driver runs only `states`, `reach` and `agent-send-state`; the last two write
nothing on the unit, and `agent-send-state` sends it one Envoy message. Every other step prints
`UNKNOWN`, naming itself, before any change: it runs against the release after the merge, as
"Accept the meeting voice" says.

The driver runs the step on that unit as it runs: it never starts, stops or restarts a unit and
never writes `.env`. Where the step would write a setting into `.env` and restart the release, the
driver reads the environment of the unit's main process (`/proc/<MainPID>/environ`) and checks that
each setting the step needs has the value it needs. For each one that does not, it prints `UNKNOWN`
with the setting's name and the value the step needs, never a value the environment holds, as that
holds the Pi's secrets; then it prints the `branch-run.sh` command with every setting the step
needs, and exits 2 before any change. It prints `UNKNOWN` before any change, too, when the unit is
not active, so it never runs the step on the release in the build's place. At the step's end,
whatever the result, it puts capture back through the API alone (`POST /api/pause`, then
`POST /api/close`, or `POST /api/resume` and `POST /api/pause`) to the state it found, and checks
that the saved capture state, `.env` and the unit's process are as it found them. If the unit
restarted or ended during the run, what answers on the API is another process (when the build's
unit ends, `branch-run.sh` starts the release again at the same address), and the exit leaves it
alone: it never resumes or closes it, and fails. It reads the unit at its start and again right
before each resume and close. It only pauses what answers when it captures, since the run's resume
is saved and a new process starts capturing from it; a pause opens no microphone.

The command `states` runs itself (`ghost-wispr light-state`) runs the build's own binary: the path
of the unit's `ExecStart`, whose `pid` must be its main process, with that process's environment
alone (`/proc/<MainPID>/environ`), every key kept, in `/opt/ghost-wispr`. That environment never
passes through a command line: the driver's Python helper reads it and starts the binary with it. A
variable the driver's own shell holds, such as a token, never reaches it. Each setting the driver
reads itself, such as `reach`'s Dispatch URL and token and the Envoy hub's URL, comes from that
environment too, as the recorder reads it (an empty value is no setting), else from the config the
unit loads (`GHOST_WISPR_CONFIG` in that environment, else `ghost-wispr.yaml`, a relative path in
`/opt/ghost-wispr`) and its local settings file beside it, never from `.env`: a setting given with
`--env` is the one it reads. `reach`'s requests connect directly, through no proxy of the driver's
own shell, as a build with no proxy does; a unit whose environment names an HTTP proxy
(`HTTP_PROXY` or `HTTPS_PROXY`, in either case) makes `reach` print `UNKNOWN`, naming the variable,
before any read, as the driver's `curl` does not follow Go's proxy rules. The driver prints `UNKNOWN`
before any change when the unit has no main process, its `ExecStart` is not one command, that
command's `pid` is not the main process, its path holds no binary the driver can run, or the unit
restarted or ended before the driver's first change, while it waited for its `/ws` subscription: the
driver reads the unit last right before that change, after its clock.

Read the run's unit, or end it before its 2 hours:

```bash
ssh ghost-wispr@ghost-wispr 'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user status ghost-wispr-branch.service'
ssh ghost-wispr@ghost-wispr 'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user stop ghost-wispr-branch.service'
```

After it ends, `ghost-wispr.service` is active again, and `/api/version` answers the release's
commit.

## Enable models and Drive sync

Run the models step once on a Pi, after the shared drive exists and its members are added. It
takes the shared-drive ID and rejects an absent or malformed one. It renders the release's
`ghost-wispr.yaml` with that ID, `gdrive_sync_enabled: true` and `gc_enabled: true`, installs the
result over `/opt/ghost-wispr/ghost-wispr.yaml`, and restarts Ghost Wispr. It writes no `.env`
line: the restart refreshes the update's four lines ("The Pi's secrets"). A restart ends a
conversation that is being recorded, so run it outside meetings. Settings saved on the page stay in
the local settings file, `/opt/ghost-wispr/ghost-wispr.local.yaml`, and apply over the installed
config (README, "Configuration"). Each nightly install renders the release's config with the drive
ID of the installed config's `gdrive_folder_id:` line and both enablements, so the Pi needs the
step again only to change its shared drive. The models step refuses before it writes anything if a
line of `.env`, or the environment of `ghost-wispr`'s user manager, could set `GHOST_WISPR_CONFIG`,
which would have the recorder load another file than the config it installs, or
`GHOST_WISPR_ENVOY_ENABLED`, `GHOST_WISPR_ENVOY_HUB_URL` or `GHOST_WISPR_VOICE_ENVOY_URL`, which
override the template's `envoy_enabled`, `envoy_hub_url` and `voice.envoy_url` ("Turn on the
meeting voice", step 1), naming the variable. Set `GHOST_WISPR_CONFIG` only on a command line, as
for the test instance ("Accept slice 2"). Before it reads the manager's environment it reloads the
manager, and refuses while `ghost-wispr.service` or `ghost-wispr-update.service` has a drop-in,
naming it, since a drop-in can set the recorder's environment past both checks; the nightly update
makes the same checks ("Update and inspect"). Remove the drop-in and run the step again.

Run it only from the release the Pi runs, which can be older than the latest release: the models
step installs that release's `ghost-wispr.yaml`, and the Pi's binary must not run on a newer
release's config. `provision.sh --models` refuses the directory of another release than the one
`deploy.verified` names, and names the commit the Pi runs. Enter that release's directory on the Pi
as "Update and inspect", "The release the Pi runs" says. Then, in that release directory, run the
models step with the shared drive's ID:

<!-- runbook_blocks_test.sh: models -->
```bash
./provision.sh --models '<shared-drive-id>'
```

That YAML names the Pi's providers (README, "Model providers"): `vertex` and `vertex-us`, Vertex AI
in `theorem-agent-infra` at `global` and at the `us` multi-region, signed in with the Pi's Google
workload identity; `openai`, by OpenAI workload identity; and `deepgram`, by the key that the
nightly update reads from Secret Manager into `.env` as `GHOST_WISPR_DEEPGRAM_API_KEY` ("The Pi's
secrets"). The Pi calls each of them directly: Theorem's model gateway carries none of its calls
(dispatch://INFRA-4853), since it has no route for GPT-Live, refuses Deepgram pass-through, answers
an embedding call that comes over the tailnet with 400, and serves no speech model. Both Vertex AI
providers carry
the labels `owner: sjawhar`, `project: infra` and `stream: agents-no-stream`: every Gemini generate
call (summaries, speech) sends them, and Vertex AI copies them into Cloud Billing, so
the Pi's Gemini spend is attributed to its owner, Dispatch project and stream
(dispatch://INFRA-1027); search's embeddings
carry none. Its roles:
`deepgram/nova-3` for live and batch transcription,
`vertex/gemini-4-carbon` for summaries (each session online: `summarization.batch_jobs: false`,
because `theorem-agent-infra`'s IAM deny policy `vertex-jobs-fence`, dispatch://INFRA-3614, refuses
every Vertex AI batch job create, and genai sends Vertex AI no batch of inlined requests anyway),
`vertex/gemini-embedding-2` for search, `vertex-us/gemini-3.8-flash-tts` with voice `Kore` for
speech, `openai/gpt-live-1.1` for GPT-Live, and the `deepgram` provider for Deepgram's Voice Agent.
Another text-to-speech provider is a config change (README, "Text-to-speech"):
Chirp 3: HD voices, for one, need a `google-tts` provider; Ghost Wispr does not switch by itself.
Nothing sets `GOOGLE_APPLICATION_CREDENTIALS`. Garbage collection keeps every session
(`gc_max_age_days: 0`) and holds local audio to a 20000 MB budget
(`gc_max_audio_size_mb: 20000`), removing only audio that Drive holds a copy of; the template
ships GC off so it never runs before sync is on. It also holds the office's five recording rules
(`recording_rules`), which the web UI shows under Recording rules; the nightly update and the
models step install them with the rest of the template.

## Pause and resume at the unit

With `power_button: true`, set in `deploy/pi/files/ghost-wispr.yaml`, a short press of the Pi's
power button pauses recording, or resumes it when it is paused; with `jabra_mute_button: true`,
which the template also sets, so does a tap of the Jabra Speak2 75's Mute button. A restart of a
paused unit stays paused: before the fix of defect D9 (#75) it could resume recording by itself,
because the Jabra sends a mute-key press as the old process closes its microphone. The buttons
change the same pause switch as the web page, `POST /api/pause` and `POST /api/resume`, so any of
them resumes a pause made by any other, and a resume from a button checks the recording light as
one from the web page does. A long press of the power button is left to the Pi, which powers off.

The nightly update installs the template with the rest of each release ("A release that changes
config"), so a key added to the template reaches the Pi with its release. Settings saved on the
page stay in the local settings file through each release. To turn the Jabra's button off or on
without a release, put `GHOST_WISPR_JABRA_MUTE_BUTTON=false` or `GHOST_WISPR_JABRA_MUTE_BUTTON=true`
in `/opt/ghost-wispr/.env`, which overrides the YAML, and restart `ghost-wispr.service`. The nightly
update keeps that line. A settings save on the page never writes that line's value to the local
settings file, so once the line is removed, the button the page saved, or else the template's,
applies ("Settings saved on the page"). Turn it off while recording, or unplug the Jabra and plug
it in again afterwards: Ghost Wispr leaves the Jabra's light as it last set it.

The Jabra's mute light is on while recording is paused and off otherwise, whichever control
paused it. Ghost Wispr never changes it while any of the Jabra's streams is open, its microphone
or the speaker's stream: a Jabra Speak2 75 whose light changed while one of its streams was open
sends Phone Mute by itself 12-15 ms after its microphone stream next closes, which reads as a tap.
The speaker's stream opens with the first sound and closes 0.3 s after the last one. So a pause
closes the microphone, then lights the Jabra, and a resume darkens the Jabra, then opens the
microphone. Ghost Wispr also sets the light when the Jabra connects or is plugged in again, after
each tap, and within a quarter of a second after any other pause or resume, each time only while
no stream is open; a change during speech waits for the speaker's stream to close. A resume
during speech waits for the speaker's stream to close, 0.3 s after the last sound, with capture
shown as resuming and the blink(1) off, then darkens the Jabra, turns the blink(1) red and opens
the microphone, so the ring never reads Muted while the unit records. A pause during that wait
cancels the resume. If the ring may still
show Muted while recording is on, as when the Jabra is plugged in while the microphone is open,
or when a pause and a resume come during one microphone open, no audio is recorded: Ghost Wispr
closes the microphone, darkens the Jabra and opens the microphone again, and the log says
`the Jabra's ring may show the pause while capture is on; reopening the microphone`. During
speech that takes until the speaker's stream closes, with capture shown as resuming and the
blink(1) off.

A Mute press that would resume recording is ignored when the kernel stamped it during Ghost
Wispr's own open, close or PortAudio device scan of the microphone, or the close of the speaker's
stream, or within 100 ms after one: that is the Jabra's own report, and recording stays
paused. Ghost Wispr has the kernel stamp the Jabra's events with the monotonic clock, so a change
of the Pi's time does not move the stamps. The log says
`Jabra mute report came with Ghost Wispr's own microphone operation; capture stays paused`.
A press that would pause always pauses. The blink(1) stays the recording light: the Jabra's light
only shows the pause switch.

The blink(1) reads back red before the microphone opens, and stays red until it is open: every
start, resume and reconnect of the microphone, and PortAudio's device scan, waits for that check.
Before it lights the blink(1) for an open, Ghost Wispr looks in `/proc/asound` for a capture PCM
(`cardN/pcmMc`) of the card `mic_device: J75` names, the Jabra Speak2 75's ALSA card id, without
opening one, and it opens only that card's input, through ALSA's plug layer (`plughw:0,0`): the
Jabra captures only at 32000 Hz, and the plug layer gives Ghost Wispr the 16000 Hz it records and
streams at, so the log says `microphone started at 16000 Hz`. With the Jabra unplugged there is
none, also while another capture card, such as the ALSA loopback or a second Jabra device, is
present; then
the blink(1) stays off, `/api/status` warns `No microphone found`, and the start-up retry (every 15
seconds) and the reconnect (backing off to every 30 seconds) look again without lighting it. A unit that
starts paused scans only at its first resume. The speaker does not wait for it: it plays through the
ALSA playback PCM of the card `speaker_device: J75` names (`plughw:CARD=J75,DEV=0`, the Jabra's
`pcmC0D0p` on the office Pi), opening no microphone and needing no red light, so a unit restarted
paused still speaks. It plays at the first of 48000, 44100, 32000, 24000 and 16000 Hz that the
Jabra takes without resampling, with 10 ms periods and an 80 ms buffer. When a cancel stops the
speech, as when someone talks over it, the speaker rewinds that buffer, so the stream plays on,
and writes the rest of the mix (a chime, say) again without the speech. Audio the Jabra has
already taken still plays. If that is more than a period, or the device cannot rewind, the speaker
drops the buffer instead. Each time the speaker opens, the log says
`speaker stream` with the rate, period and buffer the Jabra granted, and `"rewind":true` if it
can rewind. Each cancel logs `speaker cancel` with `"way":"rewind"` or `"way":"drop"`, so the log
shows what the Jabra did. Each underrun, when the speaker runs out of audio and clicks, is logged as
`speaker underrun` with the device, the count so far in that stream and the buffer the device
granted, and the count again at the close as `speaker stream closed after underruns`. A check that
counts underruns reads those lines: a reader of `/proc/asound` can miss a short one between its
polls. The speaker needs no package beyond `libportaudio2`,
whose dependency `libasound2t64` the Pi already has (`deploy/pi/baseline.txt`). A pause during an
open keeps the blink(1) red until that open has finished.

To find what keeps the speaker's mixer from the Jabra when it underruns, set the debug setting
`speaker_trace_dir` (or `GHOST_WISPR_SPEAKER_TRACE_DIR`) to a directory and restart the service; it
is off by default. The process then keeps its last 3 seconds of Go execution trace in memory, aiming
at 16 MiB, a target the Go runtime can pass during a burst of events, and on an underrun writes them
to `speaker-underrun-<time>.trace` there, at most once every 10 seconds. A capture larger than
32 MiB is not saved (the log says `speaker trace: the capture was not saved`), and the directory
keeps the newest 20 captures that fit 128 MiB together; the log says `speaker trace: saved the
capture of an underrun`.
`/opt/ghost-wispr/ghost-wispr speaker-trace FILE` prints each turn of the mixer longer than 40 ms
in the capture (`-slow` changes the bound), longest first, with its start and end on the wall
clock in UTC, as `journalctl --utc -o short-iso-precise` prints the journal's lines, and with what
it spent the time on: running, runnable (Go had no processor free), in a system call (ALSA's
write), or waiting on the pacer's sleep, the garbage collector, the speaker's lock (naming the
goroutine that held it) or something else, and how long the Go runtime stopped the world and the
collector marked during the turn. The wall-clock times come from the clock snapshots the trace
takes once each generation (about every second): each is projected from the latest snapshot before
it, assuming the clock did not step since. A time the snapshots cannot pin is printed qualified,
never as a plain time: `between A and B` when the next snapshot shows the clock stepped (an NTP
correction), at a moment the trace does not show; and `no clock snapshot before it` when it comes
before the capture's first snapshot. The time it also gives into the capture counts from the
capture's first event, not from the process's start. "Running" covers both computing and a thread
Linux took off its processor, which a Go trace cannot tell apart.

Every capture ends with the turn-off: remove `speaker_trace_dir`, and anything else added for the
capture (a systemd drop-in, a `GODEBUG=gctrace=1` in `/opt/ghost-wispr/.env`), then restart the
service. The trace costs CPU and memory while it runs. No deploy step is a turn-off: the nightly
update installs the release's `ghost-wispr.service` and keeps each `.env` line that it does not own
but those of variables Ghost Wispr no longer reads, so a forgotten `GODEBUG` line stays on through
it. While a drop-in is under `ghost-wispr.service.d`, the nightly update and the models step refuse
to install anything, so the Pi stays on its release until the drop-in goes.

The microphone is never open while the blink(1) is off: the blink(1) stays red while the microphone
is open, and goes off only once Ghost Wispr has closed it. A pause closes it at once, also while
its read waits on a device that delivers no frame or its audio waits on a stuck recording file;
then the blink(1) goes off, within 500 ms of the tap: that is the bound for A1. If a call into
PortAudio does not return, the microphone cannot be
closed: the blink(1) stays red, `/api/status` warns `Microphone still open after a pause` until it
closes, and nothing is recorded meanwhile. Once no audio has reached the recording for 2 seconds,
Ghost Wispr closes the microphone, and the blink(1) goes off, with `capture_state` `no_audio`; it
opens it again under a new check after a wait that doubles up to 30 seconds: with a microphone that
delivers nothing, the light shows red for about 2 seconds at each retry while nothing is recorded.
After a stream error
it closes the microphone before it waits to reconnect. It reads the blink(1) back for each buffer
of audio: once the blink(1) was not red while the microphone was open, as when it was unplugged or
its watchdog turned it off, Ghost Wispr drops what the microphone holds and opens it again under a
new check; the log says `the recording light was not red while the microphone was open; reopening
the microphone`. At shutdown the blink(1) goes off once the microphone is closed.

The office Pi's blink(1) (USB `27b8:01ed`, an mk3: its version reply is `01760033 33000000`) has
two LEDs. LED 1, the top one, is the recording light: every check above reads LED 1 alone, and
only exact red counts. LED 2, the bottom one, is red with LED 1 while the unit records, and flashes
green, half a second on and half a second off, for 60 seconds after a held result of the meeting
arrives (README, "Meeting voice"). It goes back to red when those 60 seconds end, when the voice
turns off, or when its session ends,
and goes off with LED 1 at a pause, a light hold or shutdown; it never flashes while the unit does
not record, and flashes only while room audio reaches the recording: while the microphone closes
after a pause or reopens under a red check, LED 2 shows red. A check that finds LED 1 not red writes
both LEDs red and stops the flash until a check finds LED 1 red again. A read selects LED 1 ('l' 0)
and reads it ('r') in one hold of the lock below: the mk3 reads the LED selected last, whatever LED
the read names. The flash writes LED 2 alone with a fade of one 10 ms tick ('c', LED 2): an 'n'
write that names one LED writes the next one and starts the blink(1)'s pattern player, which fades
both LEDs to the stored black pattern. That pattern counts as black only when each line is black on
every LED (LED number 0, which 'l' 0 before the pattern's writes sets), since a black line on LED 1
alone would leave LED 2 lit once the watchdog plays it.

`/opt/ghost-wispr/ghost-wispr light-state` prints the colour of the blink(1)'s LED 1 (`red`, `off`,
or `other` and its values) and `light-off` turns both LEDs off; both may run while the recorder
runs. The blink(1)
has one report buffer, and each read gets the reply to the last command that any program sent:
on the office Pi a `light-state` run while the recorder recorded made the recorder read its red
light as 0,51,51, the version reply, and drop its audio. So every command that Ghost Wispr sends,
from the recorder or from a subcommand, holds an exclusive `flock` on the blink(1)'s hidraw node
from the command to its reply, and a read takes only a reply that names its own command. A recorder
command that does not get the lock within 50 ms, or a subcommand's within 2 seconds, sends nothing:
the recorder counts such a read as the light not red, and `light-state` prints `unknown` and
fails. While another program keeps the light from the recorder, `/api/status` warns `Recording
light busy: another program is using it`, until the recorder's next look at the light gets
through. A waiting recorder gets the lock before a subcommand does, so `light-state` runs that finish
do not make the recorder drop audio; one stopped while it holds the lock does, until it is
continued. The watchdog tickle and an off write, which wait for no reply, are then sent without the
lock, so the watchdog does not fire while the recorder runs, a pause turns the blink(1) off within
500 ms whoever holds the lock, and `light-off` turns it off. A red write sends nothing. The recorder
tickles only a blink(1) whose stored pattern it knows is black: a save of the black pattern reached
it, since a read shows the pattern the light plays, not the one it saves. After a device error it
knows the same unit by its serial number and tickles it at once, whoever holds the lock; another
unit, or one with no serial number, gets off writes only until a check finds its pattern black (the
one before a red confirmation, or one a refused tickle or red write starts), and a check that finds
it black saves it once more before it knows the unit. `/opt/ghost-wispr/data/blink1-saves/` holds
two records per serial number: `<hex serial>.attempt`, written before each save is sent, after
which no save is sent for a day (and none at all if the attempt cannot be written); and
`<hex serial>.saved`, written once a save is seen to reach the unit, after which for a day a check
that finds that unit's pattern black knows it without a save. A recorder that restarts every 10 s
so writes the blink(1)'s flash at most once a day. An attempt with no `.saved` after it, as after a
crash or a failed transfer, leaves the unit unknown, so the recorder checks it at each open and
tickles it only once checked. Deleting the directory only allows one more save at the next start. That check runs before a resume
takes the pause switch, from the web page, the power button or the Jabra alike, so a pause tapped
during it is not held up, and the resume or microphone open it overtakes does not light the
blink(1). A press of the power button or the Jabra that resumes checks the light in the background,
so a press right after it is taken at once and pauses; otherwise a press reads the pause switch, so a
refused resume is tried again by the next press. While a Jabra press resumes, the Jabra's ring goes
off at once, as the button counts the unit as resumed, though the blink(1) stays off until red is
confirmed; if the light refuses the resume, the ring shows Muted again. Other programs
that open the blink(1), such as `blink1-tool`, do not take the lock: do not run them while the
recorder runs, since their own colour read can still answer the recorder's. A process stopped while
it holds the lock (`kill -STOP`) keeps it. So the Light hang step of `deploy/pi/accept-slice1.sh`
("Accept slice 1"), which stops the recorder and requires the blink(1) dark within 3 seconds, stops
it with `flock` on the node, between two of its commands.

Do not open the Jabra's microphone or speaker with another program, such as `arecord`, `aplay` or
a second Ghost Wispr, while the unit runs with the Jabra button on. Ghost Wispr cannot see that
program's stream, so it may change the light while the stream is open, and the Jabra's own Phone
Mute then comes when the other program closes it, outside every operation the guard covers: a
paused unit would resume. Turn the button off first (`GHOST_WISPR_JABRA_MUTE_BUTTON=false` in
`/opt/ghost-wispr/.env` and a restart, as above), or stop `ghost-wispr.service`. The slice 2
certificate test starts its second instance so that it cannot open the Jabra ("Accept slice 2").

The kernel's HID driver gives the Jabra's input device the HID Telephony usage Phone Mute as the
key `KEY_MICMUTE`, and the HID LED usage Mute (page 0x08, usage 0x09) as the light `LED_MUTE`.
Ghost Wispr finds the input device whose name starts with `Jabra ` and which has both (on the
office Pi, `/dev/input/event1`), reads the key there and writes the light there. With two such
Jabras plugged in, it uses the first one the kernel lists. The service user is in the `input`
group, and `99-ghost-wispr.rules` gives the Jabra's input nodes mode 0660 and group `input`.
While the Jabra is missing or not accessible, or its input node refuses the monotonic clock, the
button is off, `/api/status` warns and names which, and Ghost Wispr looks for it again every 10
seconds; the other controls still work.

Answering each tap with the light is what a Microsoft Teams client does: in the
[Teams devices general specification](https://learn.microsoft.com/en-us/microsoftteams/devices/certification-specifications)
(V5, section 5.3 "Mute Button and LED"), the device mutes its own microphone on a tap, sends Phone
Mute, and takes LED Mute from the client. Jabra's
[call-control SDK](https://sdk.jabra.com/javascript/docs/jabra-js/4.4.1/interfaces/ICallControl.html)
says its `mute` "Mutes or unmutes the microphone of the Jabra device", and that it "Should only be
used during a call". Ghost Wispr uses the Jabra outside a call, so what the Jabra does with the
light is checked on the unit. After a deploy that changes these controls, open the web page, with
the Jabra's button on (the template's setting). Then:

1. While it records (the blink(1) red), tap the Jabra's Mute button. The blink(1) goes off, the
   Jabra's ring shows Muted (red), and the page shows the pause. Wait 70 seconds: the ring still
   shows Muted. Ghost Wispr closes the microphone while paused; the Jabra's manual shows the Mute
   button "only visible when the microphone is active", and its buttons fade after a minute.
2. Tap Mute again. The blink(1) turns red, the ring goes off, and the page shows recording. Say
   a sentence at once: it appears in the live transcript. If the buttons have faded, the first tap
   may only light them; if it did not resume, tap Mute once more. A resume on the second tap
   passes; none after two taps fails. Ghost Wispr sends the light again just before the microphone
   opens, so the ring may flash red for a moment as recording resumes.
3. Press the power button briefly, twice. The blink(1) and the ring change as in steps 1 and 2.
4. Pause on the web page: the ring shows Muted. Tap the Jabra's Mute button: recording resumes,
   the ring goes off, and a sentence you say appears in the transcript, so the Jabra did not keep
   its microphone muted.
5. While paused, unplug the Jabra and plug it in again. Within about 10 seconds the ring shows
   Muted again, and recording stays paused.
6. While paused, restart Ghost Wispr with `systemctl --user restart ghost-wispr` as the
   `ghost-wispr` user. Recording stays paused, the blink(1) stays off, and the ring shows Muted.

After each step the state stays as it is: nothing pauses or resumes by itself. If any step fails,
turn the Jabra's button off with `GHOST_WISPR_JABRA_MUTE_BUTTON=false` as above, and the power
button and the web page still pause and resume. The nightly update keeps that `.env` line. To ship
the button off, set `jabra_mute_button: false` in the template, in a pull request that also changes
the deploy tests that pin it on.

## Restrict OpenSSH to loopback

Only after Tailscale SSH works, restrict OpenSSH. Raspberry Pi OS Trixie can activate OpenSSH
through `ssh.socket`; disabling it and enabling `ssh.service` makes the `sshd_config` listen
address effective.

```bash
ssh ghost-wispr@ghost-wispr '
  printf "ListenAddress 127.0.0.1\n" | sudo install -m 0644 /dev/stdin /etc/ssh/sshd_config.d/50-ghost-wispr.conf &&
  sudo sshd -t &&
  sudo systemctl disable --now ssh.socket &&
  sudo systemctl enable --now ssh.service &&
  sudo systemctl restart ssh.service &&
  listeners=$(sudo ss -ltnpH | grep "sshd") &&
  test -n "$listeners" &&
  ! printf "%s\n" "$listeners" | grep -Fv "127.0.0.1:22"
'
```

That command fails if `sshd` has no listener or any listener other than `127.0.0.1:22`.
Reconnect over Tailscale SSH once more after it succeeds.

## Update and inspect

Each night the Pi installs the latest release's whole deploy set ("The release and its deploy
set"), as one unit, with no person. `ghost-wispr-update.timer` starts `ghost-wispr-update.service`
at 03:30, at 03:45, and then every 15 minutes to 06:00 local time: 11 runs a night. With
`Persistent=true`, a start missed while the Pi was off runs once it is on again. A start during a
run joins that run.

The first run of the timer that installs the release, or finds it current and refreshes its
secrets (steps 3 and 6), writes the night's local date to `/opt/ghost-wispr/update.night-done`. The
night's later runs of the timer, while the installed files are still the set
`/opt/ghost-wispr/deploy.verified` lists, then print
`ghost-wispr update: a run that ghost-wispr-update.timer started tonight succeeded (/opt/ghost-wispr/update.night-done names <date>); this run reads no release`
and end before they read the release or the recorder's status. When a file of the set has changed
since, as an update started by hand and cut short in its swap leaves it, the run prints
`ghost-wispr update: /opt/ghost-wispr/update.night-done names tonight, but the installed files are not the set /opt/ghost-wispr/deploy.verified lists, so this run reads the release`
and installs the release again. A run that finds the recorder busy,
holds a release or fails writes no date, so the next run of the night tries again. Only a run of
the timer reads or writes the date. `update.sh` counts a run as the timer's when it is the run that
`ghost-wispr-update.service` runs now (its `INVOCATION_ID` is the unit's `InvocationID`, and the
unit is `activating`) and the unit's start (`InactiveExitTimestamp`) is at most 10 s after the
second of the timer's last trigger (`LastTriggerUSec`, which `systemctl` shows to the second). So a
run of `update.sh` from a shell, and a start of the unit by hand, always run and write no date,
except a start of the unit within those 10 s of a trigger whose run already ended, which counts as
the timer's. A timer run that started more than those 10 s after its trigger's second, as at boot
for the network, runs as a start by hand. The `TRIGGER_UNIT` that the launcher prints cannot tell a
timer run from a start by hand, since systemd keeps a unit's first trigger for each later start
until a daemon-reload.

The unit runs the launcher, `/opt/ghost-wispr/ghost-wispr-update-launcher.sh`, which runs
`/opt/ghost-wispr/update.sh` under `timeout --kill-after=60s 45m`. That is the one time limit on a
whole run: the unit sets none (`TimeoutStartSec=infinity`), and each step of `update.sh` has a
limit of its own (`pi-secrets` 60 s, each `sudo -n` call 30 s, the read of Serve 10 s, the version
check 120 s). `update.sh` exits 0 when it installed, found the release current, held it, found
the recorder busy or found the night's update done, and 10 for each failure that it found and
reported, a GitHub outage included.
Any other exit code, the time limit's 124 and 137 among them, means that `update.sh` itself broke:
the launcher then runs `/opt/ghost-wispr/update.sh.prev`, the previous release's, at once, when that
file exists, under the same limit. The launcher counts the runs that failed in a row in
`/opt/ghost-wispr/update.failed-runs`. When the count reaches 11, one night of runs, it runs
`update.sh.prev` once and sets the count to 0; an exit 0 also sets it to 0. So one network fault
runs no `update.sh.prev`. A fallback run of `update.sh.prev` that installs a release keeps
`update.sh.prev` and `pi-lib.sh.prev` as they are: they are the scripts that run, and a copy of the
broken `update.sh` there would leave no update that runs once a second such release installs.
A run cut short between its renames of `pi-lib.sh` and `update.sh` leaves one release's `update.sh`
beside another's `pi-lib.sh`. `pi-lib.sh` goes in first, so the `update.sh` before reads the new
library, which runs while a library only adds functions. `update.sh` checks, before it changes
anything, that its `pi-lib.sh` defines each function it calls, and exits 2 when one is missing, so
the launcher runs `update.sh.prev` and `pi-lib.sh.prev`, a pair that ran together, at once. That
pair installs the release again. The update before this one installed `update.sh` first: a Pi
whose update to this release is cut short there recovers this way the next night.

At its start, each run, `update.sh secrets` too, puts right a certificate swap that a run cut short
("Renew the X.509 certificate"). Then it removes each staging directory
`/opt/ghost-wispr/.ghost-wispr-update.*` older than 46 minutes, the launcher's limit and its grace:
a run that limit killed left it, and it can hold the secrets that run read. A younger one may
belong to a run still going, and stays.

A run of `update.sh`:

1. Installs nothing and restarts nothing while the recorder is busy: while `/api/status` has a
   non-empty `active_session_id`, or a `call` whose `state` is not `none` (a Meet call that the call
   bridge of dispatch://INFRA-5904 links to the Pi). It reads the status before any change and again
   just before it swaps a file or restarts the recorder, and prints
   `ghost-wispr update: active session; leaving the current release in place` (or the call's
   state in place of `active session`). A later run of the night tries again. Three things can
   still change a file while the recorder is busy: the start of the run above; a run whose status
   read just before the restart finds a session or a call, which puts back the files it swapped in,
   restarts nothing, and leaves the recorder running on the files it started with; and a rollback
   after the restarted release fails its check, which puts the files back but does not restart a
   recorder that reports a session or a call (step 6).
2. Reads the latest release from GitHub's API and, before it downloads anything, finds whether the
   release is current (step 3). A current release's tarball and `.sha256` come from
   `/opt/ghost-wispr/deploy.verified.tar.gz` and `deploy.verified.tar.gz.sha256`, which the run
   that installed the release kept (step 6). When that copy is missing or is not the release's, as
   on a Pi that an older `update.sh` updated, the run downloads the two and keeps them. A release
   that is not current is downloaded. The run checks the tarball against its `.sha256`, and each
   file against `manifest.json` and the manifest against the release's commit. It installs nothing
   when one does not match. Then it finds again whether the release is current, on the installed
   files as they are now, since a person can edit or put back one of them during the download.
3. When the release is current, prints `ghost-wispr update: already current at commit <sha>`. The
   release is current when `/opt/ghost-wispr/deploy.verified` names its commit and each installed
   file but `ghost-wispr.yaml` has the SHA-256 that `deploy.verified` lists. Then, unless step 5
   refuses, it reads the Pi's secrets and a renewed certificate, and installs a change while the
   recorder is free ("The Pi's secrets", "Renew the X.509 certificate"). When nothing changed, it
   restarts a recorder that started before the installed `.env` or `device.crt`, as after a run cut
   short between a refresh's swap and its restart, and prints
   `ghost-wispr update: the recorder started before the installed <files>; restarting it`.
4. Otherwise, holds a release whose link versions the call bridge does not accept. The bridge's
   list is `call.link_versions` in `/api/status`, and the release's is `link_versions` in its
   manifest. The run compares them at the first status read, and again at the status read just
   before the swap, since the bridge can change its list while the release downloads. When both
   lists are there and share no number, it prints `ghost-wispr update: held: ...` with both lists.
   A hold at either read changes no file of the deploy set. When the installed files are the set
   `deploy.verified` lists, the run then drops what it staged for the release, and refreshes the
   secrets and the certificate of the release the Pi runs, as in step 3, so the Pi keeps taking
   them while a newer release waits. It exits 0, or 10 when step 5 refuses that refresh or the
   refresh fails.
5. Refuses to install a release, new secrets or a renewed certificate, and exits 10, while `.env`
   or the environment of `ghost-wispr`'s user manager sets `GHOST_WISPR_CONFIG` or an Envoy override
   variable ("Turn on the meeting voice", step 1), or while `ghost-wispr.service` or
   `ghost-wispr-update.service` has a drop-in. Its line names the variable or the drop-in. Remove
   it, and the next run installs. The refresh at each start of the recorder (`update.sh secrets`)
   still writes the four lines of `.env`.
6. Installs the whole set, also when the running binary already answers the release's commit: the
   binary and the ten files, `ghost-wispr.service`, the udev rule, the logind setting and the
   journald setting included. It renders `ghost-wispr.yaml` with the shared drive of the installed
   config ("Enable models and Drive sync") and writes `.env` ("The Pi's secrets"). Before the swap
   it keeps a `.prev` copy of each installed file of the set that `deploy.verified` lists. It
   installs the three system files with `sudo -n`, only when they change. Then it reloads the user
   units, reloads udev, restarts logind, or restarts journald and moves the boot's journal to the
   card (`journalctl --flush`), each when its file changed (journald also when it does not run the
   installed setting, "The Pi's journal"), restarts the recorder, and waits up to 120 s for
   `/api/version` to answer the release's commit and for `/api/status` to answer a status
   it can read, whose `call`, when it has one, is an object: a release whose status the update
   cannot read would stop each later run at its first status read, before it could install a fix.
   Then it writes `deploy.verified`, keeps the release's tarball and `.sha256` as
   `deploy.verified.tar.gz` and its `.sha256` (step 2), and prints
   `ghost-wispr update: installed commit <sha> (invocation <id>)`.
   When either answer does not come, it puts back each file from its `.prev` copy, byte for byte,
   and prints `ghost-wispr update: <why>; restored the previous release`. It restarts the recorder
   for that rollback only while the recorder reports no session and no call, and leaves it running
   otherwise. A file with no `.prev` copy stays as installed, and the line says
   `no previous release to restore`. When the installed files were not the set `deploy.verified`
   lists, as after an install cut short, the run keeps no new `.prev` copies, since those it has
   hold the set verified last. A rollback then puts back each file that has a `.prev` copy, prints
   `ghost-wispr update: <why>; restored the last verified set, the one deploy.verified lists`, and
   exits 10, also when a session starts during the swap. When those copies are not that set, the
   line says `restored each file that has a .prev copy, but they are not the set deploy.verified lists`.
   In each rollback, the certificate and its version file go back only when that run swapped them
   in: a certificate that an earlier run installed passed `pi-secrets`' checks, and its `.prev` copy
   is older.
7. After an install, or with the release current, compares the three provisioning files that the
   nightly update does not install (the launcher, `ghost-wispr-update.service` and
   `ghost-wispr-update.timer`) with the manifest, and the live Tailscale Serve setting with the
   release's `serve.conf`, for the device's tailnet name as `tailscale status --self --json` gives
   it. A Serve entry of another name, such as the one tailscaled keeps under the device's name
   before a rename, compares as a line `<port> <proxy target> on <name>`. It prints one drift line
   for each difference. Of the Pi's Serve the line names each handler as `<port> "<path>" <kind>`,
   never its text, redirect or proxy target, which `sudo tailscale serve status` shows; check 7 of
   `check-deploy.sh` names it the same way:
   - `ghost-wispr update: provisioning file <name> differs from the release; run the release's provision.sh`
   - `ghost-wispr update: Serve differs from the release: want <lines>, have <port> "<path>" <kind>; read the whole setting with: sudo tailscale serve status`
   - `ghost-wispr update: Serve: UNKNOWN (<why>)`, when it cannot read or parse Serve's setting, or
     read the device's name

   A difference changes no exit code. Apply it with one run of the release's `provision.sh`
   ("Apply a provisioning change", below).

The Pi keeps no user journal: the lines of its user units are in the system journal. Before each
run the launcher prints `ghost-wispr launcher: invocation <id> trigger <unit> at <time>`, where the
trigger is `ghost-wispr-update.timer` for a run the timer started, and `none` for a run started by
hand. Read the update's lines on the Pi:

```bash
ssh ghost-wispr@ghost-wispr 'sudo -n journalctl _SYSTEMD_USER_UNIT=ghost-wispr-update.service --since yesterday -o cat'
```

Check what the Pi runs from a tailnet member device, in a Ghost Wispr checkout:

```bash
deploy/pi/check-deploy.sh
```

It checks the latest release, or with `--release COMMIT` the release of that commit. It reads the
release from GitHub, the recorder over Serve and the Pi over SSH, writes nothing on the Pi, and
prints `PASS`, `FAIL` or `UNKNOWN` for each of eight checks. `UNKNOWN` means that it could not read
the check's input. It exits 1 when one check is not `PASS`.

1. `/api/version` answers the release's commit.
2. Each model setting and `recording_rules` runs as the release's `ghost-wispr.yaml` gives it. A
   setting that the recorder applied from the local settings file is compared with that value, and
   the line names it. The recorder reports those settings in `/api/config` as `local_settings`; the
   check reads that report, not the file. A recorder with no such report gives `UNKNOWN` for checks
   2 and 3.
3. Each provider of that config, with those the local settings add or remove, signs in. Check 3
   still prints `FAIL` for a provider that did not sign in, with or without that report.
4. `/api/status` has no warning.
5. The timer started the run that printed `installed commit` for that commit: `FAIL` for a run
   started by hand.
6. The protected recordings, which no deploy step may change, still have the SHA-256 that
   `PI_PROTECTED_RECORDINGS` in `pi.env` lists for them.
7. The three provisioning files on the Pi and Serve's setting match the release.
8. journald runs the release's `journald-ghost-wispr.conf` ("The Pi's journal"): the running
   journald writes the journal on the card, and its own usage line reports the setting's limits.

To run an update by hand, start its unit, so the launcher's time limit applies and a start of the
timer joins it. The command returns when the run ends. Check 5 then fails for that install, which
no timer started.

```bash
ssh ghost-wispr@ghost-wispr 'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user start ghost-wispr-update.service'
```

Inspect the runtime:

```bash
ssh ghost-wispr@ghost-wispr 'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user status ghost-wispr.service'
ssh ghost-wispr@ghost-wispr 'curl -fsS http://127.0.0.1:8080/api/version'
ssh ghost-wispr@ghost-wispr 'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user list-timers ghost-wispr-update.timer'
```

### The release the Pi runs

The models step runs `provision.sh --models` from the release the Pi runs ("Enable models and Drive
sync"), which can be older than the latest release: a busy night, a held release or a failed install
leaves the Pi on an older one. When check 1 of `check-deploy.sh` passes, the Pi runs the latest
release, and the directory of "Provision", step 1, is that release. Otherwise, on the Pi as
`ghost-wispr`, download the release whose commit `/api/version` names:

<!-- runbook_blocks_test.sh: download-commit -->
```bash
c=$(curl -fsS http://127.0.0.1:8080/api/version | jq -er .commit) &&
t='' p=1 prev='' &&
while [ -z "$t" ]; do
  r=$(curl -fsS "https://api.github.com/repos/sjawhar/ghost-wispr/releases?per_page=100&page=$p") &&
    t=$(jq -r --arg c "$c" 'first(.[] | select(.target_commitish == $c) | .tag_name) // ""' <<<"$r") &&
    n=$(jq length <<<"$r") && first=$(jq -c '.[0]' <<<"$r") || break
  [ -z "$t" ] || break
  if [ "$n" -lt 100 ] || [ "$first" = "$prev" ]; then
    echo "no release names commit $c" >&2
    break
  fi
  prev=$first p=$((p + 1))
done &&
[ -n "$t" ] &&
d=$(mktemp -d) && cd "$d" &&
u="https://github.com/sjawhar/ghost-wispr/releases/download/$t" &&
curl -fsSLO "$u/ghost-wispr-pi-deploy.tar.gz" &&
curl -fsSLO "$u/ghost-wispr-pi-deploy.tar.gz.sha256" &&
sha256sum -c ghost-wispr-pi-deploy.tar.gz.sha256 &&
tar -xzf ghost-wispr-pi-deploy.tar.gz &&
cd ghost-wispr-pi-deploy
```

`sha256sum` must print `ghost-wispr-pi-deploy.tar.gz: OK`, and the shell is then in that release's
directory, in `/tmp`. The block reads GitHub's release list, newest first, 100 releases a page,
until a page holds the release of the commit, or holds fewer than 100 releases (the last page), or
repeats the page before it. When no release names the commit, it prints
`no release names commit <commit>` and stops before it makes a directory.

### Apply a provisioning change

On the Pi, download the release that carries the change, normally the latest ("Provision", step 1),
and run `./provision.sh` in its directory. On a provisioned Pi it does what step 5 of "Provision"
says: it writes no credential file and prints `credentials: same as pi.env renders`, or the names of
the fields that differ. It installs the launcher, the update unit and timer, and the release's
`update.sh`, `pi-lib.sh` and `pi.env`, starts the nightly update once, applies `serve.conf`, and
stops after "already joined".

The release can be newer than the one the Pi runs, as when it fixes a launcher, unit or timer that
kept the nightly update from installing it. The nightly update keeps `.prev` copies only of the set
that `deploy.verified` lists, and `provision.sh` installs its own release's files before it starts
the update. So when it would replace `update.sh`, `pi-lib.sh` or `pi.env`, and the installed files
are the set `deploy.verified` lists, `provision.sh` first copies that set and `.env` to their
`.prev` copies, and prints
`ghost-wispr provision: kept the set of commit <sha>, which the Pi runs, as its .prev copies, so a failed install of this release rolls back to it`.
A failed install of the newer release then rolls back to the release the Pi runs. When the installed
files are not that set, as after an install cut short, it prints
`ghost-wispr provision: the installed files are not the set /opt/ghost-wispr/deploy.verified lists (<file> differs), so its .prev copies stay as they are`:
those copies already hold the set verified last.

The models step is the one exception: `provision.sh --models` runs only from the release the Pi runs
("Enable models and Drive sync").

## The Pi's journal

The Pi keeps its journal on the card, in `/var/log/journal`, so the lines of a boot before the last
reboot are there to read. Raspberry Pi OS keeps it in `/run` alone: raspberrypi-sys-mods'
`40-rpi-volatile-storage.conf`, in `/usr/lib/systemd/journald.conf.d/`, sets `Storage=volatile`.
The nightly update installs the release's `journald-ghost-wispr.conf` as
`/etc/systemd/journald.conf.d/90-ghost-wispr.conf` ("The release and its deploy set"). journald
reads the drop-ins of `/etc`, `/run` and `/usr/lib` in the order of their file names, and a later
value wins, so `90-` overrides the vendor's `40-`. It sets `Storage=persistent`; `SplitMode=none`,
so `ghost-wispr`'s units log to the one system journal, as before; a cap of `SystemMaxUse=1G`,
about seven months at the rate of 2026-11; `SystemKeepFree=5G` for the recordings; files of
`SystemMaxFileSize=64M`; and journald's default `SyncIntervalSec=5m`: a longer interval writes the
card less, but loses more of the lines before a power cut.

journald itself reports what it runs. At its start, and at each rotation that
`journalctl --rotate` asks for, it logs from its own PID a usage line, "System Journal
(/var/log/journal/<machine-id>) is …, max …, … free." (`MESSAGE_ID`
`ec387f577b844b8fa948f33cad9a75e6`), whose fields name the journal it writes and the `SystemMaxUse`
and `SystemKeepFree` it read at its start; it reads its setting at no other time. After each install
or rollback, and on the current release too, the update reads the newest such line of this boot
from journald's PID, and compares it with the setting as `systemd-analyze cat-config` gives it.
When the journal no longer holds the line, as after journald deleted its oldest files under its
cap, the update asks for a rotation, which makes journald log one, and compares again. When the line
differs, or still is missing, the update restarts journald, flushes the journal and compares again;
an install whose journald still differs rolls back. So journald restarts only when it runs another
setting, as a restart can come during a recording. check 8 of `check-deploy.sh` fails when another
drop-in overrides one of the release's values, when the running journald has no journal on the
card open or has one in `/run`, or when its usage line differs from its setting. Neither reads a
clock or a file's change time: the Pi has no real-time clock, and network time steps its clock.
The line shows no `SplitMode`, `SystemMaxFileSize` or `SyncIntervalSec`; the update restarts
journald for any change of its setting's file. Boots before the first install of this setting are
gone.

When check 8 says journald has logged no usage line that the journal still holds, run
`sudo -n journalctl --rotate` on the Pi, which makes journald log one and starts new journal files,
and check again. `journalctl --flush` makes none: once the journal is flushed, it asks journald for
nothing.

List the boots the journal holds, then read the recorder's lines of the boot before this one, and
that boot's kernel lines (USB devices such as the Jabra):

```bash
ssh ghost-wispr@ghost-wispr 'sudo -n journalctl --list-boots'
ssh ghost-wispr@ghost-wispr 'sudo -n journalctl -b -1 _SYSTEMD_USER_UNIT=ghost-wispr.service -o cat'
ssh ghost-wispr@ghost-wispr 'sudo -n journalctl -b -1 -k'
```

The recorder is a unit of `ghost-wispr`'s user manager, so `-u ghost-wispr` finds none of its
lines: they carry `_SYSTEMD_USER_UNIT=ghost-wispr.service`.

## A release that changes config

A release carries its config. The nightly update installs the release's whole deploy set together
("Update and inspect"): the binary, `ghost-wispr.yaml`, `ghost-wispr.service`, the udev rule, the
logind setting, the journald setting and the rest of the set. So a release that adds, replaces or
removes a config key, such as `recording_rules`, `mic_device`, `envoy_hub_url` or a model provider,
needs no step of its own: merge it, and the Pi installs it in the first run of the night that finds
the recorder free. A new binary never starts on an old config, and an old binary never runs on a
new config. Settings saved on the page stay in `/opt/ghost-wispr/ghost-wispr.local.yaml`, which no
release changes ("Settings saved on the page").

The update restarts the recorder only while it is free. While a session or a call goes on, it
prints `ghost-wispr update: active session; leaving the current release in place` (or the call's
state), and a later run of the night tries again. When the new release does not answer its commit
and a status the update can read within 120 s, the update puts back the whole set that ran before
and prints `...; restored the previous release`. A later run tries the release again.

A setting in `/opt/ghost-wispr/.env` overrides the YAML. The office Pi can set the Jabra's Mute
button there, with `GHOST_WISPR_JABRA_MUTE_BUTTON` ("Pause and resume at the unit"). The nightly
update writes its own four lines of `.env` and keeps every other line of `.env` but those of
variables Ghost Wispr no longer reads, so that line stays through each release. The template's
`jabra_mute_button: true` applies while no such line and no saved setting sets the button.

A release that changes a provisioning file (the launcher, `ghost-wispr-update.service`,
`ghost-wispr-update.timer` or `serve.conf`) reaches the Pi only when a person runs that release's
`provision.sh` ("Update and inspect", "Apply a provisioning change"). Until then, each night's run
prints its drift line, and check 7 of `check-deploy.sh` fails.

The morning after the release publishes, check it from a tailnet member device, in a checkout:

```bash
deploy/pi/check-deploy.sh
```

Each of its eight checks must print `PASS` ("Update and inspect"). For a release that changes
`mic_device` or the Jabra's Mute button, also check the Pi: `/api/status` must hold no
`No microphone found` warning, and `capture_state` must be `capturing` or `paused`:

```bash
curl -fsS https://ghost-wispr.tail12ec1c.ts.net/api/status | jq '{capture_state, warnings}'
```

Then check the two values the recorder runs with. `/api/config` shows neither, so the block below
reads each as the recorder resolves it: `GHOST_WISPR_MIC_DEVICE` or `GHOST_WISPR_JABRA_MUTE_BUTTON`
in the running process's environment (from `.env` or its user manager), else the local settings
file `ghost-wispr.local.yaml`, else the installed `ghost-wispr.yaml`. It prints those two settings
alone, never the process's other variables, which hold the Pi's secrets. Its lines must read
`mic_device: J75` and `jabra_mute_button: true`, each with where its value comes from.

<!-- runbook_blocks_test.sh: running-settings -->
```bash
(source "${GHOST_WISPR_PI_ENV:-deploy/pi/files/pi.env}" &&
  ssh "ghost-wispr@$PI_HOST" 'bash -s' <<'EOF'
d=/opt/ghost-wispr
pid=$(XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user show -p MainPID --value ghost-wispr.service)
[ "${pid:-0}" != 0 ] || { echo 'ghost-wispr.service runs no process' >&2; exit 1; }
environment=$(tr '\0' '\n' <"/proc/$pid/environ") || exit 1
for setting in mic_device:GHOST_WISPR_MIC_DEVICE jabra_mute_button:GHOST_WISPR_JABRA_MUTE_BUTTON; do
  key=${setting%%:*} variable=${setting#*:}
  value=$(sed -n "s/^$variable=//p" <<<"$environment" | tail -n 1)
  from="$variable in the recorder's environment"
  if [ -n "$value" ] && [ "$key" = jabra_mute_button ]; then
    case ${value,,} in true | 1) value=true ;; *) value=false ;; esac
  fi
  if [ -z "$value" ]; then
    value=$(sed -n "s/^$key: *//p" "$d/ghost-wispr.local.yaml" 2>/dev/null) from=ghost-wispr.local.yaml
  fi
  if [ -z "$value" ]; then
    value=$(sed -n "s/^$key: *//p" "$d/ghost-wispr.yaml") from=ghost-wispr.yaml
  fi
  echo "$key: ${value:-unset} (from $from)"
done
EOF
)
```

When the new release answers its commit but check 2, 3 or 4 fails, revert the change on `main`. The
revert publishes a new release, which the nightly update installs that night, or at once when you
start the update by hand:

```bash
ssh ghost-wispr@ghost-wispr 'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user start ghost-wispr-update.service'
```

Do not restore the `.prev` copies by hand: the next run finds installed files that differ from the
set `deploy.verified` lists, and installs the latest release again.

## Settings saved on the page

A setting saved on the web UI's settings page goes to the local settings file,
`/opt/ghost-wispr/ghost-wispr.local.yaml`, never to `ghost-wispr.yaml`. Ghost Wispr reads that file
over the release's config (README, "Configuration"). A save writes only the settings it changes, and
never a value that `.env` gives, such as the Jabra's `GHOST_WISPR_JABRA_MUTE_BUTTON` line: once that
line is removed, the saved setting or the template applies. A setting saved back to the template's
value leaves the file, and the file goes when no setting is left. No release holds the file, and the
nightly update never changes it, so a saved setting stays through each release. `/api/config`
reports the settings the recorder applied from the file as `local_settings`, or that it did not
apply the file, and why. Check 2 of `check-deploy.sh` compares a setting that the recorder applied
from the file with that value, and names it.
Recording rules cannot be changed on the page.

To drop every saved setting, remove the file and restart the recorder:

```bash
ssh ghost-wispr@ghost-wispr 'rm -- /opt/ghost-wispr/ghost-wispr.local.yaml && XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user restart ghost-wispr.service'
```

The first install of a deploy set on a Pi, with no `/opt/ghost-wispr/deploy.verified`, replaces the
config that the Pi had, and with it each setting that an older build saved into `ghost-wispr.yaml`
before the local settings file existed. The update keeps that config as
`/opt/ghost-wispr/ghost-wispr.yaml.before-release-config`. Read a lost setting there, and save it
again on the page.

## The settings page's providers

The web UI's settings page lists the Pi's four providers, each with its API, how it signs in, the
roles that use it and whether it signed in when last checked (README, "The settings page and the
API"): `vertex` and `vertex-us` with the Pi's Google workload identity, `openai` with OpenAI
workload identity, and `deepgram` with its key from `GHOST_WISPR_DEEPGRAM_API_KEY`. Every provider
must show that it signed in. A check is kept for 5 minutes; `GET /api/providers?refresh=1` checks
every provider at once. The `deepgram` key is read-only (`auth.read_only: true` in the template):
the page shows no key field for it, only "This unit reads its key from its deployment. It cannot be
changed here.", and `PATCH /api/config` with its key answers 400 and saves nothing. The key comes
from Secret Manager, and a new version of it reaches the Pi as "The Pi's secrets" says.

## Recover a pending segment deletion

If `/api/status` names a recording with a pending segment deletion, do not issue another
delete for that conversation. First restore Drive connectivity and confirm the session
folder still contains its recordings. Then restart Ghost Wispr:

```bash
ssh ghost-wispr@ghost-wispr.tail12ec1c.ts.net \
  'XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user restart ghost-wispr.service'
```

The startup recovery verifies the recording hash and completes the splice. It then runs the
refinement and the summary of every segment deletion a stop cut off after its splice, since
the Drive replacement waits for both. When it succeeds, no audio-recovery warning remains for
that recording. If `/api/status` instead says refinement after segment deletion failed, audio
recovery is complete: repair batch transcription, then rerun refinement with
`POST /api/sessions/{id}/retry-refinement`. The warning lasts until refinement completes or
the service restarts; after a restart, check the session's refinement badge. If an
audio-recovery warning remains, preserve the named recording and contact the recorder
operator; do not remove any database row or audio file by hand.

## Sessions kept on this unit only

`/api/status` warns "N sessions are kept on this unit only, because their Drive folder is gone
or unreadable; retry sync once the folder is back, or, if its Drive folder was deleted on
purpose, remove the session from this unit" while any session is marked deleted on Drive and
still has its audio on the Pi. Its card says "Sync: deleted on Drive". Garbage collection never
frees that audio, so clear each such session one of two ways:

- The folder should be on Drive: restore it from the Drive trash, or fix the app's access to the
  drive, then press the session card's retry button (`POST /api/sessions/{id}/retry-sync`).
  The session syncs into its folder.
- The folder was deleted on purpose: remove the session from the unit with the card's
  "Delete from this unit; this unit holds the only copy" control, or
  `DELETE /api/sessions/{id}`. That deletes the session and its audio from the Pi for good.

If a segment of the session was deleted, that delete can answer 409 "delete session ID: this
session still has a deleted segment on Google Drive; delete it after its Drive files are
replaced". The segment deletion still owes the session's Drive folder new files without the
deleted words, and a folder in the Drive trash still holds the old ones. The sync sweep retries
the replacement every 5 minutes while Drive sync is on, but it cannot reach a folder in the
trash. To clear it:

1. In Google Drive, open the trash, find the session's folder (named for the session's date and
   title) and choose "Delete forever". If the folder should be on Drive after all, restore it
   instead: the sweeps then replace its files and sync the session, with no retry needed.
2. Wait for the next sweep (up to 5 minutes). It finds the folder gone, and the segment deletion
   owes nothing more. With `id` set to the session ID the 409 names, this prints `false`:

   ```bash
   ssh ghost-wispr@ghost-wispr "curl -fsS http://127.0.0.1:8080/api/sessions/$id | jq .session.drive_replace_pending"
   ```

3. Delete the session from the unit again.

The warning goes once no such session is left. The count is read again at each status request.

## Inject speech for acceptance

The rows that need speech (slice 2's A6 and A8, slice 3) can run on synthesized speech that
bypasses the microphone: speech played through the Jabra's own speaker does not reach its
recording, because its echo cancellation removes it. Ghost Wispr records only the sound card
`mic_device` names, so for the run point it at the ALSA loopback, and back afterwards. Run these
steps on the Pi as `ghost-wispr`, outside meetings, with no session active.

1. Load the loopback: `sudo modprobe snd-aloop`. `grep Loopback /proc/asound/cards` shows its card.
   While `mic_device: J75` applies, Ghost Wispr ignores that card.
2. Add `GHOST_WISPR_MIC_DEVICE=Loopback` to `/opt/ghost-wispr/.env`, which overrides the YAML, and
   restart `ghost-wispr.service`. Ghost Wispr then captures from the loopback's device 0, under the
   same light rule as on the Jabra.
3. Play each conversation into the loopback's device 1, whose sound comes out of device 0:
   `aplay -D plughw:CARD=Loopback,DEV=1 <conversation>.wav`.
4. Afterwards, remove the `GHOST_WISPR_MIC_DEVICE` line from `.env`, restart `ghost-wispr.service`,
   and unload the loopback: `sudo modprobe -r snd-aloop`. Then `/api/status` must show
   `capture_state` `capturing` (or `paused`) with no `No microphone found` warning: the Jabra is
   the microphone again.

## Measure GPT-Live's word timing

`ghost-wispr measure gptlive-timeline` checks the rule that decides when the voice record calls a
GPT-Live word heard (dispatch://INFRA-4592, slice S2, decisions D18 to D23) against where
GPT-Live's words really play in the audio stream it sends. The rule gives each word a window on
that stream from two anchors: the answer's first loud audio against the transcript's times
(`start_ms`, `end_ms`), and when the word's text arrived. The command scores each word with the
rule's own functions, the ones the voice runs (`internal/voice/gptlive/window.go`).

Run it on the Pi as `ghost-wispr`, outside meetings, with the unit paused and no session active.
It refuses otherwise. It reads `/api/status` again every 5 s from before it opens the session
until it prints its report, the session's opening and the transcription included, and stops,
closing its session, once that changes; a read still under way when the session ends counts, and
one more read comes before any audio goes to Deepgram. It opens a GPT-Live session as voice B
does (the provider and credential of `voice.gptlive.model`, and `voice.backend_model`), with no
functions, and a new one when a session stops answering (step 2). Its speaker is ALSA's `null`
PCM, so nothing plays in the room, and its only input is the questions. It sends GPT-Live's own
answers, and nothing of the room, to Deepgram's `nova-3` for their word times: prerecorded,
unpunctuated, out of Deepgram's Model Improvement Program, at the recorder's transcription
provider with its key.

1. Make the questions: WAV files of synthesized speech, as "Inject speech for acceptance" uses
   (the wake word, then the question), in 16 kHz mono 16-bit
   (`ffmpeg -i IN -ar 16000 -ac 1 -sample_fmt s16 OUT.wav`). Name each `NNN-<kind>.wav`: the kind
   is the part of the name after its first `-`, and a name with no `-` is a `list` question. The
   command plays them in name order, so the names set the order of the kinds. A question's answer
   is GPT-Live's loud audio after the question's audio ends: its reply to the wake word while the
   question plays ("Yep.") is not the answer. In the run of 2026-12-15 such a reply opened nearly
   every question.
   - `list`: "Wispr, name twelve different fruits, one after another." Short nouns, about 10 s
     apart. A list question plays once the answer before it has had 5 s with no loud frame (a
     20 ms frame that peaks at 1000 of 32767 or more).
   - `explain`: sentence answers with long words, such as "Wispr, explain in four sentences how a
     heat pump moves heat out of a house." Paced as `list`.
   - `web`: a question GPT-Live must search the web for: it says "one sec", then answers once the
     search is done, and the next question waits for that answer. While a search GPT-Live began
     after the question started (a Responses delegation, in `events.jsonl`) runs on, or no loud
     frame has ended since it ended, the answer is not over; after that it waits 5 s with no loud
     frame, as `list`. When a question's search has not answered 90 s after its audio, the
     command marks `search_timeout` in `questions.jsonl` (where on the stream it stopped
     waiting) and ends the session there, since the late answer could still come in it and
     would be taken for the next question's; the run goes on in a new session from the question
     after it (step 2).
   - `back`: a short follow-up, played once the answer before it has had 2 s with no loud frame
     (the voice's speech closed), so the answers come about 4 s apart. Put each right after a
     `list` question, and ask for new, different items of its kind: "Wispr, name six more
     different fruits, none you named already." Only new items are measured: in the run of
     2026-12-15, 25 `back` questions that asked to say the list again, to pick one, for a
     favourite or for one more example gave 38 measured words, since their answers repeated the
     list, gave one word, or opened with the same phrase ("I don't have personal favorites").
     When the answer before it goes on after the follow-up started (a pause inside that answer
     outlasted 2 s), it is recorded as `barge`: audio whose text continues that answer's run of
     transcript (the rule's runs: one run is one answer), text that came before the follow-up
     while it plays, or text with its `start_ms` and `end_ms` while it plays or after it. Text
     with no times shows nothing of whose answer it is, so the question stays `back`, whose
     unknown words are bounded; so does the reply to its own wake word, which comes on a
     timeline of its own.
   - `barge`: 4 s after its answer's first loud frame, the command plays `interrupt.wav`
     ("Wait, stop.", with no wake word), and the next question waits 5 s with no loud frame
     after that. A directory with a `barge` question and no `interrupt.wav` is refused (exit 2);
     `interrupt.wav` is never asked. Ask for a list GPT-Live speaks itself: "Wispr, name fifteen
     different kinds of tea, one after another." Only the words before the interrupt are its
     answer's. In the run of 2026-12-16, 23 of 25 `barge` questions that asked for a long
     account ("Tell me the history of jazz music.") got an acknowledgement ("Sure, I'll keep it
     concise.") and a search; `interrupt.wav` came in the silence after the acknowledgement,
     before the answer, and the 25 gave 99 measured words, 0 to 2 in most.

   Only a word that occurs once in its session is measured (step 4), so ask for answers whose
   words do not repeat, each question about a different thing, and never the same question
   twice.
2. Run it in the directory and with the environment the recorder has, as the speaker labels'
   measurement does:

   ```bash
   XDG_RUNTIME_DIR=/run/user/$(id -u) systemd-run --user --wait --pipe --quiet \
     --property=WorkingDirectory=/opt/ghost-wispr --property=EnvironmentFile=/opt/ghost-wispr/.env \
     /opt/ghost-wispr/ghost-wispr measure gptlive-timeline -questions "$HOME/gptlive-questions" -once -keep -out "$HOME/gptlive-run/keep"
   ```

   With `-once` it plays each question once and ends when the last answer has had 5 s with no
   loud frame. Without it, it plays them again from the first until `-minutes` (10) of answer
   audio, each answer from its first loud frame to its last, are measured; a question played
   twice repeats its answer's words, which are then not measured. It keeps in `-out` (a new
   temporary directory unless given, mode 0700) GPT-Live's stream (`primary.pcm`), its
   transcript (`transcript.jsonl`), the questions asked (`questions.jsonl`: each one's name,
   kind, where it started on the stream, where `interrupt.wav` started in a `barge` answer, and
   `search_timeout` for a `web` answer it stopped waiting for),
   GPT-Live's other server events,
   each with where it came on the stream (`events.jsonl`: the session's start, with when it
   expires, and its close, with why; each search's start and end; the context window's
   `usage_ratio`; and each notice and error), Deepgram's answers (`deepgram-regions.json`), each
   measured word's window (`windows.jsonl`), the run's check that GPT-Live's adapter counted the
   stream as the command did (`adapter-clock.json`), how many samples each delta of the stream
   held (`deltas.json`: GPT-Live's deltas are 100 ms, but at times one is not, as three in the
   run of 2026-12-16) and why the run stopped before its questions were done, if it did
   (`run-end.json`, marked final only once its last status read and interrupt check are over,
   after the transcription), and deletes them at the end unless `-keep` is given. The report's
   `primary stream` line names the deltas that were not 100 ms.

   GPT-Live can stop answering a session without closing it: the D23 run of 2026-12-15 went
   silent 3,305 s into its stream, with no error and no close. When three questions in a row
   get no answer within 30 s, the last three of `-once` included, GPT-Live closes the session,
   its connection is lost (twice in the run of 2026-12-16, 23 and 32 minutes into a session,
   with no `session.closed`), or its primary stream stops (a stream that brings nothing for
   30 s while an answer waits on it), the session ends. If it answered a question, the command
   closes it, opens a new GPT-Live session and asks again from the first question the old one
   left unanswered. A web question whose search timed out ends its session too, and the new one
   asks from the question after it. It keeps each new session's files, all but `run-end.json`,
   in `session-2`, `session-3` and on under `-out`, and in `run-end.json` why each session ended
   (`reopened`, with how a lost connection closed: "the session ended (gptlive: Live connection
   ended: websocket: close 1006 (abnormal closure))") and how many questions each asked
   (`asked`). A session that answered no question stops the run early, UNKNOWN, as the recorder
   leaving pause does, during a session or the transcription; Ctrl-C stops it too.

   With `-product` each session opens as the unit's voice opens GPT-Live, from the unit's own
   code, so that the run measures the stream a product session gets (the meeting voice's answers
   of 2026-12-17 sent their text seconds ahead of their audio, where the D23 runs' did not):
   it declares the functions the unit's config gives (Dispatch, Envoy), with the backend's
   instructions for them; its seed holds the conversation the run's earlier sessions saved and
   the room's words of the last two minutes of questions, as Deepgram hears each question, the
   one about to play included; and it is told at its open and at each wake that earlier results
   are held. The questions' words are asked for once the run reads the recorder's status, under
   the same guard as the session, and the status is read again before the first session opens;
   only a clip that plays is sent (`interrupt.wav` only when a `barge` question plays it). An
   answer that no back question follows ends its exchange once it has had 10 s with no loud
   frame: the session's audio is held, its input muted and the room's audio stops, as the unit's
   exchange ends. The next question unmutes it and tells it again. Every function call is
   refused, and nothing is written to Dispatch, Envoy or the record; the one read is Dispatch's
   project keys, as the unit reads them for `file_issue`'s description when its speaker is on.
   `product.json` keeps the functions declared, and the report's `sessions:` line says how the
   run opened its sessions. Either way, the report gives each answer's pacing (`pacing
   NN-<kind>.wav`): when its own text and its loud audio came, how long its text took to arrive
   over how long its audio is, how much loud audio came after its last text, the largest gap from
   the latest text of the session, the answer before's included, to its loud frames' ends, and
   the loud frames G-b fired on, as G-b reads the session's stream across answers, with how many
   of its measured words G-b made unknown; beside them, the loud frames the session's own G-b
   fired on and the words it made unknown, as its `voice delivery guard` lines count them, every
   word then undecided, measured or not: the measured count is only a lower bound (the D23p run's
   session logged `words=6` where the analysis counted 0 of 4). `guard.jsonl` keeps each firing
   of the session's own G-b; a run kept before it says "not recorded". The report gives each
   kind's pacing too (`pacing <kind>`).

   With `-product -burst` each exchange (a question and the back questions after it) has a
   session of its own, and its question reaches GPT-Live in one of two ways, in turn from the
   first exchange. The burst way sends it as the unit's tap does: the question plays into the
   unit's own `voice.Tap` in 250 ms microphone buffers; 1.29 s after its first word starts (the
   median delay from that word to the wake on the Pi's acceptance runs) the tap opens with the
   replay from that word, at most 2 s, and the session opens. GPT-Live gets the replay and what
   queued while it connected at once, then the room live. The real-time way opens the session
   first and plays the question into it in real time, through the tap as well. A back question
   plays live in its exchange's session, and its answer counts under that exchange's way. Each
   session's seed holds the room's words before its question. Add `-product -burst` to step 2's
   command, with `-once` or `-minutes`. A session that ends with its exchange is not a short end.
   The report gives each answer's way (`pacing NN-<kind>.wav (<kind>, burst)`), and each way's
   pacing over all sessions, in all and by kind (`all sessions: pacing burst`, `all sessions:
   pacing real time list`).

   With `-product -input-buffer 250ms` the run keeps one session, as `-product` does, with
   `-product`'s seed, and each exchange's room audio reaches GPT-Live in one of two ways, by
   exchange in pairs from the first (250 ms, 250 ms, 20 ms, 20 ms, and on). The 250 ms way sends
   it as the unit does: through the unit's own `voice.Tap`, written 250 ms at a time once that
   much has played, as the unit's microphone writes it, the tap opened with no replay at the
   exchange's wake and its frames going to the session's input until the exchange ends. The
   20 ms way sends `-product`'s 20 ms frames. The tap gives the session its live audio in 20 ms
   frames, one each 20 ms from each write, as the unit sends it since the run of 2026-12-18
   showed 250 ms appends make GPT-Live's text run ahead of its audio; so on the wire both ways
   are 20 ms appends, and the 250 ms way checks the unit's own path, 250 ms later. A back
   question takes its exchange's way.
   `-input-buffer` takes more than 20 ms and at most 1 s, in whole ms, and never with `-burst`.
   `product.json` keeps the buffer (`input_buffer_ms`) and `questions.jsonl` each question's way
   and exchange (`exchange`, from 0); `-score` reads UNKNOWN for a question whose way is not
   its exchange's, and for exchanges that do not run 0, 1, 2 and on, a back question staying in
   the exchange of the question before it. The report gives each answer's way, exchange,
   session and the session's age when its audio began (`pacing NN-<kind>.wav (<kind>, 250 ms;
   exchange 3, session 1 41.20 s old)`), each way's pacing with the session's own G-b, by kind,
   and after an exchange of each way in the same session (`pacing 250 ms after a 20 ms
   exchange`): if those differ from the way's own, one exchange's way changes the next one's
   pacing, and the two ways need sessions of their own. A session that ends short (a search that
   never answers, a lost connection) is followed by a new one, so the run goes on; its seed is
   new and its age starts again, so the report then says its ways' answers are of more than one
   session and gives each way's pacing in the first session alone (`pacing 250 ms in session
   1`).
3. Score a kept run again, with the same `systemd-run` line and this command in place of the
   last line:

   ```bash
   /opt/ghost-wispr/ghost-wispr measure gptlive-timeline -score "$HOME/gptlive-run/keep"
   ```

   `-score` opens no session, reads no `/api/status` and needs no paused recorder. It cuts each
   `primary.pcm` into the deltas `deltas.json` gives (100 ms each in a run kept before it), and a
   fragment that did not arrive at a delta's start makes the run UNKNOWN. It reads the kept
   files, of the run's directory and of each `session-2` and on under it, as many as
   `run-end.json` names; asks Deepgram only for what each `deepgram-regions.json` and
   `deepgram-relisten.json` do not hold (it writes them then) and for control (b); prints the
   same report and verdict; and writes
   each `windows.jsonl` again. It keeps what the live run saw that the kept files cannot show: a
   fault in `adapter-clock.json` FAILs the run again, a reason in `run-end.json` makes it UNKNOWN
   again, and a kept directory with no `adapter-clock.json`, no `run-end.json`, or a
   `run-end.json` not marked final (a run killed before it ended) reads UNKNOWN, since every
   window rests on the adapter's counts and a run cut short looks like a shorter run. A record
   not marked final comes first: such a run reads UNKNOWN even with a clock fault or a word
   outside its window. A kept directory with no `questions.jsonl`, from before the kinds, is one
   `list` question; its report leaves out what needs to know where each answer starts. A later
   session with no `questions.jsonl`, or a session whose `questions.jsonl` holds fewer or more
   questions than `run-end.json`'s `asked` says, reads UNKNOWN: a lost question would take its
   kind out of the verdict. So does a run kept by d11c3210, whose format no kept run uses: a
   `search_timeout` of `true`, which does not say where the run stopped waiting, or more than
   one session and no `asked`. One with no `events.jsonl`, from before it, reports no GPT-Live
   events.
4. Read the report. Each session is scored on its own stream: its words, their windows and its
   anchors are its own, since no anchor carries over to a new session (D15), and the verdict
   takes every session's words per kind. Each word Deepgram hears is matched to the transcript by
   its text alone. A word is measured only when its text occurs exactly once in its session's
   whole transcript and exactly once in all of Deepgram's words for that session: then the two
   can be nothing but each other, whatever their times, and a word whose audio lies far from its
   transcript times is still found. The matched pairs, in the transcript's order, must also be in
   Deepgram's order; when two pairs cross, one of them is a misheard word and nothing tells
   which, so both are dropped, and the report counts them. Every other word, "the" and any word
   two answers share, is not measured and decides nothing. A word with no `start_ms` or `end_ms`
   is not measured either. A word GPT-Live's transcript splits across deltas (" raind", "rops,")
   is one word. A measured word's audio is Deepgram's span for it less the silent frames at its
   ends, inside the speech Deepgram was given, never past Deepgram's span. A 20 ms frame is
   silent only when every sample in it is zero: GPT-Live pads with exact zeros, but its pauses
   inside a speech are not silent (in the run of 2026-12-15 the middle of its gaps of 100 ms to
   2 s peaked at 55, median, 195 at the 90th percentile and 852 at the 99th), as high as the quiet
   last sound of a word, so every frame that holds a nonzero sample stays in the word, loud or
   not. Deepgram pads a word over the silence beside it, even past the end of the audio it was
   given: in that run "cup" ran 2.44 s and "bandsaw" 1.94 s past their last loud frame, over a
   faint tail and then exact zeros, 1.94 s and 1.44 s past the end of the audio Deepgram was
   given, and past their windows; less the zeros, each lies inside its window. A matched word
   with only silence inside its span is not measured, and the report's matching line counts it.
   A word that would be covered, but whose remaining audio lies within one frame of the span of
   the Deepgram word before or after it (compared in samples), may hold only the edge of that
   neighbour's audio, where Deepgram's span missed the word's own: it is unknown ("only a
   neighbouring word's audio"), keeps its window but has no coverage, and does not count toward
   its kind's 100 words. The rule never takes a word whose own audio lies outside its window:
   that word FAILs, its neighbour's span over it or not. But Deepgram can leave a word out and
   stretch the next one's span over it: in the run of 2026-12-16 it heard "engine together" for
   "engine hum. Together", and gave "together" the audio of "hum" and the pause after it, 105 ms
   before its window. Such a word is unknown ("re-heard inside its window"), keeps its window but
   has no coverage, and does not count toward its kind's 100 words, only when both hold. First,
   the matching left a transcript word right before or after it unmatched, no retained pair
   holds it, and Deepgram heard it nowhere in the session (named in `omitted_beside` and in the
   report): a word dropped from the matching as crossing another, or as repeated, does not count.
   Second, Deepgram, given a wide clip alone (its span for the word widened by 1.5 s on each side,
   short of the retained matches beside it), hears the word itself there, its normalised text the
   same, exactly once, and that audio, moved back to the stream and less its silent ends, lies
   inside the word's window and more than one 20 ms frame from the clip's start and end. A frame
   the clip cuts keeps its part inside the clip, when that part holds sound: the clip's edges need
   not fall on frames. Nearer the edge, the clip cannot show whether the word's audio goes on
   past it. Any other hearing (not at all, twice, a homophone, a clipped, numeral or contracted
   form) leaves the word outside, and it FAILs. The re-listen, its clip,
   Deepgram's words there with their times, and the word re-timed are in the word's
   `windows.jsonl` line and the report; Deepgram's answer is kept with the SHA-256 of the clip in
   `deepgram-relisten.json`, and used again only for the same audio. Each measured word belongs to the
   question whose answer holds its audio, but for a word whose audio comes after a search timed
   out in its session: it belongs to the question whose search timed out and is unknown ("after
   a search timed out"), since nothing tells a late search's answer from a later question's own.

   The rule gives each measured word its window, and decides it as the voice would: unknown when
   it holds text at or after a reset of GPT-Live's transcript timeline (a `start_ms` below the
   one before it: every later word of the session is unknown, whatever window a later anchor
   gives it), or text with no `start_ms`, `end_ms` or `event_id`; when its answer had loud audio
   in the 300 ms before its first text arrived or no audio within 820 ms after it; when the audio
   ran more than 1,860 ms past the latest text before the word was decided (G-b); when its window
   holds audio of two of the voice's speeches; or when nothing in its window is loud; else heard.
   No word is decided before the stream has had 2 s with no loud frame and no text after its
   window (H2). The voice's holds and drops do not reach this
   command. For the run and for each kind, the report gives the measured words, those outside
   their windows and the unknown ones by reason; how long after each word's audio ends its
   window ends, and its decision with H2 (median, 90th percentile, max, min); and the largest gap
   from the latest text to a loud frame's end, against G-b's 1,860 ms. For the run it also gives
   the stream's length, the runs of transcript and their anchors (each run with none, and why),
   the questions asked and answered and any asked twice, the `web` questions in whose answers
   GPT-Live began a search and those it stopped waiting for, the longest run with no loud frame
   inside one answer against Z (2 s), each answer the voice split into two speeches, and how many
   of Deepgram's words were measured at the first five, the last five, the middle and the first
   word after a pause of at least 1,500 ms of each answer and speech. From `events.jsonl` it
   gives GPT-Live's events by type, when the session expires, its searches (created, ended,
   failed, never ended), the context window's last and highest `usage_ratio` and, when it fell
   after its highest (GPT-Live starts a replacement voice engine within the session past 0.90 of
   the window), how low and how many of the questions asked after the highest the session
   answered, each notice and error, and its close and why. With more than one session it gives
   each session's lines after its number, where on its stream and why each session it went on
   from ended, and the words of all of them per kind.

   It passes when every kind asked has at least 100 measured words, no measured word lies
   outside its window, and, but in `barge`, at most 2% of each kind's measured words are
   unknown. In a `barge` answer the interrupt is meant to make words unknown, so the report
   counts them and the verdict does not bound them. Before the verdict it runs its controls: the
   measured word closest to its window's start, and apart the one closest to its window's end,
   moved 100 ms past that bound must fail the same check that passes the run; and a copy of one
   speech with 1 s of zeros inserted after its third word must move Deepgram's later words by
   1 s and the earlier ones not at all, a word being where the loud frames inside its span lie,
   comparing only words that occur once in each of its two transcriptions and whose loud frames
   the zeros do not split, in either transcription. A trimmed edge moves by the whole silence
   between two words when Deepgram's boundary falls a frame into the next word in one
   transcription and not in the other: in the run of 2026-12-15 "arabic" moved 1,320 ms so. A
   word outside its window, or a voice whose count of the stream differs from the command's own,
   reads FAIL and names the kinds. A kind short of words or with too many
   unknown, a control that does not fail, or a run that stopped early reads UNKNOWN. A PASS is a
   result on the measured sample: it says `PASS (sample; ...)` and lists the answers, speeches
   and positions with no measured word.

   Control (a), the two words moved 100 ms past their windows' bounds, is what makes the check
   able to fail, so the report always gives its two lines (`control (a): ... by 100 ms: FAIL: ...`),
   live and in `-score`. When either move does not fail the check, the run reads `UNKNOWN: the
   coverage check cannot fail`, never PASS. A test keeps both: it breaks control (a) on purpose,
   its moves left on the bounds, and requires UNKNOWN live and in `-score`, and it requires the two
   lines in every report (`TestControlARunsAndABrokenOneNeverPasses`).

Post the report on dispatch://INFRA-7459.

### The mixed 60-minute run

The delivery change does not merge before this run passes, on the release that carries this
command (D23). Outside meetings:

1. Make 220 distinct questions, as step 1 says: 50 `list`, 50 `explain`, 30 `web`, 40 `back`
   (each right after a `list` question, asking for six more different items of its kind) and 50
   `barge` (each a list of a kind no other question names), interleaved in a fixed order of
   names, and `interrupt.wav`. A `back` answer of six new items gives about 5 measured words
   (the run of 2026-12-15 measured 480 words in its 50 `list` answers of twelve items): 40 of
   them about 190, and at least 100 even at half that rate. A `barge` answer gives the words of
   its first 4 s: the `list` answers of the runs of 2026-12-15 and 2026-12-16 held 2.3 to 4.4
   measured words there (3.1 on the mean, per session): 50 of them about 155, and at least 114 at
   the lowest session's rate. At about 26 s a question they take about 5,700 s; each `web`
   question adds the time its search takes (in the run of 2026-12-15, 10 of the 18 search
   answers that came began 8 to 37 s after their question).
2. Run step 2's command, with `-once -keep -out "$HOME/gptlive-run/keep"`, as a transient user
   unit so that it outlives the SSH session.
3. The run counts only when its stream is at least 3,600 s (`primary.pcm`'s bytes / 48,000, of
   the run's directory and each `session-N` in it, added up), every kind has at least 100
   measured words, and no question was asked twice in one session (each `questions.jsonl`; a
   question asked again in a new session, after the old one stopped answering, is not). Else it
   is UNKNOWN: run it again with more new questions.
4. Score it with step 3's `-score`: it must PASS.
5. Copy the kept directory, which holds only GPT-Live's answers to synthesized questions and the
   questions, to the workstation that holds the drift analysis, and run its
   `recommended.py --score DIR` on the directory and on each `session-N` in it. It scores the
   same files with its own matching and window code, sharing only Deepgram's answers, and must
   report 0 words outside their windows in every kind, the same measured and unknown words per
   kind as `-score`'s lines for that session (`session N: words ...`, or the report's own lines
   with one session), and every window within 1 ms of that directory's `windows.jsonl`.
6. Post both reports, per kind, with the delays with and without H2 and G-b's largest gap, on
   dispatch://INFRA-7459. A failure stops the delivery change: the rule's constants change only
   through a new analysis and the plan owner's decision.

## Turn on the meeting voice

The template turns the meeting voice on (`voice.enabled: true`; README, "Meeting voice") with
GPT-Live (`voice.engine: gptlive`): "Wispr, what is happening with …?" gets a chime, then GPT-Live
answers from Dispatch's record. GPT-Live signs in with the Pi's own Google identity, by OpenAI
workload identity (the `openai` provider). The settings page can pick Deepgram's Voice Agent
instead (`dgagent`), which signs in with the Pi's Deepgram key. The fifth recording rule tells the
room that a question sent to an agent leaves the unit.

The nightly update installs the template over the Pi's `ghost-wispr.yaml`, keeping only its shared
drive. It leaves `ghost-wispr.local.yaml`, where the settings page saves, as it is, and drops from
`.env` only the variables of removed settings. Voice A's `voice.engine: tts`, which this release
removed, runs as GPT-Live with a warning wherever it is set, and `concierge.dispatch_url` and
`concierge.envoy_url` in `ghost-wispr.local.yaml` are read as `voice.dispatch_url` and
`voice.envoy_url`, with a warning (README, "Removed settings"). After the update, `/api/config`
must show `"voice":{"enabled":true,"engine":"gptlive"}`.

1. Reach. The voice reads `voice.dispatch_url`, and registers the Pi's own Envoy session with the
   Envoy listener at `voice.envoy_url` while `voice.enabled` is on; the session closes when the
   voice turns off. Agents tell the meeting something through that session (README, "Agents that
   speak up"). The Pi reaches neither service until the tailnet grant of dispatch://INFRA-4617 is
   applied; without reach the voice reports it cannot connect, and the Envoy session retries
   without a restart. The template
   sets `envoy_enabled: true`, and `envoy_hub_url` and `voice.envoy_url` to the hub's listener.
   A `.env` line overrides the YAML, so the nightly update refuses to install a release, new secrets
   or a renewed certificate, and the models step (`provision.sh --models`) refuses and changes
   nothing, while a line of the Pi's `.env` could set `GHOST_WISPR_ENVOY_ENABLED`,
   `GHOST_WISPR_ENVOY_HUB_URL` or
   `GHOST_WISPR_VOICE_ENVOY_URL`, or `GHOST_WISPR_CONFIG`, which would have the recorder load
   another file than the installed config and so replace every setting, Envoy's included: a line
   that, past leading space and an `export`, starts with the name and `=`, where a carriage return
   ends a line as a line feed does, as systemd reads `.env`. Each refuses the same way while
   `ghost-wispr`'s user manager sets one of them in its own environment
   (`systemctl --user set-environment` or `import-environment`, an `environment.d` file,
   `DefaultEnvironment=`, the manager's own start-up environment), which the recorder inherits: it
   reads the names from `systemctl --user show-environment`, and refuses too when it cannot read
   that environment or reads an empty one. A variable from `set-environment` or `import-environment`
   goes with `systemctl --user unset-environment NAME`; one from an `environment.d` or `user.conf`
   line goes once you remove the line and run `systemctl --user daemon-reload`; one from the
   manager's start-up environment (`/etc/environment`, a `user@.service` drop-in) goes once you
   remove it and restart `user@<uid>.service`. Each reloads the manager before it reads, so a newly
   written `environment.d` line counts. `provision.sh` refuses the same way while the manager's
   environment sets one of them, before it changes anything. The models step and `provision.sh`
   name `GHOST_WISPR_CONFIG` first, with why; the nightly update names each variable it found.
   `GHOST_WISPR_ENVOY_BROKER_URL` is not one of them: it overrides no setting of the config, and a
   line of `.env` is where the Pi gets it ("Give the recorder its broker").
   The refresh at each start of the recorder (`update.sh secrets`) still writes the four lines of
   `.env`. While a config names a hub with Envoy off, the web page shows a notice
   under the warnings, and `/api/status` gives it in `notices`, never in `warnings`, which check 4
   of `check-deploy.sh` needs empty: no session event goes to the hub, each completed summary waits
   until Envoy is on again, and, with no `voice.envoy_url`, the voice cannot reach an agent and no
   agent can reach the meeting.
2. The Pi's Dispatch token: a no-scope agent token, never a person's, which the nightly update
   reads from Secret Manager into `.env` as `GHOST_WISPR_DISPATCH_TOKEN`. "The Pi's secrets" says
   how to replace it, and how to check that the Pi runs with the secret's latest version. Without
   it the voice gets no Dispatch function, so it can neither read nor write Dispatch.
3. After the deploy, `/api/status` must hold no `voice` warning, and the running process must
   have logged `voice: ready (wake phrases ["Wispr" "Ghost Wispr"]; ...)`; once the voice is on,
   it logs `envoy: session is open` too. The service writes JSON records, so the journal holds
   the first with its quotes escaped, `voice: ready (wake phrases [\"Wispr\" \"Ghost Wispr\"]; ...)`,
   and it keeps the lines of the processes before the deploy. This prints the `message` of each
   record the running process wrote, its quotes decoded:

   ```bash
   ssh ghost-wispr@ghost-wispr 'pid=$(XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user show -p MainPID --value ghost-wispr.service) &&
     sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service _PID="$pid" -o cat | jq -R -r "fromjson? | .message // empty"'
   ```

   The voice reads `voice.enabled` and `voice.engine` at each wake, so the journal names no
   voice: `/api/config` shows which one answers, `"voice":{"enabled":true,"engine":"gptlive"}` for
   GPT-Live and `"engine":"dgagent"` for Deepgram's Voice Agent.

## Accept the meeting voice

`deploy/pi/accept-voice.sh` checks the meeting voice, GPT-Live and Deepgram's Voice Agent, on the
Pi. Most of its steps run on the loopback, so nothing plays in the room and nothing of the room is
recorded; measurement 1 (point 8) is the one step of the driver that records the room, with no
person at the Pi and the light red while it records, and the takes of point 9 record it through the
unit. For the takes, tell the people in the room that a test recording is running; nobody has to
agree to it. The Pi's release does not hold the driver, so copy it
to the Pi from a tailnet member device, in a checkout of the commit the Pi runs (its
`/api/version`), with `recording-times.awk` and `pi-lib.sh`, which the driver reads beside itself
(each `.env` it writes, and the restore's, goes in place with `pi-lib.sh`'s `durable_rename`, in the
mode the `.env` has: "The release and its deploy set"):

```bash
d=$(ssh ghost-wispr@ghost-wispr 'mktemp -d') &&
scp deploy/pi/accept-voice.sh deploy/pi/recording-times.awk deploy/pi/pi-lib.sh "ghost-wispr@ghost-wispr:$d/" &&
printf '%s\n' "$d"
```

Run the steps below on the Pi as `ghost-wispr`, in the directory that the block printed, outside
meetings, with the unit paused and no session active. The driver needs `curl`, `jq` and `python3`
on the Pi, and refuses when one is missing. Remove the directory afterwards
(`ssh ghost-wispr@ghost-wispr "rm -r -- '$d'"`).

1. `sudo modprobe snd-aloop`, as in "Inject speech for acceptance".
2. Make WAV clips of a short question, "Wispr, count slowly from one to twenty", a web question
   such as "Wispr, search the web for today's weather in Reykjavik", and "Wispr, go ahead", using
   any text-to-speech engine. The counting answer must last more than 5 seconds.
3. `bash accept-voice.sh --question question.wav --second-question count.wav`. It switches `.env`
   to the loopback (microphone `Loopback`, speaker `plughw:CARD=Loopback,DEV=0,SUBDEV=1`, voice on)
   and to GPT-Live on the exchange loop (`GHOST_WISPR_VOICE_ENGINE=gptlive`), restarts the service,
   resumes, plays the question in, and records the speaker's side. It prints one `PASS` or `FAIL`
   line for each of `voice_wake`, `voice_exchange_started` (once GPT-Live's session opened or
   unmuted and the exchange had its recording session, timed from `voice_wake`) and `voice_spoken`
   on `/ws` (session id only, no words), the chime after the wake (at most 400 ms) and the speech
   after the question (at most 3000 ms). The wake is the timing log's `wake_heard`, and a `NOTE`
   line says how long after it `voice_wake` came: a build up to 6e44ac48 sent the `voice_wake` of an
   exchange that starts its recording session only once that session started, a second or more
   after the chime. On a build that logs no `wake_heard`, the chime is timed from `voice_wake`. The
   speech is the first separate sound after the chime, which can come before
   `voice_exchange_started`. A sound longer than the 240 ms wake PCM, or a `first_audio` line no
   later than the chime's possible end, makes speech timing `UNKNOWN`: the chime may contain
   speech. If there is no `first_audio` line, a `NOTE` says the recording cannot reveal speech
   wholly inside the chime.

   It then polls the first exchange's record for confirmed words, waits for that exchange to end,
   and pauses at the next answer's onset. The pause must reach the voice within 700 ms of
   `first_audio`; the cut words must be uncertain, not said. A row under said fails at any read.
   The record is judged on a read begun after the service's `delivery_settled` timing line for
   that recording session and exchange: the service logs one once each conversation's said and
   heard rows are written and decided, naming the conversation's exchanges and whether every
   delivery write was stored. The line does not cover tool rows, call statuses or agent replies.
   With no such line within 30 s, or one that says a delivery write was lost, the step reports
   `UNKNOWN`; a row still pending then fails. A late pause or no words gives `UNKNOWN`. Before
   updating to a release with delivery confirmation, run the same command against the installed
   release: its pause control must fail. If it passes, the control has not demonstrated the fault.
   The exchange step does not take `--go-ahead`; the `late-answer` and `ask-agent` steps check held
   results.

   The other record checks each run one step:

   ```bash
   bash accept-voice.sh --step late-answer --question weather.wav --go-ahead go-ahead.wav
   bash accept-voice.sh --step wake-text --question weather.wav --go-ahead go-ahead.wav
   bash accept-voice.sh --step write-acts --project SCRATCH --script writes.json
   ```

   `late-answer` asks the web question once. It checks that the answer is held after the exchange
   ends, plays after the go-ahead, and remains under held with its held flag cleared after pause
   ends the recording session. The answer is the held row of the question's exchange in the voice
   record. Its `voice_answer_ready` names only the recording session, so the step takes every ready
   of the session as the answer's when the record holds no agent reply and no held words of another
   exchange; otherwise it reports `UNKNOWN`. An acknowledgement inside the exchange is not the
   answer. If the backend answered inside the exchange and held no answer within
   `--answer-timeout`, the step reports `UNKNOWN`: run it again. A second question in the same
   recording session could meet the first one's answer, arriving after its deadline.

   `wake-text` reads what the unit told the voice at a wake, from the `wake_told` line the unit
   writes for every wake it told (README, "wake_told"). It runs one recording session for each of
   the three states, on GPT-Live: a new session, whose wake finds nothing held; the web question
   again, whose late answer it waits for until the record holds it under `held` and decided, and
   then `--go-ahead`; and the same question again, with `--go-ahead` as soon as the record holds the
   answer under `uncertain` and pending, which cuts it. In each state it reads the lines of that
   state's session from the start of the clip that woke the voice: `voice_wake` is stamped as the
   unit broadcasts it and the line as the telling ends, so neither is reliably the older. The line
   must name `gptlive` and the text the state calls for (`nothing-held`, `held`, `held`: the cut
   answer is still a held result to the unit, though the page shows it under `uncertain`). Its count
   must be 0 in the new session and 1 where the answer waits; 0, more than the rows of words in the
   record, or no count fails there. A wake with no line fails, also when the journal holds no timing
   line at all. A right unit can fail so: before you call it a fault of the unit, look in its log
   for `voice: tell the voice:` and `voice: read the held results to tell the voice:`, which say why
   the telling failed. Then look in the whole journal, with no `-u`, for `Suppressed N messages
   from`: journald dropped lines, which the step does not see, so it says `FAIL` and not `UNKNOWN`.
   For a user unit journald can name `user@UID.service` there. The step prints that text and that
   count, and no word of the room. It reports `UNKNOWN`, with the reason, where it cannot judge: no
   late answer came, a state went on in the session before it, the answer came inside the exchange,
   the record held words in the new session or another result beside the answer, a part of the cut
   answer was decided at the first read that held it or at the first read begun after its wake's
   line, a second wake came after the clip, the journal dropped lines, or the line's count is above
   1 and not above the rows of words. The voice can give one answer as several speeches, each a held
   result of its own, and the record does not say which speech a row is of. It resumes capture as
   test spans, so its sessions never leave the unit, and its exit deletes them; it refuses a build
   without test sessions before it changes anything.

   `write-acts` needs a scratch Dispatch project and this JSON fixture, with paths relative to the
   fixture. The clips after `file` refer to the issue that clip creates. Use the same scratch issue
   and distinctive text in each clip:

   ```json
   {
     "file": {"clip": "file.wav", "title": "Voice acceptance bridge", "text": "paper bridge marker"},
     "notes": {"clip": "notes.wav", "text": "meeting summary marker"},
     "ask": {"clip": "ask.wav", "text": "ask marker", "asked_of": "reader@example.invalid"},
     "comment": {"clip": "comment.wav", "text": "comment marker"},
     "undo": {"clip": "undo.wav"}
   }
   ```

   Replace the recipient and project with a real person and a scratch project. Each write runs at
   once: for each clip the driver waits for the write's record row to leave `held`, fails on any
   status but `ok`, and reads the result back from Dispatch.
4. Whatever the result, and on Ctrl-C, it pauses capture, stops the service, writes `.env` back
   byte for byte and the saved capture state it read, starts the service and checks it reads paused.
   With `--unit` ("Run a pull request's build") it does none of that: it puts capture back through
   the API alone, and checks that `.env` and the unit's process are as it found them.
   Then unload the loopback: `sudo modprobe -r snd-aloop`.
5. Each other check runs one step: `bash accept-voice.sh --step NAME ...`; `--help` lists the steps
   and what each needs. `exchange` and `ask-agent` run on GPT-Live, `pause-closes-vendors` on each
   voice its `--engine` names (both by default), `write-acts` on the one voice its `--engine` names
   (GPT-Live by default), and `wake-sound` and `playback-cancel` on the voice the unit's settings
   pick. They need more inputs than the question:
   - for `wake-sound`, `playback-cancel`, `ask-agent` and `pause-closes-vendors`, a USB microphone
     about 30 cm from the Jabra, named by `--rig-mic` (such as `plughw:CARD=Mic,DEV=0`). These
     steps play through the Jabra, so run them with the room empty. The step asks you to confirm
     that, measures the room and sets its sound threshold 10 dB above the room's peak;
   - for `ask-agent`, a question WAV that asks "Ghost Wispr test agent", a `--go-ahead` WAV of
     "Wispr, go ahead", which asks for a held result, and `--request-words` containing words from
     that question. The step opens its own test agent, checks the message and reply, LED 2 and
     answer sound, then checks an unsolicited message from the test agent;
   - for `write-acts`, a scratch Dispatch project (`--project KEY`) and its JSON fixture of spoken
     clips (`--script FILE`); it writes only to that project, and `--help` gives the fixture's
     fields.

   `reach` writes nothing on the unit, and `agent-send-state` sends it one message and writes
   nothing; the others restore it as in point 4. `agent-send-state` needs no clip and no rig
   microphone: it opens a test Envoy session (`ghost-wispr agent-probe`), sends the voice one
   message from it, and reads the state Envoy gives that sender. The state must be `connected`
   with the recipient state `live`, and the voice must then tell the test session that nobody
   heard the message. Run it outside a meeting: while one records, the voice holds the message,
   so the step refuses.

   The check's negative control runs on the same release:
   `bash accept-voice.sh --step agent-send-state --control not-live`. It makes the check's reads,
   reads the unit again, then stops `ghost-wispr.service`, so that no process of the voice holds
   its Envoy session, and sends the same message. Envoy then answers something other than the state
   `connected` with the recipient state `live` (the hub answers `stopped` when no process of the
   recipient holds its subscription). The control passes only on the check's own line
   `FAIL: agent-send-state: Envoy answered the sender state ...` that names that state, and it
   exits 1. A `PASS` on Envoy's answer there means that the step does not read the state, and the
   control prints `UNKNOWN` and exits 2. The control waits for no notice, as no voice runs to send
   one. It refuses unless the unit is paused with a saved capture state of 1 or 2, and changes
   nothing if the unit changed between its reads and the stop. Its exit, also on Ctrl-C, starts
   the unit again and checks that it reads paused, in the capture state and with the saved capture
   state it found, and that the voice's Envoy session is live again; each check prints a
   `restore:` line. Exit 1 also follows a refusal, a usage error or a `FAIL: restore:` line, so read
   the lines: the control passed only with the state-naming `FAIL` line and every `restore:` line
   `PASS`.
   With `--unit` it prints `UNKNOWN` before any change, as the driver never stops a pull request's
   build.

   `reach` runs its
   control first: the Dispatch, Envoy hub and NATS probes each read the lowest loopback port that
   `ss -ltn` shows nothing listens on, and the registry probe asks the hub for a fresh random
   session id that it does not hold. Each must report the failure, in a `PASS` line. A probe that
   reports success there reports success whatever it reads, so it is blind: the step prints
   `UNKNOWN` naming it, makes none of its real reads, and exits 2.

   `playback-cancel` starts with `ghost-wispr play-sound wake` and `ghost-wispr play-sound start`,
   which each play that sound once on the speaker as the unit plays it and return once the
   speaker's stream has closed. A second of quiet separates the two calibration windows;
   the wake window ends halfway through that quiet, before the start sound's capture uncertainty.
   How long the rig hears each sound alone is the step's calibration, and a chime, or the start
   sound, after a stop may be heard at most 20 ms longer. Each stop is a
   `POST /api/pause` during the answer, which cancels the speaker's output; 1.5 s later the step
   resumes capture, and the resume plays the start sound, which the step tells apart by its
   calibration and does not count as audio of the cancelled answer. Before the next question, the
   step waits through the start sound's 500 ms start window, its calibration command's duration,
   and another second of quiet. This keeps the next question's chime separate from the start sound.
   A start sound that cannot be identified makes the result `UNKNOWN` unless other audio proves a leak.
   The steps that read the service's log lines (the voice timing lines, the speaker's stream and
   underrun lines) read the system journal with
   `sudo -n journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service _PID=<MainPID> --boot=0`, the
   running process's lines in the current boot: the Pi keeps no user journal, and a process ID can
   recur after a reboot. The underrun check reports UNKNOWN if its journal read fails. The voice
   writes its timing lines through a queue that drops lines when it holds 1,024 and then logs
   `voice: journal dropped N lines`; with that line in the run's journal, every check of the voice
   timing lines (`delivery_settled`, the exchange and talk timings) reports UNKNOWN,
   naming the count, rather than judge a partial set. The windows
   and thresholds of the rig steps are not yet calibrated: the first run on the Pi calibrates them.
   The driver reads each recording itself, with Python's `wave` module, in exact sample indices at
   any length; it needs no ffmpeg, whose printed times are good only to 10 ms past 1000 s.
   Every time the rig steps take from a recording lies between two bounds. The late bound comes
   from the anchors that tie the file to the Pi's clock, and is late by however late the driver
   read them. The early bound comes from the recording's start: the driver's last read of the
   file's size before arecord wrote its header, since arecord writes its whole header before the
   read that starts its capture. It is early by up to the time between two reads (10 ms on an idle
   Pi), the time arecord took from its header to its first read, and up to 400 ppm of the time into
   the recording. A read of the size that fails moves the start nowhere. When `/proc/asound` shows
   the capture substream arecord holds, every read of the size also bounds the times after it from
   below, while continuity holds: arecord reports no overrun and no suspend (it runs without `-q`,
   so that it prints both, and with `LC_ALL=C`, so that it prints them in the English the driver
   reads whatever the caller's locale), and each read of the size is followed by a read of the substream's
   state that shows it `RUNNING`, from the `trigger_time` of the first such read. arecord may not
   live to report an overrun, as when the step stops it in a stalled write and it closes the
   substream, and the kernel sets `trigger_time` at every start, stop, suspend and resume. It is
   compared exactly, as the kernel prints it: whole seconds (no leading zero, within signed 64
   bits) and nine digits of nanoseconds. A state read that shows anything else, another trigger,
   or no `trigger_time` in that form (which can show no restart) turns this bound off for the
   whole recording. The first `trigger_time` counts only for samples of its own run, so before the
   first samples every read of the size is preceded by a state read too, and each must show no
   substream, one never started (`trigger_time` 0, as the kernel shows it before the first start),
   or `RUNNING` from the trigger the first anchor's read shows; and samples that land before the
   sampler knows arecord's process, and so before it can read the state at all, turn the bound off
   too. A restart that lands between the last read that found no sample and the state read before
   the next stays unseen; it needs a start, a 10 ms chunk, a stall past the buffer (40 ms) and a new
   start within it, so it needs the sampler about 40 ms late for one of its reads 10 ms apart, and
   arecord's overrun line still turns the bound off there whenever arecord lives to print it.
   No substream at all is arecord closing its capture as it ends, which it does after its last
   write: it turns the bound off only if the file grows after it. A sample not yet in the file was
   captured at most two periods and the buffer before (61 ms with arecord's 40 ms buffer and 10 ms
   periods). That includes 1 ms for the interrupt that delivers a period, an assumption about the
   Pi, not a measured bound. That holds only for a sample that reaches the file, so a read that
   finds the whole file bounds nothing: arecord rewrites its header and closes the file before it
   closes its capture, and the substream can show it running after its last write. The size
   read is the file's length, never arecord's offset in it: arecord seeks back to rewrite the
   header as it ends, and a read that finds only the header counts only before the first sample.
   The recording shows every sound that starts before its end's early bound, which the start plus
   its length gives, or a read that found fewer samples than the file holds, whichever is later;
   and a silence's length is never longer than its length in the file.
   Every check passes or fails only when its verdict holds for every time between the bounds, and
   otherwise reports UNKNOWN with how late the recording's times may be. `playback-cancel` passes a
   stop when the late time of its tail is within 20 ms, and fails it when even the early time is
   over. `wake-sound` and the exchange step's chime and speech pass a delay when its late bound is
   within the bound, and fail it when its early bound is over.
   So an arecord slow to open its device makes no time early, and one held back between its header
   and its first read makes no time early by more than those 61 ms, unless it overran or the
   substream is not shown: then these steps can read UNKNOWN.
   The clips the driver plays are timed the same way. A clip begins no earlier than when the
   driver starts `aplay`, and ends no later than when `aplay` returns, since `aplay` returns only
   after it drains the clip. Its WAV length gives the other bound of each: the clip begins no later
   than its length before `aplay` returned, and ends no earlier than its length after `aplay` began.
   So the clips must be WAV files. A delay from a clip's end, such as the exchange step's speech,
   lies between the two. `aplay`'s own start and exit on a loaded Pi widen the bounds and can make
   these checks UNKNOWN.
   Every time the driver compares is on the Pi's monotonic clock (`CLOCK_MONOTONIC`): its own,
   read by a Python process, and the voice's, which each timing line, `/ws` voice event and test
   agent step carries as `at_mono_ns`. A step of the system clock (an NTP step, `settimeofday`)
   moves none of them, so it changes no verdict. The driver uses the wall clock only for
   journalctl's `--since`. A build whose events lack `at_mono_ns` reads UNKNOWN.
   The rig's times are when each sound reached the rig microphone. A USB microphone captures a
   sound about 1 to 2 ms after it arrives: its converter's filter and the USB audio class transfer,
   which moves audio in 1 ms frames. The driver allows 2 ms for that delay: every early bound comes
   2 ms earlier, and every silence's lower bound 2 ms shorter. So a time within 2 ms of a bound reads
   UNKNOWN: words that begin less than 2 ms after the end of the go-ahead do not pass `ask-agent`,
   and a playback-cancel tail that may be 18 to 20 ms is not a FAIL. The 2 ms is an assumption about
   the rig, not a measured bound. A microphone slower than that can make an early bound late by the
   difference.
   `playback-cancel` also checks that nothing starts after the next question's chime before its
   answer can be heard. The service logs an `audible` timing line as each sound on the chime or the
   voice starts: when its first sample left the speaker's buffer, by the stream's own account (its
   delay, read while it runs, with the clock read around it), how much earlier a resampled voice can
   sound (its filter's span), how far off the time can be, and the disruptions (replays, underruns,
   failures) the speaker had had. The rig hears both sounds a latency after that, the same for both,
   so the earliest the answer can be heard is the chime's onset in the same recording plus the time
   between their audible lines, counted in samples. A leak that starts within about 9 ms of the
   answer is not told apart from it: 6 ms for the chime's 5 ms attack, 1 ms for each audible line,
   about 1.4 ms for the voice's filter, and 200 ppm. The 1 ms is an assumption about the USB speaker,
   which moves audio in 1 ms frames, not a measured bound. A disruption between the two lines can
   make the chime play later than its line says, so the check then falls back to the answer's
   `first_audio`, with a NOTE, as it does for a build without the lines: a leak within the speaker's
   queue before `first_audio`, about 40 ms, is then not seen. After an overrun the recording's
   times may not tell which of two sounds near the chime is the chime. The check leaves out the
   resume's start sound, including a sound that may start in its window when it cannot be identified.
   Of the remaining sounds, only the chime may precede the next answer, so two that each end more
   than 20 ms after the stop and start before the answer's `first_audio` fail the stop: one is audio
   of the cancelled answer, whichever is the chime.
6. Two steps check the three capture states and the paused listener, with the
   listener turned on for the run only (`GHOST_WISPR_VOICE_PAUSED_LISTENER=true`, beside the
   voice). Both keep the microphone on the loopback, so the listener hears only what the step plays
   in, and the room is never captured. Before its first pause, each waits up to `--event-timeout`
   for `/api/status` to read `listener_ready` true: a pause before the spotter has loaded and the
   Jabra's button is attached closes the microphone, which then stays closed. A listener not ready
   in that time, or a build whose `/api/status` does not say, makes the step `UNKNOWN`. The steps:
   - `--step states --phrase start.wav --speech stop.wav` needs a person at the Pi. It moves the
     unit through every cell of the control table with the page's controls, `POST /api/close`,
     the phrase played in, and the person's presses of the power button and the Jabra's mute
     button, which it asks for on the terminal. After each move it reads `/api/status`, the light
     (`ghost-wispr light-state`), the saved state, whether the loopback's capture device is open,
     and asks the person whether the Jabra's ring shows Muted. In listening it checks that the
     service holds no socket to Deepgram or OpenAI, by the certificate each port-443 peer serves,
     and that its sockets to the Envoy hub send at most 2048 bytes while `--speech` plays for
     `--hub-seconds`. It also reads `LimitCORE=0` and `MemorySwapMax=0` from the unit.
   - `--step listener-cpu --speech speech.wav` reads the whole process's CPU time from
     `/proc/<MainPID>/stat` for `--cpu-seconds` (600 by default) in listening and again in closed,
     each quiet and with `--speech` played in, and passes when the listener's share of one core is
     at most 25 % in both. `--threads 4` runs the spotter on four threads: the check's control,
     whose reading must be at least twice the one-thread reading.

   The control of `states` (check c-states-pi) runs the step on a build that records with a light
   that is not red: the branch `INFRA-7461-m-states-control`, never merged, whose recorder lights
   LED 1 at (200, 0, 0) while it records and accepts that colour back. Run steps 1 to 3 and 5 from a
   tailnet member device, in a checkout, with `gh` signed in, as "Run a pull request's build" says,
   and the driver on the Pi, with a person there:

   1. Open a draft pull request of the branch, only so that the Release workflow builds it:

      ```bash
      gh pr create -R sjawhar/ghost-wispr --draft --head INFRA-7461-m-states-control \
        --title 'control build, never merge: the recorder lights 200,0,0 while it records' \
        --body 'The control of check c-states-pi, opened for its Release run alone. Never merge.'
      ```

      Wait for its Release run to succeed; its `databaseId` is `RUN_ID`:

      ```bash
      gh run list -R sjawhar/ghost-wispr --workflow release.yml --branch INFRA-7461-m-states-control \
        --limit 1 --json databaseId,conclusion,headSha
      ```

   2. The control's own control: start the build with every setting the step needs but one, the
      loopback microphone. Its microphone is set to the Jabra (`J75`, the card `mic_device` names),
      which the build's own settings give over the Pi's `.env`, so a loopback setting the unit would
      inherit from `.env` cannot satisfy the step:

      <!-- accept_voice_test.sh: states-own-control -->

      ```bash
      deploy/pi/branch-run.sh RUN_ID --env GHOST_WISPR_MIC_DEVICE=J75 \
        --env GHOST_WISPR_VOICE_PAUSED_LISTENER=true --env GHOST_WISPR_VOICE_ENABLED=true \
        --env GHOST_WISPR_VOICE_PAUSED_LISTENER_THREADS=1
      ```

      On the Pi, in the driver's directory, with a person there to answer its first question:

      ```bash
      bash accept-voice.sh --step states --phrase start.wav --speech stop.wav --unit ghost-wispr-branch.service
      ```

      It must print one `UNKNOWN` line, naming `GHOST_WISPR_MIC_DEVICE=Loopback`, and exit 2 with
      nothing changed. Any other result means the driver does not check the build's settings, and
      the run in step 4 would show nothing: stop there. End the unit, as "Run a pull request's
      build" says (`systemctl --user stop ghost-wispr-branch.service`).
   3. Start the build with every setting the step needs, exactly these four, the microphone now the
      loopback (with `--threads N`, the last is `GHOST_WISPR_VOICE_PAUSED_LISTENER_THREADS=N`):

      ```bash
      deploy/pi/branch-run.sh RUN_ID --env GHOST_WISPR_MIC_DEVICE=Loopback \
        --env GHOST_WISPR_VOICE_PAUSED_LISTENER=true --env GHOST_WISPR_VOICE_ENABLED=true \
        --env GHOST_WISPR_VOICE_PAUSED_LISTENER_THREADS=1
      ```

   4. On the Pi, run the same `accept-voice.sh` command again. It must pass the loopback line and
      stop at the first recording state with
      `FAIL: states: the start: ghost-wispr light-state failed: recording light is neither red nor off`,
      then put capture back. That is the control build's own `light-state`, which still reads only
      (255, 0, 0) as red. A `PASS` of the start, or a stop anywhere else, means the step does not
      see a recording light that is not red.
   5. End the unit, and close the pull request unmerged, keeping the branch:

      ```bash
      gh pr close -R sjawhar/ghost-wispr NUMBER --comment 'The control of check c-states-pi has run. Never merged.'
      ```
7. The speaker labels' measurement scores Deepgram's speaker labels on a recorded meeting against
   hand labels. Run it on the Pi as `ghost-wispr`, with the unit paused and no session active. The
   command below runs it in the directory and with the environment that
   `deploy/pi/files/ghost-wispr.service` gives the recorder, so it reads the unit's config, its
   `.env` and its Deepgram key as the recorder does:

   ```bash
   XDG_RUNTIME_DIR=/run/user/$(id -u) systemd-run --user --wait --pipe --quiet \
     --property=WorkingDirectory=/opt/ghost-wispr --property=EnvironmentFile=/opt/ghost-wispr/.env \
     /opt/ghost-wispr/ghost-wispr measure labels -audio "$HOME/meeting.wav" -vendors deepgram
   ```

   The meeting is a 16 kHz mono 16-bit WAV of 4 to 8 people; point 9 records one on the Jabra. Its
   hand labels are `meeting.wav.labels.json` beside it, or the file `-labels` names: a JSON array,
   or `{"segments": [...]}`, of stretches such as
   `{"speaker": "A", "from": 0.0, "to": 3.0, "control": true}`, in seconds from the meeting's start.
   Give each turn of a speaker its own stretch, so a gap between two of their stretches is a pause.
   At least one stretch carries `"control": true`: one speaker alone, which no other speaker's
   stretch overlaps. Each speaker needs two turns on one side of the meeting's middle, and a turn on
   each side of it; a turn that crosses the middle counts on both sides.

   It reads `/api/status` (`-status-url` changes the address) before it reads the labels or the
   audio, and every 30 s while it streams; when recording starts or a read fails, it prints the
   audio sent and the final words collected, then `UNKNOWN`. It streams the meeting to Deepgram in
   real time, so it takes as long as the meeting, with the recorder's live options, over two
   sockets: the second takes the audio from the start of the 100 ms frame that holds the middle, as
   a reconnect would. It prints DER (diarization error rate) as missed speech, false alarm and
   speaker confusion, each a share of the hand-labelled speaker-time, from Deepgram's final words
   only, then for each speaker the label of each turn before and after the reconnect, and whether
   the speaker kept one label across a pause and across the reconnect. `PASS` needs confusion of at
   most 15 % and every speaker keeping one label across both; a word with no speaker keeps none.
   `UNKNOWN` means a control stretch got no label or more than one, so Deepgram's score is not
   trusted, or a speaker's labels could not be compared.
8. Measurement 1, `--step measure-echo`, is the one step of the driver that records the room, and
   it needs no person at the Pi: the rig speaker plays recorded speech of consenting corpus readers
   in place of people ("The rig speaker and the clips", at the end of this section, says how to
   place it and make its clips). So each reading of its sound is a loudspeaker result, not a
   result with live speakers, and its lines name the rig speaker. The light reads red while the
   step records. The step does not need the loopback, and it reads nothing on its standard input.
   It runs on the unit as it is: it neither writes `.env` nor restarts the unit, so the microphone
   and the speaker stay the Jabra. Run it with the rig speaker's PCM, the rig microphone's PCM, and
   the two texts and the two clips on the Pi:

   ```bash
   bash accept-voice.sh --step measure-echo --rig-speaker "$RIG_SPEAKER" --rig-mic "$RIG_MIC" --played-text "$PLAYED_TEXT" --played-clip "$PLAYED_CLIP" --reading-clip "$READING_CLIP" --read-text "$READ_TEXT"
   ```

   Once the rig speaker's volume is set at its placement, add `--speech-level DBFS`, the level the
   step printed then ("The rig speaker and the clips"); it needs `--rig-mic`.
   `--played-text` is the known speech, one paragraph a line, each short enough for the unit to
   synthesize within its 30 s limit, and none saying "Wispr"; `--played-clip` is a WAV of it that
   `ghost-wispr tts-clip` makes in the voice the Jabra speaks it in. `--reading-clip` is two
   corpus readers reading in turns, and `--read-text` its text, both from
   `ghost-wispr measure reading-clip`. The reading text must hold at least 20 words that the known
   speech does not hold: the reading clip is scored on those words alone, so that the Jabra's own
   words, which the transcript holds too, never count as the clip's. Keep the texts and the clips
   on the Pi, out of the repository. The unit must run a release that has test sessions.

   Before it changes anything or plays a sound, the step refuses (`REFUSED`) unless
   `GET /api/openapi.json` lists `test_session` on `POST /api/resume`, each text has words, the
   reading text holds at least 20 words that the known speech does not hold (so a reading text that
   is the known speech has none), and each clip is a WAV it can read. It prints `UNKNOWN`, and
   plays nothing, when `--rig-speaker` is not given, names no card (give it as
   `plughw:CARD=ID,DEV=N`), names a card that `/proc/asound/cards` does not list, or names the ALSA
   loopback or the Jabra: the card of the unit's `mic_device` or `speaker_device`. The Jabra's echo
   canceller removes the Jabra's own playback, so its speaker cannot stand in for a voice in the
   room. With `--rig-mic`, the rig microphone's card must be listed too.

   With `--rig-mic`, the step first checks the rig speaker's place: it reads the room at the rig
   microphone for 5 s, then plays a tone that it makes (2 s of 1 kHz, its peak 12 dB under full
   scale) through the rig speaker while the rig microphone records it. The tone must reach the rig
   microphone at least 20 dB above the room, else `UNKNOWN`: the rig speaker is not in place, is off
   or plays too quietly, and the step plays no clip. Both levels are printed, RMS in dBFS over the
   recording. Without `--rig-mic`, a `NOTE` says that the rig speaker's place was not checked.

   The step then has five parts. Each resumes capture as a test span
   (`POST /api/resume?test_session=true`, which only a process on the Pi may send), so that the
   unit opens a test session at the first words Deepgram hears. A test session's words never leave
   the unit: it gets no summary, refinement, Drive upload, embedding or Envoy event, and no merge
   takes it. Each part pauses at its end (`POST /api/pause`), which ends that session; the step then
   reads the session's transcript (`GET /api/sessions/ID`) and deletes it
   (`DELETE /api/sessions/ID`). The step's own sessions are those that started during its run and
   that the session reads mark `test_session: true`. The test span lasts until a resume that does
   not ask for one, such as a press of a button or the page's resume; a session that starts after
   such a resume is an ordinary one, perhaps a meeting. The step names it on a `NOTE` line, never
   reads or deletes it, and prints UNKNOWN for the part it started in. The step counts a text's
   words in a transcript in the text's order (their longest common subsequence), in lower case and
   without punctuation, and prints each share with the count of words it is a share of.
   - muted: while the unit records from the Jabra, the Jabra's USB capture stream must read
     `Running` (the `Status:` line of the `Capture:` section of `/proc/asound/cardN/stream0`, for
     the card that `mic_device` names), the control of this read. Then the step runs
     `ghost-wispr press jabra`, which presses the Jabra's mute button at the kernel's input layer
     (the key the button sends, not a press inside the Jabra), waits for `/api/status` to read
     `capture_state` `paused`, and reads the ring from the kernel with `ghost-wispr jabra-ring`
     until it reads `muted`, each for at most `--event-timeout`. It then reports whether the Jabra
     still sends audio over USB while Ghost Wispr shows its ring as Muted. A build without the two
     subcommands, a ring that still reads `unmuted` at the deadline, or a read that fails makes this
     part `UNKNOWN`, and the step goes on.
   - control: the rig speaker plays `--played-clip` once, with the Jabra silent. With `--rig-mic`,
     the rig microphone records it, and the step prints its active speech level in dBFS: the RMS of
     the 20 ms frames that are speech, a frame being speech as `measure cut-phrases` decides it (a
     third of the way, in dB, from the recording's quiet level to its loud level; point 9). With
     `--speech-level`, a level more than 3 dB from it is `UNKNOWN`: the rig speaker's volume is not
     the one set at its placement, and the step plays nothing more. Without it, the line says
     `uncalibrated`. Without `--rig-mic`, a `NOTE` says that the speech level was not measured. The
     transcript must hold at least one of the known speech's words; if it holds none, the
     transcript is blind to echo, the step prints `UNKNOWN`, and the Jabra plays nothing.
   - baseline: the rig speaker plays `--reading-clip` once, with the Jabra silent, and the step
     reports the share of the reading text's scored words that the transcript loses. A `NOTE` line
     states the rule: only the reading text's words that the known speech does not hold are
     scored. Above 10 % lost, the transcript does not hear the clip well enough at its level and
     place: `UNKNOWN`, and the Jabra plays nothing. Then, with `--rig-mic`, the step reads the room
     at the rig microphone for 5 s: a room less than 20 dB under the reading clip's level there is
     `UNKNOWN`, with both levels, and the Jabra plays nothing. Without `--rig-mic`, a `NOTE` says
     that the room's quiet was not read.
   - echo: the Jabra speaks the known speech through `POST /api/tts/speak`, a line at a time and
     again from the first, for `--played-seconds` (300 by default). The step reports the share of
     its words in the transcript.
   - readers: the Jabra speaks it again while the rig speaker plays `--reading-clip` once. The step
     reports the share of the scored words that the transcript loses, with their count. More than
     20 % lost means that the Jabra cuts people off while it plays, and the stop phrase and the
     buttons are the only sure stops; at most 20 %, that it does not. That finding's line gives
     both numbers, the loss over the Jabra's speech and the baseline's with the Jabra silent. It is
     a finding that the step prints, not a FAIL.

   The step prints its readings as `MEASURED` lines. A part in which `/ws` gave Deepgram a status
   other than connected reads UNKNOWN. An `aplay` of the rig speaker that fails is a `FAIL`. On
   every exit, Ctrl-C included, the step pauses capture, deletes each test session that is left,
   lists the sessions again to show that none of its own remains, puts capture back as it found it
   (closed or listening; a return to listening resumes as a test span too), and checks that `.env`
   and the unit's process are as it found them.
9. The takes record the room on the Jabra through the unit itself, as test sessions: takes of
   people saying the start phrase, for the paused listener's measurement
   (`ghost-wispr measure wake -mode listener -phrases DIR`; README, "The three states of the
   microphone"), and the staged meeting of point 7. A test session's recording is kept as a WAV:
   16-bit mono PCM at the rate the microphone opened at (the unit tries 16 kHz first, the rate the
   cutter and the measurements read), the samples the unit captured, with no MP3 encode. Its words
   never leave the unit, as in point 8. A release from before test sessions were kept as WAV saves
   an MP3, which the cutter below refuses. The light reads red while the unit records; tell the
   people in the room that a test recording is running. Do not record the Jabra with `arecord` or
   any other program instead ("Pause and resume at the unit").

   Only a process on the Pi starts a test span: `POST /api/resume?test_session=true` to
   `127.0.0.1:8080` with no `X-Forwarded-For` header. Any other caller, such as a member's device
   through Serve, gets `403`, and a unit that records gets `409`. The span lasts until a resume
   without the flag, such as a press of a button, the page's resume or the paused listener hearing
   the phrase; a session that starts after such a resume is an ordinary one, whose words leave the
   unit. So the block below ends each take with `POST /api/close`, which also stops the paused
   listener: the phrase said between two takes resumes nothing. The unit stays closed after the
   last take, until a person resumes it as usual.

   Run the block on the Pi as `ghost-wispr`, outside meetings, with the unit paused and no session
   active. Its first line names the person, the distance and the take's file. Keep the room quiet
   until the block names the session, then speak: for a phrase take, the person says the phrase at
   least 10 times (`measure wake`'s `-min-cell`), with at least 2 s between two; then press Enter.
   The block checks that the session is a test session, fetches its recording and deletes the
   session:

   <!-- runbook_blocks_test.sh: test-take -->
   ```bash
   person=amy distance=1m take="$HOME/takes/$person-$distance.wav" api=http://127.0.0.1:8080 &&
   mkdir -p "$(dirname "$take")" &&
   curl -fsS -X POST "$api/api/resume?test_session=true" &&
   for _ in {1..30}; do curl -fsS "$api/api/status" | jq -e .capturing >/dev/null && break; sleep 1; done &&
   curl -sS -o /dev/null -X POST "$api/api/sessions/start" &&
   id=$(curl -fsS "$api/api/status" | jq -er '.active_session_id | select(. != "")') &&
   printf 'Recording test session %s: speak now, then press Enter.\n' "$id" && read -r &&
   curl -fsS -X POST "$api/api/close" &&
   for _ in {1..30}; do curl -fsS "$api/api/sessions/$id" | jq -e '.session.audio_path != ""' >/dev/null && break; sleep 1; done &&
   curl -fsS "$api/api/sessions/$id" | jq -e .session.test_session >/dev/null &&
   curl -fsS -o "$take" "$api/api/sessions/$id/audio" &&
   curl -fsS -X DELETE "$api/api/sessions/$id" &&
   printf 'Saved %s; test session %s is deleted.\n' "$take" "$id"
   ```

   A block that stops before its last line leaves the unit as it stopped, perhaps recording. Close
   it (`curl -fsS -X POST http://127.0.0.1:8080/api/close`), list the day's test sessions
   (`curl -fsS "http://127.0.0.1:8080/api/sessions?date=$(date -u +%F)&include_discarded=true" | jq -r '.[] | select(.test_session) | .id'`)
   and delete each with `curl -fsS -X DELETE http://127.0.0.1:8080/api/sessions/ID`. A block that
   stops at the `test_session` check found an ordinary session: someone resumed the unit during the
   take. Do not use that take; record it again.

   Cut each phrase take into one clip a phrase, in `phrases/<person>-<distance>/`: run the block
   below in the shell of the take's block, which set `person` and `distance`, with `-expect` the
   number of times the person said the phrase. The cutter reads the take alone, with no network:

   ```bash
   /opt/ghost-wispr/ghost-wispr measure cut-phrases -audio "$HOME/takes/$person-$distance.wav" -out "$HOME/phrases/$person-$distance" -expect 25
   ```

   It prints each phrase it finds, with its start, end and length in seconds, and writes `01.wav`,
   `02.wav`, ..., each with 250 ms of the take before and after the phrase, in the take's format. A
   20 ms frame is speech when its level is a third of the way, in dB, from the take's quiet level
   to its loud level; a quiet shorter than `-min-gap` (1 s) inside a phrase does not split it. It
   writes nothing, and exits non-zero, unless it finds exactly `-expect` phrases: a cough, a door or
   a word of the meeting voice is a phrase to it too, and its lines show where each one is. Record
   such a take again. It also refuses a take that is not 16 kHz mono 16-bit and an `-out` that
   holds anything. Then measure the listener on the clips, with the unit paused and no session
   active: `/opt/ghost-wispr/ghost-wispr measure wake -mode listener -phrases "$HOME/phrases"`.

   For the staged meeting of point 7, run the block with `take="$HOME/meeting.wav"` on its first
   line, and press Enter once the meeting ends. A session started this way ends 5 minutes after the
   last words Deepgram heard, and the take ends there. Keep the takes, the clips and the meeting on
   the Pi, out of the repository.
10. The two wake measurements, `ghost-wispr measure wake -mode listener` and `-mode transcript`,
    each read a corpus of at least 10 h of speech, which `ghost-wispr measure corpus` builds from
    recordings that a person supplies: it never chooses or synthesizes speech. The listener's
    speech, the background speech and the call clips are all inputs, and any recording may be one,
    the Pi's own recordings included: nobody has to consent to its use in the measurement. Keep the
    inputs and the corpora out of the repository. Every input is a 16 kHz
    mono 16-bit WAV: the builder refuses any
    other file, names it and prints the command that converts it,
    `ffmpeg -i IN -ar 16000 -ac 1 -sample_fmt s16 OUT.wav`. Build on the device that holds the
    inputs, in a checkout set up as README's "Requirements" and "Setup" say (`make build` writes
    `./ghost-wispr`). The builder reads nothing of the Pi or the room and sends nothing anywhere.
    It checks every input before it writes, creates `-out`, which must not exist or lie in an
    input, only once the corpus is whole, and never changes an input, so a refusal writes nothing.
    It refuses an input whose bytes changed between its check and its write, a call clip no call
    holds included, and leaves as it was a directory that appeared at `-out` during the build;
    build again after either.
    Each corpus holds a `manifest.json` that names the source of each of its parts.
    - The listener corpus is speech that holds no start phrase ("Wispr, start recording"), in
      which people say "and then" often: the measurement's control must hear it at least 10 times.
      Each directory of WAV files under the inputs is one recording, its files in their sorted
      order. The corpus keeps each as one stream directory, which the measurement hears as one
      continuous stream. The builder refuses less than `-min-hours` (10) of speech:

      ```bash
      ./ghost-wispr measure corpus -mode listener -out listener-corpus speech/meetings speech/podcasts
      ```

    - The transcript corpus is background speech with staged calls inserted in it. `-background`
      is a directory of at least `-min-hours` (10) of speech, whose WAV files are one timeline in
      their sorted path order. It must hold sentences that start with "Whisper", such as "Whisper
      it quietly.": the measurement's position-off control counts them as false wakes, and the
      measurement prints `UNKNOWN` when that control counts none. The builder cannot hear words,
      so it cannot check this; choose the background for it. Nor can it hear where a sentence
      ends, and a call never goes inside one: each background `NAME.wav` needs
      `NAME.sentences.json` beside it, a JSON array of the spans of its sentences, each two
      numbers in seconds from that WAV's start, `[[from, to], ...]`, from a sentence's first
      word's start to its last word's end (a refined transcript of the recording gives them), and
      `[]` for a file with none. Each WAV must end between sentences: a sentence cannot cross from
      one WAV into the next. Overlapping sentences count as one. `-clips` is a directory of call
      clips, each WAV one staged call: the wake phrase, a spoken key and a description. The
      builder inserts `-calls` (200) calls, each a clip of its own, each with 1 s of silence
      before and after it: the k'th of N calls where the k'th of N+1 even shares of the
      background ends, or, when a sentence holds that point, at that sentence's nearer end: its
      start when both ends are as near, and when the sentence ends the background. A sentence's
      ends are the samples at or outside its times. A call inside another speaker's sentence is
      no call a person makes, and Deepgram writes the two as one result in which the name opens
      no sentence. Times are read exactly as written, whatever their digits or exponent. It
      refuses a background WAV with no sentences file, a file that is not such an array, a
      sentence that ends before it starts, starts before its WAV or ends past it, two calls that a
      sentence would bring before one sample, or out of order (calls whose even points already
      coincide, in a background shorter than the calls, go there together), a sentences file that
      changes during the build, as a WAV that does, fewer than 200 calls, the fewest the
      measurement reads, and fewer clips than calls. The same inputs give the same corpus:

      ```bash
      ./ghost-wispr measure corpus -mode transcript -background speech/background -clips speech/calls -out transcript-corpus
      ```

      The corpus's WAV files, in sorted path order, are one timeline, and its `calls.json` gives
      the span of each call's clip in seconds from that timeline's start. Its `manifest.json` names
      the clip of each call, and the background file and the second of it where the call went in.

    Copy the corpora to the Pi as `ghost-wispr`. A 10 h corpus is about 1.2 GB:

    ```bash
    scp -r listener-corpus transcript-corpus ghost-wispr@ghost-wispr:
    ```

    On the Pi, the listener corpus is `-audio "$HOME/listener-corpus"` of
    `ghost-wispr measure wake -mode listener`, and the transcript corpus is
    `-audio "$HOME/transcript-corpus" -calls "$HOME/transcript-corpus/calls.json"` of
    `ghost-wispr measure wake -mode transcript`. After each of its count lines, the transcript
    measurement prints a `false_wake` line for each false wake (the wake phrase's time, whether
    Deepgram's result was final or interim, and its text) and a `missed_call` line for each missed
    call (`call=N`, its index from 0 in the array of `calls.json`, its span, and the final text
    Deepgram wrote over it). The verdict rule: the verdict reads only the keyterms-on stream, its
    position-on line and its own position-off control, which must count a false wake. It streams
    the corpus once for each keyterms setting, keyterms on and then off, about 21 h for a 10.65 h
    corpus; the keyterms-off stream is a comparison, and an error, an incomplete stream, a status
    failure or a silent position-off control of its own prints a `comparison keyterms=off
    UNKNOWN:` line and changes no verdict. `-keyterms on` streams the verdict's setting alone,
    about 10.7 h, one night with the office empty, and prints the same keyterms-on lines and
    verdict. `-keyterms off` alone, or a `-position` other than `on,off`, gives no verdict and is
    refused. A failure of the keyterms-on stream, or a status failure read while it ran, ends the
    run `UNKNOWN` before any keyterms-off stream. A status failure read while a stream ran is
    printed on that stream's line, beside any error the stream ended on. One read after the last
    stream ended is printed as `status after the streams:` and changes no verdict. A save that
    fails is printed on stderr and makes the run exit 1, after the stream's lines and any status
    failure: a stream file that cannot be saved ends the run `UNKNOWN`; an `outcome.json` that
    cannot be saved keeps the run's final line. `outcome.json` keeps a status failure no saved
    stream file holds, and a save directory that cannot be made ends the run before any status
    polling. Give it
    `-save DIR`, a directory that does not exist, to keep each stream's results, interim and
    final, and the error it ended on, as `DIR/keyterms-on.json` and, when that stream runs,
    `DIR/keyterms-off.json`, and once the run streams no more, the status failure read after the
    last stream, if any, as `DIR/outcome.json`; `-saved DIR -calls calls.json`, in place
    of `-audio`, with the `-keyterms` the saving run had, scores them again with no stream and no
    status read, and ends as the run that saved them did, so a change to the wake rule is scored
    on the same results in seconds, not in another night of streaming.

    When Deepgram drops a stream's connection, the
    measurement keeps the results the connection returned and, 5 s later and with a status read
    that shows the recorder still safe, opens a new one. That connection starts at the cut, a seam
    at or before the end of the last final result the dropped one returned that no result of it
    splits: the middle of the latest pause of at least 0.5 s between its words where no result has
    words on both sides; with none in that file, the file's start; and with a word across that too,
    the dropped connection's own start. It sends the audio from the seam again, with no context, as
    Deepgram never changes audio it has finalized, so a connection that never dropped splits no
    result there either. The score then counts each result wholly or not at all: the dropped
    connection's before the seam, the new one's from it on, so nothing is heard twice or matched
    across connections. A call the dropped connection had heard only in an interim result is heard
    again, and a detection that only a dropped interim after the seam made does not count: the new
    connection's hearing of that audio takes its place. Each reconnect prints a `reconnect` line
    before that stream's count lines: the corpus second the dropped connection had sent to, the cut
    in seconds and as a corpus sample (`cut_sample`), the file it is in, the audio the new
    connection is to send again (`resend_seconds`), and the error. The audio hours stay the
    corpus's. What a reconnect cannot recover is a result the dropped connection never delivered
    whose wake starts before the seam: the connection that heard it is gone. A connection that
    fails (a reset, a failed write, or a close that Deepgram does not answer in 10 s) after it had
    sent all the corpus, once Deepgram had replied to its Finalize or its last final reached the
    corpus's end, leaves no audio without a final result: no connection replaces it, and if a
    fresh status read still shows the recorder safe, the stream counts as complete and a
    `final_drop` line records it (the corpus second sent to, the end of the last final as `cut`
    and `cut_sample`, the error). A stream Deepgram closes normally without replying to Finalize,
    at any point, did not fail and gets no reconnect: it is incomplete. That, a fourth drop of one
    stream that needs a reconnect, a second drop in a row whose cut is in the same file, a failed
    status read, which never reconnects, or a failed dial ends that stream with its error: the run
    `UNKNOWN` for the keyterms-on stream, the comparison's `UNKNOWN` for the keyterms-off stream.
11. `--step follow-up --question question.wav --follow-up follow-up.wav` times GPT-Live's first
    audio and the 10 s window of its exchange, after which words with no name open nothing. It runs
    on the loopback with the speaker recorded, as the exchange step does, and restores the unit as
    in point 4. Make both clips with any text-to-speech engine: the question starts with the name
    and lasts at least 2 s, so that the chime ends before it does ("Wispr, what is the capital of
    France?"); the follow-up holds no name ("And what is the capital of Italy?"). `--engine NAME`
    names the voice, `gptlive` (the default) or `dgagent`; give it once for each voice to run, as in
    `--engine gptlive --engine dgagent`, and the step runs them in that order: a voice the
    build refuses reads `UNKNOWN`, and the step goes on to the next. Each voice runs four rounds,
    with the follow-up 7 s, 11 s, 7 s and 11 s after the voice's last word, in about two minutes;
    longer on a build whose exchange does not end. Each round plays the question and, without
    waiting for `voice_spoken`, which a build can send at a gap inside its words or not at all,
    reads the speaker's recording every 250 ms while it records, up to the bytes the sampler's last
    anchor found. It reads at the voice's loud level: a 20 ms frame is loud when it peaks at 1000 of
    32767 or more (−30.3 dBFS), the level at which a GPT-Live speech opens and from which its 10 s
    window counts. The voice's last word, L, is the end of the first loud sound after the question
    (and after the chime, when the question brought a `voice_wake`) that 5000 ms with no loud frame
    follows: a pause inside one GPT-Live answer can outlast 2 s, as a 4,060 ms pause inside one
    answer did on the Pi. The other steps' −50 dBFS level would read L late: GPT-Live's quiet
    frames come up to 1.9 s after its last loud one. The chime is
    looked for at the timing log's `wake_heard`, not at the `voice_wake` on `/ws`: a build up to
    6e44ac48 sent the `voice_wake` of an exchange that starts a meeting session only once the
    session started, at the question's first final transcript, about a second after the question
    ended, while the chime plays at the wake. The step plays the follow-up its 7 s or 11 s after
    L's late bound, so at least that long after the true last word, and, before the next question,
    waits for an `exchange_end` line in the voice timing log, at most 15 s after the later of the
    voice's last word and the follow-up's end: a follow-up the exchange hears moves its end,
    answered or not. Once a voice's rounds end, the step reads the whole recording and judges each
    round, with L between its two bounds:
    - a round whose follow-up brings a `voice_wake` is `UNKNOWN`, whatever follows it: the
      follow-up holds no wake word, and a wake can open an exchange of its own, so an answer after
      it shows neither an open window at 7 s nor one that did not close by 11 s;
    - a 7 s round passes when a loud sound starts after the follow-up ends, within
      `--event-timeout`: the exchange was still open. With no such sound, or one that may have
      started before the follow-up ended, the round is `UNKNOWN`: without an open window at 7 s, a
      quiet 11 s round shows no closed one, so the step is `UNKNOWN` unless a check fails. A 7 s
      round whose follow-up began more than 8500 ms after L's early bound is `UNKNOWN` too: the
      step found the voice's last word too late to play the follow-up 7 s after it;
    - an 11 s round passes when no loud sound starts within 15 s after the follow-up ends, and fails
      when one does: the follow-up was "heard as a follow-up 11 s after the voice's last word";
    - a round with no loud sound within `--event-timeout` of the question's end, or no 5000 ms of
      quiet after the voice's words within `--answer-timeout`, is `UNKNOWN`, and plays no follow-up.
      A question that brings no `voice_wake` goes on: an exchange still open hears it as the room's
      words, with no wake and no chime, as on a build whose exchange never ends, and its `NOTE` says
      so.

    Each round prints a `NOTE` line of its numbers, each an interval that holds the true one: when L
    came after the question; when the follow-up began after L; the first-audio lead, the exchange's
    `first_audio` line less the onset of the voice's first sound, the first loud sound after the
    chime, from the wake on (GPT-Live can answer the bare wake word, "Go ahead.", while the question
    goes on, in the speech that then carries the answer); `voice_spoken` less L (`none` when none
    came before the follow-up); `exchange_end` less the voice's last word before it, with its
    reason; and the answer to the follow-up. A 7 s follow-up continues the exchange, so its
    `exchange_end` counts from the end of the answer to the follow-up. On a build that logs
    `exchange_end`, it must come 9500 to 10500 ms after that last word, and the first-audio lead
    must lie from −500 to 100 ms: the speech's pre-roll before its first loud frame, the 80 ms device
    buffer and the capture's latency all come before the onset the step reads. An interval outside
    fails, and one across a limit is `UNKNOWN`. A round with no `exchange_end` before the next
    question fails too: its exchange outlasted the window by 5 s or more. In a 7 s round whose
    follow-up was not certainly answered, or brought a `voice_wake`, `exchange_end` is a number
    alone: the follow-up's words, heard, move the end (the room's speech re-arms the quiet), from a
    time the step cannot read, so neither a late end nor a missing one there fails. A round with no
    `first_audio`, whose chime cannot be identified within 400 ms of the wake, whose sound lasts
    more than 240 ms, or whose `first_audio` may overlap the chime, is `UNKNOWN` and has no
    first-audio lead. A build that logs no `exchange_end`, as before GPT-Live's speech
    boundaries, gets one `NOTE` ("this build logs no exchange_end: the clips decide the window"),
    and its first-audio lead is a number alone. Each round's `NOTE` comes once the voice's rounds
    end, with its verdict. After the rounds, the step prints one `JSON:` line of every voice's rounds
    and numbers, for the record of the run: per round `gap_ms`, `outcome`,
    `last_word_after_question_ms`, `follow_up_after_last_word_ms`, `first_audio_lead_ms`,
    `voice_spoken_after_last_word_ms`, `exchange_end_after_last_word_ms`, `exchange_end_reason`,
    `follow_up_answer_after_clip_ms`, `question_wake` and `follow_up_wake`, each interval
    `[low, high]` and `null` for none. Then come its `FAIL` lines, before any `UNKNOWN`, or else its
    `PASS` and `UNKNOWN` lines.

    The step times a release from before it too, such as the release a change to GPT-Live's speech
    replaces. Copy the driver from a checkout of the branch that has the step, in the block at the
    start of this section, in place of a checkout of the commit the Pi runs, and run the same
    command before and after the Pi updates.

### The rig speaker and the clips

Measurement 1 (point 8) plays recorded speech through the rig speaker in place of people in the
room: the reading clip is two readers of a public corpus, who agreed to publish their speech, and
the played clip is the unit's own text-to-speech. Neither is of people in the room, and no audio of
either goes into the repository.

The rig speaker is a USB loudspeaker that the Pi drives, placed one time about 1 m in front of the
Jabra, where a person at the table would sit. It is the partner of the rig microphone, the USB
microphone about 30 cm from the Jabra that `--rig-mic` names (point 5): through the rig microphone,
the step checks the rig speaker's place, its speech level and the room. Connect the rig speaker to
the Pi and find its PCM with `aplay -l`, which lists each playback card as
`card N: ID [NAME], device M: ...`; the PCM is `plughw:CARD=ID,DEV=M`. Never give the Jabra's card or
the loopback: the step reads `UNKNOWN` for either and plays nothing.

Set the rig speaker's volume one time, at its placement. Play the played clip through it
(`aplay -D "$RIG_SPEAKER" "$PLAYED_CLIP"`) with a sound level meter 1 m in front of it, and set the
volume (`alsamixer -c ID`) so that the speech reads about 62 dB SPL, a normal voice. Then run point
8's command, with `--rig-mic` and without `--speech-level`. Its control part prints the clip's
active speech level at the rig microphone, as
`MEASURED: measure-echo: speech level: the rig speaker's control reaches the rig microphone at X dBFS active speech level, uncalibrated`.
Record X with the placement, and from then on give it as `--speech-level X`. A run whose level
lies more than 3 dB from it reads `UNKNOWN` and plays nothing more: the rig speaker's volume, or the
place of the rig speaker or the rig microphone, has changed. Set the volume again, and record the new
value.

The reading clip comes from LibriSpeech ([openslr.org/12](https://www.openslr.org/12)), read English
speech from LibriVox audiobooks, under CC BY 4.0. Make it on any device with `ffmpeg`, in a checkout
set up as README's "Requirements" and "Setup" say (`make build` writes `./ghost-wispr`), outside the
checkout's tree. Download the test set, `test-clean`, from a mirror that the page lists, and check it
against the page's checksums:

```bash
curl -fLO https://openslr.trmal.net/resources/12/test-clean.tar.gz &&
curl -fLO https://openslr.trmal.net/resources/12/md5sum.txt &&
grep ' test-clean.tar.gz$' md5sum.txt | md5sum -c - &&
tar -xzf test-clean.tar.gz
```

Choose two speakers' directories under `LibriSpeech/test-clean/`, of different voices
(`LibriSpeech/SPEAKERS.TXT` gives each speaker's sex). The corpus's audio is FLAC; convert each file
of the two speakers to a 16 kHz mono 16-bit WAV beside it, which is what the builder reads:

```bash
a=LibriSpeech/test-clean/SPEAKER_A b=LibriSpeech/test-clean/SPEAKER_B &&
for f in "$a"/*/*.flac "$b"/*/*.flac; do
  ffmpeg -nostdin -loglevel error -n -i "$f" -ar 16000 -ac 1 -sample_fmt s16 "${f%.flac}.wav" || break
done
```

Then build the clip with `ghost-wispr measure reading-clip`:

```bash
/path/to/checkout/ghost-wispr measure reading-clip -out reading "$a" "$b"
```

It takes paragraphs from the two speakers in turns, A, B, A, B, for `-paragraphs` paragraphs (8),
each the shortest run of one speaker's consecutive utterances, in one chapter, that lasts
`-paragraph-seconds` (20), with `-gap` (800 ms) of silence between two. It refuses two directories
of one speaker, a speaker with too little speech, and a FLAC file with no WAV beside it. It writes
`reading/reading.wav`, the clip; `reading/reading.txt`, its text, one paragraph a line, in lower case
and without punctuation but apostrophes, the form `--read-text` takes; and `reading/manifest.json`,
each paragraph's speaker, utterances and place in the clip, the sources' SHA-256, and the corpus's
name, URL and licence. Keep the manifest with the clip: it is the clip's attribution. Copy the clip
and its text to the Pi, as `ghost-wispr`, into a directory of your choice, such as `~/echo`.

The played clip is the known speech, `--played-text`, spoken by the unit's own text-to-speech in
the voice in which the Jabra speaks it in the echo part. Make it on the Pi, as `ghost-wispr`, with
`ghost-wispr tts-clip`, in the directory and with the environment that the unit has, as point 7
runs `measure labels`:

```bash
XDG_RUNTIME_DIR=/run/user/$(id -u) systemd-run --user --wait --pipe --quiet \
  --property=WorkingDirectory=/opt/ghost-wispr --property=EnvironmentFile=/opt/ghost-wispr/.env \
  /opt/ghost-wispr/ghost-wispr tts-clip -out "$HOME/echo/played.wav" "$HOME/echo/played.txt"
```

It speaks each line of the text in order with the unit's text-to-speech model, in `-voice`
(`tts.voice` by default, the voice of `POST /api/tts/speak`), joins the lines with `-gap` (600 ms)
of silence, writes a 16 kHz mono WAV, and prints the file, the lines, the seconds, the model and the
voice. It refuses a file that exists.

## Accept slice 1

Run the acceptance driver from a tailnet member device, in a Ghost Wispr checkout, after the
tailnet policy of "Prerequisites" (step 4) applies. The driver reads the Pi's settings from
`deploy/pi/files/pi.env`.

<!-- runbook_blocks_test.sh: accept -->
```bash
deploy/pi/accept-slice1.sh
```

The driver pauses and resumes the recorder, asks the operator to power-cycle it, checks the
light state, verifies the tagged identity and loopback listeners, and checks that the Pi reaches
the Envoy hub its config names (`envoy_hub_url`, `GET /healthz` from the Pi) and that
`/api/status` holds no Envoy warning. Before the pause it requires the Ghost Wispr Deepgram socket to grow by
at least 32 kB/s over 60 s, between two readings that one command on the Pi takes 60 s apart: the
stream runs less than 1 % above 32 kB/s in 8060-byte chunks, so a 5-second window can hold one
chunk fewer and fail. When a socket to `api.deepgram.com` opens or closes between the two readings
(the stream reconnects, or a batch upload starts), it measures once more; a stream that is too slow
keeps its socket and fails at once. During the 60-second pause it permits at most 4096 bytes on
that same socket.
It finds the socket among Ghost Wispr's sockets by its peer's certificate for `api.deepgram.com`,
checked from the Pi, and does not resolve the name: the name has several addresses, and a new
lookup often misses the one the recorder is connected to. It compares package
and running-service inventories against `deploy/pi/baseline.txt`, allowing only
`libportaudio2`, `ffmpeg`, `lame`, `jq`, their package dependencies, and Ghost Wispr's user
services. An empty inventory is UNKNOWN, not a pass. While it runs, a member device must also
subscribe with `nats sub 'notifications.ghostwispr.>' --server nats://envoy-hub.tail12ec1c.ts.net:4222`
and confirm a real `session.started` and `session.ended` notification.

A2 asks a person to open the unit's page and choose Recording rules. The page shows the rules
under `recording_rules` in the Pi's config, `/opt/ghost-wispr/ghost-wispr.yaml`, which
the nightly update renders from the release's `ghost-wispr.yaml`: each must appear verbatim and in
order. A unit whose config has no rules shows no Recording rules button.

A5 asks a person to reach the recorder from a phone that is off the tailnet and from a device that
carries `PI_DENIED_TAG`; both must fail. The Hindsight memory server's control-plane pods carry that
tag, in namespace `legion` of the `dispatch` GKE cluster. The tailscaled in their `tailscale`
container listens on the socket `/scratch/tailscaled.sock`, so the CLI there needs `--socket`. Run
the probe on a tailnet member whose kubectl context is that cluster and on which
`kubectl -n legion auth can-i create pods --subresource=exec` answers `yes`:

```bash
source "${GHOST_WISPR_PI_ENV:-deploy/pi/files/pi.env}"
recorder=$(tailscale ip -4 "${PI_HOST:?}")
member=$(tailscale ip -4)
pod=$(kubectl -n legion get pods -l app=hindsight-control-plane --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}')
ts() { kubectl -n legion exec "${pod:?}" -c tailscale -- tailscale --socket=/scratch/tailscaled.sock "$@"; }
netmap() { jq --arg tag "$PI_DENIED_TAG" --arg ip "${recorder:?}" \
  '{carries_denied_tag: (.Self.Tags // [] | index($tag) != null), online: .Self.Online, recorder_peers: [.Peer // {} | .[] | select(.TailscaleIPs | index($ip)) | {HostName, DNSName, Tags}]}'; }
tailscale status --json | netmap
ts status --json | netmap
ts ping --until-direct=false -c 3 "${member:?}"
ts ping -c 3 "${recorder:?}"
```

When a lookup finds nothing, each command that needs it prints `parameter null or not set` and
does not run. The first `netmap`, of this member device, is the control for the filter: its
`recorder_peers` must hold one device, whose `DNSName` is `PI_HOST` with a final dot and whose
`Tags` are `["tag:ghost-wispr"]`. The pod must carry the tag and be `online`, which means it is
connected to the coordination server and its netmap is current. Its `recorder_peers` must be
empty. The first ping is the control for the pod: it must get a pong from this member device and
exit 0, so kubectl prints no `command terminated` line. With `--until-direct=false`, pongs through
a DERP relay count too. The second ping must then say `no matching peer`.

## Accept slice 2

Run both from a tailnet member after the models step. The self-test plants a
service-account key, a key body inside binary data, a sweep that missed its control, Drive
sync disabled, a missing Drive folder, a status warning, a superseded model, the embedding model
on another provider, swapped batch and summarization models, deployed providers that differ from
the plan's, a removed setting at any depth of
the YAML, a provider-model mismatch, a running model that differs from the YAML, a running
provider that signs in otherwise than the plan or that the plan does not name, an environment
override of a model setting, a removed variable in the service environment, an unapproved Drive
writer, and a status with no
certificate warning; each planted condition must be rejected before the live driver runs. The
self-test also checks `deploy/pi/files/ghost-wispr.yaml` itself.

```bash
deploy/pi/accept-slice2.sh --self-test
deploy/pi/accept-slice2.sh --drive-members "$members_file" --readers-group "$readers_group" --cert-test
```

`--drive-members FILE` is the shared drive's member list, as the drive's Manager reads it on its
"Manage members" page in Google Drive (the app's `drive.file` scope cannot read it), one
`email|role` line each with Drive API role names (`organizer`, `fileOrganizer`, `writer`,
`commenter`, `reader`). `--readers-group EMAIL` is the readers' Google group that the drive's
Manager added as its one Viewer.
`--cert-test` reads `/api/status` from a test instance on the Pi
at `127.0.0.1:8081`. The binary has no `--config` flag. Put the test credential file and
its certificate config in a private temporary directory, point the copied certificate config
at the certificate that expires in 10 days, and use a copied YAML that sets its
`google_credentials_file`, separate `db_path` and `audio_dir`, and disables Drive sync, GC,
Envoy, speaker, indicator light, power button, and Jabra mute button. Before starting it, seed its
separate database as paused, and do not resume it: a paused instance opens the microphone, and
connects to Deepgram, only when someone resumes it.

The test instance must not open the Jabra at all. PortAudio opens every audio device once when an
instance first starts its microphone: at start-up, or, for an instance seeded paused, at its
first resume. The recorder, running beside it with the Jabra button on, cannot see that stream: a
light change while it is open makes the Jabra send Phone Mute when it closes, which the recorder
reads as a tap. So start it with no supplementary groups: the Pi's sound devices are
`root:audio` and its input nodes `root:input`, both mode 0660, so it can open neither. Also set
`GHOST_WISPR_JABRA_MUTE_BUTTON=false`, which overrides the YAML. Seed and start it like this:

<!-- accept_slice2_test.sh: cert-test instance -->
```bash
GHOST_WISPR_CONFIG="$test_dir/ghost-wispr.yaml" \
/opt/ghost-wispr/ghost-wispr seed-paused-state
sudo setpriv --reuid=ghost-wispr --regid=ghost-wispr --clear-groups \
  env HOME=/home/ghost-wispr \
  GHOST_WISPR_CONFIG="$test_dir/ghost-wispr.yaml" \
  GHOST_WISPR_ADDR=127.0.0.1:8081 \
  GHOST_WISPR_JABRA_MUTE_BUTTON=false \
  /opt/ghost-wispr/ghost-wispr
```

`seed-paused-state` resolves the config and its `db_path` exactly as the recorder does
(`GHOST_WISPR_CONFIG`, else `ghost-wispr.yaml` in the working directory; a relative `db_path`
against the working directory) and prints the absolute database path it wrote. Check that the
path is the copy's database, not the production one under `/opt/ghost-wispr`.

Then run the driver with `--cert-test`. Without that flag, the row prints `NEEDS-PERSON`. With
it, the row first reads the process that listens on `127.0.0.1:8081` and fails unless all its
user and group ids are `ghost-wispr`'s, it holds no capabilities and no supplementary groups, runs
with `GHOST_WISPR_JABRA_MUTE_BUTTON=false`, and holds no sound or input device. It also fails if
`ghost-wispr` with no groups can open any sound or input device, as it can while someone is logged
in at the Pi's own console as `ghost-wispr`: the console session gives that user ACLs on them.

The live driver reports `RAN`, `FAILED`, or `NEEDS-PERSON` for each slice 2 row.

- A9 plants a service-account control in `/tmp`, sweeps the whole root once, and requires
  the sweep to find that control and no other key material; a binary file that names a key
  field without a key body (the `ghost-wispr` binary's Go struct tags) is printed as a note.
  The configured credential must be an external-account X.509 credential.
- A6 requires `/api/config` to show Drive sync on, a folder ID, credentials present, and GC
  enabled with no age limit and the 20000 MB audio budget. After the real session ends, it
  requires `summary.ready`, a synced Drive folder, and a keyword-search result for that session.
- A8 requires `/api/status` to report no warnings, and the running process's `/api/config` to
  name the plan's provider/model for every role under `models` (live and batch transcription,
  summaries, embeddings, text-to-speech and its voice, GPT-Live's model and the Deepgram voice's
  provider), and under
  `providers` to sign in to each provider as the plan says (Vertex AI in the Pi's project at
  `global` and `us`, OpenAI by workload identity, Deepgram with its key) and to name no other: a
  YAML edited after the service started does not change what runs. It also requires
  the deployed YAML to name the roles and exactly the plan's providers, each as the template sets
  it, and to set no removed setting, and the service environment to
  override none of them and set no removed variable, which is what the next start runs. It then
  starts one real session and calls summary, semantic search, speech, and batch refinement, and
  compares the summary's `summary_model`, semantic-search `model`, speech response headers and
  status model/voice, and refinement `refinement_model` with the model of each role's
  provider/model. A provider that does not report its model produces `not reported by provider`.
  The spec asks that the unit run the plan's models, so A8 passes that role on the model the
  running process reports for it.
- A10 checks the member list: the only organizers are the service account and Sami, and the
  approved readers group is the only reader.

Record the Drive, search, Envoy, model-call, read-only-member, and (without `--cert-test`)
expiring-certificate observations requested by its `NEEDS-PERSON` rows before accepting
the slice.

## Accept slice 3

Run both from a tailnet member once the slice 3 build is on the Pi. The self-test plants, and
must reject, a transcript, Drive document, recording transcription, title or folder name that
still holds the phrase; a changed recording sha256 or path; a Drive file id that answers 404
after "Delete text", or an old one that answers 200 after "Delete text and audio"; a new Drive
file with two revisions; a database, write-ahead log or pre-migration backup that still holds
the phrase; and a build that does not refuse a deletion without a mode. An empty download, a
failed search, a database scan without one of its files, and a read without the control phrase
must each be UNKNOWN, not PASS. The self-test also runs the database scan over planted binary
files, and the Pi-side token, Drive and Deepgram requests against a fake `curl`; it fails if a
token or key reaches a `curl` argument or the evidence, or if a Deepgram request does not send
`mip_opt_out=true`.

```bash
deploy/pi/accept-slice3.sh --self-test
deploy/pi/accept-slice3.sh
```

The driver uses `ssh ghost-wispr@ghost-wispr.tail12ec1c.ts.net`. It reaches Drive with the
Pi's own credential: on the Pi, it exchanges the X.509 certificate for a token and impersonates
`ghost-wispr@theorem-agent-infra.iam.gserviceaccount.com` with the read-only Drive scope. It
transcribes recordings on the Pi with the Deepgram key in `/opt/ghost-wispr/.env`, and opts each
request out of Deepgram's Model Improvement Program (`mip_opt_out=true`), as Ghost Wispr does.
Neither credential leaves the Pi, and the driver prints neither.

One run records one conversation for both rows:

1. The mode guard sends `DELETE` for a segment of a session that does not exist, once without
   a mode and once with `mode=bogus`. Both must answer 400 with an error that names `text` and
   `text_and_audio`. A build without the modes would read `mode=text` as "Delete text and
   audio", so the driver stops here, before it records anything.
2. The precheck requires that no conversation and no file in the database's directory already
   holds "orange tractor ninety" or "purple elephant seventeen" as adjacent words. If one does,
   delete that conversation from the unit and run again. It also notes which of "orange",
   "tractor", "purple" and "elephant" no file holds yet: only those are counted on their own
   after each delete (see the database check below), so another conversation that says "orange
   juice" neither stops the run nor fails it. Record no other conversation until the run ends:
   a counted word said in one reads as a word the delete left.
3. The driver starts a conversation and prints its script (`Setup NEEDS-PERSON`). Two people
   read it: "purple elephant seventeen", the topic, and "orange tractor ninety" are each said
   alone in their own turn, and the control phrase "blue harbor lantern" in another. Press Enter
   after the last line. The driver waits until refinement, summary and sync finish. It selects
   only batch-derived timed segments with a positive transcript revision.
4. It restarts `ghost-wispr.service` once no conversation is recording. Ghost Wispr writes the
   pre-migration backup at each start, so the backup then holds the conversation. That is the
   control for the backup check.
5. A11 text only: every check runs once and must find "orange tractor ninety". The driver then
   chooses "Delete text" on that timed segment with its revision
   (`?mode=text&revision=N`) and checks again until the phrase is gone or 15 minutes pass. It
   then chooses "retry refinement" and checks once more.
6. A11: every check runs once and must find "purple elephant seventeen", in any case and with
   its number as digits or words, except the title and the Drive folder name: the summarizer
   chooses whether to name the phrase there, so those two are noted, and after the delete they
   must hold no trace of it either way. The driver then chooses "Delete text and audio" on that
   timed segment with its revision (`?mode=text_and_audio&revision=N`) and checks again.

`--session ID` uses a conversation already recorded from the script, and skips the precheck.

The live driver reports `PASS`, `FAILED` or `UNKNOWN` for each check, and a verdict for each
row and for the run.

- Before each delete, each check must find the phrase (A11's title and Drive folder name only
  note it). That finding is the control for the same check after the delete. If a check cannot
  find the phrase, the row is UNKNOWN and nothing is deleted; record a new conversation and run
  again. A `NOTE` line says what a round did not check and why (for example, no word to count on
  its own with `--session`); it changes no verdict and is never counted as a check that passed.
- After a delete, a read that is empty, that failed, or that does not hold "blue harbor
  lantern" is UNKNOWN, not PASS.
- A11 text only checks the segments, the transcript, the refined transcript, the summary, the
  UI search and, with `grep` while Ghost Wispr runs, every file in the database's directory: the
  database, its write-ahead log and the pre-migration backup. It exports the Drive
  `transcript.md` and `summary.md` as text, and requires the recording's sha256 on the unit and
  every Drive file id to stay the same, each id still answering 200.
- A11 checks the segments, the transcript, the refined transcript, the summary, the title, the
  UI search, the same database files as A11 text only, a Deepgram transcription of the unit's
  recording and the Drive folder name. It exports the new `transcript.md` and `summary.md`, and
  downloads and transcribes the new recording. Each old file id must answer 404 to `files.get`
  and `revisions.list`, and each new file must hold one revision. It also checks that "orange
  tractor ninety" stays gone, the database files included.
- The database check counts each phrase twice in every file: as adjacent words, as a
  conversation's rows hold it, and each distinctive word on its own ("orange" and "tractor",
  "purple" and "elephant"; the number is left out, because live transcription may write it as
  digits), as SQLite's search index holds it: each word as its own term, in sorted order, never
  next to its neighbour. A word matches only where a word starts, so "contractor" is not
  "tractor". Only the words the precheck found in no file are counted on their own, because
  `grep` cannot tell which conversation a word in a binary file belongs to; with `--session` the
  precheck does not run, and no word is. On an index page each term after the first is stored as
  the part that differs from the term before it, so a word that shares its first letters with
  its neighbour can still escape `grep`. The UI search cannot see what is left in the index
  either: it joins the live rows, and a deleted row has none. So an A11 PASS does not show that
  the index is clean. What shows it is the delete's rebuild of the index and its Go tests
  (`internal/storage/search_index_erase_test.go`), which read the database, its log and the
  backup for a one-word secret.
