import Foundation

/// One row in the queue: a pending question or a thread, never both.
public enum Item: Identifiable, Equatable, Sendable {
    case question(Question)
    case thread(ThreadSummary)

    public var id: String {
        switch self {
        case .question(let q): "question:" + q.id
        case .thread(let t): "thread:" + t.id
        }
    }

    /// Nil for a question that no agent asked.
    public var agent: String? {
        switch self {
        case .question(let q): q.agentId
        case .thread(let t): t.agentId
        }
    }

    public var title: String {
        switch self {
        case .question(let q): cleanLine(q.body)
        case .thread(let t): cleanLine(t.title)
        }
    }

    public var at: Date {
        switch self {
        case .question(let q): q.createdAt
        case .thread(let t): t.updatedAt
        }
    }

    public var needsYou: Bool {
        switch self {
        case .question: true
        case .thread(let t): t.needsAttention
        }
    }
}

/// Everything the main screen shows, as Fleet sends it.
struct Overview: Decodable, Sendable {
    var health: Health
    var questions: [Question]?
    var threads: [ThreadSummary]?
    var agents: [Agent]?
    var sessions: [Session]?
    /// Whether there are older runs than those listed.
    var sessionsPartial: Bool
    var work: [Trouble.Work]?
    var summary: DailySummary?
    var closing: Closing?
    var updates: [Update]?
}

/// Everything the main screen shows, loaded together.
public struct Snapshot: Equatable, Sendable {
    public var questions: [Question]
    public var threads: [ThreadSummary]
    public var agents: [Agent]
    /// Oldest first, by agent.
    public var runs: [String: [Session]]
    /// Checks that found nothing to do, kept apart so that they never pass for work. Oldest first, by agent.
    public var skips: [String: [Session]]
    public var faults: [Fault]
    public var alerts: [Trouble]
    /// What agents watch, healthy or not.
    public var watched: [Trouble]
    /// The longest-waiting question first, then threads that need you, then the rest by latest change.
    public var items: [Item]
    /// The daemon's order, so tracks stay in place as work changes.
    public var lanes: [String]

    public init(questions: [Question] = [], threads: [ThreadSummary] = [], agents: [Agent] = [],
                sessions: [Session] = [], faults: [Fault] = []) { self.init(questions, threads, agents, sessions, faults, []) }

    init(_ questions: [Question], _ threads: [ThreadSummary], _ agents: [Agent], _ sessions: [Session], _ faults: [Fault], _ work: [Trouble.Work]) {
        self.questions = questions.sorted { $0.createdAt < $1.createdAt }
        self.threads = threads
        self.agents = agents
        self.faults = faults
        func byAgent(_ some: [Session]) -> [String: [Session]] { Dictionary(grouping: some, by: \.agentId).mapValues { $0.sorted { $0.start < $1.start } } }
        runs = byAgent(sessions.filter { !$0.isQuiet })
        skips = byAgent(sessions.filter(\.isQuiet))
        alerts = Trouble.all(work, agents, threads, runs)
        watched = Trouble.watched(work)
        items = self.questions.map(Item.question) + threads.sorted {
            $0.needsAttention == $1.needsAttention ? $0.updatedAt > $1.updatedAt : $0.needsAttention
        }.map(Item.thread)
        var lanes = agents.map(\.name)
        for agent in items.compactMap(\.agent) where !lanes.contains(agent) { lanes.append(agent) }
        // Ops looks after the others, so it comes after them.
        let ops = Set(agents.filter(\.isOps).map(\.name))
        self.lanes = lanes.filter { !ops.contains($0) } + lanes.filter(ops.contains)
    }

    public var working: Int { runs.values.joined().count { $0.isExecuting } }
    public var failed: Int { threads.count { $0.lastFailed } }

    /// Items whose title, agent, key, ID or latest message contains every typed word.
    public func matches(_ query: String, past: [ThreadSummary] = []) -> [Item] {
        let words = query.lowercased().split(whereSeparator: \.isWhitespace)
        // Closed threads only once you type, because there can be hundreds.
        let all = words.isEmpty ? items : items + past.lazy.filter { old in !threads.contains { $0.id == old.id } }.map(Item.thread)
        return all.filter { item in
            var text = item.title + " " + (item.agent ?? "")
            if case .thread(let t) = item { text += " " + [t.key, t.id, t.latestPostBody].compactMap { $0 }.joined(separator: " ") }
            text = text.lowercased()
            return words.allSatisfy { text.contains($0) }
        }
    }

    public func session(_ id: String, of agent: String) -> Session? {
        runs[agent]?.first { $0.id == id } ?? skips[agent]?.first { $0.id == id }
    }

    /// Whether that agent is the one that looks after the others.
    public func isOps(_ agent: String?) -> Bool { agents.contains { $0.isOps && $0.name == agent } }

    /// Prefers the thread's title, which says what the run was for.
    public func title(of run: Session) -> String {
        if let thread = threads.first(where: { $0.id == run.threadId }) { return cleanLine(thread.title) }
        // A routine goes by the name it was given.
        if let routine = run.routineId, !routine.isEmpty { return cleanLine(routine) }
        return run.source.prefix(1).uppercased() + run.source.dropFirst()
    }
}
