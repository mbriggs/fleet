import Foundation

/// How far an agent may go in one run.
public struct Limits: Decodable, Equatable, Sendable {
    public var timeoutSecs: Int
    public var maxBudgetUsd: Double?
    public var maxTurns: Int?

    public init(timeoutSecs: Int, maxBudgetUsd: Double?, maxTurns: Int?) { (self.timeoutSecs, self.maxBudgetUsd, self.maxTurns) = (timeoutSecs, maxBudgetUsd, maxTurns) }

    /// Such as "30 min, 40 turns, $5.00".
    public var text: String {
        [timeoutSecs >= 60 ? counted(timeoutSecs / 60, "min", "min") : "\(timeoutSecs) s", maxTurns.map { counted($0, "turn", "turns") },
         maxBudgetUsd.map { String(format: "$%.2f", $0) }].compactMap { $0 }.joined(separator: ", ")
    }
}

/// An agent's settings and its latest runs.
public struct AgentDetail: Decodable, Equatable, Sendable {
    public struct Suggestion: Decodable, Equatable, Sendable {
        public var sampleSessions: Int
        public var suggested: Limits
    }

    public struct Later: Decodable, Identifiable, Equatable, Sendable {
        public var id: String
        public var routineId: String?
        public var promptOverride: String?
        public var runAt: Date
    }

    public struct Run: Decodable, Identifiable, Equatable, Sendable {
        public var session: Session
        public var cost: Double?
        public var tokens: Int64
        public var id: String { session.id }

        private enum Keys: String, CodingKey { case costUsd, inputTokens, outputTokens }

        public init(from decoder: any Decoder) throws {
            session = try Session(from: decoder)
            let all = try decoder.container(keyedBy: Keys.self)
            cost = try all.decodeIfPresent(Double.self, forKey: .costUsd)
            tokens = (try all.decodeIfPresent(Int64.self, forKey: .inputTokens) ?? 0) + (try all.decodeIfPresent(Int64.self, forKey: .outputTokens) ?? 0)
        }
    }

    public var guardrails: Limits
    public var calibration: Suggestion?
    public var oneShots: [Later]?
    /// Newest first.
    public var sessions: [Run]?
}

/// A starting point that Fleet fills in, which you then edit.
public struct Template: Identifiable, Equatable, Sendable {
    public var id, name, help: String
    /// What the daemon would use if you gave none. Shown first, so nothing runs on a schedule you haven't seen.
    public var schedule = ""

    public static let routines = [
        Template(id: "default", name: "Blank", help: "Starts empty.", schedule: ""),
        Template(id: "issue-triage", name: "Issue triage", help: "Sorts new issues.", schedule: "0 */4 * * *"),
        Template(id: "perf-monitor", name: "Performance watch", help: "Looks for slowdowns.", schedule: "0 7 * * *"),
        Template(id: "infra-monitor", name: "Infrastructure watch", help: "Looks for faults in what’s running.", schedule: "0 */6 * * *"),
        Template(id: "retro", name: "Weekly retro", help: "Looks back over the week’s work.", schedule: "0 10 * * SUN"),
        Template(id: "patrol", name: "Fleet patrol", help: "Checks on every other agent. For Ops.", schedule: "0 */4 * * *"),
        Template(id: "daily-summary", name: "Daily summary", help: "Tells you about the last day. For Ops.", schedule: "0 7 * * *"),
        Template(id: "thread-review", name: "Thread review", help: "Decides what needs you. For Ops.", schedule: "*/15 * * * *"),
    ]

    public static let agents = [
        Template(id: "workspace", name: "Project", help: "Works in one repository."),
        Template(id: "home", name: "Home", help: "Notes, research and tasks across projects."),
        Template(id: "ops", name: "Ops", help: "Runs the other agents, and talks to you on Telegram."),
    ]
}

extension Store {
    public static let newRoutine = "new routine"
    public static let newAgent = "new agent"

    public func details(of agent: String) async throws -> AgentDetail { try await api.get("/api/agents/" + escape(agent) + "?skips_since=" + Store.stamp(.now)) }

    public func createRoutine(_ name: String, from template: Template, schedule: String, description: String, for agent: String) async -> Bool {
        // An empty schedule says that it only runs when asked. Leaving it out would take the template's.
        var body = ["name": JSON.string(name), "template": .string(template.id), "schedule": .string(schedule)]
        if !description.isEmpty { body["description"] = .string(description) }
        return await perform(Store.newRoutine, "/api/agents/\(escape(agent))/routines", body)
    }

