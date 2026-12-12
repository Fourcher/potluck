#!/bin/sh
# Installs Potluck on Linux for the current user (no root needed):
#
#   curl -fsSL https://github.com/Fourcher/potluck/releases/latest/download/install.sh | sh
#
# It downloads the Potluck program for this computer, checks it against the release's
# checksums, puts it in ~/.local/bin, adds Potluck to the applications menu, and starts it.
# To remove Potluck: rm ~/.local/bin/potluck ~/.local/bin/potluck-desktop ~/.local/share/applications/potluck.desktop
# ~/.config/autostart/potluck.desktop (there when a spare computer starts Potluck at login,
# a switch on its page) and the ~/Potluck folder (its settings and models).
set -eu

REPO="Fourcher/potluck"
BASE="https://github.com/$REPO/releases/latest/download"
BIN_DIR="${POTLUCK_BIN_DIR:-$HOME/.local/bin}"
DATA_DIR="${POTLUCK_DATA:-$HOME/Potluck}"

say() { printf '%s\n' "$*"; }
fail() { printf 'Potluck install: %s\n' "$*" >&2; exit 1; }

[ "$(uname -s)" = Linux ] || fail "this installer is for Linux. Mac and Windows downloads are at https://github.com/$REPO/releases/latest"
case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *) fail "Potluck has no build for $(uname -m) yet" ;;
esac
FILE="potluck-linux-$ARCH"

if command -v curl >/dev/null 2>&1; then
  get() { curl -fsSL -A potluck-installer -o "$2" "$1"; }
elif command -v wget >/dev/null 2>&1; then
  get() { wget -q -U potluck-installer -O "$2" "$1"; }
else
  fail "needs curl or wget"
fi

TMP=$(mktemp -d 2>/dev/null || mktemp -d -t potluck)
trap 'rm -rf "$TMP"' EXIT
trap 'rm -rf "$TMP"; exit 130' INT
trap 'rm -rf "$TMP"; exit 143' TERM

say "Downloading Potluck for Linux ($ARCH)..."
get "$BASE/$FILE" "$TMP/$FILE" || fail "download failed"
get "$BASE/SHA256SUMS.txt" "$TMP/SHA256SUMS.txt" || fail "could not download the checksums"

WANT=$(awk -v f="$FILE" '$2 == f || $2 == ("*" f) { print $1; exit }' "$TMP/SHA256SUMS.txt")
[ -n "$WANT" ] || fail "the release has no checksum for $FILE"
if command -v sha256sum >/dev/null 2>&1; then
  GOT=$(sha256sum "$TMP/$FILE" | awk '{ print $1 }')
elif command -v shasum >/dev/null 2>&1; then
  GOT=$(shasum -a 256 "$TMP/$FILE" | awk '{ print $1 }')
elif command -v openssl >/dev/null 2>&1; then
  GOT=$(openssl dgst -sha256 "$TMP/$FILE" | sed 's/.*= //')
else
  fail "needs sha256sum, shasum, or openssl to verify checksums"
fi
[ "$WANT" = "$GOT" ] || fail "the download did not match its checksum, so it was not installed"

mkdir -p "$BIN_DIR"
# Stop a Potluck that is already running from here, so the new one can take its place cleanly.
if command -v curl >/dev/null 2>&1; then
  curl -fsS -X POST -H "X-Potluck: 1" "http://127.0.0.1:7716/api/quit" >/dev/null 2>&1 || true
elif command -v wget >/dev/null 2>&1; then
  wget -q --method=POST --header="X-Potluck: 1" -O /dev/null "http://127.0.0.1:7716/api/quit" >/dev/null 2>&1 || true
