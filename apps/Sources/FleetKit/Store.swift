import Foundation
import Observation

/// Something you decided that Fleet can't take back once it's sent.
public struct Decision: Equatable, Sendable {
    public enum Action: Equatable, Sendable {
        case answer(String)
        case acceptDismissal(review: Int64)
        case resolve(disposition: String, reason: String, revision: Int64)
    }

    public var item: Item
    public var action: Action
    /// Written by hand, so it goes back in the text field if it isn't sent.
    public var typed: Bool

    public init(item: Item, action: Action, typed: Bool = false) {
        self.item = item
        self.action = action
        self.typed = typed
    }

    public var text: String {
        switch action {
        case .answer(let text): text
        case .acceptDismissal: "Dismiss thread"
        case .resolve(let disposition, _, _): disposition == "verified" ? "Mark verified" : "Dismiss thread"
        }
    }

    var request: (path: String, body: [String: JSON]) {
        let id = switch item {
        case .question(let q): escape(q.id)
        case .thread(let t): escape(t.id)
        }
        switch action {
        case .answer(let text):
            return ("/api/questions/\(id)/answer", ["answer": .string(text)])
        case .acceptDismissal(let review):
            return ("/api/ops/\(review)/accept", [:])
        case .resolve(let disposition, let reason, let revision):
            return ("/api/threads/\(id)/resolve",
                    ["disposition": .string(disposition), "reason": .string(reason), "revision": .int(revision)])
        }
    }
}

func escape(_ id: String) -> String {
    id.addingPercentEncoding(withAllowedCharacters: .alphanumerics.union(CharacterSet(charactersIn: "-_"))) ?? id
}

public struct Pending: Equatable, Sendable {
    public var decision: Decision
    public var sendsAt: Date
    public var sending = false
    var generation: Int
}

public struct Notice: Equatable, Sendable {
    public var text: String
    public var bad: Bool

    public init(text: String, bad: Bool) {
        self.text = text
        self.bad = bad
    }
}

/// The one source of what every window and the menu bar show, and the only thing that sends.
@MainActor @Observable
public final class Store {
    public static let undoSeconds = 3.0
    static let sessionLimit = 500
    /// Older checks that found nothing to do aren't worth the room.
    static func stamp(_ date: Date) -> String { date.formatted(.iso8601) }

    public private(set) var snapshot = Snapshot()
    /// The latest one, which can be from an earlier day.
    public private(set) var summary: DailySummary?
    /// The last one you've read here, whether or not Fleet knows yet.
    @ObservationIgnored var readVersion: Date?
    public private(set) var loaded = false
    /// The daemon's.
    public private(set) var version: String?
    /// Counts loads. Pages that show more than the snapshot holds load again when it changes.
    public private(set) var loads = 0
    public private(set) var offline: String?
    public private(set) var notRunning = false
    /// Runs before this moment weren't loaded. Nil when everything was.
    public private(set) var loadedFrom: Date?

    /// The selected item, or nil when an agent with nothing open is selected.
    public private(set) var selected: String?
    public private(set) var lane: String?
    public private(set) var detail: ThreadDetail?
    public private(set) var detailProblem: String?
    /// The selected item as it was last listed, so it stays readable after it leaves the list.
    public private(set) var shown: Item?

    /// Keyed by item, so a second click or another window can't send twice.
    public private(set) var pending: [String: Pending] = [:]
    public var drafts: [String: String] = [:]
    public private(set) var replying: Set<String> = []
    public private(set) var notices: [String: Notice] = [:]
    /// Separate from decisions, so a failed reply stays visible after its question closes.
    public private(set) var replyNotices: [String: Notice] = [:]
    /// Things being done at once, without an undo, by a key that names their target.
    public internal(set) var working: Set<String> = []
    public internal(set) var problems: [String: Notice] = [:]
    /// Messages from the last day that Fleet couldn't send you, newest first.
    public internal(set) var undelivered: [Update] = []
    public var edits: [FleetFile: Edit] = [:]
    /// Agents and routines you've opened, with your unsaved changes.
    public var definitions: [FleetFile: Draft] = [:]
    /// Closed threads, once something has asked for them.
    public internal(set) var past: [ThreadSummary]?
    /// True when there are older threads than Fleet would list.
    public internal(set) var pastIsPartial = false
    public internal(set) var pastProblem: String?
    @ObservationIgnored private var arriving: String?
    /// Counts sends that failed or couldn't be confirmed, so quitting can tell whether one did.
    @ObservationIgnored public internal(set) var failures = 0

