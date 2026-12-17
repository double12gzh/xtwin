import Foundation

/// Authentication strategy for local XTwin Web Console HTTP and SSE requests.
public enum WebAuthCredentials: Equatable, Sendable {
    case none
    case bearer(String)
    case cookie(session: String, csrf: String? = nil)

    /// Applies auth headers to a URLRequest. For mutating cookie-authenticated requests,
    /// also attaches the Origin and X-XTwin-CSRF headers required by XTwin middleware.
    public func apply(to request: inout URLRequest, isMutating: Bool = false) {
        switch self {
        case .none:
            break
        case .bearer(let token):
            let trimmed = token.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty {
                request.setValue("Bearer \(trimmed)", forHTTPHeaderField: "Authorization")
            }
        case .cookie(let session, let csrf):
            var pairs: [String] = []
            let trimmedSession = session.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmedSession.isEmpty {
                pairs.append("xtwin_session=\(trimmedSession)")
            }
            if let csrf, !csrf.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                let trimmedCSRF = csrf.trimmingCharacters(in: .whitespacesAndNewlines)
                pairs.append("xtwin_csrf=\(trimmedCSRF)")
                if isMutating {
                    request.setValue(trimmedCSRF, forHTTPHeaderField: "X-XTwin-CSRF")
                }
            }
            if !pairs.isEmpty {
                request.setValue(pairs.joined(separator: "; "), forHTTPHeaderField: "Cookie")
            }
            if isMutating, let url = request.url, let scheme = url.scheme, let host = url.host {
                let portSuffix = url.port.map { ":\($0)" } ?? ""
                request.setValue("\(scheme)://\(host)\(portSuffix)", forHTTPHeaderField: "Origin")
            }
        }
    }
}

/// Raw Server-Sent Events (SSE) frame parsed from a stream.
public struct SSEFrame: Equatable, Sendable {
    public let id: String?
    public let event: String
    public let data: String
    public let retryMilliseconds: Int?

    public init(id: String? = nil, event: String = "message", data: String, retryMilliseconds: Int? = nil) {
        self.id = id
        self.event = event
        self.data = data
        self.retryMilliseconds = retryMilliseconds
    }
}

/// Incremental, W3C EventSource-compliant SSE line parser.
public struct SSEParser: Sendable {
    private var currentEvent: String?
    private var currentID: String?
    private var currentRetry: Int?
    private var dataLines: [String] = []
    private var remainder: String = ""

    public init() {}

    /// Feeds raw UTF-8 text chunks (which may contain partial or multiple lines) and returns completed frames.
    public mutating func feed(chunk: String) -> [SSEFrame] {
        remainder.append(chunk)
        var frames: [SSEFrame] = []

        let scalars = remainder.unicodeScalars
        var lineStart = scalars.startIndex
        var idx = lineStart

        while idx < scalars.endIndex {
            let scalar = scalars[idx]
            if scalar == "\n" || scalar == "\r" {
                let line = String(scalars[lineStart..<idx])
                var nextIdx = scalars.index(after: idx)
                if scalar == "\r", nextIdx < scalars.endIndex, scalars[nextIdx] == "\n" {
                    nextIdx = scalars.index(after: nextIdx)
                }
                if let frame = feed(line: line) {
                    frames.append(frame)
                }
                lineStart = nextIdx
                idx = nextIdx
            } else {
                idx = scalars.index(after: idx)
            }
        }

        if lineStart != scalars.startIndex {
            remainder = String(scalars[lineStart...])
        }
        return frames
    }

    /// Feeds a single line (without trailing newline) and returns a completed frame on blank line boundaries.
    public mutating func feed(line rawLine: String) -> SSEFrame? {
        let line: String
        if rawLine.unicodeScalars.last == "\r" {
            line = String(rawLine.unicodeScalars.dropLast())
        } else {
            line = rawLine
        }

        if line.isEmpty {
            return flush()
        }

        // Comment line (e.g. ": connected" or heartbeat)
        if line.hasPrefix(":") {
            return nil
        }

        let field: String
        let value: String
        if let colonIndex = line.firstIndex(of: ":") {
            field = String(line[..<colonIndex])
            var valueStart = line.index(after: colonIndex)
            if valueStart < line.endIndex, line[valueStart] == " " {
                valueStart = line.index(after: valueStart)
            }
            value = String(line[valueStart...])
        } else {
            field = line
            value = ""
        }

        switch field {
        case "event":
            currentEvent = value
        case "data":
            dataLines.append(value)
        case "id":
            if !value.contains("\0") {
                currentID = value
            }
        case "retry":
            if let ms = Int(value.trimmingCharacters(in: .whitespaces)), ms >= 0 {
                currentRetry = ms
            }
        default:
            break
        }
        return nil
    }

