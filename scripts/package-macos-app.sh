#!/usr/bin/env bash
set -euo pipefail

# Packages apps/macos-menubar as a Universal (arm64 + x86_64) macOS .app bundle
# with an embedded Universal Go xtwin binary, optional Developer ID signing and
# Apple notarization, and .zip / .dmg distribution archives.

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

APP_NAME="XTwinMenuBar"
BUNDLE_ID="io.xtwin.menubar"
OUT_DIR="$REPO_ROOT/dist/macos"
FORMATS="zip,dmg"
VERSION=""
SKIP_GO_EMBED="0"
XTWIN_BIN=""
SWIFT_BIN=""
DRY_RUN="0"

usage() {
  cat <<'EOF'
Usage: package-macos-app.sh [OPTIONS]

Build and package the XTwin macOS menu bar companion as a Universal (.app / .zip / .dmg) release.

Options:
  --version <ver>       Release version string (default: git tag/describe or v0.1.0-dev)
  --out-dir <dir>       Output directory (default: dist/macos)
  --bundle-id <id>      CFBundleIdentifier (default: io.xtwin.menubar)
  --app-name <name>     App bundle and executable name (default: XTwinMenuBar)
  --formats <csv>       Comma-separated formats: app, zip, dmg (default: zip,dmg)
  --skip-go-embed       Do not build or embed the Go xtwin CLI inside Contents/MacOS/
  --xtwin-bin <path>    Embed a pre-built xtwin binary instead of compiling Go
  --swift-bin <path>    Use a pre-built XTwinMenuBar binary instead of running swift build
  --dry-run             Print resolved configuration and output paths without building
  -h, --help            Show this help message

Environment (optional Developer ID signing & Apple notarization):
  APPLE_SIGN_IDENTITY           Developer ID Application certificate identity (falls back to ad-hoc)
  SKIP_NOTARIZE                 Set to 1 to skip notarization even when credentials are set
  APPLE_NOTARY_KEY_PATH         App Store Connect API key (.p8) file path
  APPLE_NOTARY_KEY_ID           App Store Connect API key ID
  APPLE_NOTARY_ISSUER_ID        App Store Connect API issuer UUID
  APPLE_ID                      Apple ID email (alternative to API key notarization)
  APPLE_TEAM_ID                 Apple Developer Team ID
  APPLE_APP_SPECIFIC_PASSWORD   Apple ID app-specific password
EOF
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

require_arg() {
  if [ "$#" -lt 2 ] || [ -z "${2:-}" ]; then
    die "option $1 requires a value"
  fi
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --version)
      require_arg "$@"
      VERSION="$2"
      shift 2
      ;;
    --out-dir)
      require_arg "$@"
      OUT_DIR="$2"
      shift 2
      ;;
    --bundle-id)
      require_arg "$@"
      BUNDLE_ID="$2"
      shift 2
      ;;
    --app-name)
      require_arg "$@"
      APP_NAME="$2"
      shift 2
      ;;
    --formats)
      require_arg "$@"
      FORMATS="$2"
      shift 2
      ;;
    --skip-go-embed)
      SKIP_GO_EMBED="1"
      shift
      ;;
    --xtwin-bin)
      require_arg "$@"
      XTWIN_BIN="$2"
      shift 2
      ;;
    --swift-bin)
      require_arg "$@"
      SWIFT_BIN="$2"
      shift 2
      ;;
    --dry-run)
      DRY_RUN="1"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown option: $1 (run with --help)"
      ;;
  esac
done

if [ -n "$XTWIN_BIN" ] && [ "$SKIP_GO_EMBED" = "1" ]; then
  die "--xtwin-bin cannot be combined with --skip-go-embed"
fi

