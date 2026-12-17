import AppKit
import SwiftUI

/// Compact label rendered directly in the macOS Menu Bar.
public struct MenuBarLabelView: View {
    @ObservedObject private var controller: DaemonController

    public init(controller: DaemonController) {
        self.controller = controller
    }

    public var body: some View {
        HStack(spacing: 4) {
            Image(systemName: statusSymbolName)
                .symbolRenderingMode(.palette)
                .foregroundStyle(statusColor, .primary)
            if controller.pendingApprovalsCount > 0 {
                Text("\(controller.pendingApprovalsCount)")
                    .font(.caption2.monospacedDigit().weight(.semibold))
            }
        }
        .accessibilityLabel("XTwin \(controller.healthStatus.label), \(controller.pendingApprovalsCount) pending approvals")
    }

    private var statusSymbolName: String {
        switch controller.healthStatus.level {
        case .green:
            return "circle.fill"
        case .yellow:
            return "exclamationmark.circle.fill"
        case .red:
            return "xmark.circle.fill"
        }
    }

    private var statusColor: Color {
        switch controller.healthStatus.level {
        case .green:
            return .green
        case .yellow:
            return .yellow
        case .red:
            return .red
        }
    }
}

/// Ultra-thin popover content for the XTwin macOS Menu Bar companion.
public struct MenuBarView: View {
    @ObservedObject private var controller: DaemonController