    public func deleteRoutine(_ name: String, of agent: String) async -> Bool {
        await perform(Store.key(name, of: agent), "/api/agents/\(escape(agent))/routines/\(escape(name))", method: "DELETE")
    }

    public func createAgent(_ name: String, from template: Template, repo: String, harness: String, delivery: String) async -> Bool {
        var body = ["name": JSON.string(name), "template": .string(template.id)]
        if template.id != "ops", !repo.isEmpty { body["repo"] = .string(repo) }
        if !harness.isEmpty { body["harness"] = .string(harness) }
        if template.id == "workspace" { body["delivery"] = .string(delivery) }
        return await perform(Store.newAgent, "/api/agents", body)
    }

    /// Refuses while the agent is busy, going by what Fleet says now and not by what's on screen.
    public func deleteAgent(_ name: String) async -> Bool {
        let key = Store.key(nil, of: name)
        guard let now: [Agent] = try? await api.get("/api/agents"), let found = now.first(where: { $0.name == name }) else {
            problems[key] = Notice(text: "Couldn’t check whether \(name) is working, so nothing was deleted.", bad: true)
            return false
        }
        guard (found.running ?? 0) == 0, (found.waiting ?? 0) == 0 else {
            problems[key] = Notice(text: "Stop what \(name) is running and answer its questions first.", bad: true)
            return false
        }
        guard await perform(key, "/api/agents/" + escape(name), method: "DELETE") else { return false }
        if lane == name { forgetLane() }
        return true
    }

    /// Runs the agent's own instructions once.
    public func startSession(_ agent: String) async { _ = await perform(Store.key(nil, of: agent), "/api/agents/\(escape(agent))/run") }
}

/// Something an agent, or Fleet itself, told you.
public struct Update: Decodable, Identifiable, Equatable, Sendable {
    public var id: String
    public var sessionId, agentId: String?
    public var body: String
    public var createdAt: Date
    var source: String
    var deliveryStatus: String
    var deliveryError: String?

    /// Why it never reached you anywhere else.
    public var undelivered: String? { deliveryStatus == "failed" ? cleanLine(deliveryError ?? "") : nil }
}

extension Store {
    /// Newest first. Every agent's without one.
    public func updates(of agent: String? = nil, since: Date? = nil, limit: Int = 30) async throws -> [Update] {
        let parts = ["limit=\(limit)"] + [agent.map { "agent=" + escape($0) }, since.map { "since=" + Store.stamp($0) }].compactMap { $0 }
        let all: [Update] = try await api.get("/api/notifications?" + parts.joined(separator: "&")) ?? []
        // The daily summary has its own page.
        return all.filter { $0.source != "summary" }
    }

    func missed() async throws -> [Update] {
        let all: [Update] = try await api.get("/api/notifications?limit=500&since=" + Store.stamp(.now - 24 * 3600)) ?? []
        return all.filter { $0.undelivered != nil }
    }

    public static let runLater = "run later"

    /// Runs a routine, or the agent's own instructions, a single time.
    public func schedule(_ agent: String, routine: String?, at: Date, saying text: String) async -> Bool {
        var body = ["agent_id": JSON.string(agent), "run_at": .string(at.formatted(.iso8601))]
        if let routine { body["routine_id"] = .string(routine) }
        if !text.isEmpty { body["prompt_override"] = .string(text) }
        return await perform(Store.runLater, "/api/schedules", body, unsure: "Fleet may have scheduled it, so check the list before trying again.")
    }

    public func cancel(_ later: AgentDetail.Later) async { _ = await perform("later:" + later.id, "/api/schedules/" + escape(later.id), method: "DELETE") }
}

/// What Ops wrote about the last day.
public struct DailySummary: Decodable, Equatable, Sendable {
    public var day: String
    public var agentId, sessionId, body: String
    public var createdAt: Date
    /// When Ops last changed it.
    public var updatedAt: Date
    /// When you last read it, wherever that was.
    public var seenAt: Date?
    /// Ops keeps it current through the day, so there can be more to read after you have.
    public var isUnread: Bool { seenAt.map { $0 < updatedAt } ?? true }
    /// When Fleet sent it, because you hadn't.
    public var deliveredAt: Date?
}

extension Store {
    /// Tells Fleet you've read it, so it needn't send it. Offline, that waits for the next load.
    public func read(_ summary: DailySummary) async {
        readVersion = summary.updatedAt
        await confirmRead()
    }

    func confirmRead() async {
        guard offline == nil, let summary, summary.updatedAt == readVersion, summary.isUnread else { return }
        _ = await perform("summary", "/api/summary/\(escape(summary.day))/seen")
    }
}
