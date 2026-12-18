#!/bin/sh
# XTwin one-line installer (POSIX sh).
# Downloads a prebuilt release archive, verifies its SHA256 checksum against
# checksums.txt, and installs the `xtwin` binary.
set -eu

REPO="${XTWIN_INSTALL_REPO:-double12gzh/xtwin}"
BASE_URL="${XTWIN_INSTALL_BASE_URL:-https://github.com/${REPO}/releases/download}"
VERSION=""
BIN_DIR=""
APP_DIR=""
WITH_MACOS_APP=0
DRY_RUN=0
TMP_DIR=""

usage() {
	cat <<'EOF'
Usage: install.sh [OPTIONS]

Install the XTwin (`xtwin`) CLI from GitHub Releases with SHA256 verification.

Options:
  --version <vX.Y.Z>   Install a specific release version (default: latest)
  --bin-dir <dir>      Target install directory for xtwin CLI (default: ~/.local/bin, fallback /usr/local/bin)
  --with-macos-app     On macOS, also install Universal XTwinMenuBar.app (skipped on non-macOS)
  --app-dir <dir>      Target install directory for XTwinMenuBar.app (default: /Applications, fallback ~/Applications)
  --dry-run            Print resolved platform, URLs, and target path without modifying disk
  -h, --help           Show this help message

Environment overrides:
  XTWIN_BIN_DIR             Default target directory when --bin-dir is omitted
  XTWIN_APP_DIR             Default macOS app directory when --app-dir is omitted
  XTWIN_INSTALL_REPO        GitHub repository (default: double12gzh/xtwin)
  XTWIN_INSTALL_BASE_URL    Override release download base URL (for mirrors or tests)
  XTWIN_INSTALL_OS          Override detected OS (darwin|linux)
  XTWIN_INSTALL_ARCH        Override detected architecture (amd64|arm64)
EOF
}

log() {
	printf '%s\n' "$*"
}

err() {
	printf 'error: %s\n' "$*" >&2
}

cleanup() {
	if [ -n "${TMP_DIR:-}" ] && [ -d "$TMP_DIR" ]; then
		rm -rf "$TMP_DIR"
	fi
}

parse_args() {
	while [ "$#" -gt 0 ]; do
		case "$1" in
			--version|-v)
				if [ "$#" -lt 2 ] || [ -z "$2" ]; then
					err "--version requires a value (e.g. v1.0.0)"
					exit 2
				fi
				VERSION="$2"
				shift 2
				;;
			--version=*)
				VERSION="${1#--version=}"
				if [ -z "$VERSION" ]; then
					err "--version requires a non-empty value"
					exit 2
				fi
				shift
				;;
			--bin-dir|-b)
				if [ "$#" -lt 2 ] || [ -z "$2" ]; then
					err "--bin-dir requires a directory path"
					exit 2
				fi
				BIN_DIR="$2"
				shift 2
				;;
			--bin-dir=*)
				BIN_DIR="${1#--bin-dir=}"
				if [ -z "$BIN_DIR" ]; then
					err "--bin-dir requires a non-empty directory path"
					exit 2
				fi
				shift
				;;
			--with-macos-app)
				WITH_MACOS_APP=1
				shift
				;;
			--app-dir|-a)
				if [ "$#" -lt 2 ] || [ -z "$2" ]; then
					err "--app-dir requires a directory path"
					exit 2
				fi
				APP_DIR="$2"
				shift 2
				;;
			--app-dir=*)
				APP_DIR="${1#--app-dir=}"
				if [ -z "$APP_DIR" ]; then
					err "--app-dir requires a non-empty directory path"
					exit 2
				fi
				shift
				;;
			--dry-run|-n)
				DRY_RUN=1
				shift
				;;
			-h|--help)
				usage
				exit 0
				;;
			*)
				err "unknown argument: $1"
				usage >&2
				exit 2
				;;
		esac
	done
}

detect_os() {
	if [ -n "${XTWIN_INSTALL_OS:-}" ]; then
		raw_os="$XTWIN_INSTALL_OS"
	else
		raw_os="$(uname -s)"
	fi
	case "$raw_os" in
		Darwin|darwin)
			printf 'darwin'
			;;
		Linux|linux)
			printf 'linux'
			;;
		*)
			err "unsupported OS: ${raw_os} (supported: darwin, linux)"
			exit 1
			;;
	esac
}

