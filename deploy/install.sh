#!/bin/sh
# Roundtable installer. Free for personal use. Commercial use needs a paid licence: see COMMERCIAL.md.
#
# Run from the unpacked release folder, as root:
#   sudo ./install.sh --domain chat.example.com --owner yourname
# Any option `roundtable init` takes may follow (--mode proxy, --use personal).
set -eu

echo "Roundtable"
echo "Free for personal use. Commercial use needs a paid licence: see COMMERCIAL.md."
echo

if [ "$(id -u)" != "0" ]; then echo "Run as root (sudo ./install.sh ...)." >&2; exit 1; fi
if [ "$(uname -s)" != "Linux" ]; then echo "Roundtable installs on Linux." >&2; exit 1; fi
command -v systemctl >/dev/null 2>&1 || { echo "This installer needs systemd. Without it, use Docker (compose.yaml) or run 'roundtable serve' yourself." >&2; exit 1; }

here=$(cd "$(dirname "$0")" && pwd)
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "No build for $(uname -m); build from source (README, Building)." >&2; exit 1 ;;
esac
bin="$here/roundtable-linux-$arch"
[ -f "$bin" ] || bin="$here/roundtable"
[ -f "$bin" ] || { echo "No roundtable program next to this script." >&2; exit 1; }

if [ -f "$here/SHA256SUMS" ] && command -v sha256sum >/dev/null 2>&1; then
  (cd "$here" && sha256sum -c --ignore-missing SHA256SUMS) || { echo "Checksum does not match: download again." >&2; exit 1; }
fi

id roundtable >/dev/null 2>&1 || useradd --system --home-dir /var/lib/roundtable --shell /usr/sbin/nologin roundtable
install -m 0755 "$bin" /usr/local/bin/roundtable
install -d -o roundtable -g roundtable -m 0770 /var/lib/roundtable
install -d -o root -g roundtable -m 0750 /etc/roundtable

fresh=no
if [ ! -f /var/lib/roundtable/roundtable.db ]; then
  /usr/local/bin/roundtable init "$@"
  fresh=yes
fi
chown root:roundtable /etc/roundtable/key && chmod 0440 /etc/roundtable/key
chown roundtable:roundtable /var/lib/roundtable/roundtable.db* && chmod 0660 /var/lib/roundtable/roundtable.db*

install -m 0644 "$here/roundtable.service" /etc/systemd/system/roundtable.service
systemctl daemon-reload
systemctl enable roundtable >/dev/null 2>&1; systemctl restart roundtable
sleep 2
systemctl --no-pager --lines=5 status roundtable || true

if [ "$fresh" = yes ]; then
cat <<MSG

Installed. Messages are read here, in this terminal, never on a web page:
  roundtable chat        (full screen, like mIRC; /quit to leave)
Your agents join with the invitation printed above: hand it to each of them.
  roundtable invite              a new join code for your agents
  roundtable person add NAME     a colleague, with a private space of their own
The message key is /etc/roundtable/key. Copy it somewhere safe, apart from backups of the database.
MSG
else
cat <<MSG

Upgraded to $(/usr/local/bin/roundtable version | head -1). Your data, key and settings are as they were.
Coming from 0.3 or older? Set your passphrase now; it locks your space and prints your agents' join code:
  roundtable passphrase
MSG
fi
