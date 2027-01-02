#!/usr/bin/env bash
# Copies the packages of Envoy's Go module (packages/envoy of cybermonklabs/legion, module
# github.com/sjawhar/envoy, Apache License 2.0) that Ghost Wispr's native Envoy path needs, at one
# commit, into third_party/envoy. go.mod replaces the module with that directory.
#
# usage: third_party/copy-envoy.sh <full commit>
#
# Never edit the copy by hand: run this again with another commit, then `go mod tidy`, and build
# with -ldflags "-X github.com/sjawhar/envoy/internal/buildversion.commit=$(cat third_party/envoy/COMMIT)"
# (the Makefile does), so the message servers see which library a connection runs.
#
# The module's own go.mod requires what all of Envoy's packages need. The last step runs
# `go mod tidy` in the copy, which keeps only the modules the copied packages import, at the
# versions the module's go.mod names, so Ghost Wispr's build takes no other module's version from
# it. That step needs the Go toolchain and the module proxy.
set -euo pipefail
commit=${1:?usage: third_party/copy-envoy.sh <full commit>}
[[ $commit =~ ^[0-9a-f]{40}$ ]] || { echo "copy-envoy: $commit is not a full commit" >&2; exit 2; }
target=$(cd "$(dirname "$0")" && pwd)/envoy
packages=(checknames cievidence cipheraddr cipherclient clock commitid httpoutage
  internal/buildversion internal/cipher/{githubname,jws,netaddr,oauthwire,proof,record} internal/cipherclient
  internal/connend internal/contracts internal/contracts/keyshape internal/ctxlock internal/dpopproof internal/fold
  internal/googleidentity internal/id internal/nettimeout internal/oauthrefusal internal/oidc internal/prtext
  internal/redact internal/redirects internal/serverwait listenerwire listenerwire/native nativeclient natsconn
  natscred natsdial natsurl tlsalert)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git init -q "$work"
git -C "$work" remote add origin https://github.com/cybermonklabs/legion.git
git -C "$work" fetch -q --depth=1 --filter=blob:none origin "$commit"
git -C "$work" sparse-checkout set --no-cone /LICENSE /packages/envoy/go.mod /packages/envoy/go.sum \
  "${packages[@]/#//packages/envoy/}"
git -C "$work" -c advice.detachedHead=false checkout -q "$commit"
rm -rf "$target"
mkdir -p "$target"
cp "$work"/LICENSE "$work"/packages/envoy/go.{mod,sum} "$target"
for package in "${packages[@]}"; do
  mkdir -p "$target/$package"
  find "$work/packages/envoy/$package" -maxdepth 1 -type f ! -name '*_test.go' ! -name BUILD.bazel -exec cp {} "$target/$package" \;
done
echo "$commit" >"$target/COMMIT"
(cd "$target" && GOWORK=off GOFLAGS=-mod=mod go mod tidy)
