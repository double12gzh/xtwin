import AppKit
import Combine
import Darwin
import Foundation

/// Health indicator color mapped to the menu bar icon and status badge.
public enum HealthIndicatorLevel: String, Equatable, Sendable {
    case green
    case yellow
    case red
}

/// High-level runtime health state for the supervised or attached XTwin daemon.
public enum HealthStatus: Equatable, Sendable {
    case healthy
    case degraded(reason: String)
    case unhealthy(reason: String)

    public var level: HealthIndicatorLevel {
        switch self {
        case .healthy:
            return .green
        case .degraded:
            return .yellow
        case .unhealthy:
            return .red
        }
    }

    public var label: String {
        switch self {
        case .healthy:
            return "Healthy"
        case .degraded(let reason):
            return reason.isEmpty ? "Degraded" : reason
        case .unhealthy(let reason):
            return reason.isEmpty ? "Stopped" : reason
        }
    }
}

/// Input events driving `HealthStateMachine`.
public enum HealthProbeEvent: Equatable, Sendable {
    case starting
    case probeOK(authRequired: Bool)
    case probeDegraded(reason: String)
    case probeFailed(reason: String)
    case processExited(code: Int32, expected: Bool)
    case stoppedByUser
}

/// Pure, deterministic state machine governing green/yellow/red health transitions.
public struct HealthStateMachine: Equatable, Sendable {
    public private(set) var status: HealthStatus
    public private(set) var consecutiveFailures: Int = 0
    public let failureThreshold: Int

    public init(initialStatus: HealthStatus = .unhealthy(reason: "Stopped"), failureThreshold: Int = 2) {
        self.status = initialStatus
        self.failureThreshold = max(1, failureThreshold)
    }

    @discardableResult
    public mutating func transition(_ event: HealthProbeEvent) -> HealthStatus {
        switch event {
        case .starting:
            consecutiveFailures = 0
            status = .degraded(reason: "Starting...")

        case .probeOK:
            consecutiveFailures = 0
            status = .healthy

        case .probeDegraded(let reason):
            consecutiveFailures = 0
            let msg = reason.trimmingCharacters(in: .whitespacesAndNewlines)
            status = .degraded(reason: msg.isEmpty ? "Degraded" : msg)

        case .probeFailed(let reason):
            consecutiveFailures += 1
            let msg = reason.trimmingCharacters(in: .whitespacesAndNewlines)
            let detail = msg.isEmpty ? "Unreachable" : msg
            if case .healthy = status, consecutiveFailures < failureThreshold {
                status = .degraded(reason: "Reconnecting (\(detail))")
            } else if case .degraded = status, consecutiveFailures < failureThreshold {
                status = .degraded(reason: "Connecting (\(detail))")
            } else {
                status = .unhealthy(reason: detail)
            }

        case .processExited(let code, let expected):
            consecutiveFailures = 0
            if expected {
                status = .unhealthy(reason: "Stopped")
            } else {
                status = .unhealthy(reason: "Exited (\(code))")
            }

        case .stoppedByUser:
            consecutiveFailures = 0
            status = .unhealthy(reason: "Stopped")
        }
        return status
    }
}

/// Discovers the `xtwin` binary across bundled, PATH, and standard macOS locations.
public struct BinaryLocator: Sendable {
    public static func candidatePaths(
        explicitOverride: String? = ProcessInfo.processInfo.environment["XTWIN_BIN"],
        bundledURL: URL? = Bundle.main.url(forAuxiliaryExecutable: "xtwin")
            ?? Bundle.main.resourceURL?.appendingPathComponent("xtwin"),
        environmentPath: String? = ProcessInfo.processInfo.environment["PATH"],
        homeDirectory: String = NSHomeDirectory()
    ) -> [String] {
        var candidates: [String] = []
        var seen: Set<String> = []

        func appendUnique(_ rawPath: String?) {
            guard let rawPath else { return }
            let trimmed = rawPath.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else { return }
            let expanded = (trimmed as NSString).expandingTildeInPath
            if seen.insert(expanded).inserted {
                candidates.append(expanded)
            }
        }

        appendUnique(explicitOverride)
        appendUnique(bundledURL?.path)

        if let environmentPath {
            for dir in environmentPath.split(separator: ":") {
                let entry = String(dir).trimmingCharacters(in: .whitespacesAndNewlines)
                if !entry.isEmpty {
                    appendUnique((entry as NSString).appendingPathComponent("xtwin"))
                }
            }
        }

        appendUnique((homeDirectory as NSString).appendingPathComponent(".local/bin/xtwin"))
        appendUnique("/opt/homebrew/bin/xtwin")
        appendUnique("/usr/local/bin/xtwin")

        return candidates
    }

