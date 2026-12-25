import Foundation

// These mirror the parts of internal/api that the apps show. Statuses stay strings, so a newer
// daemon can add one without breaking an installed app.

public struct Question: Decodable, Identifiable, Equatable, Sendable {
    public var id: String
    public var sessionId: String?
    public var agentId: String?
    public var status: String
    public var body: String
    public var options: [String]
    public var createdAt: Date

    public init(id: String, sessionId: String? = nil, agentId: String?, status: String = "pending",
                body: String, options: [String] = [], createdAt: Date) {
        self.id = id
        self.sessionId = sessionId
        self.agentId = agentId
        self.status = status
        self.body = body
        self.options = options
        self.createdAt = createdAt
    }
}

public struct Agent: Decodable, Identifiable, Equatable, Sendable {
    public var name: String
    public var paused: Bool
    public var circuitTripped: Bool
    public var lastActivityAt: Date?
    public var routines: [Routine]?
    /// Only an agent with a repository can be told how to go about its work.
    public var repoPath: String?
    public var handoffDefault: Mode?
    public var delivery: String?
    public var kind: String?
    public var description: String?
    public var harness: String?
    public var model: String?
    var running: Int?
    var waiting: Int?
    public var isOps: Bool { kind == "ops" }
    /// Without a repository there's nothing to hand it, so it can be told to follow its own instructions.
    public var startsAlone: Bool { !isOps && repoPath == nil }
    /// True when neither the agent's schedule nor its routines' schedules start anything.
    public var isHeld: Bool { paused || circuitTripped }
    public var id: String { name }

    public init(name: String, paused: Bool = false, circuitTripped: Bool = false, lastActivityAt: Date? = nil) {
        self.name = name
        self.paused = paused
        self.circuitTripped = circuitTripped
        self.lastActivityAt = lastActivityAt
    }
}

/// How an agent with a repository goes about what you send it.
public enum Mode: String, Decodable, CaseIterable, Identifiable, Sendable {
    case send, ask, design
    public var id: Self { self }
}

public struct Session: Decodable, Identifiable, Equatable, Sendable {
    public var id: String
    public var agentId: String
    public var routineId: String?
    public var threadId: String?
    public var trigger: String
    public var handoffMode: String?
    public var status: String
    public var outcome: String?
    /// What the agent said about how it ended, in a line.
    public var outcomeDetail: String?
    public var summary: String?
    public var error: String?
    public var prUrl: String?
    public var createdAt: Date
    public var startedAt: Date?
    public var finishedAt: Date?

    public init(id: String, agentId: String, routineId: String? = nil, threadId: String? = nil,
                trigger: String = "manual", handoffMode: String? = nil, status: String, outcome: String? = nil,
                summary: String? = nil, error: String? = nil, createdAt: Date, startedAt: Date? = nil,
                finishedAt: Date? = nil) {
        self.id = id
        self.agentId = agentId
        self.routineId = routineId
        self.threadId = threadId
        self.trigger = trigger
        self.handoffMode = handoffMode
        self.status = status
        self.outcome = outcome
        self.summary = summary
        self.error = error
        self.createdAt = createdAt
        self.startedAt = startedAt
        self.finishedAt = finishedAt
    }

    public var start: Date { startedAt ?? createdAt }
    public var isExecuting: Bool { ["queued", "preparing", "running", "parking", "finalizing"].contains(status) }
    public var canRetry: Bool { ["failed", "timed_out", "cancelled", "interrupted"].contains(status) }
    public var isParked: Bool { status == "parked" }
    public var isTerminal: Bool {
        ["completed", "skipped", "failed", "timed_out", "cancelled", "interrupted"].contains(status)
    }
    /// A check found nothing to do, so the agent never started. One that found a problem isn't quiet.
    public var isQuiet: Bool { status == "skipped" && ["", "healthy", "no_work"].contains(outcome ?? "") }
    /// What came of it, in a line.
    public var said: String {
        let words = [failed || wasCutShort ? trouble : nil, outcomeDetail, summary].compactMap { $0 }.first { !$0.isEmpty }
        return words.map(cleanLine) ?? result.prefix(1).uppercased() + result.dropFirst()
    }
    /// Someone or something stopped it, so it neither finished nor failed.
    public var wasCutShort: Bool { status == "interrupted" || status == "cancelled" }
    /// Why it ended early, in words that don't need Fleet's insides explained.
    public var trouble: String? {
        guard let error, !error.isEmpty else { return nil }
        return error == "daemon restarted while session was active" ? "Fleet restarted while this was running, so it stopped partway." : error
    }
    var statusFailed: Bool { status == "failed" || status == "timed_out" }
    public var failed: Bool { statusFailed || outcome == "failed" || outcome == "blocked" }