    /// Called when the open questions change, with those that weren't there before. Questions already
    /// open at launch aren't new.
    @ObservationIgnored public var onQuestions: (_ open: [Question], _ new: [Question]) -> Void = { _, _ in }

    /// Called after each load, with everything that's wrong now and what has only just gone wrong.
    @ObservationIgnored public var onIncidents: (_ open: [Incident], _ new: [Incident]) -> Void = { _, _ in }
    @ObservationIgnored private var incidents = Incidents()
    public var incidentsNow: [Incident] { incidents.open }
    /// Whether Fleet itself already shows alerts on this Mac.
    @ObservationIgnored public private(set) var alertsItself = false

    @ObservationIgnored let api: any FleetAPI
    @ObservationIgnored private let now: () -> Date
    @ObservationIgnored private let undoDelay: Duration
    @ObservationIgnored private var generation = 0
    @ObservationIgnored private var loading = false
    @ObservationIgnored private var stale = false
    @ObservationIgnored private var connection: Task<Void, Never>?
    @ObservationIgnored private var detailTask: Task<Void, Never>?
    /// Sent items that a load already under way could still list.
    @ObservationIgnored private var closed: Set<String> = []
    @ObservationIgnored private var threadOf: [String: String] = [:]
    /// The thread is only loaded while something shows it.
    /// True while a document about the selected agent is open. Selection then stays with that agent.
    @ObservationIgnored public var holdsAgent = false
    @ObservationIgnored public var showsDetail = false { didSet { if showsDetail != oldValue { loadDetail() } } }

    public init(api: any FleetAPI, undoDelay: Duration = .seconds(Store.undoSeconds), now: @escaping () -> Date = Date.init) {
        self.api = api
        self.undoDelay = undoDelay
        self.now = now
    }

    // MARK: Loading

    /// Stays connected until cancelled. Events only say that something changed. The daemon drops them
    /// for a slow reader, so a slow poll catches whatever they missed.
    public func start() {
        guard connection == nil else { return }
        connection = Task { [weak self, api] in
            let poll = Task { [weak self] in
                while !Task.isCancelled {
                    try? await Task.sleep(for: .seconds(60), tolerance: .seconds(15))
                    await self?.refresh()
                }
            }
            defer { poll.cancel() }
            var wait = 1.0
            while !Task.isCancelled {
                do {
                    for try await _ in api.changes() {
                        wait = 1
                        await self?.refresh()
                        try await Task.sleep(for: .milliseconds(200))
                    }
                } catch {
                    guard !Task.isCancelled else { return }
                    self?.disconnected(error, "Lost the connection to Fleet.")
                }
                try? await Task.sleep(for: .seconds(wait), tolerance: .seconds(wait / 4))
                wait = min(wait * 2, 15)
            }
        }
    }

    public func stop() {
        connection?.cancel()
        connection = nil
    }

    private func disconnected(_ error: any Error, _ otherwise: String) {
        let known = error as? FleetError
        // The live connection reports a stopped daemon less clearly than a request does.
        notRunning = known == .notRunning || (error as? URLError)?.code == .cannotConnectToHost
        offline = notRunning ? FleetError.notRunning.text : known?.text ?? otherwise
        cancelAll(because: "Fleet disconnected, so nothing was sent.")
    }