fi
if [ -x "$BIN_DIR/potluck" ] && command -v pgrep >/dev/null 2>&1; then
  i=0
  while [ "$i" -lt 5 ] && pgrep -f "^$BIN_DIR/potluck([[:space:]]|$)" >/dev/null 2>&1; do
    sleep 1
    i=$((i + 1))
  done
  if pgrep -f "^$BIN_DIR/potluck([[:space:]]|$)" >/dev/null 2>&1 && command -v pkill >/dev/null 2>&1; then
    pkill -f "^$BIN_DIR/potluck([[:space:]]|$)" 2>/dev/null || true
    sleep 1
  fi
fi
mv "$TMP/$FILE" "$BIN_DIR/potluck"
chmod 755 "$BIN_DIR/potluck"
say "Installed $("$BIN_DIR/potluck" version 2>/dev/null || echo Potluck) to $BIN_DIR/potluck"

# A native-window desktop launcher + menu entry on Linux desktops (matches macOS/Windows app windows).
cat > "$BIN_DIR/potluck-desktop" <<'LAUNCH'
#!/bin/sh
set -e
BIN_DIR="$(dirname "$0")"
DATA_DIR="${POTLUCK_DATA:-$HOME/Potluck}"
URL="${POTLUCK_URL:-http://127.0.0.1:7716}"
mkdir -p "$DATA_DIR/logs"
probe() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsS -H "X-Potluck: 1" "$URL/api/state" >/dev/null 2>&1
  elif command -v wget >/dev/null 2>&1; then
    wget -q --header="X-Potluck: 1" -O /dev/null "$URL/api/state" >/dev/null 2>&1
  else
    return 1
  fi
}
if ! probe; then
  nohup "$BIN_DIR/potluck" --data "$DATA_DIR" --no-browser >> "$DATA_DIR/logs/potluck.log" 2>&1 < /dev/null &
  POTLUCK_PID=$!
  i=0
  while [ "$i" -lt 15 ]; do
    probe && break
    if ! kill -0 "$POTLUCK_PID" 2>/dev/null; then
      break
    fi
    sleep 1
    i=$((i + 1))
  done
  if ! probe; then
    ERR_TAIL="$(tail -n 12 "$DATA_DIR/logs/potluck.log" 2>/dev/null || echo 'See potluck.log for details.')"
    MSG="Potluck failed to start on $URL. Recent log output:\n\n$ERR_TAIL"
    printf '%b\n' "$MSG" >&2
    if command -v zenity >/dev/null 2>&1; then
      zenity --error --title="Potluck failed to start" --text="$MSG" 2>/dev/null || true
    elif command -v kdialog >/dev/null 2>&1; then
      kdialog --error "$MSG" --title "Potluck failed to start" 2>/dev/null || true
    elif command -v notify-send >/dev/null 2>&1; then
      notify-send -u critical "Potluck failed to start" "$ERR_TAIL" 2>/dev/null || true
    fi
    exit 1
  fi
fi
if command -v python3 >/dev/null 2>&1 && python3 -c "import gi; gi.require_version('Gtk', '3.0'); (gi.require_version('WebKit2', '4.1') if '4.1' in gi.Repository.get_default().enumerate_versions('WebKit2') else gi.require_version('WebKit2', '4.0')); from gi.repository import Gtk, WebKit2" 2>/dev/null; then
  exec python3 - "$URL" <<'PY'
