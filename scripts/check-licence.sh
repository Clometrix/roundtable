#!/bin/sh
# Roundtable. Free for personal use. Commercial use needs a paid licence: see COMMERCIAL.md.
#
# Fails when any place a person or an AI reads first is missing the licence.
# With --release it also fails while COMMERCIAL.md has no contact address.
set -u
cd "$(dirname "$0")/.."
sentence="Free for personal use. Commercial use needs a paid licence"
h1="// Roundtable. Copyright 2026 Panopedia Pte. Ltd."
h2="// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence."
bad=0

for f in $(find . -name '*.go' -not -path './dist/*'); do
  if [ "$(sed -n 1p "$f")" != "$h1" ] || [ "$(sed -n 2p "$f")" != "$h2" ]; then
    echo "missing licence header: $f"; bad=1
  fi
done
for f in $(find . -name '*.md' -not -path './dist/*') LICENSE deploy/install.sh deploy/roundtable.service Dockerfile compose.yaml scripts/build.sh; do
  if ! head -n 5 "$f" | grep -q "$sentence"; then
    echo "licence sentence not in the first 5 lines: $f"; bad=1
  fi
done
grep -q 'const Licence = "Free for personal use. Commercial use needs a paid licence: see COMMERCIAL.md."' internal/chat/chat.go || { echo "chat.Licence changed"; bad=1; }
grep -q '"Roundtable: " + sv.LicenceState()' internal/mcpserver/mcpserver.go || { echo "MCP instructions no longer open with the licence"; bad=1; }
if [ "${1:-}" = "--release" ] && ! grep -q 'PublicKey = "[A-Za-z0-9+/]\{43\}="' internal/licence/licence.go; then
  echo "internal/licence/licence.go carries no licence public key: set it from https://www.clometrix.com/api/roundtable/v1/public-key"; bad=1
fi
[ $bad = 0 ] && echo "licence: every place carries it"
exit $bad