    public static func locate(
        explicitOverride: String? = ProcessInfo.processInfo.environment["XTWIN_BIN"],
        bundledURL: URL? = Bundle.main.url(forAuxiliaryExecutable: "xtwin")
            ?? Bundle.main.resourceURL?.appendingPathComponent("xtwin"),
        environmentPath: String? = ProcessInfo.processInfo.environment["PATH"],
        homeDirectory: String = NSHomeDirectory(),
        isExecutable: (String) -> Bool = { FileManager.default.isExecutableFile(atPath: $0) }
    ) -> String? {
        for candidate in candidatePaths(
            explicitOverride: explicitOverride,
            bundledURL: bundledURL,
            environmentPath: environmentPath,
            homeDirectory: homeDirectory
        ) {
            if isExecutable(candidate) {
                return candidate
            }
        }
        return nil
    }
}

/// Errors returned when parsing or invoking XTwin CLI commands.
public enum XTwinCLIError: LocalizedError, Equatable, Sendable {
    case binaryNotFound
    case commandFailed(status: Int32, message: String)
    case invalidJSON(String)
    case serverReportedError(String)
    case invalidLoginURL(String)

    public var errorDescription: String? {
        switch self {
        case .binaryNotFound:
            return "Unable to locate the xtwin binary in PATH, ~/.local/bin, or /opt/homebrew/bin."
        case .commandFailed(let status, let message):
            let trimmed = message.trimmingCharacters(in: .whitespacesAndNewlines)
            return trimmed.isEmpty ? "xtwin exited with status \(status)." : trimmed
        case .invalidJSON(let detail):
            return "Failed to parse xtwin JSON output: \(detail)"
        case .serverReportedError(let message):
            return message
        case .invalidLoginURL(let raw):
            return "Invalid login URL returned by xtwin: \(raw)"
        }
    }
}

/// Parsed payload of `xtwin web login-url -o json`.
public struct LoginURLResponse: Equatable, Sendable {
    public let loginURL: URL
    public let path: String?
    public let expiresAt: String?
    public let ttlSeconds: Int?

    public init(loginURL: URL, path: String? = nil, expiresAt: String? = nil, ttlSeconds: Int? = nil) {
        self.loginURL = loginURL
        self.path = path
        self.expiresAt = expiresAt
        self.ttlSeconds = ttlSeconds
    }

    private struct WirePayload: Decodable {
        let ok: Bool?
        let error: String?
        let loginURL: String?
        let url: String?
        let path: String?
        let expiresAt: String?
        let ttlSeconds: Int?
        let expiresInSeconds: Int?

        enum CodingKeys: String, CodingKey {
            case ok
            case error
            case loginURL = "login_url"
            case url
            case path
            case expiresAt = "expires_at"
            case ttlSeconds = "ttl_seconds"
            case expiresInSeconds = "expires_in_seconds"
        }
    }

    public static func parse(from data: Data) throws -> LoginURLResponse {
        let wire: WirePayload
        do {
            wire = try JSONDecoder().decode(WirePayload.self, from: data)
        } catch {
            throw XTwinCLIError.invalidJSON(error.localizedDescription)
        }

        if wire.ok == false {
            throw XTwinCLIError.serverReportedError(wire.error ?? "xtwin web login-url failed")
        }

        let rawURL = (wire.loginURL ?? wire.url ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        guard let url = URL(string: rawURL),
              let scheme = url.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              let host = url.host,
              !host.isEmpty else {
            throw XTwinCLIError.invalidLoginURL(rawURL)
        }

        return LoginURLResponse(
            loginURL: url,
            path: wire.path,
            expiresAt: wire.expiresAt,
            ttlSeconds: wire.ttlSeconds ?? wire.expiresInSeconds
        )
    }
}

/// Parsed payload of `xtwin web token --reveal -o json`.
public struct WebTokenResponse: Equatable, Sendable {
    public let configured: Bool
    public let authRequired: Bool
    public let token: String?