    public func refresh() async {
        if loading { stale = true; return }
        loading = true
        defer { loading = false }
        repeat {
            stale = false
            closed = []
            do {
                async let questions: [Question]? = api.get("/api/questions?pending=true&limit=500")
                async let threads: [ThreadSummary]? = api.get("/api/threads?limit=200")
                async let agents: [Agent]? = api.get("/api/agents")
                async let sessions: [Session]? = api.get("/api/sessions?limit=\(Store.sessionLimit)&skips_since=\(Store.stamp(Date.now - 24 * 3600))")
                async let health: Health = api.get("/api/health")
                async let work: [Trouble.Work]? = api.get("/api/work")
                async let latest: DailySummary? = api.get("/api/summary")
                let runs = try await sessions ?? []
                let known = try await health
                if version != known.version { version = known.version }
                alertsItself = known.macosNotifications == true
                // An older Fleet doesn't have one.
                let written = try? await latest
                if summary != written { summary = written }
                if known.failedNotifications == 0 { if !undelivered.isEmpty { undelivered = [] } } else if let found = try? await missed(), undelivered != found { undelivered = found }
                receive(Snapshot(try await questions ?? [], try await threads ?? [], try await agents ?? [], runs, known.faults, try await work ?? []),
                        loadedFrom: runs.count < Store.sessionLimit ? nil : runs.map(\.createdAt).min())
                if let summary, summary.updatedAt == readVersion, summary.isUnread { Task { await confirmRead() } }
            } catch {
                disconnected(error, "Fleet sent something this app can't read.")
            }
        } while stale
    }

    private func receive(_ fresh: Snapshot, loadedFrom: Date?) {
        var fresh = fresh
        if !closed.isEmpty {
            fresh.questions.removeAll { closed.contains("question:" + $0.id) }
            fresh.threads.removeAll { closed.contains("thread:" + $0.id) }
            fresh.items.removeAll { closed.contains($0.id) }
        }
        let before = Set(snapshot.questions.map(\.id)), after = Set(fresh.questions.map(\.id))
        let first = !loaded
        if offline != nil { offline = nil }
        if self.loadedFrom != loadedFrom { self.loadedFrom = loadedFrom }
        if snapshot != fresh { snapshot = fresh }
        loaded = true
        loads += 1

        for (id, waiting) in pending where !waiting.sending {
            let listed = fresh.items.first { $0.id == id }
            if listed == nil || !Store.stillValid(waiting.decision, listed!) {
                cancel(id, because: "This changed before your answer was sent, so nothing was sent.")
            }
        }
        if let arriving, let item = fresh.items.first(where: { $0.id == arriving }) {
            self.arriving = nil
            select(item)
        } else if let item = fresh.items.first(where: { $0.id == selected }) {
            if shown != item { shown = item }
        } else if first || (selected == nil && lane == nil) {
            select(fresh.items.first)
        }
        if first || before != after {
            onQuestions(fresh.questions, first ? [] : fresh.questions.filter { !before.contains($0.id) })
        }
        let started = incidents.update(fresh)
        onIncidents(incidents.open, started)
        loadDetail()
    }

    private static func stillValid(_ decision: Decision, _ item: Item) -> Bool {
        switch (decision.action, item) {
        case (.acceptDismissal(let review), .thread(let t)): t.canAcceptDismissal && t.review?.id == review
        case (.resolve(_, _, let revision), .thread(let t)): t.revision == revision
        default: true
        }
    }

    // MARK: Selection

    /// True when the selected item was closed somewhere else. It stays on screen, because moving to
    /// a neighbor could send your next click to the wrong question.
    public var selectionGone: Bool {
        guard let selected else { return false }
        return !snapshot.items.contains { $0.id == selected }
    }

    public func select(_ item: Item?) {
        guard item?.id != selected || item == nil else { return }
        selected = item?.id
        shown = item
        lane = item?.agent ?? lane
        detail = nil
        detailProblem = nil
        loadDetail()
    }

    /// Selects an agent and its most pressing item.
    public func select(lane agent: String) {
        if let item = snapshot.items.first(where: { $0.agent == agent }) {
            select(item)
        } else {
            select(nil)
        }
        lane = agent
    }

