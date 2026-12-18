import Foundation
@testable import XTwinMenuBarCore

#if canImport(Testing)
import Testing

@Suite("XTwinMenuBarCore Unit Tests")
struct XTwinMenuBarTests {

    // MARK: - 1. SSE Frame & Event Parsing

    @Test("SSEParser handles comments, multiline data, and CRLF endings")
    func sseParserHandlesCommentsMultilineDataAndCRLF() throws {
        var parser = SSEParser()
        let stream = ": connected\r\n\r\nid: 42\r\nevent: approval_pending\r\nretry: 2500\r\ndata: {\"id\":\"apr-001\",\r\ndata: \"subject\":\"Approve deployment\"}\r\n\r\n"

        let frames = parser.feed(chunk: stream)
        try #require(frames.count == 1)
        #expect(frames[0].id == "42")
        #expect(frames[0].event == "approval_pending")
        #expect(frames[0].retryMilliseconds == 2500)
        #expect(frames[0].data == "{\"id\":\"apr-001\",\n\"subject\":\"Approve deployment\"}")
    }

    @Test("SSEParser reassembles split chunks across boundaries")
    func sseParserHandlesSplitChunks() {
        var parser = SSEParser()
        #expect(parser.feed(chunk: "event: budget_upd").isEmpty)
        #expect(parser.feed(chunk: "ated\ndata: {\"total_cost_usd\":12.5}\n").isEmpty)
        let frames = parser.feed(chunk: "\n")
        #expect(frames.count == 1)
        #expect(frames[0].event == "budget_updated")
        #expect(frames[0].data == "{\"total_cost_usd\":12.5}")
    }

    @Test("XTwinSSEEvent parses approval_pending payloads")
    func xtwinSSEEventParsesApprovalPending() throws {
        let frame = SSEFrame(
            event: "approval_pending",
            data: #"{"id":"apr-101","kind":"tool_approval","status":"pending","target_agent":"ops-bot","subject":"Restart staging worker","target_fingerprint":"fp-abc"}"#
        )
        let event = XTwinSSEEvent.parse(frame: frame)
        guard case .approvalPending(let item) = event else {
            Issue.record("Expected .approvalPending, got \(event)")
            return
        }
        #expect(item.id == "apr-101")
        #expect(item.targetAgent == "ops-bot")
        #expect(item.subject == "Restart staging worker")
        #expect(item.targetFingerprint == "fp-abc")
    }

    @Test("XTwinSSEEvent parses xtwin_change for approvals and usage")
    func xtwinSSEEventParsesStoreChange() {
        let approvalFrame = SSEFrame(
            event: "xtwin_change",
            data: #"{"channel":"xtwin_changes","event":"approval.created","target":"apr-202","actor":"ops-bot","timestamp":"2026-12-17T10:00:00Z"}"#
        )
        #expect(
            XTwinSSEEvent.parse(frame: approvalFrame)
                == .approvalChanged(id: "apr-202", event: "approval.created", actor: "ops-bot")
        )