    private struct WirePayload: Decodable {
        let ok: Bool?
        let configured: Bool?
        let authRequired: Bool?
        let token: String?

        enum CodingKeys: String, CodingKey {
            case ok
            case configured
            case authRequired = "auth_required"
            case token
        }
    }

    public static func parse(from data: Data) throws -> WebTokenResponse {
        let wire = try JSONDecoder().decode(WirePayload.self, from: data)
        return WebTokenResponse(
            configured: wire.configured ?? false,
            authRequired: wire.authRequired ?? false,
            token: wire.token
        )
    }
}

/// Discovered local workspace entry from `xtwin workspace list -o json`.
public struct WorkspaceEntry: Equatable, Identifiable, Sendable {
    public var id: String { runtimeDir }
    public let alias: String
    public let name: String
    public let preset: String?
    public let runtimeDir: String
    public let webURL: URL?
    public let isRunning: Bool
    public let overallState: String?
    public let webHealthy: Bool

    public init(
        alias: String,
        name: String,
        preset: String? = nil,
        runtimeDir: String,
        webURL: URL? = nil,
        isRunning: Bool = false,
        overallState: String? = nil,
        webHealthy: Bool = false
    ) {
        self.alias = alias
        self.name = name
        self.preset = preset
        self.runtimeDir = runtimeDir
        self.webURL = webURL
        self.isRunning = isRunning
        self.overallState = overallState
        self.webHealthy = webHealthy
    }

    public var displayTitle: String {
        if !alias.isEmpty { return alias }
        if !name.isEmpty { return name }
        return (runtimeDir as NSString).lastPathComponent
    }
}

/// Parser for `xtwin workspace list -o json`.
public enum WorkspaceListParser {
    private struct WireWeb: Decodable {
        let url: String?
        let addr: String?
        let healthzOK: Bool?

        enum CodingKeys: String, CodingKey {
            case url
            case addr
            case healthzOK = "healthz_ok"
        }
    }

    private struct WireService: Decodable {
        let running: Bool?
    }

    private struct WireItem: Decodable {
        let alias: String?
        let name: String?
        let preset: String?
        let runtimeDir: String?
        let overallState: String?
        let service: WireService?
        let web: WireWeb?

        enum CodingKeys: String, CodingKey {
            case alias
            case name
            case preset
            case runtimeDir = "runtime_dir"
            case overallState = "overall_state"
            case service
            case web
        }
    }

    private struct WireEnvelope: Decodable {
        let workspaces: [WireItem]?
    }

    public static func parse(from data: Data) throws -> [WorkspaceEntry] {
        let env = try JSONDecoder().decode(WireEnvelope.self, from: data)
        return (env.workspaces ?? []).compactMap { item in
            guard let dir = item.runtimeDir?.trimmingCharacters(in: .whitespacesAndNewlines), !dir.isEmpty else {
                return nil
            }
            let webURL = parseWebURL(rawURL: item.web?.url, addr: item.web?.addr)
            return WorkspaceEntry(
                alias: item.alias ?? "",
                name: item.name ?? "",
                preset: item.preset,
                runtimeDir: dir,
                webURL: webURL,
                isRunning: item.service?.running ?? false,
                overallState: item.overallState,
                webHealthy: item.web?.healthzOK ?? false
            )
        }
    }

    /// Chooses the best default workspace on startup, preferring running and healthy instances.
    public static func preferredInitialWorkspace(from entries: [WorkspaceEntry]) -> WorkspaceEntry? {
        if let runningHealthy = entries.first(where: {
            $0.isRunning && ($0.overallState?.lowercased() == "healthy" || $0.webHealthy)
        }) {
            return runningHealthy
        }
        if let running = entries.first(where: { $0.isRunning }) {
            return running
        }
        if let healthy = entries.first(where: { $0.overallState?.lowercased() == "healthy" }) {
            return healthy
        }
        return entries.first
    }

    static func parseWebURL(rawURL: String?, addr: String?) -> URL? {
        if let rawURL, let url = URL(string: rawURL.trimmingCharacters(in: .whitespacesAndNewlines)),
           let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https" {
            return url
        }
        guard let addr = addr?.trimmingCharacters(in: .whitespacesAndNewlines), !addr.isEmpty else {
            return nil
        }
        let normalized = addr.hasPrefix(":") ? "127.0.0.1\(addr)" : addr
        return URL(string: "http://\(normalized)")
    }
}

