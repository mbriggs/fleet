import Foundation

/// Something Ops decided or did, and why.
public struct OpsEntry: Decodable, Identifiable, Equatable, Sendable {
    public var id: Int64
    public var at: Date
    public var actor: String
    public var action: String
    public var reason: String
    public var target: String
    public var agent, thread, session, evidence, expected, revisit, question, preference, scope, followUp, followUpStatus, result: String?
    /// Why Ops could only suggest closing the thread.
    public var held: String?
    public var parent: Int64?
    public var corrected: Bool?

    /// Corrections and acceptances are yours, so there's nothing to correct.
    public var canCorrect: Bool { corrected != true && (parent ?? 0) == 0 }
    /// Ops closed the thread itself, and you haven't undone it.
    public var canUndo: Bool { action == "dismiss" && canCorrect && !failed }
    public var failed: Bool { result == "unconfirmed" || result?.contains("failed") == true }
    public var title: String { OpsEntry.names.first { $0.0 == action }?.1 ?? action.replacingOccurrences(of: "-", with: " ") }

    /// Records something and changes nothing else. A failure or a correction still gets a line of its own.
    var isFiling: Bool { ["report", "append", "file", "metrics", "artifacts"].contains(action) && !failed && corrected != true && (parent ?? 0) == 0 && session?.isEmpty == false }

    /// Matches the labels in the web dashboard.
    public static let names = [
        ("escalate", "Escalated to you"), ("recommend-dismiss", "Suggested dismissing"), ("recommend-verify", "Suggested verifying"), ("dismiss", "Dismissed a thread"), ("watching", "Watching"),
        ("dispatch", "Asked a follow-up"), ("correct", "You corrected Ops"), ("accept", "You accepted a suggestion"),
        ("pause", "Paused"), ("unpause", "Resumed"), ("run", "Started a run"), ("report", "Reported"), ("notify", "Notified you"),
        ("ask", "Asked you"), ("messages", "Sent a message"), ("threads", "Started a thread"), ("replies", "Replied"),
        ("schedules", "Scheduled a run"), ("cancel-schedule", "Cancelled a scheduled run"), ("routines", "Created a routine"),
        ("delete-routine", "Deleted a routine"), ("source", "Edited a routine"), ("metrics", "Recorded a measurement"),
        ("artifacts", "Saved an artifact"), ("append", "Added to notes"), ("file", "Wrote notes"),
    ]
}

/// One line of the history. What a single run only filed, such as reports and notes, counts as one, because a
/// patrol can file ten of them in a minute.
public struct OpsGroup: Identifiable, Equatable, Sendable {
    /// Newest first, and never empty.
    public var entries: [OpsEntry]
    public init(entries: [OpsEntry]) { self.entries = entries }
    public var first: OpsEntry { entries[0] }
    /// Its oldest entry, which stays the same as newer ones arrive.
    public var id: Int64 { entries[entries.count - 1].id }

    public static func all(_ entries: [OpsEntry]) -> [OpsGroup] {
        entries.reduce(into: []) { groups, entry in
            if entry.isFiling, let last = groups.last?.first, last.isFiling, last.session == entry.session { groups[groups.count - 1].entries.append(entry) } else { groups.append(OpsGroup(entries: [entry])) }
        }
    }

    /// Such as "8 reports, 2 notes".
    public var counts: String {
        [("report", "report", "reports"), ("append", "note", "notes"), ("file", "file", "files"), ("metrics", "measurement", "measurements"), ("artifacts", "artifact", "artifacts")].compactMap { action, one, many in
            let count = entries.count { $0.action == action }
            return count == 0 ? nil : "\(count) \(count == 1 ? one : many)"
        }.joined(separator: ", ")
    }

    /// The one most of them share.
    public var reason: String? { reasons.max { a, b in entries.count { $0.reason == a } < entries.count { $0.reason == b } } }

    /// Each different reason once.
    public var reasons: [String] { entries.reduce(into: []) { if !$1.reason.isEmpty, !$0.contains($1.reason) { $0.append($1.reason) } } }
}

/// What Ops may close by itself, and what it closed lately.
public struct Closing: Decodable, Equatable, Sendable {
    public var level: String
    public var revision: Int64
    /// The closure you undid, if that's what turned closing off.
    public var stoppedBy: Int64?
    public var recent: [OpsEntry]?
}