    public func end(now: Date) -> Date { finishedAt ?? (isTerminal ? start : now) }

    /// What came of the run, such as "timed out" or "no work".
    public var result: String {
        let raw = if let outcome, !outcome.isEmpty, isTerminal, !statusFailed { outcome } else { status }
        return raw.replacingOccurrences(of: "_", with: " ")
    }

    /// What started the run.
    public var source: String {
        if let routineId { return cleanLine(routineId) }
        if let handoffMode { return "handoff, " + handoffMode }
        return trigger.replacingOccurrences(of: "_", with: " ") + " run"
    }
}

public struct Review: Decodable, Equatable, Sendable {
    public var id: Int64
    public var action: String
    public var reason: String
    public var evidence: String?
    public var result: String?
    public var revisit: String?
    /// Why Ops left this to you.
    public var held: String?

    public init(id: Int64, action: String, reason: String, evidence: String? = nil, result: String? = nil) {
        self.id = id
        self.action = action
        self.reason = reason
        self.evidence = evidence
        self.result = result
    }

    var unconfirmed: Bool { result == "unconfirmed" || result?.hasPrefix("failed") == true }
}

public struct ThreadSummary: Decodable, Identifiable, Equatable, Sendable {
    public var id: String
    public var agentId: String
    public var title: String
    public var disposition: String
    public var revision: Int64
    public var updatedAt: Date
    public var working: Bool
    public var needsYou: Bool
    public var lastFailed: Bool
    /// Fleet refuses replies while a tool approval is waiting.
    public var pendingApprovals: Int
    public var prUrl: String?
    public var review: Review?
    var key: String?
    var latestPostBody: String?

    public init(id: String, agentId: String, title: String, disposition: String = "open", revision: Int64 = 1,
                updatedAt: Date, working: Bool = false, needsYou: Bool = false, lastFailed: Bool = false,
                pendingApprovals: Int = 0, review: Review? = nil) {
        self.id = id
        self.agentId = agentId
        self.title = title
        self.disposition = disposition
        self.revision = revision
        self.updatedAt = updatedAt
        self.working = working
        self.needsYou = needsYou
        self.lastFailed = lastFailed
        self.pendingApprovals = pendingApprovals
        self.review = review
    }

    /// Matches needsOpsDecision in the web dashboard.
    public var opsVerdict: String? {
        guard let review, !isClosed else { return nil }
        if review.unconfirmed { return "Ops action unconfirmed" }
        switch review.action {
        case "escalate": return "Ops escalated"
        case "recommend-dismiss": return "Ops suggests dismissing"
        case "recommend-verify": return "Ops suggests verifying"
        default: return nil
        }
    }

    /// What Ops last did here, when it wants nothing from you.
    public var opsNote: String? {
        guard let review, !isClosed, opsVerdict == nil else { return nil }
        switch review.action {
        case "watching": return "Ops is watching this"
        case "dispatch": return "Ops asked about this"
        default: return nil
        }
    }

    /// How this closes if you accept what Ops suggests. Matches when the web dashboard offers it.
    public var suggestedClose: String? {
        guard let review, !isClosed, !review.unconfirmed, !working, !needsYou else { return nil }
        return ["recommend-dismiss": "dismissed", "recommend-verify": "verified"][review.action]
    }

    public var isClosed: Bool { disposition == "verified" || disposition == "dismissed" }
    public var needsAttention: Bool { !isClosed && (opsVerdict != nil || lastFailed || disposition == "blocked") }
}

public struct Post: Decodable, Identifiable, Equatable, Sendable {
    public var id: Int64
    public var authorKind: String
    public var authorId: String
    public var kind: String
    public var body: String
    public var createdAt: Date
}

public struct ThreadDetail: Decodable, Equatable, Sendable {
    public var thread: ThreadSummary
    public var posts: [Post]
    public var sessions: [Session]?
    public var artifacts: [Trace.Artifact]?
    var settledQuestions: [Settled]?
    /// The run that opened it, when nobody asked for it in a post.
    public var origin: Origin?
    /// How Ops closed it, while that can still be undone.
    public var closedByOps: OpsEntry?

    public struct Origin: Decodable, Equatable, Sendable {
        public var sessionId, agentId: String
        public var routineId: String?
        public var trigger, prompt: String
        public var createdAt: Date
    }

    struct Settled: Decodable, Equatable {
        var agentId: String?
        var status, body: String
        var answer: String?
        var createdAt: Date
        var answeredAt: Date?
    }

