import Foundation
import UserNotifications

/// Quick-action decision mapped from a macOS notification response.
public enum ApprovalQuickAction: String, Equatable, Sendable {
    case approve = "approve"
    case reject = "reject"
}

/// Extracted payload from a user's click on a notification quick action.
public struct ApprovalActionDecision: Equatable, Sendable {
    public let approvalID: String
    public let action: ApprovalQuickAction
    public let expectedFingerprint: String?

    public init(approvalID: String, action: ApprovalQuickAction, expectedFingerprint: String? = nil) {
        self.approvalID = approvalID
        self.action = action
        self.expectedFingerprint = expectedFingerprint
    }
}

/// Wraps `UNUserNotificationCenter` to register actionable approval notification categories
/// (`APPROVE` / `REJECT`), post native macOS notifications for pending approvals, and route
/// action callbacks back to XTwin's local approval API.
///
/// Safely degrades to a no-op when executed outside a `.app` bundle (such as `swift run` or `swift test`).
public final class ApprovalNotifier: NSObject, @unchecked Sendable {
    public static let categoryIdentifier = "XTWIN_APPROVAL_CATEGORY"
    public static let approveActionIdentifier = "APPROVE"
    public static let rejectActionIdentifier = "REJECT"

    public static let userInfoApprovalIDKey = "approval_id"
    public static let userInfoFingerprintKey = "expected_fingerprint"
    public static let userInfoAgentKey = "target_agent"

    public typealias DecisionHandler = @Sendable (ApprovalActionDecision) async -> Void

    public let isAvailable: Bool

    private let center: UNUserNotificationCenter?
    private let lock = NSLock()
    private var notifiedIDs: Set<String> = []
    private var decisionHandler: DecisionHandler?

    /// Returns `true` only when running inside a real macOS `.app` bundle with a bundle identifier.
    /// Calling `UNUserNotificationCenter.current()` outside an `.app` bundle raises an ObjC exception.
    public static func isBundleNotificationSupported(
        bundleURL: URL = Bundle.main.bundleURL,
        bundleIdentifier: String? = Bundle.main.bundleIdentifier
    ) -> Bool {
        let hasAppExtension = bundleURL.pathExtension.lowercased() == "app"
        let hasIdentifier = (bundleIdentifier?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty == false)
        return hasAppExtension && hasIdentifier
    }

    public init(
        bundleURL: URL = Bundle.main.bundleURL,
        bundleIdentifier: String? = Bundle.main.bundleIdentifier,
        decisionHandler: DecisionHandler? = nil
    ) {
        let supported = Self.isBundleNotificationSupported(bundleURL: bundleURL, bundleIdentifier: bundleIdentifier)
        self.isAvailable = supported
        self.center = supported ? UNUserNotificationCenter.current() : nil
        self.decisionHandler = decisionHandler
        super.init()

        if let center {
            center.delegate = self
            registerCategories(on: center)
        }
    }

    /// Updates the callback invoked when the user clicks Approve or Reject on a native notification.
    public func setDecisionHandler(_ handler: @escaping DecisionHandler) {
        lock.lock()
        decisionHandler = handler
        lock.unlock()
    }

    /// Requests macOS notification authorization when running in an `.app` bundle.
    public func requestAuthorizationIfNeeded() async -> Bool {
        guard let center else { return false }
        do {
            return try await center.requestAuthorization(options: [.alert, .sound, .badge])
        } catch {
            return false
        }
    }

    /// Posts a native macOS notification for a new pending approval (deduplicated by `approval.id`).
    /// Returns `true` if a new notification was enqueued, `false` if already notified or unavailable.
    @discardableResult
    public func notifyIfNew(_ approval: ApprovalItem) -> Bool {
        let trimmedID = approval.id.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedID.isEmpty else { return false }

        lock.lock()
        let inserted = notifiedIDs.insert(trimmedID).inserted
        lock.unlock()
        guard inserted else { return false }

        guard let center else {
            return false
        }

        let content = UNMutableNotificationContent()
        content.title = "XTwin Approval Required"
        if let agent = approval.targetAgent, !agent.isEmpty {
            content.subtitle = "Agent: \(agent)"
        }
        let subject = approval.subject?.trimmingCharacters(in: .whitespacesAndNewlines)
        content.body = (subject?.isEmpty == false) ? subject! : "Approval \(trimmedID) is awaiting your decision."
        content.sound = .default
        content.categoryIdentifier = Self.categoryIdentifier

        var info: [String: Any] = [
            Self.userInfoApprovalIDKey: trimmedID,
        ]
        if let fp = approval.targetFingerprint, !fp.isEmpty {
            info[Self.userInfoFingerprintKey] = fp
        }
        if let agent = approval.targetAgent, !agent.isEmpty {
            info[Self.userInfoAgentKey] = agent
        }
        content.userInfo = info

        let request = UNNotificationRequest(
            identifier: "xtwin.approval.\(trimmedID)",
            content: content,
            trigger: nil
        )
        center.add(request)
        return true
    }