// MARK: - Local HTTP API Response Models

private struct HealthzPayload: Decodable {
    let status: String?
    let authRequired: Bool?

    enum CodingKeys: String, CodingKey {
        case status
        case authRequired = "auth_required"
    }
}

private struct OverviewPayload: Decodable {
    let workspace: String?
    let preset: String?
    let displayName: String?
    let pendingApprovals: Int?
    let workspaceRoot: String?
    let budgetLimitUSD: Double?
    let realtimeEvents: Bool?

    enum CodingKeys: String, CodingKey {
        case workspace
        case preset
        case displayName = "display_name"
        case pendingApprovals = "pending_approvals"
        case workspaceRoot = "workspace_root"
        case budgetLimitUSD = "budget_limit_usd"
        case realtimeEvents = "realtime_events"
    }
}

private struct UsageEnvelope: Decodable {
    let hardStop: Bool?
    let summary: BudgetSummary?

    enum CodingKeys: String, CodingKey {
        case hardStop = "hard_stop"
        case summary
    }
}

private struct ApprovalsEnvelope: Decodable {
    let count: Int?
    let items: [ApprovalItem]?
}

/// Ownership mode of the XTwin daemon observed by the menu bar companion.
public enum DaemonSupervisionMode: String, Equatable, Sendable {
    case stopped = "Stopped"
    case managed = "Managed"
    case attached = "Attached"
}

/// Supervises the local `xtwin serve --web` daemon, polls health/workspace/budget/approvals,
/// manages SSE notifications, and opens single-use Web Console login URLs.
@MainActor
public final class DaemonController: ObservableObject {
    @Published public private(set) var healthStatus: HealthStatus = .unhealthy(reason: "Stopped")
    @Published public private(set) var supervisionMode: DaemonSupervisionMode = .stopped
    @Published public private(set) var binaryPath: String?
    @Published public private(set) var webBaseURL: URL
    @Published public private(set) var workspaceName: String = "Default"
    @Published public private(set) var workspacePreset: String = ""
    @Published public private(set) var activeWorkspacePath: String?
    @Published public private(set) var workspaces: [WorkspaceEntry] = []
    @Published public private(set) var pendingApprovals: [ApprovalItem] = []
    @Published public private(set) var budgetSummary: BudgetSummary?
    @Published public private(set) var sseState: SSEConnectionState = .disconnected
    @Published public private(set) var lastError: String?
    @Published public private(set) var isBusy: Bool = false

    public var pendingApprovalsCount: Int {
        pendingApprovals.count
    }

    public let notifier: ApprovalNotifier

    private let sseClient: SSEClient
    private let session: URLSession
    private var stateMachine = HealthStateMachine()
    private var managedProcess: Process?
    private var stoppingExpected = false
    private var pollingTask: Task<Void, Never>?
    private var credentials: WebAuthCredentials = .none
    private var sseAttemptedForCurrentConnection = false

    public init(
        defaultWebURL: URL = URL(string: "http://127.0.0.1:8080")!,
        session: URLSession = .shared,
        sseClient: SSEClient = SSEClient(),
        notifier: ApprovalNotifier = ApprovalNotifier()
    ) {
        self.webBaseURL = defaultWebURL
        self.session = session
        self.sseClient = sseClient
        self.notifier = notifier
        self.binaryPath = BinaryLocator.locate()

        self.notifier.setDecisionHandler { [weak self] decision in
            guard let self else { return }
            await self.handleApprovalDecision(decision)
        }
    }

    /// Initializes polling, workspace discovery, and optional notification permission prompt.
    public func bootstrap() {
        binaryPath = BinaryLocator.locate()
        Task {
            _ = await notifier.requestAuthorizationIfNeeded()
            await refreshWorkspaces()
            await refreshCredentials()
            await pollOnce()
            startPollingLoop()
        }
    }