    /// Flushes any pending accumulated event lines.
    public mutating func flush() -> SSEFrame? {
        defer {
            currentEvent = nil
            currentRetry = nil
            dataLines.removeAll(keepingCapacity: true)
        }
        guard !dataLines.isEmpty else {
            return nil
        }
        let eventName = (currentEvent?.isEmpty == false) ? currentEvent! : "message"
        return SSEFrame(
            id: currentID,
            event: eventName,
            data: dataLines.joined(separator: "\n"),
            retryMilliseconds: currentRetry
        )
    }
}

/// Payload for a pending approval item received via SSE or `/api/approvals`.
public struct ApprovalItem: Codable, Equatable, Identifiable, Sendable {
    public let id: String
    public let kind: String?
    public let status: String?
    public let targetAgent: String?
    public let subject: String?
    public let targetFingerprint: String?
    public let channel: String?
    public let createdAt: String?

    public enum CodingKeys: String, CodingKey {
        case id
        case kind
        case status
        case targetAgent = "target_agent"
        case subject
        case targetFingerprint = "target_fingerprint"
        case channel
        case createdAt = "created_at"
    }

    public init(
        id: String,
        kind: String? = nil,
        status: String? = nil,
        targetAgent: String? = nil,
        subject: String? = nil,
        targetFingerprint: String? = nil,
        channel: String? = nil,
        createdAt: String? = nil
    ) {
        self.id = id
        self.kind = kind
        self.status = status
        self.targetAgent = targetAgent
        self.subject = subject
        self.targetFingerprint = targetFingerprint
        self.channel = channel
        self.createdAt = createdAt
    }
}

/// Monthly token usage and budget summary matching XTwin's `store.UsageSummary`.
public struct BudgetSummary: Codable, Equatable, Sendable {
    public let month: String?
    public let calls: Int?
    public let totalTokens: Int?
    public let totalCostUSD: Double
    public let monthlyLimitUSD: Double?
    public let warnPercent: Double?
    public let usedPercent: Double?
    public let projectedMonthUSD: Double?
    public let riskLevel: String?

    public enum CodingKeys: String, CodingKey {
        case month
        case calls
        case totalTokens = "total_tokens"
        case totalCostUSD = "total_cost_usd"
        case monthlyLimitUSD = "monthly_limit_usd"
        case warnPercent = "warn_percent"
        case usedPercent = "used_percent"
        case projectedMonthUSD = "projected_month_usd"
        case riskLevel = "risk_level"
    }

    public init(
        month: String? = nil,
        calls: Int? = nil,
        totalTokens: Int? = nil,
        totalCostUSD: Double,
        monthlyLimitUSD: Double? = nil,
        warnPercent: Double? = nil,
        usedPercent: Double? = nil,
        projectedMonthUSD: Double? = nil,
        riskLevel: String? = nil
    ) {
        self.month = month
        self.calls = calls
        self.totalTokens = totalTokens
        self.totalCostUSD = totalCostUSD
        self.monthlyLimitUSD = monthlyLimitUSD
        self.warnPercent = warnPercent
        self.usedPercent = usedPercent
        self.projectedMonthUSD = projectedMonthUSD
        self.riskLevel = riskLevel
    }

    /// Fraction in 0...1 suitable for SwiftUI `ProgressView`.
    public var progressFraction: Double {
        if let used = usedPercent, used.isFinite {
            return min(max(used / 100.0, 0.0), 1.0)
        }
        if let limit = monthlyLimitUSD, limit > 0 {
            return min(max(totalCostUSD / limit, 0.0), 1.0)
        }
        return 0.0
    }
}

/// Change notification payload emitted on `event: xtwin_change` (matching `store.ChangeNotification`).
public struct StoreChangeNotification: Codable, Equatable, Sendable {
    public let channel: String?
    public let event: String
    public let target: String?
    public let actor: String?
    public let timestamp: String?

    public init(channel: String? = nil, event: String, target: String? = nil, actor: String? = nil, timestamp: String? = nil) {
        self.channel = channel
        self.event = event
        self.target = target
        self.actor = actor
        self.timestamp = timestamp
    }
}