        let usageFrame = SSEFrame(
            event: "xtwin_change",
            data: #"{"channel":"xtwin_changes","event":"usage.recorded","target":"acme","actor":"web","timestamp":"2026-12-17T10:01:00Z"}"#
        )
        guard case .storeChange(let change) = XTwinSSEEvent.parse(frame: usageFrame) else {
            Issue.record("Expected .storeChange")
            return
        }
        #expect(change.event == "usage.recorded")
        #expect(change.target == "acme")
    }

    @Test("XTwinSSEEvent parses budget, status, and malformed frames gracefully")
    func xtwinSSEEventParsesBudgetStatusAndMalformed() {
        let budgetFrame = SSEFrame(
            event: "budget_updated",
            data: #"{"month":"2026-12","total_tokens":45000,"total_cost_usd":14.25,"monthly_limit_usd":50.0,"used_percent":28.5,"risk_level":"normal"}"#
        )
        guard case .budgetUpdated(let budget) = XTwinSSEEvent.parse(frame: budgetFrame) else {
            Issue.record("Expected .budgetUpdated")
            return
        }
        #expect(abs(budget.totalCostUSD - 14.25) < 0.001)
        #expect(budget.monthlyLimitUSD == 50.0)
        #expect(abs(budget.progressFraction - 0.285) < 0.001)

        let progressFrame = SSEFrame(
            event: "chat_progress",
            data: #"{"request_id":"req-1","actor":"ops-bot","status":"thinking","timestamp":"2026-12-17T10:02:00Z"}"#
        )
        guard case .statusUpdated(let status) = XTwinSSEEvent.parse(frame: progressFrame) else {
            Issue.record("Expected .statusUpdated")
            return
        }
        #expect(status.status == "thinking")
        #expect(status.actor == "ops-bot")

        let malformed = SSEFrame(event: "approval_pending", data: "not-json")
        #expect(XTwinSSEEvent.parse(frame: malformed) == .unknown(event: "approval_pending", data: "not-json"))
    }

    @Test("ExponentialBackoff doubles, caps, resets, and honors server retry")
    func exponentialBackoffBehavior() {
        var backoff = ExponentialBackoff(initialDelay: 1.0, maxDelay: 10.0, multiplier: 2.0)
        #expect(abs(backoff.nextDelay() - 1.0) < 0.001)
        #expect(abs(backoff.nextDelay() - 2.0) < 0.001)
        #expect(abs(backoff.nextDelay() - 4.0) < 0.001)
        #expect(abs(backoff.nextDelay() - 8.0) < 0.001)
        #expect(abs(backoff.nextDelay() - 10.0) < 0.001)
        #expect(abs(backoff.nextDelay(serverRetryMilliseconds: 2500) - 2.5) < 0.001)

        backoff.reset()
        #expect(backoff.attempt == 0)
        #expect(abs(backoff.nextDelay() - 1.0) < 0.001)
    }

    // MARK: - 2. Login URL, Token & Workspace List JSON Parsing

    @Test("LoginURLResponse parses standard xtwin web login-url JSON")
    func loginURLResponseParsesStandardPayload() throws {
        let json = """
        {
          "ok": true,
          "code": 0,
          "login_url": "http://127.0.0.1:8080/console/login?ticket=tk_sample_123",
          "path": "/console/login?ticket=tk_sample_123",
          "expires_at": "2026-12-17T14:00:30Z",
          "ttl_seconds": 30
        }
        """
        let parsed = try LoginURLResponse.parse(from: Data(json.utf8))
        #expect(parsed.loginURL.absoluteString == "http://127.0.0.1:8080/console/login?ticket=tk_sample_123")
        #expect(parsed.path == "/console/login?ticket=tk_sample_123")
        #expect(parsed.ttlSeconds == 30)
    }

    @Test("LoginURLResponse handles fallback url field and rejects errors or non-HTTP schemes")
    func loginURLResponseFallbackAndValidation() throws {
        let openJSON = #"{"ok":true,"url":"https://console.example.com/console/login?ticket=abc","expires_in_seconds":45}"#
        let parsed = try LoginURLResponse.parse(from: Data(openJSON.utf8))
        #expect(parsed.loginURL.absoluteString == "https://console.example.com/console/login?ticket=abc")
        #expect(parsed.ttlSeconds == 45)

        let errorJSON = #"{"ok":false,"code":1001,"error":"workspace store unavailable"}"#
        #expect(throws: XTwinCLIError.serverReportedError("workspace store unavailable")) {
            try LoginURLResponse.parse(from: Data(errorJSON.utf8))
        }

        let badSchemeJSON = #"{"ok":true,"login_url":"javascript:alert(1)"}"#
        #expect(throws: XTwinCLIError.invalidLoginURL("javascript:alert(1)")) {
            try LoginURLResponse.parse(from: Data(badSchemeJSON.utf8))
        }

        do {
            _ = try LoginURLResponse.parse(from: Data("not-json".utf8))
            Issue.record("Expected invalidJSON error")
        } catch let error as XTwinCLIError {
            guard case .invalidJSON = error else {
                Issue.record("Expected .invalidJSON, got \(error)")
                return
            }
        }
    }

    @Test("WorkspaceListParser decodes discovered workspace entries")
    func workspaceListParserDecodesEntries() throws {
        let json = """
        {
          "ok": true,
          "count": 2,
          "workspaces": [
            {
              "alias": "solo",
              "name": "Solo Assistant",
              "preset": "solo",
              "runtime_dir": "/Users/acme/.xtwin/solo",
              "web": { "addr": "127.0.0.1:8080", "url": "http://127.0.0.1:8080" }
            },
            {
              "alias": "team",
              "name": "Acme Team",
              "preset": "rd-team",
              "runtime_dir": "/Users/acme/.xtwin/team",
              "web": { "addr": ":8090" }
            }
          ]
        }
        """
        let entries = try WorkspaceListParser.parse(from: Data(json.utf8))
        #expect(entries.count == 2)
        #expect(entries[0].displayTitle == "solo")
        #expect(entries[0].webURL?.absoluteString == "http://127.0.0.1:8080")
        #expect(entries[1].webURL?.absoluteString == "http://127.0.0.1:8090")
    }

    // MARK: - 3. Binary Path Discovery

    @Test("BinaryLocator resolves bundled, PATH, ~/.local/bin, and Homebrew in precedence order")
    func binaryLocatorPrecedenceOrder() {
        let bundled = URL(fileURLWithPath: "/Applications/XTwin.app/Contents/MacOS/xtwin")
        let home = "/Users/acme"
        let envPath = "/custom/bin:/usr/bin"

        let candidates = BinaryLocator.candidatePaths(
            explicitOverride: "/override/bin/xtwin",
            bundledURL: bundled,
            environmentPath: envPath,
            homeDirectory: home
        )
        #expect(candidates == [
            "/override/bin/xtwin",
            "/Applications/XTwin.app/Contents/MacOS/xtwin",
            "/custom/bin/xtwin",
            "/usr/bin/xtwin",
            "/Users/acme/.local/bin/xtwin",
            "/opt/homebrew/bin/xtwin",
            "/usr/local/bin/xtwin",
        ])

        let foundBundled = BinaryLocator.locate(
            explicitOverride: nil,
            bundledURL: bundled,
            environmentPath: envPath,
            homeDirectory: home,
            isExecutable: { $0 == bundled.path || $0 == "/opt/homebrew/bin/xtwin" }
        )
        #expect(foundBundled == bundled.path)

        let foundLocalBin = BinaryLocator.locate(
            explicitOverride: nil,
            bundledURL: bundled,
            environmentPath: envPath,
            homeDirectory: home,
            isExecutable: { $0 == "/Users/acme/.local/bin/xtwin" || $0 == "/opt/homebrew/bin/xtwin" }
        )
        #expect(foundLocalBin == "/Users/acme/.local/bin/xtwin")

        let foundHomebrew = BinaryLocator.locate(
            explicitOverride: nil,
            bundledURL: nil,
            environmentPath: "",
            homeDirectory: home,
            isExecutable: { $0 == "/opt/homebrew/bin/xtwin" }
        )
        #expect(foundHomebrew == "/opt/homebrew/bin/xtwin")

        let foundNone = BinaryLocator.locate(
            explicitOverride: nil,
            bundledURL: nil,
            environmentPath: envPath,
            homeDirectory: home,
            isExecutable: { _ in false }
        )
        #expect(foundNone == nil)
    }

    // MARK: - 4. Health State Transitions

    @Test("HealthStateMachine transitions cleanly across green, yellow, and red states")
    func healthStateMachineTransitions() {
        var sm = HealthStateMachine(failureThreshold: 2)
        #expect(sm.status.level == .red)

        sm.transition(.starting)
        #expect(sm.status.level == .yellow)
        #expect(sm.status.label == "Starting...")

        sm.transition(.probeOK(authRequired: true))
        #expect(sm.status == .healthy)
        #expect(sm.status.level == .green)

        sm.transition(.probeFailed(reason: "timeout"))
        #expect(sm.status.level == .yellow)
        #expect(sm.consecutiveFailures == 1)

        sm.transition(.probeFailed(reason: "timeout"))
        #expect(sm.status.level == .red)
        #expect(sm.consecutiveFailures == 2)

        sm.transition(.probeOK(authRequired: false))
        #expect(sm.status == .healthy)
        #expect(sm.consecutiveFailures == 0)

        sm.transition(.probeDegraded(reason: "Store degraded"))
        #expect(sm.status == .degraded(reason: "Store degraded"))
        #expect(sm.status.level == .yellow)

        sm.transition(.processExited(code: 1, expected: false))
        #expect(sm.status == .unhealthy(reason: "Exited (1)"))
        #expect(sm.status.level == .red)

        sm.transition(.stoppedByUser)
        #expect(sm.status == .unhealthy(reason: "Stopped"))
    }

    // MARK: - 5. Approval Notifications & Decision Requests

    @Test("ApprovalNotifier maps APPROVE/REJECT actions and builds authenticated API requests")
    func approvalActionMappingAndDecisionRequests() throws {
        let userInfo: [AnyHashable: Any] = [
            ApprovalNotifier.userInfoApprovalIDKey: "apr/42",
            ApprovalNotifier.userInfoFingerprintKey: "sha256:deadbeef",
        ]

        let approve = try #require(ApprovalNotifier.mapAction(
            identifier: ApprovalNotifier.approveActionIdentifier,
            userInfo: userInfo
        ))
        #expect(approve == ApprovalActionDecision(
            approvalID: "apr/42",
            action: .approve,
            expectedFingerprint: "sha256:deadbeef"
        ))

        let reject = try #require(ApprovalNotifier.mapAction(
            identifier: ApprovalNotifier.rejectActionIdentifier,
            userInfo: userInfo
        ))
        #expect(reject.action == .reject)

        #expect(ApprovalNotifier.mapAction(identifier: "OTHER", userInfo: userInfo) == nil)
        #expect(ApprovalNotifier.mapAction(identifier: ApprovalNotifier.approveActionIdentifier, userInfo: [:]) == nil)

        let baseURL = try #require(URL(string: "http://127.0.0.1:8080"))

        let bearerReq = try ApprovalNotifier.buildDecisionRequest(
            baseURL: baseURL,
            decision: approve,
            credentials: .bearer("tok_demo")
        )
        #expect(bearerReq.httpMethod == "POST")
        #expect(bearerReq.url?.absoluteString == "http://127.0.0.1:8080/api/approvals/apr%2F42/decide")
        #expect(bearerReq.value(forHTTPHeaderField: "Authorization") == "Bearer tok_demo")
        let bodyData = try #require(bearerReq.httpBody)
        let body = try JSONDecoder().decode([String: String].self, from: bodyData)
        #expect(body["action"] == "approve")
        #expect(body["expected_fingerprint"] == "sha256:deadbeef")

        let cookieReq = try ApprovalNotifier.buildDecisionRequest(
            baseURL: baseURL,
            decision: reject,
            credentials: .cookie(session: "sess123", csrf: "csrf456")
        )
        #expect(cookieReq.value(forHTTPHeaderField: "Cookie") == "xtwin_session=sess123; xtwin_csrf=csrf456")
        #expect(cookieReq.value(forHTTPHeaderField: "X-XTwin-CSRF") == "csrf456")
        #expect(cookieReq.value(forHTTPHeaderField: "Origin") == "http://127.0.0.1:8080")
    }

    @Test("ApprovalNotifier degrades safely outside an .app bundle")
    func approvalNotifierDegradesSafelyOutsideAppBundle() {
        #expect(!ApprovalNotifier.isBundleNotificationSupported(
            bundleURL: URL(fileURLWithPath: "/tmp/xtwin-cli"),
            bundleIdentifier: nil
        ))
        #expect(!ApprovalNotifier.isBundleNotificationSupported(
            bundleURL: URL(fileURLWithPath: "/Applications/XTwin.app"),
            bundleIdentifier: nil
        ))
        #expect(ApprovalNotifier.isBundleNotificationSupported(
            bundleURL: URL(fileURLWithPath: "/Applications/XTwin.app"),
            bundleIdentifier: "io.xtwin.menubar"
        ))

        let notifier = ApprovalNotifier(
            bundleURL: URL(fileURLWithPath: "/tmp/swift-test-runner"),
            bundleIdentifier: nil
        )
        #expect(!notifier.isAvailable)
        let item = ApprovalItem(id: "apr-001", targetAgent: "ops-bot", subject: "Run smoke check")
        #expect(!notifier.notifyIfNew(item))
        notifier.reconcilePendingIDs([])
    }

    @Test("WorkspaceListParser decodes running state and prefers running healthy workspace")
    func workspaceListParserPreferredInitialWorkspace() throws {
        let json = """
        {
          "ok": true,
          "count": 2,
          "workspaces": [
            {
              "alias": "stopped-ws",
              "name": "Stopped Workspace",
              "preset": "rd-team",
              "runtime_dir": "/Users/acme/.xtwin/stopped-ws",
              "overall_state": "warning",
              "service": { "running": false },
              "web": { "addr": "127.0.0.1:8090", "url": "http://127.0.0.1:8090", "healthz_ok": false }
            },
            {
              "alias": "active-ws",
              "name": "Active Workspace",
              "preset": "team",
              "runtime_dir": "/Users/acme/.xtwin/active-ws",
              "overall_state": "healthy",
              "service": { "running": true },
              "web": { "addr": "127.0.0.1:8790", "url": "http://127.0.0.1:8790", "healthz_ok": false }
            }
          ]
        }
        """
        let entries = try WorkspaceListParser.parse(from: Data(json.utf8))
        #expect(entries.count == 2)
        #expect(!entries[0].isRunning)
        #expect(entries[1].isRunning)
        #expect(entries[1].overallState == "healthy")

        let preferred = WorkspaceListParser.preferredInitialWorkspace(from: entries)
        #expect(preferred?.alias == "active-ws")
    }

    @Test("XTwinBrandIcon renders full-color menu bar icons and badge")
    func brandIconRendering() {
        for level in [HealthIndicatorLevel.green, .yellow, .red] {
            let icon = XTwinBrandIcon.menuBarImage(level: level)
            #expect(!icon.isTemplate)
            #expect(icon.size == NSSize(width: 18, height: 18))
            #expect(icon.tiffRepresentation != nil)
        }

        let badge = XTwinBrandIcon.appBadgeImage(size: 18)
        #expect(!badge.isTemplate)
        #expect(badge.size == NSSize(width: 18, height: 18))
        #expect(badge.tiffRepresentation != nil)
    }
}