    /// After its agent was deleted.
    func forgetLane() {
        select(nil)
        lane = nil
        select(snapshot.items.first)
        if lane == nil { lane = snapshot.lanes.first }
    }

    public func moveLane(_ by: Int) {
        guard !snapshot.lanes.isEmpty else { return }
        let at = lane.flatMap { snapshot.lanes.firstIndex(of: $0) }.map { $0 + by } ?? 0
        select(lane: snapshot.lanes[min(max(at, 0), snapshot.lanes.count - 1)])
    }

    /// Moves through the items as they're listed.
    public func moveItem(_ by: Int, in items: [Item]) {
        guard !items.isEmpty else { return }
        let at = items.firstIndex { $0.id == selected }.map { $0 + by } ?? 0
        select(items[(at + items.count) % items.count])
    }

    private func loadDetail() {
        detailTask?.cancel()
        guard showsDetail, let shown, let selected else { return }
        detailTask = Task {
            do {
                guard let thread = try await thread(for: shown) else { return }
                let fresh: ThreadDetail = try await api.get("/api/threads/" + escape(thread))
                guard !Task.isCancelled, self.selected == selected else { return }
                if detail != fresh { detail = fresh }
                detailProblem = nil
            } catch {
                guard !Task.isCancelled, self.selected == selected else { return }
                detailProblem = (error as? FleetError)?.text ?? "Couldn't load the conversation."
            }
        }
    }

    /// Nil for a question asked outside any thread.
    private func thread(for item: Item) async throws -> String? {
        switch item {
        case .thread(let t): return t.id
        case .question(let q):
            guard let session = q.sessionId else { return nil }
            if let known = threadOf[session] ?? snapshot.runs[q.agentId ?? ""]?.first(where: { $0.id == session })?.threadId {
                return known
            }
            let found: SessionDetail = try await api.get("/api/sessions/" + escape(session))
            threadOf[session] = found.session.threadId
            return found.session.threadId
        }
    }

    // MARK: Sending

    /// Sends after a delay, so there's time to undo. Choosing again replaces the choice and starts the
    /// delay over.
    public func decide(_ decision: Decision) {
        let id = decision.item.id
        guard offline == nil, pending[id]?.sending != true, pending[id]?.decision != decision,
              snapshot.items.contains(where: { $0.id == id }) else { return }
        generation += 1
        let mine = generation
        notices[id] = nil
        pending[id] = Pending(decision: decision, sendsAt: now().addingTimeInterval(undoDelay / .seconds(1)), generation: mine)
        Task {
            try? await Task.sleep(for: undoDelay)
            guard let waiting = pending[id], waiting.generation == mine, !waiting.sending else { return }
            // The Mac slept through the delay, so you never had the chance to undo.
            guard now().timeIntervalSince(waiting.sendsAt) < 2 else {
                cancel(id, because: "Your Mac went to sleep, so nothing was sent.")
                return
            }
            await send(id)
        }
    }

    public func undo(_ id: String) { cancel(id, because: nil) }

    /// Undoes the latest choice that hasn't been sent.
    public func undoLatest() {
        if let latest = pending.filter({ !$0.value.sending }).max(by: { $0.value.generation < $1.value.generation }) {
            undo(latest.key)
        }
    }

    /// True while Fleet hasn't confirmed something that was sent.
    public var isSending: Bool { !replying.isEmpty || !working.isEmpty || pending.values.contains { $0.sending } }
    public var unsent: [Pending] { pending.values.filter { !$0.sending } }

    public func cancelAll(because reason: String) {
        for (id, waiting) in pending where !waiting.sending { cancel(id, because: reason) }
    }

    private func cancel(_ id: String, because reason: String?) {
        guard let waiting = pending[id], !waiting.sending else { return }
        pending[id] = nil
        restore(waiting.decision)
        notices[id] = reason.map { Notice(text: $0, bad: true) }
    }

    private func restore(_ decision: Decision) {
        guard decision.typed else { return }
        switch decision.action {
        case .answer(let text), .resolve(_, let text, _):
            if drafts[decision.item.id, default: ""].isEmpty { drafts[decision.item.id] = text }
        case .acceptDismissal: break
        }
    }

