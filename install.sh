#!/bin/sh
# Chewe installer for Linux and macOS.
#
#   curl -fsSL https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.sh | sh
#
# Options (after `sh -s --` when piping):
#   --version <tag>   install that release (default: the latest; a pre-release
#                     when there is no stable release yet)
#   --service         Linux: also install chewe as a systemd service that runs
#                     `chewe serve` as its own user, with data in /var/lib/chewe
#   --dir <path>      where to put the binary (default: /usr/local/bin as root
#                     or with --service, otherwise ~/.local/bin)
#   --no-path         don't add the install folder to your shell's PATH
#
# Environment: CHEWE_VERSION, CHEWE_INSTALL_DIR and CHEWE_NO_MODIFY_PATH=1 do
# the same as the options.
set -eu

REPO="ngandugilbert/chewe"
VERSION="${CHEWE_VERSION:-}"
INSTALL_DIR="${CHEWE_INSTALL_DIR:-}"
NO_PATH="${CHEWE_NO_MODIFY_PATH:-}"
SERVICE=""

info() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33mwarning:\033[0m %s\n' "$*" >&2; }
die() {
	printf '\033[1;31merror:\033[0m %s\n' "$*" >&2
	exit 1
}

while [ $# -gt 0 ]; do
	case "$1" in
	--version) [ $# -ge 2 ] || die "--version needs a value"; VERSION="$2"; shift 2 ;;
	--version=*) VERSION="${1#*=}"; shift ;;
	--dir) [ $# -ge 2 ] || die "--dir needs a value"; INSTALL_DIR="$2"; shift 2 ;;
	--dir=*) INSTALL_DIR="${1#*=}"; shift ;;
	--service) SERVICE=1; shift ;;
	--no-path) NO_PATH=1; shift ;;
	-h | --help) sed -n '2,17p' "$0" 2>/dev/null || true; exit 0 ;;
	*) die "unknown option $1 (see --help)" ;;
	esac
done

# --- platform ---------------------------------------------------------------
case "$(uname -s)" in
Linux) OS=linux ;;
Darwin) OS=darwin ;;
*) die "unsupported system $(uname -s): on Windows use install.ps1 (see the README)" ;;
esac
case "$(uname -m)" in
x86_64 | amd64) ARCH=amd64 ;;
aarch64 | arm64) ARCH=arm64 ;;
*) die "unsupported processor $(uname -m): Chewe is built for amd64 and arm64" ;;
esac
[ -z "$SERVICE" ] || [ "$OS" = linux ] || die "--service is for Linux (systemd); on macOS run 'chewe serve' yourself"

if [ "$(id -u)" -eq 0 ]; then SUDO=""; else SUDO="sudo"; fi
need_root() {
	[ -z "$SUDO" ] && return 0
	command -v sudo >/dev/null 2>&1 || die "$1 needs root: run this as root or install sudo"
}

# --- download helpers -------------------------------------------------------
if command -v curl >/dev/null 2>&1; then
	fetch() { curl -fsSL "$1"; }
	fetch_to() { curl -fsSL -o "$2" "$1"; }
elif command -v wget >/dev/null 2>&1; then
	fetch() { wget -qO- "$1"; }
	fetch_to() { wget -qO "$2" "$1"; }
else
	die "curl or wget is needed"
fi

tag_from() { sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1; }

if [ -z "$VERSION" ]; then
	VERSION="$(fetch "https://api.github.com/repos/$REPO/releases/latest" 2>/dev/null | tag_from || true)"
	if [ -z "$VERSION" ]; then # no stable release yet: take the newest pre-release
		VERSION="$(fetch "https://api.github.com/repos/$REPO/releases?per_page=1" 2>/dev/null | tag_from || true)"
	fi
	[ -n "$VERSION" ] || die "couldn't find a release of $REPO (offline, or GitHub's API rate limit; try --version v0.1.0)"
fi
case "$VERSION" in v*) ;; *) VERSION="v$VERSION" ;; esac
NUM="${VERSION#v}"
ASSET="chewe_${NUM}_${OS}_${ARCH}.tar.gz"
BASE="https://github.com/$REPO/releases/download/$VERSION"

TMP="$(mktemp -d 2>/dev/null || mktemp -d -t chewe)"
trap 'rm -rf "$TMP"' EXIT INT TERM

info "Downloading Chewe $VERSION for $OS/$ARCH"
fetch_to "$BASE/$ASSET" "$TMP/$ASSET" || die "download failed: $BASE/$ASSET"
fetch_to "$BASE/checksums.txt" "$TMP/checksums.txt" || die "download failed: $BASE/checksums.txt"

want="$(grep " $ASSET\$" "$TMP/checksums.txt" | cut -d' ' -f1)"
[ -n "$want" ] || die "$ASSET is not listed in checksums.txt"
if command -v sha256sum >/dev/null 2>&1; then
	got="$(sha256sum "$TMP/$ASSET" | cut -d' ' -f1)"
elif command -v shasum >/dev/null 2>&1; then
	got="$(shasum -a 256 "$TMP/$ASSET" | cut -d' ' -f1)"
else
	die "sha256sum or shasum is needed to verify the download"
fi
[ "$want" = "$got" ] || die "checksum mismatch for $ASSET: the download is corrupt or was tampered with"
info "Checksum verified"

