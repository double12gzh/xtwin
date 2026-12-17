# XTwin macOS Menu Bar Companion

A lightweight, zero-external-dependency SwiftUI `MenuBarExtra` shell for macOS 13+ that accompanies the pure-Go `xtwin` binary. All rich management screens stay in XTwin's embedded Web Console; this companion strictly focuses on four desktop tasks:

1. **Daemon Supervision (`DaemonController.swift`)**: Locates `xtwin` (`XTWIN_BIN`, bundled app executable, `PATH`, `~/.local/bin`, `/opt/homebrew/bin`, `/usr/local/bin`), supervises `xtwin serve --web` start/stop/restart with clean termination on app quit, polls `/healthz` and local status for the green/yellow/red menu bar indicator, and mints a 30-second single-use login URL via `xtwin web login-url -o json` for one-click Web Console launch.
2. **Realtime Event Stream (`SSEClient.swift`)**: Connects to `/api/v1/events/stream` with Bearer or session cookie authentication and exponential backoff reconnects, parsing pending approval, budget, and status events (and gracefully degrading to polling when the backend returns `501 Not Implemented`).
3. **Native Approval Notifications (`ApprovalNotifier.swift`)**: Registers `UNUserNotificationCenter` quick actions (`APPROVE` / `REJECT`) and posts native macOS banners for new pending approvals, routing action callbacks back to `POST /api/approvals/{id}/decide`. Safely degrades to a no-op when run outside a `.app` bundle via `swift run`.
4. **Menu Bar UI (`MenuBarView.swift`, `XTwinMenuBarApp.swift`)**: Displays status indicator and pending approval count in the menu bar, workspace selector, monthly token budget progress, inline approval actions, daemon controls, **Open Web Console**, and **Quit**.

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

## App Bundle Notes (`.app`)

macOS `UNUserNotificationCenter` requires the executable to run inside a signed `.app` bundle with a valid `CFBundleIdentifier` in `Info.plist`:

1. Build a release binary:
   ```bash
   swift build -c release
   ```
2. Assemble `XTwinMenuBar.app/Contents/MacOS/XTwinMenuBar` with an `Info.plist` defining `CFBundleIdentifier` (for example, `io.xtwin.menubar`), `CFBundleExecutable`, and `LSUIElement = true` (menu bar-only app without a Dock icon).
3. Optionally embed the `xtwin` Go binary at `XTwinMenuBar.app/Contents/MacOS/xtwin` or `XTwinMenuBar.app/Contents/Resources/xtwin`; `BinaryLocator` automatically prefers a bundled binary before checking `PATH` and Homebrew locations.
4. Ad-hoc or Developer ID sign the bundle (`codesign --deep --force --sign - XTwinMenuBar.app`) before launching so macOS can grant notification permissions.