import os, sys, webbrowser, gi
gi.require_version('Gtk', '3.0')
vers = gi.Repository.get_default().enumerate_versions('WebKit2')
gi.require_version('WebKit2', '4.1' if '4.1' in vers else '4.0')
from gi.repository import Gtk, WebKit2
def open_win(uri):
    w = Gtk.Window(title="Potluck")
    w.set_default_size(1180, 820)
    w.set_wmclass("potluck", "Potluck")
    v = WebKit2.WebView()
    def on_create(view, nav):
        req = nav.get_request()
        target = req.get_uri() if req else ""
        if target.startswith("http://127.0.0.1:") or target.startswith("http://localhost:"):
            open_win(target)
        elif target.startswith("http://") or target.startswith("https://"):
            webbrowser.open(target)
        return None
    def on_perm(view, req):
        cur = view.get_uri() or ""
        if isinstance(req, WebKit2.UserMediaPermissionRequest) and (cur.startswith("http://127.0.0.1:") or cur.startswith("http://localhost:")):
            req.allow()
            return True
        return False
    def on_download(ctx, dl):
        def decide(d, suggested):
            dlg = Gtk.FileChooserDialog(title="Save file", parent=w, action=Gtk.FileChooserAction.SAVE)
            dlg.add_buttons(Gtk.STOCK_CANCEL, Gtk.ResponseType.CANCEL, Gtk.STOCK_SAVE, Gtk.ResponseType.OK)
            dlg.set_current_name(suggested or "download")
            if dlg.run() == Gtk.ResponseType.OK:
                d.set_destination("file://" + dlg.get_filename())
                dlg.destroy()
                return True
            dlg.destroy()
            d.cancel()
            return True
        dl.connect("decide-destination", decide)
    v.connect("create", on_create)
    v.connect("permission-request", on_perm)
    v.get_context().connect("download-started", on_download)
    v.load_uri(uri)
    w.add(v)
    w.connect("destroy", lambda *_: Gtk.main_quit() if len(Gtk.Window.list_toplevels()) <= 1 else None)
    w.show_all()
open_win(sys.argv[1])
Gtk.main()
PY
fi
for br in chromium chromium-browser google-chrome brave-browser microsoft-edge epiphany; do
  if command -v "$br" >/dev/null 2>&1; then
    case "$br" in
      epiphany) exec "$br" --application-mode "$URL" ;;
      *) exec "$br" --app="$URL" ;;
    esac
  fi
done
exec xdg-open "$URL"
LAUNCH
chmod 755 "$BIN_DIR/potluck-desktop"

APPS="${XDG_DATA_HOME:-$HOME/.local/share}/applications"
ICONS="${XDG_DATA_HOME:-$HOME/.local/share}/icons/hicolor/scalable/apps"
if [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ] || [ -d "$APPS" ]; then
  mkdir -p "$APPS" "$ICONS"
  cat > "$ICONS/potluck.svg" <<'SVG'
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><circle cx="32" cy="32" r="30" fill="#c2410c"/><circle cx="20" cy="28" r="6.8" fill="#fff"/><circle cx="44" cy="28" r="6.8" fill="#fff"/><circle cx="32" cy="44" r="6.8" fill="#fff"/></svg>
SVG
  EXEC_PATH=$(printf '%s' "$BIN_DIR/potluck-desktop" | sed 's/\\/\\\\/g; s/"/\\"/g; s/%/%%/g')
  cat > "$APPS/potluck.desktop" <<EOF
[Desktop Entry]
Type=Application
Name=Potluck
Comment=Private AI on the computers you already own
Exec="$EXEC_PATH"
Icon=potluck
StartupWMClass=potluck
Terminal=false
Categories=Utility;Network;
EOF
  say "Added Potluck desktop app to your applications menu."
fi

case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) say "Note: $BIN_DIR is not on your PATH. Add it, or run $BIN_DIR/potluck directly." ;;
esac

# Start it now, in the background, unless asked not to (POTLUCK_NO_START=1).
if [ "${POTLUCK_NO_START:-}" != 1 ]; then
  mkdir -p "$DATA_DIR/logs"
  if [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]; then
    nohup "$BIN_DIR/potluck-desktop" >> "$DATA_DIR/logs/potluck.log" 2>&1 < /dev/null &
    say "Potluck is starting. Its desktop window opens shortly (http://127.0.0.1:7716)."
  else
    nohup "$BIN_DIR/potluck" --data "$DATA_DIR" --no-browser >> "$DATA_DIR/logs/potluck.log" 2>&1 < /dev/null &
    say "Potluck is running. No desktop here, so open http://127.0.0.1:7716 on this computer"
    say "(or through an SSH tunnel), or join it to your main computer with:"
    say "  $BIN_DIR/potluck join --main <main computer's address> --data $DATA_DIR"
  fi
fi