detect_arch() {
	if [ -n "${XTWIN_INSTALL_ARCH:-}" ]; then
		raw_arch="$XTWIN_INSTALL_ARCH"
	else
		raw_arch="$(uname -m)"
	fi
	case "$raw_arch" in
		x86_64|amd64)
			printf 'amd64'
			;;
		arm64|aarch64)
			printf 'arm64'
			;;
		*)
			err "unsupported architecture: ${raw_arch} (supported: amd64, arm64)"
			exit 1
			;;
	esac
}

resolve_bin_dir() {
	if [ -n "$BIN_DIR" ]; then
		printf '%s' "$BIN_DIR"
		return
	fi
	if [ -n "${XTWIN_BIN_DIR:-}" ]; then
		printf '%s' "$XTWIN_BIN_DIR"
		return
	fi
	if [ -n "${HOME:-}" ]; then
		candidate="${HOME}/.local/bin"
		if [ "$DRY_RUN" -eq 1 ]; then
			printf '%s' "$candidate"
			return
		fi
		if [ -d "$candidate" ] && [ -w "$candidate" ]; then
			printf '%s' "$candidate"
			return
		fi
		if mkdir -p "$candidate" 2>/dev/null && [ -w "$candidate" ]; then
			printf '%s' "$candidate"
			return
		fi
	fi
	printf '/usr/local/bin'
}

resolve_app_dir() {
	if [ -n "$APP_DIR" ]; then
		printf '%s' "$APP_DIR"
		return
	fi
	if [ -n "${XTWIN_APP_DIR:-}" ]; then
		printf '%s' "$XTWIN_APP_DIR"
		return
	fi
	if [ -d "/Applications" ] && [ -w "/Applications" ]; then
		printf '/Applications'
		return
	fi
	if [ -n "${HOME:-}" ]; then
		candidate="${HOME}/Applications"
		if [ "$DRY_RUN" -eq 1 ]; then
			printf '%s' "$candidate"
			return
		fi
		if [ -d "$candidate" ] && [ -w "$candidate" ]; then
			printf '%s' "$candidate"
			return
		fi
		if mkdir -p "$candidate" 2>/dev/null && [ -w "$candidate" ]; then
			printf '%s' "$candidate"
			return
		fi
	fi
	printf '/Applications'
}

download_file() {
	url="$1"
	dest="$2"
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --retry 2 --connect-timeout 15 -o "$dest" "$url"
	elif command -v wget >/dev/null 2>&1; then
		wget -q --timeout=15 -O "$dest" "$url"
	else
		err "neither curl nor wget is installed"
		exit 1
	fi
}

resolve_latest_tag() {
	latest_url="https://github.com/${REPO}/releases/latest"
	api_url="https://api.github.com/repos/${REPO}/releases/latest"
	tag=""

	if command -v curl >/dev/null 2>&1; then
		# Prefer HTTP redirect first (avoids GitHub API anonymous rate limits).
		effective="$(curl -fsSLI --connect-timeout 10 -o /dev/null -w '%{url_effective}' "$latest_url" 2>/dev/null || true)"
		case "$effective" in
			*/releases/tag/*)
				tag="${effective##*/releases/tag/}"
				;;
		esac
		if [ -z "$tag" ]; then
			tag="$(curl -fsSL --connect-timeout 10 "$api_url" 2>/dev/null \
				| sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' \
				| head -n 1 || true)"
		fi
	elif command -v wget >/dev/null 2>&1; then
		tag="$(wget -q --timeout=10 -O - "$api_url" 2>/dev/null \
			| sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' \
			| head -n 1 || true)"
	fi

	printf '%s' "$tag"
}

sha256_file() {
	target="$1"
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$target" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$target" | awk '{print $1}'
	else
		err "neither sha256sum nor shasum is installed; cannot verify checksum"
		exit 1
	fi
}

print_path_hint() {
	target_dir="$1"
	case ":${PATH:-}:" in
		*":${target_dir}:"*)
			;;
		*)
			log ""
			log "Note: ${target_dir} is not currently on your PATH."
			log "Add it to your shell profile:"
			log "  export PATH=\"${target_dir}:\$PATH\""
			;;
	esac
}