    /// Starts a managed `xtwin serve --web` subprocess if none is currently running.
    public func startDaemon() {
        if managedProcess?.isRunning == true {
            return
        }
        guard let bin = binaryPath ?? BinaryLocator.locate() else {
            lastError = XTwinCLIError.binaryNotFound.localizedDescription
            updateState(.probeFailed(reason: "Binary not found"))
            return
        }
        binaryPath = bin
        lastError = nil
        stoppingExpected = false
        updateState(.starting)

        let process = Process()
        process.executableURL = URL(fileURLWithPath: bin)
        var args = ["serve", "--web"]
        if let ws = activeWorkspacePath, !ws.isEmpty {
            args.append(contentsOf: ["-w", ws])
        }
        process.arguments = args
        process.standardOutput = FileHandle.nullDevice
        process.standardError = FileHandle.nullDevice

        process.terminationHandler = { [weak self] proc in
            let code = proc.terminationStatus
            Task { @MainActor [weak self] in
                guard let self else { return }
                if self.managedProcess === proc {
                    self.managedProcess = nil
                }
                let expected = self.stoppingExpected
                self.stoppingExpected = false
                self.sseClient.disconnect()
                self.sseAttemptedForCurrentConnection = false
                self.supervisionMode = .stopped
                self.updateState(.processExited(code: code, expected: expected))
            }
        }

        do {
            try process.run()
            managedProcess = process
            supervisionMode = .managed
            Task {
                await refreshCredentials()
                try? await Task.sleep(nanoseconds: 700_000_000)
                await pollOnce()
            }
        } catch {
            lastError = "Failed to launch xtwin: \(error.localizedDescription)"
            supervisionMode = .stopped
            updateState(.probeFailed(reason: "Launch failed"))
        }
    }

    /// Cleanly stops the managed `xtwin` subprocess (SIGTERM followed by SIGKILL fallback).
    public func stopDaemon() {
        sseClient.disconnect()
        sseAttemptedForCurrentConnection = false
        terminateManagedProcessSynchronously()
        supervisionMode = .stopped
        updateState(.stoppedByUser)
    }

    /// Restarts the managed `xtwin` subprocess cleanly.
    public func restartDaemon() {
        isBusy = true
        stopDaemon()
        Task {
            try? await Task.sleep(nanoseconds: 300_000_000)
            isBusy = false
            startDaemon()
        }
    }

    /// Synchronous process teardown suitable for `applicationWillTerminate` to prevent orphans.
    public func terminateManagedProcessSynchronously() {
        pollingTask?.cancel()
        pollingTask = nil
        sseClient.disconnect()

        guard let proc = managedProcess else { return }
        stoppingExpected = true
        let pid = proc.processIdentifier
        if proc.isRunning {
            proc.terminate()
            let deadline = Date().addingTimeInterval(2.5)
            while proc.isRunning && Date() < deadline {
                usleep(50_000)
            }
            if proc.isRunning && pid > 0 {
                kill(pid, SIGKILL)
            }
        }
        managedProcess = nil
    }

    /// Switches the active workspace target and refreshes status, credentials, and SSE.
    public func selectWorkspace(_ entry: WorkspaceEntry) {
        let wasManaged = (managedProcess?.isRunning == true)
        activeWorkspacePath = entry.runtimeDir
        workspaceName = entry.displayTitle
        workspacePreset = entry.preset ?? ""
        if let url = entry.webURL {
            webBaseURL = url
        }
        sseClient.disconnect()
        sseAttemptedForCurrentConnection = false
        lastError = nil

        if wasManaged {
            restartDaemon()
        } else {
            Task {
                await refreshCredentials()
                await pollOnce()
            }
        }
    }

    /// Mints a 30s single-use Web Console login URL via `xtwin web login-url -o json` and opens it.
    public func openWebConsole() {
        Task {
            isBusy = true
            defer { isBusy = false }
            do {
                let response = try await mintLoginURL()
                lastError = nil
                NSWorkspace.shared.open(response.loginURL)
            } catch {
                lastError = error.localizedDescription
            }
        }
    }

    /// Runs `xtwin web login-url -o json` and parses the JSON response.
    public func mintLoginURL() async throws -> LoginURLResponse {
        var args = ["web", "login-url", "-o", "json"]
        if let ws = activeWorkspacePath, !ws.isEmpty {
            args.append(contentsOf: ["-w", ws])
        }
        let data = try await runCLICommand(arguments: args)
        return try LoginURLResponse.parse(from: data)
    }