public struct OpsFilter: Equatable, Sendable {
    public var agent = ""
    public var action = ""
    /// Such as "2026-12-22", in UTC, which is how Fleet files them.
    public var day = ""
    public var corrected = false
    public var thread: String?

    public init(thread: String? = nil) { self.thread = thread }
    public var isOn: Bool { self != OpsFilter() }
}

/// Something that watches your work has gone wrong. It waits for you, but nobody asked a question.
public struct Trouble: Identifiable, Equatable, Sendable {
    public enum Kind: String, Sendable { case coverage, outcome, failure, schedule }
    public var kind: Kind
    public var agent: String
    public var title: String
    public var detail: String
    public var routine: String?
    public var session: String?
    public var at: Date?
    var key = ""
    var revision: Int64 = 0
    /// Of something that's watched, in one word, and when it was last fine.
    public var state = ""
    public var lastHealthy: Date?
    public var isHealthy: Bool { state == "healthy" }
    /// What's watched, without its state.
    public var name: String { cleanLine(key) }

    public var id: String { [kind.rawValue, agent, routine ?? "", key, session ?? ""].joined(separator: ":") }
    /// What you can do about it here. A stopped schedule is resumed on the Routines page.
    public var verb: String? {
        switch kind {
        case .coverage: "Retire"
        case .outcome: "Acknowledge"
        case .failure, .schedule: nil
        }
    }

    struct Work: Decodable, Sendable {
        var kind, key, state, detail, agent: String
        var routine: String?
        var revision: Int64
        var session: String?
        var updated: Date?
        var lastHealthy: Date?
    }

    /// Everything that Fleet was told to watch, with what's wrong first.
    static func watched(_ work: [Work]) -> [Trouble] {
        work.compactMap { $0.kind == "coverage" && $0.state != "retired" ? Trouble($0) : nil }
            .sorted { ($0.isHealthy ? 1 : 0, $0.agent, $0.name) < ($1.isHealthy ? 1 : 0, $1.agent, $1.name) }
    }

    private init?(_ item: Work) {
        guard let kind = Kind(rawValue: item.kind) else { return nil }
        let state = item.state.replacingOccurrences(of: "_", with: " ")
        self.init(kind: kind, agent: item.agent, title: kind == .outcome ? "Run " + state : cleanLine(item.key) + " is " + state,
                  // What's watched belongs to the agent, whichever routine last looked at it.
                  detail: item.detail, routine: kind == .outcome && item.routine?.isEmpty == false ? item.routine : nil, session: item.session, at: item.updated, key: item.key, revision: item.revision, state: state, lastHealthy: item.lastHealthy)
    }

    init(kind: Kind, agent: String, title: String, detail: String, routine: String? = nil, session: String? = nil, at: Date? = nil, key: String = "", revision: Int64 = 0, state: String = "", lastHealthy: Date? = nil) {
        (self.kind, self.agent, self.title, self.detail, self.routine, self.session, self.at) = (kind, agent, title, detail, routine, session, at)
        (self.key, self.revision, self.state, self.lastHealthy) = (key, revision, state, lastHealthy)
    }

    /// Matches collectMonitorAlerts in the web dashboard, but leaves out a failure that a listed thread shows.
    static func all(_ work: [Work], _ agents: [Agent], _ threads: [ThreadSummary], _ runs: [String: [Session]]) -> [Trouble] {
        var out = work.compactMap { item -> Trouble? in
            guard let kind = Kind(rawValue: item.kind), kind == .outcome || (kind == .coverage && item.state != "healthy") else { return nil }
            return Trouble(item)
        }
        for agent in agents {
            var stopped = agent.circuitTripped ? [Trouble(kind: .schedule, agent: agent.name, title: "Schedules stopped", detail: "It failed too many times in a row.")] : []
            stopped += (agent.routines ?? []).filter(\.circuitTripped).map {
                Trouble(kind: .schedule, agent: agent.name, title: cleanLine($0.name) + " stopped", detail: "It failed too many times in a row.", routine: $0.name)
            }
            out += stopped
            if stopped.isEmpty, let last = runs[agent.name]?.last(where: \.isTerminal), last.statusFailed,
               !out.contains(where: { $0.kind == .outcome && $0.agent == agent.name }),
               !threads.contains(where: { $0.lastFailed && $0.agentId == agent.name }) {
                out.append(Trouble(kind: .failure, agent: agent.name, title: "Last run " + last.result, detail: last.error ?? "", session: last.id, at: last.end(now: last.start), key: last.routineId ?? ""))
            }
        }
        return out
    }
}