    /// Everything said, in order. Fleet keeps questions and answers apart from the posts.
    public var talk: [Post] {
        let asked = (settledQuestions ?? []).enumerated().flatMap { at, question -> [Post] in
            let id = -2 * Int64(at) - 1, ask = Post(id: id, authorKind: "agent", authorId: question.agentId ?? thread.agentId, kind: "question", body: question.body, createdAt: question.createdAt)
            if let answer = question.answer, !answer.isEmpty {
                return [ask, Post(id: id - 1, authorKind: "operator", authorId: "operator", kind: "answer", body: answer, createdAt: question.answeredAt ?? question.createdAt)]
            }
            return [ask, Post(id: id - 1, authorKind: "system", authorId: "fleet", kind: "system", body: "The question closed without an answer.", createdAt: question.answeredAt ?? question.createdAt)]
        }
        // Posts at the same moment stay in their own order.
        return (posts + asked).enumerated().sorted { ($0.element.createdAt, $0.offset) < ($1.element.createdAt, $1.offset) }.map(\.element)
    }
}

struct SessionDetail: Decodable {
    var session: Session
}

public struct Health: Decodable, Equatable, Sendable {
    struct Watchdog: Decodable, Equatable { var consecutiveAlerts: Int? }
    struct Check: Decodable, Equatable { var detail: String }

    public internal(set) var version: String?
    var trippedCircuits = 0
    var opsWatchdog: Watchdog?
    var opsChecks: [Check]?
    /// Whether Fleet itself shows alerts on its Mac.
    var macosNotifications: Bool?

    public init() {}

    /// Faults in Fleet itself.
    public var faults: [Fault] {
        var out: [Fault] = []
        if let alerts = opsWatchdog?.consecutiveAlerts, alerts > 0 { out.append(Fault(kind: .ops, text: "Ops is overdue")) }
        out += (opsChecks ?? []).map { Fault(kind: .ops, text: "Ops: " + cleanLine($0.detail)) }
        if trippedCircuits > 0 { out.append(Fault(kind: .schedules, text: counted(trippedCircuits, "schedule", "schedules") + " stopped after failures")) }
        return out
    }
}

public struct Fault: Equatable, Sendable {
    public enum Kind: Sendable { case ops, schedules }
    public var kind: Kind
    public var text: String
}

public func counted(_ n: Int, _ one: String, _ many: String) -> String { "\(n) \(n == 1 ? one : many)" }

/// Makes control and invisible format characters visible. An agent's question can contain a command
/// to approve, so nothing in it may be hidden or reordered, and nothing may be silently dropped.
public func clean(_ s: String) -> String {
    var out = String.UnicodeScalarView()
    for c in s.replacingOccurrences(of: "\r\n", with: "\n").replacingOccurrences(of: "\t", with: "    ").unicodeScalars {
        let zeroWidthJoiner: Unicode.Scalar = "\u{200D}" // joins emoji
        if c == "\n" || c == zeroWidthJoiner {
            out.append(c)
        } else if c.value < 0x20, let picture = Unicode.Scalar(0x2400 + c.value) {
            out.append(picture)
        } else if c.properties.generalCategory == .control || c.properties.generalCategory == .format {
            out.append(contentsOf: String(format: "<U+%04X>", c.value).unicodeScalars)
        } else {
            out.append(c)
        }
    }
    return String(out)
}

public func cleanLine(_ s: String) -> String {
    clean(s).split(whereSeparator: \.isWhitespace).joined(separator: " ")
}

/// What an agent wrote in Markdown, for a place that shows only plain text.
public func plain(_ s: String) -> String {
    clean(s).split(whereSeparator: \.isNewline).map { $0.replacing(/^\s*(#{1,6}|[*>])\s+/, with: "").replacing(/\[([^\]]+)\]\([^)]*\)/) { $0.output.1 } }
        .joined(separator: "\n").replacing("**", with: "").replacing("`", with: "")
}

/// Short ages, such as "42 min" or "3 h".
public func age(_ from: Date, now: Date) -> String {
    let minutes = Int(max(now.timeIntervalSince(from), 0) / 60)
    switch minutes {
    case 0: return "under 1 min"
    case ..<60: return "\(minutes) min"
    case ..<(48 * 60): return "\(minutes / 60) h"
    default: return "\(minutes / 60 / 24) days"
    }
}

extension Session {
    /// What it was asked last before it started, then everything until it ended. Replying to a finished run can go on
    /// with the same one, and then the reply belongs to it, answered yet or not.
    func said(in posts: [Post]) -> [Post] {
        let sorted = posts.sorted { $0.createdAt < $1.createdAt }
        let asked = sorted.last { $0.createdAt <= start && $0.authorId != agentId }
        let end = end(now: .distantFuture)
        // Fleet can save the agent's last words just after it notes that the run ended.
        return (asked.map { [$0] } ?? []) + sorted.filter { $0.createdAt >= start && $0.createdAt <= ($0.authorId == agentId ? end + 1 : end) && $0.id != asked?.id }
    }
}