    /// Submits an inline or notification quick-action decision (`approve` / `reject`).
    public func decideApproval(_ item: ApprovalItem, action: ApprovalQuickAction) {
        let decision = ApprovalActionDecision(
            approvalID: item.id,
            action: action,
            expectedFingerprint: item.targetFingerprint
        )
        Task {
            await handleApprovalDecision(decision)
        }
    }

    /// Refreshes local workspace list via `xtwin workspace list --probe-web=false -o json`.
    public func refreshWorkspaces() async {
        guard binaryPath != nil else { return }
        do {
            let data = try await runCLICommand(arguments: ["workspace", "list", "--probe-web=false", "-o", "json"])
            let discovered = try WorkspaceListParser.parse(from: data)
            workspaces = discovered
            if activeWorkspacePath == nil, let preferred = WorkspaceListParser.preferredInitialWorkspace(from: discovered) {
                activeWorkspacePath = preferred.runtimeDir
                workspaceName = preferred.displayTitle
                workspacePreset = preferred.preset ?? ""
                if let url = preferred.webURL {
                    webBaseURL = url
                }
            }
        } catch {
            // Non-fatal: workspace list is optional when running a standalone local config.
        }
    }

    /// Performs one healthz + overview + budget + pending approvals poll cycle.
    public func pollOnce() async {
        let healthURL = webBaseURL.appendingPathComponent("healthz")
        var req = URLRequest(url: healthURL)
        req.timeoutInterval = 3.0

        do {
            let (data, response) = try await session.data(for: req)
            guard let http = response as? HTTPURLResponse else {
                updateState(.probeFailed(reason: "Invalid response"))
                return
            }
            let payload = try? JSONDecoder().decode(HealthzPayload.self, from: data)
            let authRequired = payload?.authRequired ?? false

            if http.statusCode == 200 && (payload?.status?.lowercased() ?? "ok") == "ok" {
                updateState(.probeOK(authRequired: authRequired))
                supervisionMode = (managedProcess?.isRunning == true) ? .managed : .attached
                if authRequired && credentials == .none {
                    await refreshCredentials()
                }
                await refreshControlPlaneData()
            } else if http.statusCode == 503 || payload?.status?.lowercased() == "degraded" {
                updateState(.probeDegraded(reason: "Store degraded"))
                supervisionMode = (managedProcess?.isRunning == true) ? .managed : .attached
            } else {
                updateState(.probeFailed(reason: "HTTP \(http.statusCode)"))
            }
        } catch {
            if managedProcess?.isRunning == true {
                updateState(.probeFailed(reason: "Starting"))
            } else {
                supervisionMode = .stopped
                updateState(.probeFailed(reason: "Stopped"))
                sseClient.disconnect()
                sseAttemptedForCurrentConnection = false
            }
        }
    }

    // MARK: - Internal Polling & SSE Integration