main() {
	parse_args "$@"

	OS="$(detect_os)"
	ARCH="$(detect_arch)"
	TARGET_BIN_DIR="$(resolve_bin_dir)"

	if [ -z "$VERSION" ] || [ "$VERSION" = "latest" ]; then
		TAG="$(resolve_latest_tag)"
		if [ -z "$TAG" ]; then
			if [ "$DRY_RUN" -eq 1 ]; then
				TAG="v0.0.0-latest"
				printf 'warning: could not query GitHub for latest release tag; showing placeholder in dry-run\n' >&2
			else
				err "failed to resolve latest release tag for ${REPO}; pass --version <vX.Y.Z> explicitly"
				exit 1
			fi
		fi
	else
		case "$VERSION" in
			v*) TAG="$VERSION" ;;
			*)  TAG="v${VERSION}" ;;
		esac
	fi

	VER="${TAG#v}"
	ARCHIVE="xtwin_${VER}_${OS}_${ARCH}.tar.gz"
	ARCHIVE_URL="${BASE_URL}/${TAG}/${ARCHIVE}"
	CHECKSUMS_URL="${BASE_URL}/${TAG}/checksums.txt"
	TARGET_PATH="${TARGET_BIN_DIR}/xtwin"

	APP_ARCHIVE="XTwinMenuBar_${VER}_darwin_universal.zip"
	APP_CHECKSUMS="XTwinMenuBar_${VER}_darwin_universal_checksums.txt"
	APP_ARCHIVE_URL="${BASE_URL}/${TAG}/${APP_ARCHIVE}"
	APP_CHECKSUMS_URL="${BASE_URL}/${TAG}/${APP_CHECKSUMS}"
	TARGET_APP_DIR="$(resolve_app_dir)"
	APP_TARGET_PATH="${TARGET_APP_DIR}/XTwinMenuBar.app"

	if [ "$DRY_RUN" -eq 1 ]; then
		log "XTwin installer (dry-run)"
		log "  repo:      ${REPO}"
		log "  version:   ${TAG}"
		log "  os/arch:   ${OS}/${ARCH}"
		log "  archive:   ${ARCHIVE_URL}"
		log "  checksums: ${CHECKSUMS_URL}"
		log "  target:    ${TARGET_PATH}"
		if [ "$WITH_MACOS_APP" -eq 1 ]; then
			if [ "$OS" = "darwin" ]; then
				log "  macos_app:     ${APP_ARCHIVE_URL}"
				log "  app_checksums: ${APP_CHECKSUMS_URL}"
				log "  app_target:    ${APP_TARGET_PATH}"
			else
				log "  macos_app: skipped (${OS} is not macOS)"
			fi
		fi
		print_path_hint "$TARGET_BIN_DIR"
		exit 0
	fi

	if ! command -v tar >/dev/null 2>&1; then
		err "tar is required to extract ${ARCHIVE}"
		exit 1
	fi

	TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/xtwin-install.XXXXXX")"
	trap cleanup EXIT INT TERM HUP

	log "Downloading ${ARCHIVE_URL} ..."
	download_file "$ARCHIVE_URL" "${TMP_DIR}/${ARCHIVE}"

	log "Downloading ${CHECKSUMS_URL} ..."
	download_file "$CHECKSUMS_URL" "${TMP_DIR}/checksums.txt"

	EXPECTED_SHA="$(awk -v f="$ARCHIVE" '$2 == f || $2 == ("*" f) { print $1; exit }' "${TMP_DIR}/checksums.txt")"
	if [ -z "$EXPECTED_SHA" ]; then
		err "checksum entry for ${ARCHIVE} not found in checksums.txt"
		exit 1
	fi

	ACTUAL_SHA="$(sha256_file "${TMP_DIR}/${ARCHIVE}")"
	if [ "$EXPECTED_SHA" != "$ACTUAL_SHA" ]; then
		err "SHA256 mismatch for ${ARCHIVE} (expected ${EXPECTED_SHA}, got ${ACTUAL_SHA})"
		exit 1
	fi
	log "Checksum verified (sha256: ${ACTUAL_SHA})"

	mkdir -p "${TMP_DIR}/extract"
	tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "${TMP_DIR}/extract"

	if [ ! -f "${TMP_DIR}/extract/xtwin" ] || [ -L "${TMP_DIR}/extract/xtwin" ]; then
		err "expected regular file 'xtwin' inside ${ARCHIVE}"
		exit 1
	fi

	mkdir -p "$TARGET_BIN_DIR"
	if [ ! -w "$TARGET_BIN_DIR" ]; then
		err "target directory ${TARGET_BIN_DIR} is not writable; re-run with --bin-dir <writable-dir> or appropriate permissions"
		exit 1
	fi

	STAGED_BIN="${TARGET_BIN_DIR}/.xtwin.tmp.$$"
	cp "${TMP_DIR}/extract/xtwin" "$STAGED_BIN"
	chmod 0755 "$STAGED_BIN"
	mv -f "$STAGED_BIN" "$TARGET_PATH"

	log "Installed xtwin (${TAG}) to ${TARGET_PATH}"
	if [ "$WITH_MACOS_APP" -eq 1 ]; then
		if [ "$OS" = "darwin" ]; then
			install_macos_app
		else
			log "Skipping XTwinMenuBar.app installation (${OS} is not macOS)."
		fi
	fi
	print_path_hint "$TARGET_BIN_DIR"
}