    /// Removes resolved approvals from the deduplication set and clears delivered banners.
    public func reconcilePendingIDs(_ activePendingIDs: Set<String>) {
        lock.lock()
        let stale = notifiedIDs.subtracting(activePendingIDs)
        notifiedIDs.subtract(stale)
        lock.unlock()

        guard let center, !stale.isEmpty else { return }
        let identifiers = stale.map { "xtwin.approval.\($0)" }
        center.removeDeliveredNotifications(withIdentifiers: identifiers)
    }

    /// Maps a `UNNotificationResponse` action identifier and userInfo into an `ApprovalActionDecision`.
    public static func mapAction(
        identifier: String,
        userInfo: [AnyHashable: Any]
    ) -> ApprovalActionDecision? {
        guard let approvalID = userInfo[userInfoApprovalIDKey] as? String,
              !approvalID.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            return nil
        }

        let action: ApprovalQuickAction
        switch identifier {
        case approveActionIdentifier:
            action = .approve
        case rejectActionIdentifier:
            action = .reject
        default:
            return nil
        }

        let fingerprint = (userInfo[userInfoFingerprintKey] as? String)?
            .trimmingCharacters(in: .whitespacesAndNewlines)
        return ApprovalActionDecision(
            approvalID: approvalID,
            action: action,
            expectedFingerprint: (fingerprint?.isEmpty == false) ? fingerprint : nil
        )
    }

    /// Builds the HTTP `POST /api/approvals/{id}/decide` request for an approval decision.
    public static func buildDecisionRequest(
        baseURL: URL,
        decision: ApprovalActionDecision,
        credentials: WebAuthCredentials
    ) throws -> URLRequest {
        var allowed = CharacterSet.urlPathAllowed
        allowed.remove(charactersIn: "/?#")
        let encodedID = decision.approvalID.addingPercentEncoding(withAllowedCharacters: allowed) ?? decision.approvalID
        guard let url = URL(string: "api/approvals/\(encodedID)/decide", relativeTo: baseURL)?.absoluteURL else {
            throw URLError(.badURL)
        }

        var request = URLRequest(url: url)
        request.httpMethod = "POST"
        request.timeoutInterval = 15
        request.setValue("application/json; charset=utf-8", forHTTPHeaderField: "Content-Type")
        credentials.apply(to: &request, isMutating: true)

        var payload: [String: String] = ["action": decision.action.rawValue]
        if let fp = decision.expectedFingerprint, !fp.isEmpty {
            payload["expected_fingerprint"] = fp
        }
        request.httpBody = try JSONEncoder().encode(payload)
        return request
    }

    /// Submits an approval decision directly to XTwin's local HTTP API.
    public static func submitDecision(
        baseURL: URL,
        decision: ApprovalActionDecision,
        credentials: WebAuthCredentials,
        session: URLSession = .shared
    ) async throws {
        let request = try buildDecisionRequest(baseURL: baseURL, decision: decision, credentials: credentials)
        let (_, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse, (200...299).contains(http.statusCode) else {
            throw URLError(.badServerResponse)
        }
    }

    private func registerCategories(on center: UNUserNotificationCenter) {
        let approveAction = UNNotificationAction(
            identifier: Self.approveActionIdentifier,
            title: "Approve",
            options: []
        )
        let rejectAction = UNNotificationAction(
            identifier: Self.rejectActionIdentifier,
            title: "Reject",
            options: [.destructive]
        )
        let category = UNNotificationCategory(
            identifier: Self.categoryIdentifier,
            actions: [approveAction, rejectAction],
            intentIdentifiers: [],
            options: []
        )
        center.setNotificationCategories([category])
    }
}

extension ApprovalNotifier: UNUserNotificationCenterDelegate {
    public func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        willPresent notification: UNNotification,
        withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void
    ) {
        completionHandler([.banner, .sound, .list])
    }

    public func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        didReceive response: UNNotificationResponse,
        withCompletionHandler completionHandler: @escaping () -> Void
    ) {
        guard let decision = Self.mapAction(
            identifier: response.actionIdentifier,
            userInfo: response.notification.request.content.userInfo
        ) else {
            completionHandler()
            return
        }

        lock.lock()
        let handler = decisionHandler
        lock.unlock()

        guard let handler else {
            completionHandler()
            return
        }

        Task {
            await handler(decision)
            completionHandler()
        }
    }
}