    public init(controller: DaemonController) {
        self.controller = controller
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            headerSection
            Divider()
            workspaceSection
            approvalsSection
            budgetSection
            if let error = controller.lastError, !error.isEmpty {
                errorBanner(error)
            }
            Divider()
            controlsSection
            footerSection
        }
        .padding(14)
        .frame(width: 310)
    }

    private var headerSection: some View {
        HStack {
            HStack(spacing: 6) {
                Circle()
                    .fill(statusColor)
                    .frame(width: 9, height: 9)
                Text("XTwin")
                    .font(.headline)
            }
            Spacer()
            Text(controller.healthStatus.label)
                .font(.caption.weight(.medium))
                .foregroundStyle(.secondary)
            Text("· \(controller.supervisionMode.rawValue)")
                .font(.caption)
                .foregroundStyle(.tertiary)
        }
    }

    private var workspaceSection: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack {
                Text("Workspace")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.secondary)
                Spacer()
                if !controller.workspacePreset.isEmpty {
                    Text(controller.workspacePreset)
                        .font(.caption2)
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background(Color.secondary.opacity(0.15))
                        .clipShape(Capsule())
                }
            }

            if controller.workspaces.count > 1 {
                Picker("Active Workspace", selection: Binding(
                    get: { controller.activeWorkspacePath ?? controller.workspaces.first?.runtimeDir ?? "" },
                    set: { newPath in
                        if let entry = controller.workspaces.first(where: { $0.runtimeDir == newPath }) {
                            controller.selectWorkspace(entry)
                        }
                    }
                )) {
                    ForEach(controller.workspaces) { ws in
                        Text(ws.displayTitle).tag(ws.runtimeDir)
                    }
                }
                .labelsHidden()
                .pickerStyle(.menu)
            } else {
                Text(controller.workspaceName)
                    .font(.subheadline.weight(.medium))
                    .lineLimit(1)
            }
        }
    }

    private var approvalsSection: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack {
                Text("Pending Approvals")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.secondary)
                Spacer()
                Text("\(controller.pendingApprovalsCount)")
                    .font(.caption.monospacedDigit().weight(.semibold))
                    .padding(.horizontal, 7)
                    .padding(.vertical, 1)
                    .background(controller.pendingApprovalsCount > 0 ? Color.orange.opacity(0.2) : Color.secondary.opacity(0.12))
                    .foregroundStyle(controller.pendingApprovalsCount > 0 ? .orange : .secondary)
                    .clipShape(Capsule())
            }

            if controller.pendingApprovals.isEmpty {
                Text("No items waiting for approval.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            } else {
                ForEach(controller.pendingApprovals.prefix(3)) { item in
                    HStack(spacing: 6) {
                        VStack(alignment: .leading, spacing: 1) {
                            Text(item.subject ?? item.id)
                                .font(.caption.weight(.medium))
                                .lineLimit(1)
                            if let agent = item.targetAgent, !agent.isEmpty {
                                Text(agent)
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                            }
                        }
                        Spacer()
                        Button("Approve") {
                            controller.decideApproval(item, action: .approve)
                        }
                        .buttonStyle(.borderedProminent)
                        .controlSize(.mini)

                        Button("Reject") {
                            controller.decideApproval(item, action: .reject)
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.mini)
                    }
                }
            }
        }
    }

    private var budgetSection: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack {
                Text("Monthly Budget")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.secondary)
                Spacer()
                Text(budgetSummaryLabel)
                    .font(.caption.monospacedDigit())
                    .foregroundStyle(.secondary)
            }

            if let budget = controller.budgetSummary {
                if let limit = budget.monthlyLimitUSD, limit > 0 {
                    ProgressView(value: budget.progressFraction)
                        .tint(budgetTint(riskLevel: budget.riskLevel))
                }
                if let tokens = budget.totalTokens {
                    Text("\(tokens.formatted()) tokens this month")
                        .font(.caption2)
                        .foregroundStyle(.tertiary)
                }
            } else {
                Text("Unavailable while daemon is stopped")
                    .font(.caption2)
                    .foregroundStyle(.tertiary)
            }
        }
    }

    private var controlsSection: some View {
        VStack(spacing: 8) {
            Button {
                controller.openWebConsole()
            } label: {
                HStack {
                    Image(systemName: "safari")
                    Text("Open Web Console")
                }
                .frame(maxWidth: .infinity)
            }
            .buttonStyle(.borderedProminent)
            .disabled(controller.isBusy || controller.binaryPath == nil)

            HStack(spacing: 6) {
                Button("Start") {
                    controller.startDaemon()
                }
                .frame(maxWidth: .infinity)
                .disabled(controller.supervisionMode != .stopped || controller.isBusy)

                Button("Restart") {
                    controller.restartDaemon()
                }
                .frame(maxWidth: .infinity)
                .disabled(controller.supervisionMode != .managed || controller.isBusy)

                Button("Stop") {
                    controller.stopDaemon()
                }
                .frame(maxWidth: .infinity)
                .disabled(controller.supervisionMode != .managed || controller.isBusy)
            }
            .buttonStyle(.bordered)
            .controlSize(.small)
        }
    }

    private var footerSection: some View {
        HStack {
            Text(streamFooterLabel)
                .font(.caption2)
                .foregroundStyle(.tertiary)
            Spacer()
            Button("Quit") {
                controller.terminateManagedProcessSynchronously()
                NSApplication.shared.terminate(nil)
            }
            .buttonStyle(.plain)
            .font(.caption)
            .foregroundStyle(.secondary)
        }
    }

    private func errorBanner(_ message: String) -> some View {
        Text(message)
            .font(.caption2)
            .foregroundStyle(.red)
            .lineLimit(3)
            .padding(6)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(Color.red.opacity(0.08))
            .clipShape(RoundedRectangle(cornerRadius: 6))
    }

    private var statusColor: Color {
        switch controller.healthStatus.level {
        case .green: return .green
        case .yellow: return .yellow
        case .red: return .red
        }
    }

    private var budgetSummaryLabel: String {
        guard let budget = controller.budgetSummary else { return "—" }
        let spent = String(format: "$%.2f", budget.totalCostUSD)
        if let limit = budget.monthlyLimitUSD, limit > 0 {
            let cap = String(format: "$%.2f", limit)
            let pct = Int((budget.progressFraction * 100.0).rounded())
            return "\(spent) / \(cap) (\(pct)%)"
        }
        return spent
    }

    private func budgetTint(riskLevel: String?) -> Color {
        switch riskLevel?.lowercased() {
        case "critical", "exceeded", "hard_stop":
            return .red
        case "warn", "warning":
            return .orange
        default:
            return .accentColor
        }
    }

    private var streamFooterLabel: String {
        switch controller.sseState {
        case .connected:
            return "Live SSE connected"
        case .connecting, .reconnecting:
            return "SSE reconnecting..."
        case .unsupported:
            return "Polling mode"
        case .disconnected:
            return controller.supervisionMode == .stopped ? "Offline" : "Polling mode"
        }
    }
}
