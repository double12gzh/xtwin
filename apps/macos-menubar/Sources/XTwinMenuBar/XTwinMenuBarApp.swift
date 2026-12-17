import AppKit
import SwiftUI
import XTwinMenuBarCore

/// Ensures any managed `xtwin serve --web` child process is cleanly terminated on app quit.
@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate {
    weak var controller: DaemonController?

    func applicationWillTerminate(_ notification: Notification) {
        controller?.terminateManagedProcessSynchronously()
    }
}

@main
struct XTwinMenuBarApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var appDelegate
    @StateObject private var controller: DaemonController

    init() {
        let daemon = DaemonController()
        _controller = StateObject(wrappedValue: daemon)
        appDelegate.controller = daemon
        daemon.bootstrap()
    }

    var body: some Scene {
        MenuBarExtra {
            MenuBarView(controller: controller)
        } label: {
            MenuBarLabelView(controller: controller)
        }
        .menuBarExtraStyle(.window)
    }
}