    /// Sends without the delay. They all count as sending by the time this returns.
    public func sendNow(_ decisions: [Decision]) {
        for decision in decisions {
            let id = decision.item.id
            guard pending[id] == nil else { continue }
            guard offline == nil, let listed = snapshot.items.first(where: { $0.id == id }), Store.stillValid(decision, listed) else {
                fail(id, decision, "This changed before it was sent, so nothing was sent.")
                continue
            }
            if decision.typed { drafts[id] = nil }
            generation += 1
            pending[id] = Pending(decision: decision, sendsAt: now(), sending: true, generation: generation)
            Task { await deliver(id, decision) }
        }
    }

    private func send(_ id: String) async {
        guard let decision = pending[id]?.decision, pending[id]?.sending == false else { return }
        pending[id]?.sending = true
        await deliver(id, decision)
    }

    private func fail(_ id: String, _ decision: Decision, _ text: String) {
        failures += 1
        pending[id] = nil
        restore(decision)
        notices[id] = Notice(text: text, bad: true)
    }

    private func deliver(_ id: String, _ decision: Decision) async {
        let (path, body) = decision.request
        do {
            try await api.post(path, body)
            finish(id)
        } catch let error as FleetError where error.nothingSent {
            fail(id, decision, error.text)
        } catch {
            await reconcile(id, decision, error)
        }
        await refresh()
    }

    /// Never sends again by itself. It asks Fleet what was recorded.
    private func reconcile(_ id: String, _ decision: Decision, _ error: any Error) async {
        // Set when Fleet did reply, even if what it says doesn't settle whether it saved anything.
        let refusal: String? = if case .refused(_, let message)? = error as? FleetError { cleanLine(message) } else { nil }
        struct Recorded: Decodable, Sendable { var id, status: String; var answer: String? }
        guard case .question(let q) = decision.item, case .answer(let text) = decision.action,
              let all: [Recorded] = try? await api.get("/api/questions?limit=500"),
              let found = all.first(where: { $0.id == q.id }) else {
            fail(id, decision, refusal ?? Store.unconfirmed)
            return
        }
        if found.status == "pending" {
            fail(id, decision, refusal ?? "Fleet didn't receive this. You can send it again.")
        } else if found.answer == text.trimmingCharacters(in: .whitespacesAndNewlines) {
            finish(id)
        } else {
            fail(id, decision, "This was already answered with something else.")
        }
    }

    private func finish(_ id: String) {
        pending[id] = nil
        notices[id] = nil
        closed.insert(id)
        let place = snapshot.items.firstIndex { $0.id == id }
        snapshot.items.removeAll { $0.id == id }
        snapshot.questions.removeAll { "question:" + $0.id == id }
        snapshot.threads.removeAll { "thread:" + $0.id == id }
        onQuestions(snapshot.questions, [])
        guard selected == id else { return }
        if holdsAgent { select(snapshot.items.first { $0.agent == lane }); return }
        let items = snapshot.items
        select(items.isEmpty ? nil : items[min(place ?? 0, items.count - 1)])
    }

    /// Replies go at once, because an agent can be told something else afterwards.
    public func reply(to thread: String, item id: String, _ text: String) async {
        guard !replying.contains(id) else { return }
        replying.insert(id)
        replyNotices[id] = nil
        do {
            try await api.post("/api/threads/\(escape(thread))/replies", ["body": .string(text)])
            if replyDrafts[id] == text { replyDrafts[id] = nil }
        } catch {
            failures += 1
            replyNotices[id] = Notice(text: Store.explain(error), bad: true)
        }
        replying.remove(id)
        await refresh()
    }

    /// Fleet saves a reply before it starts the agent, so an error can follow a saved reply. The text
    /// stays, because a matching reply in the conversation could be someone else's.
    private static func explain(_ error: any Error) -> String {
        guard let failure = error as? FleetError else { return unconfirmed }
        if failure.nothingSent { return failure.text }
        guard case .refused = failure else { return unconfirmed }
        return failure.text + "\nFleet may have saved this reply, so check the conversation before sending again."
    }