mkdir -p "$TMP/pkg"
tar -xzf "$TMP/$ASSET" -C "$TMP/pkg"
[ -f "$TMP/pkg/chewe" ] || die "the archive has no chewe binary"

# --- install the binary -----------------------------------------------------
if [ -z "$INSTALL_DIR" ]; then
	if [ -n "$SERVICE" ] || [ -z "$SUDO" ]; then INSTALL_DIR=/usr/local/bin; else INSTALL_DIR="$HOME/.local/bin"; fi
fi
[ -n "$SERVICE" ] && [ "$INSTALL_DIR" != /usr/local/bin ] && die "--service installs to /usr/local/bin; leave out --dir"

AS=""
if ! mkdir -p "$INSTALL_DIR" 2>/dev/null || [ ! -w "$INSTALL_DIR" ]; then
	need_root "installing to $INSTALL_DIR"
	AS="$SUDO"
	$AS mkdir -p "$INSTALL_DIR"
fi
# Copy then rename, so a running chewe (the service) is replaced cleanly.
$AS cp "$TMP/pkg/chewe" "$INSTALL_DIR/.chewe.new"
$AS chmod 0755 "$INSTALL_DIR/.chewe.new"
$AS mv -f "$INSTALL_DIR/.chewe.new" "$INSTALL_DIR/chewe"
info "Installed $INSTALL_DIR/chewe"

# --- PATH -------------------------------------------------------------------
on_path() { case ":$PATH:" in *":$1:"*) return 0 ;; esac; return 1; }
PATH_NOTE=""
if [ -z "$NO_PATH" ] && ! on_path "$INSTALL_DIR"; then
	shell="$(basename "${SHELL:-sh}")"
	case "$shell" in
	zsh) rc="${ZDOTDIR:-$HOME}/.zshrc"; line="export PATH=\"$INSTALL_DIR:\$PATH\"" ;;
	bash)
		if [ "$OS" = darwin ]; then rc="$HOME/.bash_profile"; else rc="$HOME/.bashrc"; fi
		line="export PATH=\"$INSTALL_DIR:\$PATH\""
		;;
	fish) rc="$HOME/.config/fish/conf.d/chewe.fish"; line="fish_add_path \"$INSTALL_DIR\"" ;;
	*) rc="$HOME/.profile"; line="export PATH=\"$INSTALL_DIR:\$PATH\"" ;;
	esac
	if [ -f "$rc" ] && grep -qF "$line" "$rc"; then
		:
	else
		mkdir -p "$(dirname "$rc")"
		printf '\n# Added by the Chewe installer\n%s\n' "$line" >>"$rc"
		info "Added $INSTALL_DIR to PATH in $rc"
	fi
	PATH_NOTE="Open a new terminal (or run: $line) so 'chewe' is found."
fi

# --- Linux service ------------------------------------------------------------
if [ -n "$SERVICE" ]; then
	command -v systemctl >/dev/null 2>&1 || die "--service needs systemd (systemctl not found)"
	need_root "setting up the service"
	DATA=/var/lib/chewe
	if ! id chewe >/dev/null 2>&1; then
		NOLOGIN="$(command -v nologin || echo /usr/sbin/nologin)"
		if command -v useradd >/dev/null 2>&1; then
			$SUDO useradd --system --user-group --home-dir "$DATA" --create-home --shell "$NOLOGIN" chewe
		else
			$SUDO adduser --system --group --home "$DATA" --shell "$NOLOGIN" chewe
		fi
		info "Created system user chewe"
	fi
	$SUDO mkdir -p "$DATA"
	$SUDO chown chewe:chewe "$DATA"
	$SUDO chmod 0700 "$DATA"

	[ -f "$TMP/pkg/deploy/chewe.service" ] || die "the archive has no deploy/chewe.service"
	$SUDO cp "$TMP/pkg/deploy/chewe.service" /etc/systemd/system/chewe.service
	$SUDO chmod 0644 /etc/systemd/system/chewe.service
	$SUDO systemctl daemon-reload
	$SUDO systemctl enable chewe >/dev/null
	info "Installed and enabled the chewe service"

	if $SUDO test -f "$DATA/chewe.yaml"; then
		$SUDO systemctl restart chewe
		info "Restarted chewe with the new version (logs: journalctl -u chewe -f)"
	else
		cat <<EOF

Next, set Chewe up as the service user. This opens the chat, where you pick
a provider and model and connect Slack or Discord with /connect:

    sudo -u chewe -H $INSTALL_DIR/chewe -config $DATA/chewe.yaml chat

Then quit the chat (ctrl+c) and start the service:

    sudo systemctl start chewe
    journalctl -u chewe -f
EOF
	fi
fi

# --- done -------------------------------------------------------------------
if v="$("$INSTALL_DIR/chewe" version 2>/dev/null)"; then
	info "$v is ready"
else
	warn "$INSTALL_DIR/chewe was installed but didn't run on this machine"
fi
[ -z "$PATH_NOTE" ] || printf '\n%s\n' "$PATH_NOTE"
if [ -z "$SERVICE" ]; then
	printf '\nStart with:  chewe chat\n'
	[ "$OS" != linux ] || printf 'Run it as a service later:  curl -fsSL https://raw.githubusercontent.com/%s/main/install.sh | sh -s -- --service\n' "$REPO"
fi