#elseif canImport(XCTest)
import XCTest

final class XTwinMenuBarTests: XCTestCase {
    func testSSEParserHandlesCommentsMultilineDataAndCRLF() {
        var parser = SSEParser()
        let stream = ": connected\r\n\r\nid: 42\r\nevent: approval_pending\r\nretry: 2500\r\ndata: {\"id\":\"apr-001\",\r\ndata: \"subject\":\"Approve deployment\"}\r\n\r\n"
        let frames = parser.feed(chunk: stream)
        XCTAssertEqual(frames.count, 1)
        XCTAssertEqual(frames[0].id, "42")
        XCTAssertEqual(frames[0].event, "approval_pending")
        XCTAssertEqual(frames[0].retryMilliseconds, 2500)
        XCTAssertEqual(frames[0].data, "{\"id\":\"apr-001\",\n\"subject\":\"Approve deployment\"}")
    }

    func testSSEEventDecodingAndBackoff() {
        let approvalFrame = SSEFrame(
            event: "approval_pending",
            data: #"{"id":"apr-101","target_agent":"ops-bot","subject":"Restart staging worker","target_fingerprint":"fp-abc"}"#
        )
        if case .approvalPending(let item) = XTwinSSEEvent.parse(frame: approvalFrame) {
            XCTAssertEqual(item.id, "apr-101")
            XCTAssertEqual(item.targetAgent, "ops-bot")
        } else {
            XCTFail("Expected .approvalPending")
        }

        let changeFrame = SSEFrame(
            event: "xtwin_change",
            data: #"{"channel":"xtwin_changes","event":"approval.created","target":"apr-202","actor":"ops-bot"}"#
        )
        XCTAssertEqual(
            XTwinSSEEvent.parse(frame: changeFrame),
            .approvalChanged(id: "apr-202", event: "approval.created", actor: "ops-bot")
        )

        var backoff = ExponentialBackoff(initialDelay: 1.0, maxDelay: 10.0, multiplier: 2.0)
        XCTAssertEqual(backoff.nextDelay(), 1.0, accuracy: 0.001)
        XCTAssertEqual(backoff.nextDelay(), 2.0, accuracy: 0.001)
        XCTAssertEqual(backoff.nextDelay(serverRetryMilliseconds: 2500), 2.5, accuracy: 0.001)
        backoff.reset()
        XCTAssertEqual(backoff.attempt, 0)
    }