install_macos_app() {
	log "Downloading ${APP_ARCHIVE_URL} ..."
	download_file "$APP_ARCHIVE_URL" "${TMP_DIR}/${APP_ARCHIVE}"

	log "Downloading ${APP_CHECKSUMS_URL} ..."
	download_file "$APP_CHECKSUMS_URL" "${TMP_DIR}/${APP_CHECKSUMS}"

	APP_EXPECTED_SHA="$(awk -v f="$APP_ARCHIVE" '$2 == f || $2 == ("*" f) { print $1; exit }' "${TMP_DIR}/${APP_CHECKSUMS}")"
	if [ -z "$APP_EXPECTED_SHA" ]; then
		err "checksum entry for ${APP_ARCHIVE} not found in ${APP_CHECKSUMS}"
		exit 1
	fi

	APP_ACTUAL_SHA="$(sha256_file "${TMP_DIR}/${APP_ARCHIVE}")"
	if [ "$APP_EXPECTED_SHA" != "$APP_ACTUAL_SHA" ]; then
		err "SHA256 mismatch for ${APP_ARCHIVE} (expected ${APP_EXPECTED_SHA}, got ${APP_ACTUAL_SHA})"
		exit 1
	fi
	log "App checksum verified (sha256: ${APP_ACTUAL_SHA})"

	mkdir -p "${TMP_DIR}/app-extract"
	if command -v ditto >/dev/null 2>&1; then
		ditto -x -k "${TMP_DIR}/${APP_ARCHIVE}" "${TMP_DIR}/app-extract"
	elif command -v unzip >/dev/null 2>&1; then
		unzip -q "${TMP_DIR}/${APP_ARCHIVE}" -d "${TMP_DIR}/app-extract"
	else
		err "ditto or unzip is required to extract ${APP_ARCHIVE}"
		exit 1
	fi

	EXTRACTED_APP="${TMP_DIR}/app-extract/XTwinMenuBar.app"
	if [ ! -d "$EXTRACTED_APP" ] || [ -L "$EXTRACTED_APP" ] || [ ! -f "${EXTRACTED_APP}/Contents/MacOS/XTwinMenuBar" ]; then
		err "expected XTwinMenuBar.app bundle inside ${APP_ARCHIVE}"
		exit 1
	fi

	mkdir -p "$TARGET_APP_DIR"
	if [ ! -w "$TARGET_APP_DIR" ]; then
		err "target app directory ${TARGET_APP_DIR} is not writable; re-run with --app-dir <writable-dir> or appropriate permissions"
		exit 1
	fi

	STAGED_APP="${TARGET_APP_DIR}/.XTwinMenuBar.app.tmp.$$"
	rm -rf "$STAGED_APP"
	if command -v ditto >/dev/null 2>&1; then
		ditto "$EXTRACTED_APP" "$STAGED_APP"
	else
		cp -R "$EXTRACTED_APP" "$STAGED_APP"
	fi
	chmod 0755 "${STAGED_APP}/Contents/MacOS/XTwinMenuBar"
	if [ -f "${STAGED_APP}/Contents/MacOS/xtwin" ]; then
		chmod 0755 "${STAGED_APP}/Contents/MacOS/xtwin"
	fi

	rm -rf "$APP_TARGET_PATH"
	mv -f "$STAGED_APP" "$APP_TARGET_PATH"

	log "Installed XTwinMenuBar.app (${TAG}) to ${APP_TARGET_PATH}"
	log "Launch with: open \"${APP_TARGET_PATH}\""
}

main "$@"