    /// Does something at once and says whether Fleet confirmed it. It's never tried again by itself.
    func perform(_ key: String, _ path: String, _ body: [String: JSON] = [:], method: String = "POST", unsure: String? = nil,
                 done: (Data) -> Void = { _ in }) async -> Bool {
        guard offline == nil, working.insert(key).inserted else { return false }
        // Held until the lists show the change, so a second press can't do it again.
        defer { working.remove(key) }
        problems[key] = nil
        var worked = false
        do {
            let reply = try await api.send(method, path, body)
            worked = true
            done(reply)
        } catch {
            failures += 1
            let known = error as? FleetError
            var text = Store.unconfirmed
            if case .unclear? = known {} else if let known {
                text = known.text
                if case .refused = known, let unsure { text += "\n" + unsure }
            }
            problems[key] = Notice(text: text, bad: true)
        }
        await refresh()
        return worked
    }

    public func report(_ text: String, _ key: String) { problems[key] = Notice(text: text, bad: true) }
    public func clearProblem(_ key: String) { problems[key] = nil }

    public static let newThread = "new thread"

    /// Starts an agent on something new, drops its draft, then selects the thread once it's listed.
    /// `ongoing` adds to the one conversation of an agent that has no repository instead.
    public func startThread(_ agent: String, _ text: String, title: String = "", ongoing: Bool = false) async -> Bool {
        struct Started: Decodable {
            struct Thread: Decodable { var id: String }
            struct Session: Decodable { var threadId: String? }
            var thread: Thread?; var session: Session?
        }
        func finish(_ reply: Data) {
            if drafts[Store.newThread]?.trimmingCharacters(in: .whitespacesAndNewlines) == text { drafts[Store.newThread] = nil }
            let started: Started? = try? Client.decode(reply)
            if let id = started?.thread?.id ?? started?.session?.threadId { arriving = "thread:" + id }
        }
        if ongoing {
            return await perform(Store.newThread, "/api/agents/\(escape(agent))/messages", ["text": .string(text)],
                                 unsure: "Fleet may have saved the message, so check the conversation before sending it again.", done: finish)
        }
        var body = ["body": JSON.string(text)]
        body["agent_id"] = .string(agent)
        if !title.isEmpty { body["title"] = .string(title) }
        // Fleet saves the thread before it starts the agent, so an error can follow a saved thread.
        return await perform(Store.newThread, "/api/threads", body,
                             unsure: "Fleet may have saved the thread, so check the list before starting it again.", done: finish)
    }

    public func stop(_ run: Session) async { _ = await perform("run:" + run.id, "/api/sessions/\(escape(run.id))/cancel") }

    public func retry(_ run: Session) async {
        _ = await perform("run:" + run.id, "/api/sessions/\(escape(run.id))/resume",
                          ["prompt": .string("Please retry and recover from the previous error.")])
    }

    public func run(_ routine: String, of agent: String) async { await act("run", routine, agent) }

    /// Holds back scheduled runs, for one routine or everything the agent does on a schedule. Resuming
    /// also clears a schedule that Fleet stopped after repeated failures.
    public func hold(_ held: Bool, _ routine: String? = nil, of agent: String) async { await act(held ? "pause" : "unpause", routine, agent) }

    private func act(_ verb: String, _ routine: String?, _ agent: String) async {
        let path = "/api/agents/" + escape(agent) + (routine.map { "/routines/" + escape($0) } ?? "")
        _ = await perform(Store.key(routine, of: agent), path + "/" + verb)
    }

    public static func key(_ routine: String?, of agent: String) -> String { "agent:\(agent):\(routine ?? "")" }

    private static let unconfirmed = "No reply from Fleet. It may have received this, so check before sending again."

    /// Separate from answers, since a question's thread has both fields on screen.
    public var replyDrafts: [String: String] = [:]
}
