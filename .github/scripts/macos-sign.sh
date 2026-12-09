#!/bin/bash
# Signs a macOS binary with the Developer ID in MACOS_CERT_P12 (a base64
# .p12) and MACOS_CERT_PASSWORD, with the hardened runtime and a secure
# timestamp, then checks the result. release.yml runs it on every macOS
# build; ci.yml runs it against a throwaway identity, so a change here is
# tried before a release depends on it. The keychain it makes lives in
# RUNNER_TEMP; release.yml's clean-up step deletes it.
set -euo pipefail
bin="$1"
kc="$RUNNER_TEMP/signing.keychain-db"
kcpass="$(uuidgen)"
printf '%s' "$MACOS_CERT_P12" | base64 --decode > "$RUNNER_TEMP/cert.p12"
security create-keychain -p "$kcpass" "$kc"
security set-keychain-settings -lut 21600 "$kc"
security unlock-keychain -p "$kcpass" "$kc"
security import "$RUNNER_TEMP/cert.p12" -P "$MACOS_CERT_PASSWORD" -A -t cert -f pkcs12 -k "$kc"
security set-key-partition-list -S apple-tool:,apple: -s -k "$kcpass" "$kc" > /dev/null
# shellcheck disable=SC2046
security list-keychains -d user -s "$kc" $(security list-keychains -d user | tr -d '"')
identity="$(security find-identity -v -p codesigning "$kc" | awk -F'"' '/Developer ID Application/ { print $2; exit }')"
if [ -z "$identity" ]; then
  echo "::error::MACOS_CERT_P12 holds no Developer ID Application identity."; exit 1
fi
codesign --force --options runtime --timestamp --sign "$identity" "$bin"
codesign --verify --strict --verbose=2 "$bin"
details="$(codesign -dv --verbose=4 "$bin" 2>&1)"
echo "$details" | grep -q 'flags=0x10000(runtime)' || { echo "::error::No hardened runtime"; exit 1; }
echo "$details" | grep -q '^Authority=Developer ID Application' || { echo "::error::Not signed with a Developer ID"; exit 1; }
echo "$details" | grep -q '^Timestamp=' || { echo "::error::No secure timestamp"; exit 1; }
echo "Signed $bin as $identity"