extension Store {
    public static let opsPage = 50
    /// The most that Fleet returns at once.
    public static let opsLimit = 500
    public static func correcting(_ id: Int64) -> String { "correct:\(id)" }

    /// Newest first, a page at a time. `before` is the last one already shown.
    public func opsHistory(_ filter: OpsFilter, before: Int64? = nil, limit: Int = Store.opsPage) async throws -> [OpsEntry] {
        var parts = ["limit=\(limit)"]
        for (name, value) in [("agent", filter.agent), ("action", filter.action), ("day", filter.day), ("thread", filter.thread ?? "")] where !value.isEmpty {
            parts.append(name + "=" + escape(value))
        }
        if filter.corrected { parts.append("corrected=true") }
        if let before { parts.append("before=\(before)") }
        let found: [OpsEntry]? = try await api.get("/api/ops?" + parts.joined(separator: "&"))
        return found ?? []
    }

    /// `redirect` asks the thread's agent something, but only if the thread hasn't changed since `revision`.
    public func correct(_ id: Int64, _ reason: String, remember: String, scope: String, redirect: String, revision: Int64) async -> Bool {
        await perform(Store.correcting(id), "/api/ops/\(id)/correct",
                      ["reason": .string(reason), "preference": .string(remember), "scope": .string(scope), "redirect": .string(redirect), "revision": .int(revision)],
                      unsure: "Fleet may have recorded part of this, so check the Ops page before trying again.")
    }

    /// Reopens a thread Ops closed, which also stops it closing any more.
    public func undoClosing(_ id: Int64) async -> Bool {
        await perform(Store.correcting(id), "/api/ops/\(id)/correct", ["reason": .string("Undone")])
    }

    public static let closingKey = "closing"

    /// Lets Ops close threads by itself, or not. `seen` is what was on screen, and Fleet refuses if that has changed.
    public func letOpsClose(_ on: Bool, seen: Closing) async -> Bool {
        await perform(Store.closingKey, "/api/ops/policy", ["level": .string(on ? "dismiss" : "off"), "revision": .int(seen.revision)], method: "PUT")
    }

    public func settle(_ alert: Trouble, _ reason: String) async -> Bool {
        await perform(alert.id, "/api/work/resolve",
                      ["agent": .string(alert.agent), "kind": .string(alert.kind.rawValue), "key": .string(alert.key), "revision": .int(alert.revision),
                       "state": .string(alert.kind == .coverage ? "retired" : "acknowledged"), "detail": .string(reason)])
    }

    /// For runs and threads that are too old or too closed to be listed.
    public func session(_ id: String) async throws -> Session {
        if let known = snapshot.runs.values.joined().first(where: { $0.id == id }) { return known }
        let found: SessionDetail = try await api.get("/api/sessions/" + escape(id))
        return found.session
    }

    public func thread(_ id: String) async throws -> ThreadSummary {
        if let known = snapshot.threads.first(where: { $0.id == id }) { return known }
        let found: ThreadDetail = try await api.get("/api/threads/" + escape(id))
        return found.thread
    }

    /// What was said in a run's thread up to when the run ended.
    public func posts(before run: Session) async throws -> [Post] {
        guard let id = run.threadId, !id.isEmpty else { return [] }
        let found: ThreadDetail = try await api.get("/api/threads/" + escape(id))
        return run.said(in: found.posts)
    }

    /// Loaded only while something lists them.
    public func loadPast() async {
        do {
            let all: [ThreadSummary]? = try await api.get("/api/threads?include_closed=true&limit=500")
            let closed = (all ?? []).filter(\.isClosed).sorted { $0.updatedAt > $1.updatedAt }
            if past != closed { past = closed }
            (pastIsPartial, pastProblem) = ((all ?? []).count >= 500, nil)
        } catch { pastProblem = (error as? FleetError)?.text ?? "Couldn’t load closed threads." }
    }
}