/// Status or progress payload from SSE (`status_updated`, `chat_progress`, `health`).
public struct StatusEventPayload: Codable, Equatable, Sendable {
    public let status: String
    public let actor: String?
    public let requestID: String?
    public let workspace: String?
    public let pendingApprovals: Int?
    public let timestamp: String?

    public enum CodingKeys: String, CodingKey {
        case status
        case actor
        case requestID = "request_id"
        case workspace
        case pendingApprovals = "pending_approvals"
        case timestamp
    }
}

/// Typed XTwin events parsed from `/api/v1/events/stream`.
public enum XTwinSSEEvent: Equatable, Sendable {
    case approvalPending(ApprovalItem)
    case approvalChanged(id: String?, event: String, actor: String?)
    case budgetUpdated(BudgetSummary)
    case statusUpdated(StatusEventPayload)
    case storeChange(StoreChangeNotification)
    case unknown(event: String, data: String)

    /// Decodes a raw `SSEFrame` into a typed `XTwinSSEEvent`.
    public static func parse(frame: SSEFrame) -> XTwinSSEEvent {
        let normalizedEvent = frame.event.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let rawData = frame.data.data(using: .utf8) ?? Data()
        let decoder = JSONDecoder()

        switch normalizedEvent {
        case "approval", "approval_pending", "approval_created", "approval_updated":
            if let item = try? decoder.decode(ApprovalItem.self, from: rawData), !item.id.isEmpty {
                return .approvalPending(item)
            }
            if let change = try? decoder.decode(StoreChangeNotification.self, from: rawData) {
                return .approvalChanged(id: change.target, event: change.event, actor: change.actor)
            }
            return .unknown(event: frame.event, data: frame.data)

        case "budget", "budget_updated", "usage", "usage_updated":
            if let summary = try? decoder.decode(BudgetSummary.self, from: rawData) {
                return .budgetUpdated(summary)
            }
            return .unknown(event: frame.event, data: frame.data)

        case "status", "status_updated", "health", "chat_progress":
            if let payload = try? decoder.decode(StatusEventPayload.self, from: rawData) {
                return .statusUpdated(payload)
            }
            return .unknown(event: frame.event, data: frame.data)

        case "xtwin_change":
            if let change = try? decoder.decode(StoreChangeNotification.self, from: rawData) {
                let lowerChangeEvent = change.event.lowercased()
                if lowerChangeEvent.contains("approval") {
                    return .approvalChanged(id: change.target, event: change.event, actor: change.actor)
                }
                return .storeChange(change)
            }
            return .unknown(event: frame.event, data: frame.data)

        default:
            // Best-effort structural decode for default "message" frames.
            if normalizedEvent == "message" {
                if let item = try? decoder.decode(ApprovalItem.self, from: rawData),
                   !item.id.isEmpty,
                   item.subject != nil || item.targetAgent != nil {
                    return .approvalPending(item)
                }
                if let summary = try? decoder.decode(BudgetSummary.self, from: rawData),
                   summary.monthlyLimitUSD != nil || summary.month != nil || summary.riskLevel != nil {
                    return .budgetUpdated(summary)
                }
                if let change = try? decoder.decode(StoreChangeNotification.self, from: rawData), !change.event.isEmpty {
                    if change.event.lowercased().contains("approval") {
                        return .approvalChanged(id: change.target, event: change.event, actor: change.actor)
                    }
                    return .storeChange(change)
                }
                if let status = try? decoder.decode(StatusEventPayload.self, from: rawData), !status.status.isEmpty {
                    return .statusUpdated(status)
                }
            }
            return .unknown(event: frame.event, data: frame.data)
        }
    }
}

/// Deterministic exponential backoff policy for SSE reconnections.
public struct ExponentialBackoff: Equatable, Sendable {
    public let initialDelay: TimeInterval
    public let maxDelay: TimeInterval
    public let multiplier: Double
    public private(set) var attempt: Int = 0

    public init(initialDelay: TimeInterval = 1.0, maxDelay: TimeInterval = 30.0, multiplier: Double = 2.0) {
        self.initialDelay = max(0.1, initialDelay)
        self.maxDelay = max(self.initialDelay, maxDelay)
        self.multiplier = max(1.0, multiplier)
    }

