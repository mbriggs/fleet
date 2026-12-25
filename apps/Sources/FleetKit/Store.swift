import Foundation
import Observation

/// Something you decided that Fleet can't take back once it's sent.
public struct Decision: Equatable, Sendable {
    public enum Action: Equatable, Sendable {
        case answer(String)
        case accept(review: Int64, disposition: String)
        case resolve(disposition: String, reason: String, revision: Int64)
    }

    public var item: Item
    public var action: Action
    /// Written by hand, so it goes back in the text field if it isn't sent.
    public var typed: Bool

    /// What you typed, if you did.
    var written: String? {
        guard typed else { return nil }
        return switch action {
        case .answer(let text), .resolve(_, let text, _): text
        case .accept: nil
        }
    }

    public init(item: Item, action: Action, typed: Bool = false) {
        self.item = item
        self.action = action
        self.typed = typed
    }

    public var text: String {
        switch action {
        case .answer(let text): text
        case .accept(_, let disposition), .resolve(let disposition, _, _): disposition == "verified" ? "Mark verified" : "Dismiss thread"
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
        case .accept(let review, _):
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

/// The one source of what every window and the menu bar show, and the only thing that sends. Where a window is
/// belongs to that window.
@MainActor @Observable
public final class Store {
    public static let undoSeconds = 3.0
    #if os(macOS)
    static let device = "Your Mac"
    #else
    static let device = "Your phone"
    #endif
    static func stamp(_ date: Date) -> String { date.formatted(.iso8601) }

    public private(set) var snapshot = Snapshot()
    /// The latest one, which can be from an earlier day.
    public private(set) var summary: DailySummary?
    /// None from a Fleet that can't let Ops close threads.
    public private(set) var closing: Closing?
    /// The last one you've read here, whether or not Fleet knows yet.
    @ObservationIgnored var readVersion: Date?
    /// The last closure by Ops that was listed with it.
    @ObservationIgnored var readClosed: Int64 = 0
    public private(set) var loaded = false
    /// The daemon's.
    public private(set) var version: String?
    /// Counts loads. Pages that show more than the snapshot holds load again when it changes.
    public private(set) var loads = 0
    /// Counts every answer from Fleet, for what it never announces and doesn't list, such as measurements.
    public private(set) var checks = 0
    public private(set) var offline: String?
    public private(set) var notRunning = false
    /// Signing in again is the only thing that helps.
    public private(set) var signedOut = false
    /// Runs before this moment weren't loaded. Nil when everything was.
    public private(set) var loadedFrom: Date?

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
    public var edits: [FleetFile: Edit] = [:]
    /// Agents and routines you've opened, with your unsaved changes.
    public var definitions: [FleetFile: Draft] = [:]
    /// Closed threads, once something has asked for them.
    public internal(set) var past: [ThreadSummary]?
    /// True when there are older threads than Fleet would list.
    public internal(set) var pastIsPartial = false
    public internal(set) var pastProblem: String?
    /// Counts sends that failed or couldn't be confirmed, so quitting can tell whether one did.
    @ObservationIgnored public internal(set) var failures = 0

    public enum Change: Sendable {
        /// Fleet was asked, and what's here is current. Threads can have changed even when nothing here did.
        case loaded
        /// You settled something, which was at this place in the list.
        case finished(String, at: Int)
    }
    /// Tells the window, which decides whether that moves it.
    @ObservationIgnored public var onChange: (Change) -> Void = { _ in }

    /// Called when the open questions change, with those that weren't there before. Questions already
    /// open at launch aren't new.
    @ObservationIgnored public var onQuestions: (_ open: [Question], _ new: [Question]) -> Void = { _, _ in }

    /// Called after each load, with everything that's wrong now and what has only just gone wrong.
    @ObservationIgnored public var onIncidents: (_ open: [Incident], _ new: [Incident]) -> Void = { _, _ in }
    @ObservationIgnored private var incidents = Incidents()
    public var incidentsNow: [Incident] { incidents.open }
    /// Called after each load, with the messages that have only just come, oldest first. Those from before launch
    /// aren't new.
    @ObservationIgnored public var onUpdates: (_ new: [Update]) -> Void = { _ in }
    /// The last day's messages, newest first, once there's a list.
    @ObservationIgnored private var updates: [Update]?

    /// False for what something else already tells you, or what you've seen.
    private func isNews(_ update: Update) -> Bool {
        if update.source == "summary" { return summary.map { $0.isUnread && $0.updatedAt != readVersion } ?? false }
        guard update.source == "daemon", let agent = update.agentId, let run = update.sessionId.flatMap({ snapshot.session($0, of: agent) }), run.failed else { return true }
        return !incidents.open.contains {
            switch $0.target {
            case .thread(let thread): thread.id == run.threadId
            case .alert(let alert): alert.session == run.id || (alert.kind == .schedule && alert.agent == agent && (alert.routine == nil || alert.routine == run.routineId))
            }
        }
    }

    /// Whether Fleet itself already shows alerts on this Mac.
    @ObservationIgnored public private(set) var alertsItself = false

    @ObservationIgnored let api: any FleetAPI
    @ObservationIgnored private let now: () -> Date
    @ObservationIgnored private let undoDelay: Duration
    @ObservationIgnored private var generation = 0
    /// Counts each start and stop. A phone can suspend the app in the middle of a load, and what comes of that
    /// afterwards says nothing about now.
    @ObservationIgnored private var era = 0
    /// The era of the load that's under way.
    @ObservationIgnored private var loading: Int?
    @ObservationIgnored private var stale = false
    /// Says which snapshot is on screen, so Fleet needn't send it again.
    @ObservationIgnored private var tag: String?
    @ObservationIgnored private var connection: Task<Void, Never>?
    /// Sent items that a load already under way could still list.
    @ObservationIgnored private var closed: Set<String> = []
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
        era += 1
        connection = Task { [weak self, api] in
            let poll = Task { [weak self] in
                while !Task.isCancelled {
                    try? await Task.sleep(for: .seconds(60), tolerance: .seconds(15))
                    await self?.refresh(polling: true)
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
        era += 1
        connection?.cancel()
        connection = nil
    }

    /// Connects again with a new login, and keeps everything you'd typed.
    public func signIn() {
        (signedOut, offline) = (false, nil)
        stop()
        start()
    }

    private func disconnected(_ error: any Error, _ otherwise: String) {
        let known = error as? FleetError
        if known?.isSignedOut == true {
            signedOut = true
            #if os(iOS)
            // Only a new login helps. A Mac reads its own again each time.
            stop()
            #endif
        }
        // The live connection reports a stopped daemon less clearly than a request does.
        notRunning = known == .notRunning || (error as? URLError)?.code == .cannotConnectToHost
        offline = notRunning ? FleetError.notRunning.text : known?.text ?? otherwise
        cancelAll(because: "Fleet disconnected, so nothing was sent.")
    }

    /// `polling` asks only whether something was missed, so when nothing changed, nothing reloads.
    public func refresh(polling: Bool = false) async {
        // It couldn't finish a load, and whoever came next would leave theirs to it.
        guard !Task.isCancelled else { return }
        if loading == era {
            if !polling { stale = true }
            return
        }
        let mine = era
        loading = mine
        defer { if loading == mine { loading = nil } }
        var polling = polling && offline == nil
        repeat {
            stale = false
            closed = []
            do {
                let fresh: Tagged<Overview>? = try await api.get("/api/snapshot", unless: tag)
                guard mine == era else { return }
                if let fresh { take(fresh.value) }
                // What was closed meanwhile was left out of this one, so the next has to be read whole.
                if let fresh { tag = closed.isEmpty ? fresh.tag : nil }
                if offline != nil { offline = nil }
                checks += 1
                if fresh != nil || !polling {
                    loads += 1
                    onChange(.loaded)
                }
                if let summary, summary.updatedAt == readVersion, summary.isUnread { Task { await confirmRead() } }
            } catch {
                // Stopped on purpose, which says nothing about Fleet. The next start loads again.
                guard mine == era else { return }
                if Task.isCancelled {
                    // Whoever asked for this has gone, but someone else may have left their load to it.
                    if stale { Task { await refresh() } }
                    return
                }
                disconnected(error, "Fleet sent something this app can't read.")
            }
            polling = false
        } while stale
    }

    private func take(_ fresh: Overview) {
        if version != fresh.health.version { version = fresh.health.version }
        alertsItself = fresh.health.macosNotifications == true
        if summary != fresh.summary { summary = fresh.summary }
        if closing != fresh.closing { closing = fresh.closing }
        let runs = fresh.sessions ?? []
        receive(Snapshot(fresh.questions ?? [], fresh.threads ?? [], fresh.agents ?? [], runs, fresh.health.faults, fresh.work ?? []),
                loadedFrom: fresh.sessionsPartial ? runs.map(\.createdAt).min() : nil)
        // A Fleet from before this list was sent has none, which mustn't make all of them new once it's updated.
        let old = updates.map { Set($0.map(\.id)) }
        updates = fresh.updates ?? updates
        onUpdates(old.map { old in (updates ?? []).filter { !old.contains($0.id) && isNews($0) }.reversed() } ?? [])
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
        if self.loadedFrom != loadedFrom { self.loadedFrom = loadedFrom }
        if snapshot != fresh { snapshot = fresh }
        loaded = true

        for (id, waiting) in pending where !waiting.sending {
            let listed = fresh.items.first { $0.id == id }
            if listed == nil || !Store.stillValid(waiting.decision, listed!) {
                cancel(id, because: "This changed before your answer was sent, so nothing was sent.")
            }
        }
        if first || before != after {
            onQuestions(fresh.questions, first ? [] : fresh.questions.filter { !before.contains($0.id) })
        }
        let started = incidents.update(fresh)
        onIncidents(incidents.open, started)
    }

    private static func stillValid(_ decision: Decision, _ item: Item) -> Bool {
        switch (decision.action, item) {
        case (.accept(let review, let disposition), .thread(let t)): t.suggestedClose == disposition && t.review?.id == review
        case (.resolve(_, _, let revision), .thread(let t)): t.revision == revision
        default: true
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
                cancel(id, because: "\(Store.device) went to sleep, so nothing was sent.")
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

    /// What you wrote that Fleet hasn't confirmed, for an app that can be closed while it waits.
    public struct Unfinished: Codable, Equatable, Sendable {
        var drafts: [String: String] = [:], replies: [String: String] = [:]
        var notices: [String: String] = [:], replyNotices: [String: String] = [:]
        /// About the thread you were starting.
        var problem: String?
        public var isEmpty: Bool { self == Unfinished() }
    }

    public var unfinished: Unfinished {
        var left = Unfinished(drafts: drafts.filter { !$0.value.isEmpty }, replies: replyDrafts.filter { !$0.value.isEmpty },
                              notices: notices.filter(\.value.bad).mapValues(\.text), replyNotices: replyNotices.filter(\.value.bad).mapValues(\.text))
        for (id, waiting) in pending {
            if let text = waiting.decision.written, left.drafts[id] == nil { left.drafts[id] = text }
            // It can still go after this is written down, so this can't say that it didn't.
            left.notices[id] = Store.cutOff
        }
        for id in replying { left.replyNotices[id] = Store.cutOff }
        left.problem = working.contains(Store.newThread) ? Store.cutOff : problems[Store.newThread].flatMap { $0.bad ? $0.text : nil }
        return left
    }

    public func restore(_ left: Unfinished) {
        drafts.merge(left.drafts) { now, _ in now }
        replyDrafts.merge(left.replies) { now, _ in now }
        notices.merge(left.notices.mapValues { Notice(text: $0, bad: true) }) { now, _ in now }
        if let problem = left.problem, problems[Store.newThread] == nil { problems[Store.newThread] = Notice(text: problem, bad: true) }
        replyNotices.merge(left.replyNotices.mapValues { Notice(text: $0, bad: true) }) { now, _ in now }
    }

    private func cancel(_ id: String, because reason: String?) {
        guard let waiting = pending[id], !waiting.sending else { return }
        pending[id] = nil
        restore(waiting.decision)
        notices[id] = reason.map { Notice(text: $0, bad: true) }
    }

    private func restore(_ decision: Decision) {
        guard let text = decision.written, drafts[decision.item.id, default: ""].isEmpty else { return }
        drafts[decision.item.id] = text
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
        let place = snapshot.items.firstIndex { $0.id == id } ?? 0
        snapshot.items.removeAll { $0.id == id }
        snapshot.questions.removeAll { "question:" + $0.id == id }
        snapshot.threads.removeAll { "thread:" + $0.id == id }
        onQuestions(snapshot.questions, [])
        onChange(.finished(id, at: place))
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

    /// What Fleet made of a new message. It may not be listed yet, and has no thread if Fleet didn't say.
    public struct Start: Sendable { public var thread: String? }

    /// Starts an agent on something new and drops its draft. Nil if that failed.
    /// `ongoing` adds to the one conversation of an agent that has no repository instead.
    public func startThread(_ agent: String, _ text: String, title: String = "", ongoing: Bool = false) async -> Start? {
        struct Started: Decodable {
            struct Thread: Decodable { var id: String }
            struct Session: Decodable { var threadId: String? }
            var thread: Thread?; var session: Session?
        }
        var start = Start()
        func finish(_ reply: Data) {
            if drafts[Store.newThread]?.trimmingCharacters(in: .whitespacesAndNewlines) == text { drafts[Store.newThread] = nil }
            let started: Started? = try? Client.decode(reply)
            start.thread = started?.thread?.id ?? started?.session?.threadId
        }
        if ongoing {
            return await perform(Store.newThread, "/api/agents/\(escape(agent))/messages", ["text": .string(text)],
                                 unsure: "Fleet may have saved the message, so check the conversation before sending it again.", done: finish) ? start : nil
        }
        var body = ["body": JSON.string(text)]
        body["agent_id"] = .string(agent)
        if !title.isEmpty { body["title"] = .string(title) }
        // Fleet saves the thread before it starts the agent, so an error can follow a saved thread.
        return await perform(Store.newThread, "/api/threads", body,
                             unsure: "Fleet may have saved the thread, so check the list before starting it again.", done: finish) ? start : nil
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

    private static let cutOff = "\(device) closed Fleet before this was confirmed. It may have been sent, so check before sending again."
    private static let unconfirmed = "No reply from Fleet. It may have received this, so check before sending again."

    /// Separate from answers, since a question's thread has both fields on screen.
    public var replyDrafts: [String: String] = [:]
}