    func testLoginURLParsingAndValidation() throws {
        let json = #"{"ok":true,"login_url":"http://127.0.0.1:8080/console/login?ticket=tk1","ttl_seconds":30}"#
        let parsed = try LoginURLResponse.parse(from: Data(json.utf8))
        XCTAssertEqual(parsed.loginURL.absoluteString, "http://127.0.0.1:8080/console/login?ticket=tk1")
        XCTAssertEqual(parsed.ttlSeconds, 30)

        let badScheme = #"{"ok":true,"login_url":"javascript:alert(1)"}"#
        XCTAssertThrowsError(try LoginURLResponse.parse(from: Data(badScheme.utf8)))
    }

    func testBinaryDiscoveryHealthTransitionsAndNotifications() throws {
        let found = BinaryLocator.locate(
            explicitOverride: nil,
            bundledURL: nil,
            environmentPath: "",
            homeDirectory: "/Users/acme",
            isExecutable: { $0 == "/opt/homebrew/bin/xtwin" }
        )
        XCTAssertEqual(found, "/opt/homebrew/bin/xtwin")

        var sm = HealthStateMachine(failureThreshold: 2)
        XCTAssertEqual(sm.status.level, .red)
        sm.transition(.starting)
        XCTAssertEqual(sm.status.level, .yellow)
        sm.transition(.probeOK(authRequired: false))
        XCTAssertEqual(sm.status.level, .green)
        sm.transition(.probeFailed(reason: "timeout"))
        XCTAssertEqual(sm.status.level, .yellow)
        sm.transition(.probeFailed(reason: "timeout"))
        XCTAssertEqual(sm.status.level, .red)

        let decision = ApprovalNotifier.mapAction(
            identifier: ApprovalNotifier.approveActionIdentifier,
            userInfo: [ApprovalNotifier.userInfoApprovalIDKey: "apr-1"]
        )
        XCTAssertEqual(decision?.action, .approve)
        XCTAssertFalse(ApprovalNotifier.isBundleNotificationSupported(
            bundleURL: URL(fileURLWithPath: "/tmp/cli"),
            bundleIdentifier: nil
        ))

        let greenIcon = XTwinBrandIcon.menuBarImage(level: .green)
        XCTAssertFalse(greenIcon.isTemplate)
        XCTAssertEqual(greenIcon.size, NSSize(width: 18, height: 18))
        let badge = XTwinBrandIcon.appBadgeImage(size: 18)
        XCTAssertFalse(badge.isTemplate)
    }
}
#endif