    public mutating func nextDelay(serverRetryMilliseconds: Int? = nil) -> TimeInterval {
        defer { attempt += 1 }
        if let retryMs = serverRetryMilliseconds, retryMs > 0 {
            return min(TimeInterval(retryMs) / 1000.0, maxDelay)
        }
        let scaled = initialDelay * pow(multiplier, Double(attempt))
        return min(scaled, maxDelay)
    }

    public mutating func reset() {
        attempt = 0
    }
}

/// Connection state of `SSEClient`.
public enum SSEConnectionState: Equatable, Sendable {
    case disconnected
    case connecting
    case connected
    case unsupported
    case reconnecting(delaySeconds: TimeInterval)
}

/// Lightweight URLSession-backed SSE client for XTwin's `/api/v1/events/stream`.
public final class SSEClient: @unchecked Sendable {
    private let session: URLSession
    private var streamTask: Task<Void, Never>?
    private let lock = NSLock()

    public init(session: URLSession = .shared) {
        self.session = session
    }

    deinit {
        disconnect()
    }

    /// Starts streaming SSE events from `<baseURL>/api/v1/events/stream` with exponential backoff reconnect.
    public func connect(
        baseURL: URL,
        credentials: WebAuthCredentials,
        onStateChange: @escaping @Sendable (SSEConnectionState) -> Void,
        onEvent: @escaping @Sendable (XTwinSSEEvent) -> Void
    ) {
        disconnect()

        let streamURL = baseURL.appendingPathComponent("api/v1/events/stream")
        let task = Task { [session] in
            var backoff = ExponentialBackoff()
            var lastEventID: String?
            var serverRetryMs: Int?

            while !Task.isCancelled {
                onStateChange(.connecting)

                var request = URLRequest(url: streamURL)
                request.httpMethod = "GET"
                request.timeoutInterval = 300
                request.setValue("text/event-stream", forHTTPHeaderField: "Accept")
                request.setValue("no-cache", forHTTPHeaderField: "Cache-Control")
                if let lastEventID, !lastEventID.isEmpty {
                    request.setValue(lastEventID, forHTTPHeaderField: "Last-Event-ID")
                }
                credentials.apply(to: &request, isMutating: false)

                do {
                    let (bytes, response) = try await session.bytes(for: request)
                    guard let httpResponse = response as? HTTPURLResponse else {
                        throw URLError(.badServerResponse)
                    }

                    // SQLite backends return 501 Not Implemented for SSE; degrade cleanly to polling.
                    if httpResponse.statusCode == 501 {
                        onStateChange(.unsupported)
                        return
                    }

                    guard (200...299).contains(httpResponse.statusCode) else {
                        throw URLError(.badServerResponse)
                    }

                    backoff.reset()
                    onStateChange(.connected)

                    var parser = SSEParser()
                    var lineBuffer: [UInt8] = []
                    lineBuffer.reserveCapacity(512)

                    for try await byte in bytes {
                        if Task.isCancelled { break }
                        if byte == 0x0A { // '\n'
                            let rawLine = String(decoding: lineBuffer, as: UTF8.self)
                            lineBuffer.removeAll(keepingCapacity: true)
                            if let frame = parser.feed(line: rawLine) {
                                if let id = frame.id {
                                    lastEventID = id
                                }
                                if let retry = frame.retryMilliseconds {
                                    serverRetryMs = retry
                                }
                                onEvent(XTwinSSEEvent.parse(frame: frame))
                            }
                        } else {
                            lineBuffer.append(byte)
                        }
                    }

                    if !lineBuffer.isEmpty {
                        let rawLine = String(decoding: lineBuffer, as: UTF8.self)
                        if let frame = parser.feed(line: rawLine) {
                            onEvent(XTwinSSEEvent.parse(frame: frame))
                        }
                    }

                    if let trailing = parser.flush() {
                        onEvent(XTwinSSEEvent.parse(frame: trailing))
                    }
                } catch is CancellationError {
                    break
                } catch {
                    if Task.isCancelled { break }
                }

                if Task.isCancelled { break }
                let delay = backoff.nextDelay(serverRetryMilliseconds: serverRetryMs)
                onStateChange(.reconnecting(delaySeconds: delay))
                try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            }

            onStateChange(.disconnected)
        }

        lock.lock()
        streamTask = task
        lock.unlock()
    }

    /// Cancels the active SSE stream and stops reconnection attempts.
    public func disconnect() {
        lock.lock()
        let task = streamTask
        streamTask = nil
        lock.unlock()
        task?.cancel()
    }
}