    private func startPollingLoop() {
        pollingTask?.cancel()
        pollingTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 5_000_000_000)
                if Task.isCancelled { break }
                await self?.pollOnce()
            }
        }
    }

    private func refreshCredentials() async {
        if let envToken = ProcessInfo.processInfo.environment["XTWIN_WEB_TOKEN"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
           !envToken.isEmpty {
            credentials = .bearer(envToken)
            return
        }
        guard binaryPath != nil else { return }
        var args = ["web", "token", "--reveal", "-o", "json"]
        if let ws = activeWorkspacePath, !ws.isEmpty {
            args.append(contentsOf: ["-w", ws])
        }
        if let data = try? await runCLICommand(arguments: args),
           let parsed = try? WebTokenResponse.parse(from: data),
           let token = parsed.token,
           !token.isEmpty {
            credentials = .bearer(token)
        }
    }

    private func refreshControlPlaneData() async {
        if let overview: OverviewPayload = await fetchAPIJSON(path: "api/overview") {
            if let ws = overview.workspace, !ws.isEmpty {
                workspaceName = ws
            }
            if let preset = overview.preset {
                workspacePreset = preset
            }
            if activeWorkspacePath == nil, let root = overview.workspaceRoot, !root.isEmpty {
                activeWorkspacePath = root
            }
            if overview.realtimeEvents == true, !sseAttemptedForCurrentConnection {
                connectSSE()
            }
        }

        if let usage: UsageEnvelope = await fetchAPIJSON(path: "api/usage"), let summary = usage.summary {
            budgetSummary = summary
        }

        await refreshPendingApprovals()
    }

    private func refreshPendingApprovals() async {
        if let env: ApprovalsEnvelope = await fetchAPIJSON(path: "api/approvals", queryItems: [
            URLQueryItem(name: "status", value: "pending"),
            URLQueryItem(name: "limit", value: "50"),
        ]) {
            let items = env.items ?? []
            pendingApprovals = items
            let activeIDs = Set(items.map(\.id))
            notifier.reconcilePendingIDs(activeIDs)
            for item in items {
                notifier.notifyIfNew(item)
            }
        }
    }

    private func connectSSE() {
        sseAttemptedForCurrentConnection = true
        sseClient.connect(
            baseURL: webBaseURL,
            credentials: credentials,
            onStateChange: { [weak self] state in
                Task { @MainActor [weak self] in
                    self?.sseState = state
                }
            },
            onEvent: { [weak self] event in
                Task { @MainActor [weak self] in
                    await self?.handleSSEEvent(event)
                }
            }
        )
    }

    private func handleSSEEvent(_ event: XTwinSSEEvent) async {
        switch event {
        case .approvalPending(let item):
            if !pendingApprovals.contains(where: { $0.id == item.id }) {
                pendingApprovals.insert(item, at: 0)
            }
            notifier.notifyIfNew(item)
        case .approvalChanged:
            await refreshPendingApprovals()
        case .budgetUpdated(let summary):
            budgetSummary = summary
        case .statusUpdated:
            await pollOnce()
        case .storeChange(let change):
            if change.event.lowercased().contains("usage") || change.event.lowercased().contains("budget") {
                if let usage: UsageEnvelope = await fetchAPIJSON(path: "api/usage"), let summary = usage.summary {
                    budgetSummary = summary
                }
            }
        case .unknown:
            break
        }
    }

    private func handleApprovalDecision(_ decision: ApprovalActionDecision) async {
        do {
            try await ApprovalNotifier.submitDecision(
                baseURL: webBaseURL,
                decision: decision,
                credentials: credentials,
                session: session
            )
            lastError = nil
            await refreshPendingApprovals()
        } catch {
            lastError = "Failed to \(decision.action.rawValue) \(decision.approvalID): \(error.localizedDescription)"
        }
    }

    private func fetchAPIJSON<T: Decodable>(path: String, queryItems: [URLQueryItem] = []) async -> T? {
        guard var components = URLComponents(
            url: webBaseURL.appendingPathComponent(path),
            resolvingAgainstBaseURL: false
        ) else {
            return nil
        }
        if !queryItems.isEmpty {
            components.queryItems = queryItems
        }
        guard let url = components.url else { return nil }

        var req = URLRequest(url: url)
        req.timeoutInterval = 5.0
        credentials.apply(to: &req, isMutating: false)

        do {
            let (data, response) = try await session.data(for: req)
            guard let http = response as? HTTPURLResponse, (200...299).contains(http.statusCode) else {
                return nil
            }
            return try JSONDecoder().decode(T.self, from: data)
        } catch {
            return nil
        }
    }

    private func updateState(_ event: HealthProbeEvent) {
        healthStatus = stateMachine.transition(event)
    }

    private func runCLICommand(arguments: [String]) async throws -> Data {
        guard let bin = binaryPath ?? BinaryLocator.locate() else {
            throw XTwinCLIError.binaryNotFound
        }
        binaryPath = bin

        return try await withCheckedThrowingContinuation { continuation in
            DispatchQueue.global(qos: .userInitiated).async {
                let proc = Process()
                proc.executableURL = URL(fileURLWithPath: bin)
                proc.arguments = arguments

                let outPipe = Pipe()
                let errPipe = Pipe()
                proc.standardOutput = outPipe
                proc.standardError = errPipe

                do {
                    try proc.run()
                    proc.waitUntilExit()
                    let outData = outPipe.fileHandleForReading.readDataToEndOfFile()
                    let errData = errPipe.fileHandleForReading.readDataToEndOfFile()
                    if proc.terminationStatus != 0 {
                        let msg = String(data: errData.isEmpty ? outData : errData, encoding: .utf8) ?? ""
                        continuation.resume(throwing: XTwinCLIError.commandFailed(status: proc.terminationStatus, message: msg))
                    } else {
                        continuation.resume(returning: outData)
                    }
                } catch {
                    continuation.resume(throwing: error)
                }
            }
        }
    }
}