# Resolve relative OUT_DIR against REPO_ROOT if not absolute.
case "$OUT_DIR" in
  /*) ;;
  *) OUT_DIR="$REPO_ROOT/$OUT_DIR" ;;
esac

# Parse requested formats (app, zip, dmg).
WANT_ZIP="0"
WANT_DMG="0"
OLD_IFS="$IFS"
IFS=','
for raw_fmt in $FORMATS; do
  fmt="$(printf '%s' "$raw_fmt" | tr -d '[:space:]')"
  case "$fmt" in
    "")
      ;;
    app)
      ;;
    zip)
      WANT_ZIP="1"
      ;;
    dmg)
      WANT_DMG="1"
      ;;
    *)
      IFS="$OLD_IFS"
      die "unsupported format '$fmt' (allowed: app, zip, dmg)"
      ;;
  esac
done
IFS="$OLD_IFS"

# Resolve version defaults from git metadata.
GIT_COMMIT="$(git -C "$REPO_ROOT" rev-parse --short=8 HEAD 2>/dev/null || printf 'dev')"
GIT_TAG="$(git -C "$REPO_ROOT" describe --tags --exact-match 2>/dev/null || git -C "$REPO_ROOT" tag --points-at HEAD 2>/dev/null | head -n 1 || true)"
GIT_DESCRIBE="$(git -C "$REPO_ROOT" describe --tags --abbrev=8 2>/dev/null || true)"

if [ -z "$VERSION" ]; then
  if [ -n "$GIT_TAG" ]; then
    VERSION="$GIT_TAG"
  elif [ -n "$GIT_DESCRIBE" ]; then
    VERSION="$GIT_DESCRIBE"
  else
    VERSION="v0.1.0-$GIT_COMMIT"
  fi
fi

# Normalize version strings for archive names and CFBundleVersion.
PLAIN_VERSION="${VERSION#v}"
PLAIN_VERSION="$(printf '%s' "$PLAIN_VERSION" | tr '/' '-')"
if [ -z "$PLAIN_VERSION" ]; then
  PLAIN_VERSION="0.1.0"
fi
SHORT_VERSION="$PLAIN_VERSION"

BUILD_VERSION="0.1.0"
if printf '%s' "$PLAIN_VERSION" | grep -Eq '^[0-9]+(\.[0-9]+){1,2}'; then
  BUILD_VERSION="$(printf '%s' "$PLAIN_VERSION" | sed -E 's/^([0-9]+(\.[0-9]+){1,2}).*$/\1/')"
fi
if [ -n "${GITHUB_RUN_NUMBER:-}" ] && printf '%s' "${GITHUB_RUN_NUMBER}" | grep -Eq '^[0-9]+$'; then
  BUILD_VERSION="${BUILD_VERSION}.${GITHUB_RUN_NUMBER}"
fi

# Resolve signing and notarization configuration.
APPLE_SIGN_IDENTITY="${APPLE_SIGN_IDENTITY:-}"
SKIP_NOTARIZE="${SKIP_NOTARIZE:-0}"
APPLE_NOTARY_KEY_PATH="${APPLE_NOTARY_KEY_PATH:-}"
APPLE_NOTARY_KEY_ID="${APPLE_NOTARY_KEY_ID:-}"
APPLE_NOTARY_ISSUER_ID="${APPLE_NOTARY_ISSUER_ID:-}"
APPLE_ID="${APPLE_ID:-}"
APPLE_TEAM_ID="${APPLE_TEAM_ID:-}"
APPLE_APP_SPECIFIC_PASSWORD="${APPLE_APP_SPECIFIC_PASSWORD:-}"

SIGNING_MODE="ad-hoc"
if [ -n "$APPLE_SIGN_IDENTITY" ]; then
  SIGNING_MODE="developer-id"
fi

NOTARY_MODE="disabled"
if [ -n "$APPLE_SIGN_IDENTITY" ] && [ "$SKIP_NOTARIZE" != "1" ]; then
  if [ -n "$APPLE_NOTARY_KEY_PATH" ] && [ -n "$APPLE_NOTARY_KEY_ID" ] && [ -n "$APPLE_NOTARY_ISSUER_ID" ]; then
    NOTARY_MODE="enabled (api-key)"
  elif [ -n "$APPLE_ID" ] && [ -n "$APPLE_TEAM_ID" ] && [ -n "$APPLE_APP_SPECIFIC_PASSWORD" ]; then
    NOTARY_MODE="enabled (apple-id)"
  fi
fi

ARTIFACT_BASE="${APP_NAME}_${PLAIN_VERSION}_darwin_universal"
APP_DIR="$OUT_DIR/${APP_NAME}.app"
ZIP_PATH="$OUT_DIR/${ARTIFACT_BASE}.zip"
DMG_PATH="$OUT_DIR/${ARTIFACT_BASE}.dmg"
CHECKSUMS_PATH="$OUT_DIR/${ARTIFACT_BASE}_checksums.txt"

EMBED_GO_LABEL="yes (universal arm64 + x86_64)"
if [ "$SKIP_GO_EMBED" = "1" ]; then
  EMBED_GO_LABEL="no (--skip-go-embed)"
elif [ -n "$XTWIN_BIN" ]; then
  EMBED_GO_LABEL="custom ($XTWIN_BIN)"
fi

SWIFT_LABEL="swift build (universal arm64 + x86_64)"
if [ -n "$SWIFT_BIN" ]; then
  SWIFT_LABEL="custom ($SWIFT_BIN)"
fi

if [ "$DRY_RUN" = "1" ]; then
  cat <<EOF
XTwin macOS App Packager (dry-run)
  repo_root:      $REPO_ROOT
  version:        $VERSION
  plain_version:  $PLAIN_VERSION
  bundle_version: $BUILD_VERSION
  app_name:       $APP_NAME
  bundle_id:      $BUNDLE_ID
  out_dir:        $OUT_DIR
  swift_binary:   $SWIFT_LABEL
  embed_xtwin:    $EMBED_GO_LABEL
  signing:        $SIGNING_MODE
  notarization:   $NOTARY_MODE
  app_bundle:     $APP_DIR
EOF
  if [ "$WANT_ZIP" = "1" ]; then
    printf '  zip_archive:    %s\n' "$ZIP_PATH"
  fi
  if [ "$WANT_DMG" = "1" ]; then
    printf '  dmg_archive:    %s\n' "$DMG_PATH"
  fi
  if [ "$WANT_ZIP" = "1" ] || [ "$WANT_DMG" = "1" ]; then
    printf '  checksums:      %s\n' "$CHECKSUMS_PATH"
  fi
  exit 0
fi

if [ "$(uname -s)" != "Darwin" ]; then
  die "macOS app packaging requires Darwin (found $(uname -s))"
fi

for required_cmd in swift lipo codesign ditto plutil shasum; do
  command -v "$required_cmd" >/dev/null 2>&1 || die "missing required macOS tool: $required_cmd"
done
if [ "$WANT_DMG" = "1" ]; then
  command -v hdiutil >/dev/null 2>&1 || die "missing required tool for dmg packaging: hdiutil"
fi
if [ "$NOTARY_MODE" != "disabled" ]; then
  command -v xcrun >/dev/null 2>&1 || die "missing required tool for notarization: xcrun"
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/xtwin-macos-pkg.XXXXXX")"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

mkdir -p "$OUT_DIR"

verify_universal_archs() {
  local bin_path="$1"
  local label="$2"
  local archs
  archs="$(lipo -archs "$bin_path" 2>/dev/null || true)"
  printf '==> %s architectures: %s\n' "$label" "$archs"
  case " $archs " in
    *" arm64 "*) ;;
    *) die "$label ($bin_path) is missing arm64 slice (found: $archs)" ;;
  esac
  case " $archs " in
    *" x86_64 "*) ;;
    *) die "$label ($bin_path) is missing x86_64 slice (found: $archs)" ;;
  esac
}

sign_macho_or_bundle() {
  local target="$1"
  if [ "$SIGNING_MODE" = "developer-id" ]; then
    codesign --force --options runtime --timestamp --sign "$APPLE_SIGN_IDENTITY" "$target"
  else
    codesign --force --sign - "$target"
  fi
}

notarize_item() {
  local artifact="$1"
  if [ "$NOTARY_MODE" = "enabled (api-key)" ]; then
    xcrun notarytool submit "$artifact" \
      --key "$APPLE_NOTARY_KEY_PATH" \
      --key-id "$APPLE_NOTARY_KEY_ID" \
      --issuer "$APPLE_NOTARY_ISSUER_ID" \
      --wait
  elif [ "$NOTARY_MODE" = "enabled (apple-id)" ]; then
    xcrun notarytool submit "$artifact" \
      --apple-id "$APPLE_ID" \
      --team-id "$APPLE_TEAM_ID" \
      --password "$APPLE_APP_SPECIFIC_PASSWORD" \
      --wait
  fi
}

# 1. Build or resolve Swift menu bar executable.
RESOLVED_SWIFT_BIN="$SWIFT_BIN"
if [ -z "$RESOLVED_SWIFT_BIN" ]; then
  printf '==> Building Universal Swift binary (%s)...\n' "$APP_NAME"
  swift build --package-path "$REPO_ROOT/apps/macos-menubar" -c release --arch arm64
  SWIFT_ARM64_DIR="$(swift build --package-path "$REPO_ROOT/apps/macos-menubar" -c release --arch arm64 --show-bin-path)"
  swift build --package-path "$REPO_ROOT/apps/macos-menubar" -c release --arch x86_64
  SWIFT_X86_64_DIR="$(swift build --package-path "$REPO_ROOT/apps/macos-menubar" -c release --arch x86_64 --show-bin-path)"

  [ -x "$SWIFT_ARM64_DIR/$APP_NAME" ] || die "built arm64 Swift executable not found at $SWIFT_ARM64_DIR/$APP_NAME"
  [ -x "$SWIFT_X86_64_DIR/$APP_NAME" ] || die "built x86_64 Swift executable not found at $SWIFT_X86_64_DIR/$APP_NAME"

  RESOLVED_SWIFT_BIN="$TMP_DIR/${APP_NAME}-universal"
  lipo -create "$SWIFT_ARM64_DIR/$APP_NAME" "$SWIFT_X86_64_DIR/$APP_NAME" -output "$RESOLVED_SWIFT_BIN"
  chmod 0755 "$RESOLVED_SWIFT_BIN"
  verify_universal_archs "$RESOLVED_SWIFT_BIN" "$APP_NAME"
else
  [ -x "$RESOLVED_SWIFT_BIN" ] || die "custom --swift-bin is not executable: $RESOLVED_SWIFT_BIN"
fi

# 2. Build or resolve Go xtwin CLI binary to embed inside Contents/MacOS/xtwin.
RESOLVED_XTWIN_BIN=""
if [ "$SKIP_GO_EMBED" != "1" ]; then
  if [ -n "$XTWIN_BIN" ]; then
    [ -x "$XTWIN_BIN" ] || die "custom --xtwin-bin is not executable: $XTWIN_BIN"
    RESOLVED_XTWIN_BIN="$XTWIN_BIN"
  else
    command -v go >/dev/null 2>&1 || die "missing Go toolchain to build embedded xtwin binary (or pass --skip-go-embed / --xtwin-bin)"
    BUILD_TIME="$(date -u +'%Y-%m-%dT%H:%M:%SZ')"
    BUILD_USER="${XTWIN_BUILD_USER:-$(git -C "$REPO_ROOT" config user.name 2>/dev/null || whoami)}"
    GO_TAG_VAL="${GIT_TAG:-none}"
    GO_LDFLAGS="-s -w -X github.com/double12gzh/xtwin/pkg/version.Version=$VERSION -X github.com/double12gzh/xtwin/pkg/version.GitTag=$GO_TAG_VAL -X github.com/double12gzh/xtwin/pkg/version.GitCommit=$GIT_COMMIT -X github.com/double12gzh/xtwin/pkg/version.BuildTime=$BUILD_TIME -X github.com/double12gzh/xtwin/pkg/version.BuildUser=$BUILD_USER"

    printf '==> Building Universal Go xtwin binary (darwin/arm64 + darwin/amd64)...\n'
    (
      cd "$REPO_ROOT"
      CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$GO_LDFLAGS" -o "$TMP_DIR/xtwin-arm64" ./cmd/xtwin
      CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags "$GO_LDFLAGS" -o "$TMP_DIR/xtwin-amd64" ./cmd/xtwin
    )
    RESOLVED_XTWIN_BIN="$TMP_DIR/xtwin-universal"
    lipo -create "$TMP_DIR/xtwin-arm64" "$TMP_DIR/xtwin-amd64" -output "$RESOLVED_XTWIN_BIN"
    chmod 0755 "$RESOLVED_XTWIN_BIN"
    verify_universal_archs "$RESOLVED_XTWIN_BIN" "xtwin"
  fi
fi

# 3. Assemble .app bundle.
printf '==> Assembling %s...\n' "$APP_DIR"
rm -rf "$APP_DIR"
mkdir -p "$APP_DIR/Contents/MacOS" "$APP_DIR/Contents/Resources"

cp "$RESOLVED_SWIFT_BIN" "$APP_DIR/Contents/MacOS/$APP_NAME"
chmod 0755 "$APP_DIR/Contents/MacOS/$APP_NAME"

if [ -n "$RESOLVED_XTWIN_BIN" ]; then
  cp "$RESOLVED_XTWIN_BIN" "$APP_DIR/Contents/MacOS/xtwin"
  chmod 0755 "$APP_DIR/Contents/MacOS/xtwin"
fi

printf 'APPL????' > "$APP_DIR/Contents/PkgInfo"

ICON_PLIST_ENTRY=""
ICON_SOURCE="$REPO_ROOT/apps/macos-menubar/Resources/AppIcon.icns"
if [ -f "$ICON_SOURCE" ]; then
  cp "$ICON_SOURCE" "$APP_DIR/Contents/Resources/AppIcon.icns"
  ICON_PLIST_ENTRY="  <key>CFBundleIconFile</key>
  <string>AppIcon</string>"
fi

xml_escape() {
  printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' -e 's/"/\&quot;/g'
}

ESC_APP_NAME="$(xml_escape "$APP_NAME")"
ESC_BUNDLE_ID="$(xml_escape "$BUNDLE_ID")"
ESC_SHORT_VERSION="$(xml_escape "$SHORT_VERSION")"
ESC_BUILD_VERSION="$(xml_escape "$BUILD_VERSION")"

cat > "$APP_DIR/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleDisplayName</key>
  <string>XTwin</string>
  <key>CFBundleExecutable</key>
  <string>${ESC_APP_NAME}</string>
  <key>CFBundleIdentifier</key>
  <string>${ESC_BUNDLE_ID}</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>XTwin</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${ESC_SHORT_VERSION}</string>
  <key>CFBundleVersion</key>
  <string>${ESC_BUILD_VERSION}</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSHighResolutionCapable</key>
  <true/>
  <key>NSSupportsAutomaticTermination</key>
  <false/>
  <key>NSSupportsSuddenTermination</key>
  <false/>
${ICON_PLIST_ENTRY}
</dict>
</plist>
EOF

plutil -lint "$APP_DIR/Contents/Info.plist" >/dev/null

# 4. Sign inside-out (embedded CLI first, then outer .app bundle).
printf '==> Signing bundle (%s)...\n' "$SIGNING_MODE"
if [ -f "$APP_DIR/Contents/MacOS/xtwin" ]; then
  sign_macho_or_bundle "$APP_DIR/Contents/MacOS/xtwin"
fi
sign_macho_or_bundle "$APP_DIR"
codesign --verify --deep --strict --verbose=2 "$APP_DIR"

# 5. Notarize .app if Developer ID + notary credentials are configured.
if [ "$NOTARY_MODE" != "disabled" ]; then
  printf '==> Notarizing %s.app (%s)...\n' "$APP_NAME" "$NOTARY_MODE"
  NOTARY_APP_ZIP="$TMP_DIR/${APP_NAME}-notarize.zip"
  ditto -c -k --keepParent "$APP_DIR" "$NOTARY_APP_ZIP"
  notarize_item "$NOTARY_APP_ZIP"
  xcrun stapler staple "$APP_DIR"
fi

GENERATED_ARCHIVES=()

# 6. Package .zip archive (after stapling .app if notarized).
if [ "$WANT_ZIP" = "1" ]; then
  printf '==> Creating %s...\n' "$ZIP_PATH"
  rm -f "$ZIP_PATH"
  ditto -c -k --keepParent "$APP_DIR" "$ZIP_PATH"
  GENERATED_ARCHIVES+=("$(basename "$ZIP_PATH")")
fi

# 7. Package .dmg disk image with Applications symlink.
if [ "$WANT_DMG" = "1" ]; then
  printf '==> Creating %s...\n' "$DMG_PATH"
  DMG_STAGE="$TMP_DIR/dmg-stage"
  mkdir -p "$DMG_STAGE"
  ditto "$APP_DIR" "$DMG_STAGE/${APP_NAME}.app"
  ln -s /Applications "$DMG_STAGE/Applications"

  rm -f "$DMG_PATH"
  dmg_attempt=1
  while [ "$dmg_attempt" -le 3 ]; do
    if hdiutil create -volname "XTwin" -srcfolder "$DMG_STAGE" -ov -format UDZO "$DMG_PATH"; then
      break
    fi
    if [ "$dmg_attempt" -eq 3 ]; then
      die "hdiutil create failed after 3 attempts"
    fi
    printf 'hdiutil create failed (attempt %d/3), retrying in 2s...\n' "$dmg_attempt" >&2
    dmg_attempt=$((dmg_attempt + 1))
    sleep 2
  done

  if [ "$SIGNING_MODE" = "developer-id" ]; then
    codesign --force --timestamp --sign "$APPLE_SIGN_IDENTITY" "$DMG_PATH"
  fi
  if [ "$NOTARY_MODE" != "disabled" ]; then
    printf '==> Notarizing DMG...\n'
    notarize_item "$DMG_PATH"
    xcrun stapler staple "$DMG_PATH"
  fi
  GENERATED_ARCHIVES+=("$(basename "$DMG_PATH")")
fi

# 8. Generate SHA-256 checksums for produced archives.
if [ "${#GENERATED_ARCHIVES[@]}" -gt 0 ]; then
  printf '==> Writing %s...\n' "$CHECKSUMS_PATH"
  (
    cd "$OUT_DIR"
    shasum -a 256 "${GENERATED_ARCHIVES[@]}" > "$(basename "$CHECKSUMS_PATH")"
  )
fi

printf '==> Done! Outputs in %s:\n' "$OUT_DIR"
ls -lh "$OUT_DIR"
