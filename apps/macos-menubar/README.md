# XTwin macOS Menu Bar Companion

A lightweight, zero-external-dependency SwiftUI `MenuBarExtra` shell for macOS 13+ that accompanies the pure-Go `xtwin` binary. All rich management screens stay in XTwin's embedded Web Console; this companion strictly focuses on four desktop tasks:

1. **Daemon Supervision (`DaemonController.swift`)**: Locates `xtwin` (`XTWIN_BIN`, bundled app executable, `PATH`, `~/.local/bin`, `/opt/homebrew/bin`, `/usr/local/bin`), supervises `xtwin serve --web` start/stop/restart with clean termination on app quit, polls `/healthz` and local status for the green/yellow/red menu bar indicator, and mints a 30-second single-use login URL via `xtwin web login-url -o json` for one-click Web Console launch.
2. **Realtime Event Stream (`SSEClient.swift`)**: Connects to `/api/v1/events/stream` with Bearer or session cookie authentication and exponential backoff reconnects, parsing pending approval, budget, and status events (and gracefully degrading to polling when the backend returns `501 Not Implemented`).
3. **Native Approval Notifications (`ApprovalNotifier.swift`)**: Registers `UNUserNotificationCenter` quick actions (`APPROVE` / `REJECT`) and posts native macOS banners for new pending approvals, routing action callbacks back to `POST /api/approvals/{id}/decide`. Safely degrades to a no-op when run outside a `.app` bundle via `swift run`.
4. **Menu Bar UI (`MenuBarView.swift`, `XTwinMenuBarApp.swift`)**: Displays status indicator and pending approval count in the menu bar, workspace selector, monthly token budget progress, inline approval actions, daemon controls, **Open Web Console**, and **Quit**.

## Install

Install both the `xtwin` CLI and Universal `XTwinMenuBar.app` (SHA-256 verified) with one command on macOS:

```bash
curl -fsSL https://raw.githubusercontent.com/double12gzh/xtwin/main/scripts/install.sh | sh -s -- --with-macos-app
open /Applications/XTwinMenuBar.app 2>/dev/null || open ~/Applications/XTwinMenuBar.app
```

Or install via Homebrew Cask (pass `--no-quarantine` while builds are ad-hoc signed) or download `XTwinMenuBar_<version>_darwin_universal.dmg` / `.zip` directly from [GitHub Releases](https://github.com/double12gzh/xtwin/releases):

```bash
brew install --cask --no-quarantine double12gzh/tap/xtwin-menubar
```

## Requirements

- macOS 13.0 (Ventura) or later
- Swift 5.9+ toolchain (Xcode 15+ or Xcode Command Line Tools)
- An installed `xtwin` binary (e.g. via Homebrew, `~/.local/bin/xtwin`, or `make build` from the repository root)

## Build, Test & Run

```bash
cd apps/macos-menubar

# Build the Swift package
swift build

# Run unit tests (Xcode 15+ / full Xcode toolchain)
swift test

# If running with Xcode Command Line Tools only (without Xcode.app), pass CLT's Swift Testing framework search paths:
swift test \
  -Xswiftc -F -Xswiftc /Library/Developer/CommandLineTools/Library/Developer/Frameworks \
  -Xlinker -F -Xlinker /Library/Developer/CommandLineTools/Library/Developer/Frameworks \
  -Xlinker -rpath -Xlinker /Library/Developer/CommandLineTools/Library/Developer/Frameworks \
  -Xlinker -rpath -Xlinker /Library/Developer/CommandLineTools/Library/Developer/usr/lib

# Run directly from the command line (native notifications degrade gracefully outside .app)
swift run XTwinMenuBar
```

To point at a specific `xtwin` binary during development:

```bash
XTWIN_BIN=/path/to/xtwin swift run XTwinMenuBar
```

## App Bundle & Universal Packaging (`.app` / `.zip` / `.dmg`)

macOS `UNUserNotificationCenter` requires the executable to run inside a signed `.app` bundle with a valid `CFBundleIdentifier` in `Info.plist`. Use the repository packaging script (or `make package-macos-app`) to build a **Universal (`arm64` + `x86_64`)** `XTwinMenuBar.app` with an embedded Universal Go `xtwin` CLI binary:

```bash
# From repository root
make package-macos-app

# Or invoke the packager directly
./scripts/package-macos-app.sh --version v1.2.1 --out-dir dist/macos --formats zip,dmg
```

This produces:

- `dist/macos/XTwinMenuBar.app` (with `Contents/MacOS/XTwinMenuBar`, embedded `Contents/MacOS/xtwin`, `LSUIElement = true`, and `Info.plist`)
- `dist/macos/XTwinMenuBar_<version>_darwin_universal.zip`
- `dist/macos/XTwinMenuBar_<version>_darwin_universal.dmg`
- `dist/macos/XTwinMenuBar_<version>_darwin_universal_checksums.txt`

### GitHub Actions Automation & Signing

- **CI (`.github/workflows/ci.yml`)**: The `macos-menubar` job runs `swift test` on `macos-15` and builds/uploads the Universal `.zip` + `.dmg` + checksums artifact (`XTwinMenuBar-macos-universal`) on every `main` push and PR.
- **Release (`.github/workflows/release.yml`)**: Pushing a `v*` tag runs `macos-app`, attaches the Universal `.zip`, `.dmg`, and checksums file to the GitHub Release, and (when `HOMEBREW_TAP_GITHUB_TOKEN` is configured) updates `Casks/xtwin-menubar.rb` in `double12gzh/homebrew-tap` for non-prerelease tags.
- **Ad-hoc vs. Developer ID Signing**: Without signing secrets, builds fall back to ad-hoc signing (`codesign --force --sign -`). If a user downloads an ad-hoc build from GitHub, macOS Gatekeeper may quarantine it until cleared once:
  ```bash
  xattr -dr com.apple.quarantine /Applications/XTwinMenuBar.app
  ```
- **Optional Apple Developer ID & Notarization Secrets**: Configure these repository secrets in GitHub to enable full Developer ID signing and Apple notarization + stapling in `release.yml`:
  - `APPLE_CERTIFICATE_P12_BASE64` — Base64-encoded `.p12` Developer ID Application certificate
  - `APPLE_CERTIFICATE_PASSWORD` — Password for the `.p12` certificate
  - `APPLE_SIGN_IDENTITY` — Signing identity string (for example, `Developer ID Application: Example Corp (TEAMID)`)
  - `APPLE_NOTARY_KEY_P8_BASE64`, `APPLE_NOTARY_KEY_ID`, `APPLE_NOTARY_ISSUER_ID` — App Store Connect API key credentials (or `APPLE_ID`, `APPLE_TEAM_ID`, `APPLE_APP_SPECIFIC_PASSWORD`)
