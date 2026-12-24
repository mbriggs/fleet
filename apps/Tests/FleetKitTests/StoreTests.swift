import Foundation
import Testing
@testable import FleetKit
@testable import FleetUI

private let t0 = Date(timeIntervalSince1970: 1_800_000_000)

/// Stands in for the daemon: one list of questions and threads that requests read and change.
private actor Daemon: FleetAPI {
    var questions: [String: (body: String, answer: String?)]
    var posts: [String] = []
    var threads: [String] = []
    var starter = "api"
    var sessions = "null"
    var listing = Duration.zero

    func slowLists(_ listing: Duration) { self.listing = listing }
    func run(_ sessions: String) { self.sessions = sessions }
    var failure: FleetError?
    var savesBeforeFailing = false
    var refusal: FleetError?
    func refuse(_ error: FleetError) { refusal = error }

    var latency = Duration.zero

    func slow(_ latency: Duration) { self.latency = latency }

    init(_ ids: [String]) { questions = Dictionary(uniqueKeysWithValues: ids.map { ($0, ("Question \($0)?", nil)) }) }

    func answerElsewhere(_ id: String, _ text: String) { questions[id]?.answer = text }
    func answer(_ id: String) -> String? { questions[id]?.answer }
    func fail(_ error: FleetError, saving: Bool = false) { failure = error; savesBeforeFailing = saving }

    func get<T: Decodable & Sendable>(_ path: String) async throws -> T {
        try? await Task.sleep(for: listing)
        if stopped { throw FleetError.notRunning }
        if let refusal { throw refusal }
        if path.hasPrefix("/api/threads/") { reads += 1 }
        if path.hasPrefix("/api/memory/file") || path.hasSuffix("/source"), note == nil { throw FleetError.refused(status: 404, message: "not found") }
        return try Client.decode(Data(body(path).utf8))
    }

    private func body(_ path: String) -> String {
        let rows = questions.sorted { $0.key < $1.key }.enumerated().compactMap { index, row -> String? in
            if path.contains("pending=true"), row.value.answer != nil { return nil }
            let answer = row.value.answer.map { "\"\($0)\"" } ?? "null"
            return """
            {"id":"\(row.key)","session_id":null,"agent_id":"api","status":"\(row.value.answer == nil ? "pending" : "answered")",
             "body":"\(row.value.body)","options":["Yes","No"],"answer":\(answer),"created_at":"2026-12-22T10:0\(index):00.000Z"}
            """
        }
        return switch path {
        case _ where path.hasSuffix("/source"): source
        case _ where path.hasPrefix("/api/memory/file"): #"{"content":"\#(note!)","revision":"r-\#(note!)"}"#
        case _ where path.hasPrefix("/api/questions"): "[" + rows.joined(separator: ",") + "]"
        case _ where path.hasPrefix("/api/threads?"):
            "[" + threads.indices.map { """
            {"id":"thr_\($0 + 1)","agent_id":"\(starter)","title":"New","disposition":"open","revision":1,"updated_at":"2026-12-22T10:00:00.000Z",
             "working":true,"needs_you":false,"last_failed":false,"pending_approvals":0}
            """ }.joined(separator: ",") + "]"
        case _ where path.hasPrefix("/api/sessions?"): sessions
        case "/api/summary": summary
        case "/api/ops/policy": closing
        case "/api/agents": "[" + agents.map { name in #"{"name":"\#(name)","paused":false,"circuit_tripped":false,"running":\#(busy ? 1 : 0),"waiting":0,"routines":[{"name":"nightly","description":"","schedule":"30 2 * * *","paused":false,"circuit_tripped":false}]}"# }.joined(separator: ",") + "]"
        case "/api/notifications": updates.map { "[" + $0.joined(separator: ",") + "]" } ?? "null"
        case "/api/health": #"{"tripped_circuits":0,"ops_watchdog":null,"ops_checks":[]}"#
        default: "null"
        }
    }

    /// How often everything was sent, which it isn't when nothing changed.
    var sent = 0

    func get<T: Decodable & Sendable>(_ path: String, unless tag: String?) async throws -> Tagged<T>? {
        try? await Task.sleep(for: listing)
        try Task.checkCancellation()
        if stopped { throw FleetError.notRunning }
        if let refusal { throw refusal }
        var parts: [String] = []
        for (name, path) in [("questions", "/api/questions?pending=true"), ("threads", "/api/threads?"), ("agents", "/api/agents"), ("sessions", "/api/sessions?"),
                             ("health", "/api/health"), ("summary", "/api/summary"), ("closing", "/api/ops/policy"), ("updates", "/api/notifications")] { parts.append("\"\(name)\":\(body(path))") }
        let json = "{\"sessions_partial\":false," + parts.joined(separator: ",") + "}"
        if json == tag { return nil }
        sent += 1
        return Tagged(value: try Client.decode(Data(json.utf8)), tag: json)
    }

    var updates: [String]?
    func tell(_ updates: [String]) { self.updates = updates }
    var agents = ["api"]
    func employ(_ agents: [String]) { self.agents = agents }
    /// How often a thread was read.
    var reads = 0

    var stopped = false
    func stop(_ stopped: Bool) { self.stopped = stopped }
    /// What Ops wrote, once it has.
    var summary = "null"
    func summarize() { summary = #"{"day":"2026-12-22","agent_id":"ops","session_id":"s","body":"Quiet.","created_at":"2026-12-22T07:00:00.000Z","updated_at":"2026-12-22T07:00:00.000Z","seen_at":null}"# }

    /// What Ops closed. An undo turns closing off, as Fleet does.
    var closing = "null"
    var revision = 4
    func revise(_ to: Int) { revision = to; letOpsClose("off", stoppedBy: 12) }
    func letOpsClose(_ level: String = "dismiss", stoppedBy: Int = 0) {
        closing = #"{"level":"\#(level)","revision":\#(revision),"stopped_by":\#(stoppedBy),"closed_today":1,"daily_limit":10,"human_only":[],"recent":["#
            + #"{"id":12,"at":"2026-12-22T09:00:00.000Z","actor":"ops","action":"dismiss","reason":"Cleared","evidence":"Depth 0","target":"Queue","agent":"api","thread":"thr_1","result":"dismissed"\#(stoppedBy == 12 ? #","corrected":true"# : "")}]}"#
    }
    func closeLater(_ id: Int64) {
        closing = closing.replacing(#""recent":["#, with: #""recent":[{"id":\#(id),"at":"2026-12-22T10:00:00.000Z","actor":"ops","action":"dismiss","reason":"Cleared","target":"Disk","agent":"api","thread":"thr_2","result":"dismissed"},"#)
    }
    var bodies: [[String: JSON]] = []

    var busy = false
    func work(_ busy: Bool) { self.busy = busy }

    var note: String? = "one"
    var settings: [String: JSON] = ["model": .string("opus"), "permissions": .string("read-only")]
    func change(_ key: String, _ value: JSON) { settings[key] = value }
    var source: String {
        let settings = String(data: try! JSONEncoder().encode(settings), encoding: .utf8)!
        return #"{"path":"/a","definition":{"settings":\#(settings),"instructions":"\#(note!)","instructions_revision":"r-\#(note!)"}}"#
    }
    func write(_ text: String?) { note = text }

    func send(_ method: String, _ path: String, _ body: [String: JSON]) async throws -> Data {
        posts.append(path)
        bodies.append(body)
        if path == "/api/ops/12/correct" { letOpsClose("off", stoppedBy: 12) }
        if path == "/api/ops/policy", case .string(let level) = body["level"] { letOpsClose(level) }
        if method == "PATCH" {
            try? await Task.sleep(for: latency)
            guard let note else { throw FleetError.refused(status: 404, message: "not found") }
            guard body["expected_instructions"].map({ $0 == .string("r-" + note) }) ?? true else { throw FleetError.refused(status: 409, message: "changed") }
            if case .object(let changes)? = body["set"] { for (key, value) in changes { settings[key] = value } }
            if case .string(let text)? = body["instructions"] { self.note = text }
            return Data(source.utf8)
        }
        if path == "/api/memory/file", case .string(let text) = body["content"] {
            try? await Task.sleep(for: latency)
            if let failure, !savesBeforeFailing { throw failure }
            guard body["expected_revision"] == .string(note.map { "r-" + $0 } ?? "") else { throw FleetError.refused(status: 409, message: "changed") }
            note = text
            if let failure { throw failure }
            return Data(#"{"revision":"r-\#(text)"}"#.utf8)
        }
        try? await Task.sleep(for: latency)
        if path == "/api/threads", case .string(let text) = body["body"], failure == nil || savesBeforeFailing {
            threads.append(text)
            if failure == nil { return Data(#"{"thread":{"id":"thr_\#(threads.count)"}}"#.utf8) }
        }
        if body["body"] != nil, let failure { throw failure }
        guard case .string(let text) = body["answer"] else { return Data() }
        let id = path.components(separatedBy: "/")[3]
        if failure == nil || savesBeforeFailing {
            guard questions[id]?.answer == nil else { throw FleetError.refused(status: 409, message: "already answered") }
            questions[id]?.answer = text
        }
        if let failure { throw failure }
        return Data()
    }

    nonisolated func changes() -> AsyncThrowingStream<Void, any Error> { AsyncThrowingStream { $0.finish() } }
}

private final class Clock: @unchecked Sendable { var now = t0 }

@MainActor
struct StoreTests {
    private func open(_ ids: [String] = ["a", "b"], delay: Duration = .milliseconds(40)) async -> (Store, Daemon, Clock) {
        let daemon = Daemon(ids), clock = Clock()
        let store = Store(api: daemon, undoDelay: delay, now: { clock.now })
        await store.refresh()
        return (store, daemon, clock)
    }

    private func choose(_ store: Store, _ text: String = "Yes", typed: Bool = false) {
        store.decide(Decision(item: store.snapshot.items[0], action: .answer(text), typed: typed))
    }

    private func settle(_ store: Store) async throws {
        for _ in 0..<200 where !store.pending.isEmpty { try await Task.sleep(for: .milliseconds(5)) }
        #expect(store.pending.isEmpty)
    }

    @Test func sendsOnceAfterTheDelayThenMovesOn() async throws {
        let (store, daemon, _) = await open()
        let state = WindowState(store: store)
        choose(store)
        choose(store) // a double click
        #expect(await daemon.posts.isEmpty)
        try await settle(store)
        #expect(await daemon.posts == ["/api/questions/a/answer"])
        #expect(await daemon.answer("a") == "Yes")
        #expect(state.selected == "question:b")
    }

    /// Otherwise Fleet later sends you what you've already read.
    @Test func readingTheSummaryOfflineCountsOnceConnected() async throws {
        let (store, daemon, _) = await open()
        await daemon.summarize()
        await daemon.letOpsClose()
        await store.refresh()
        let listed = try #require(store.closing?.recent?.first?.id)
        await daemon.stop(true)
        await store.refresh()
        await store.read(try #require(store.summary))
        #expect(await daemon.posts.isEmpty)
        // Ops closes another while you're away, which you haven't seen.
        await daemon.closeLater(listed + 1)
        await daemon.stop(false)
        await store.refresh()
        for _ in 0..<200 where await daemon.posts.isEmpty { try await Task.sleep(for: .milliseconds(5)) }
        #expect(await daemon.posts.first == "/api/summary/2026-12-22/seen")
        #expect(store.closing?.recent?.first?.id == listed + 1)
        #expect(await daemon.bodies.first == ["closed": .int(listed)])
    }

    @Test func startingAThreadSendsOnce() async throws {
        let (store, daemon, _) = await open()
        await daemon.slow(.milliseconds(40))
        async let first = store.startThread("api", "Clean up")
        async let second = store.startThread("api", "Clean up") // a double click
        let started = await [first, second]
        #expect(started.compactMap { $0?.thread } == ["thr_1"])
        #expect(await daemon.threads == ["Clean up"])
    }

    /// The list can take a while after the thread is saved, and the button must stay off until then.
    @Test func startingAgainWhileTheListReloadsSendsNothing() async throws {
        let (store, daemon, _) = await open()
        store.drafts[Store.newThread] = "Clean up"
        await daemon.slowLists(.milliseconds(80))
        async let first = store.startThread("api", "Clean up")
        try await Task.sleep(for: .milliseconds(40))
        #expect(await daemon.threads.count == 1)
        #expect(store.drafts[Store.newThread] == nil)
        #expect(await store.startThread("api", "Clean up") == nil)
        #expect(await first != nil)
        #expect(await daemon.threads.count == 1)
    }

    /// An agent can write to its notes while you're editing them.
    @Test func savingNeverOverwritesAVersionYouHaveNotSeen() async {
        let (store, daemon, _) = await open()
        let file = FleetFile.memory("agents/api.md")
        #expect(await store.edit(file))
        store.edits[file]?.text = "mine"
        await daemon.write("theirs")
        #expect(await store.save(file) == false)
        #expect(await daemon.note == "theirs")
        #expect(store.edits[file]?.text == "mine" && store.edits[file]?.theirs?.content == "theirs")
        #expect(await store.save(file) == false) // until you've chosen
        await daemon.write("theirs again")
        #expect(await store.replaceTheirs(file) == false)
        #expect(await daemon.note == "theirs again")
        #expect(await store.replaceTheirs(file))
        #expect(await daemon.note == "mine")
    }

    @Test func typingDuringASaveStaysUnsaved() async throws {
        let (store, daemon, _) = await open()
        let file = FleetFile.memory("agents/api.md")
        _ = await store.edit(file)
        store.edits[file]?.text = "two"
        await daemon.slow(.milliseconds(60))
        async let saved = store.save(file)
        try await Task.sleep(for: .milliseconds(20))
        store.edits[file]?.text = "three"
        #expect(await saved == false)
        #expect(await daemon.note == "two")
        #expect(store.unsavedFiles == [file])
        #expect(await store.save(file))
        #expect(await daemon.note == "three")
    }

    /// The editor closes when a save says that everything is saved.
    @Test func typingWhileTheListReloadsAfterASaveStaysUnsaved() async throws {
        let (store, daemon, _) = await open()
        let file = FleetFile.memory("agents/api.md")
        _ = await store.edit(file)
        store.edits[file]?.text = "two"
        await daemon.slowLists(.milliseconds(60))
        async let saved = store.save(file)
        while await daemon.note != "two" { try await Task.sleep(for: .milliseconds(2)) }
        try await Task.sleep(for: .milliseconds(20))
        store.edits[file]?.text = "three"
        #expect(await saved == false)
        #expect(store.edits[file]?.isChanged == true)
    }

    /// Fleet can save a note and then fail to index it.
    @Test func aSaveThatOnlyLooksFailedCountsAsSaved() async {
        let (store, daemon, _) = await open()
        let file = FleetFile.memory("agents/api.md")
        _ = await store.edit(file)
        store.edits[file]?.text = "two"
        await daemon.fail(.unclear("timed out"), saving: true)
        #expect(await store.save(file))
        await daemon.fail(.unclear("timed out"))
        store.edits[file]?.text = "three"
        #expect(await store.save(file) == false)
        #expect(store.edits[file]?.text == "three" && store.problems[Store.key(file)] != nil)
    }

    @Test func aDeletedRoutineCannotBeSavedBack() async {
        let (store, daemon, _) = await open()
        let routine = FleetFile.routine("nightly", agent: "api")
        #expect(await store.open(routine))
        store.definitions[routine]?.instructions = "mine"
        await daemon.write(nil)
        #expect(await store.saveDefinitions(of: "api") == false)
        #expect(await daemon.note == nil && store.definitions[routine]?.instructions == "mine")
        // A note that doesn't exist yet can be started.
        #expect(await store.edit(.memory("MEMORY.md")))
        store.edits[.memory("MEMORY.md")]?.text = "first"
        #expect(await store.save(.memory("MEMORY.md")))
        #expect(await daemon.note == "first")
    }

    /// The minute's check costs nothing while nothing changes, but news still reaches the open page.
    @Test func onlyNewsReloads() async {
        let (store, daemon, _) = await open()
        let loads = store.loads
        let checks = store.checks
        await store.refresh(polling: true)
        #expect(await daemon.sent == 1 && store.loads == loads)
        #expect(store.checks == checks + 1) // for measurements, which Fleet never announces
        await store.refresh() // something changed that the snapshot doesn't hold
        #expect(await daemon.sent == 1 && store.loads == loads + 1)
        await daemon.answerElsewhere("a", "Yes")
        await store.refresh(polling: true)
        #expect(store.snapshot.questions.map(\.id) == ["b"] && store.loads == loads + 2)
        await daemon.stop(true)
        await store.refresh(polling: true)
        #expect(store.offline != nil)
        await daemon.stop(false)
        await store.refresh(polling: true)
        #expect(store.offline == nil && store.loads == loads + 3)
    }

    /// An agent can rewrite its own routine while you're changing it.
    @Test func changingAnAgentKeepsWhatOthersChanged() async {
        let (store, daemon, _) = await open()
        let file = FleetFile.agent("api")
        #expect(await store.open(file))
        store.definitions[file]?["model"] = .string("sonnet")
        await daemon.change("permissions", .string("full-access"))
        await store.open(file) // as every reload does
        #expect(store.definitions[file]?["model"] == .string("sonnet") && store.definitions[file]?["permissions"] == .string("full-access"))
        #expect(store.unsavedFiles == [file])
        store.definitions[file]?.instructions = "mine"
        await daemon.write("theirs")
        #expect(await store.saveDefinitions(of: "api") == false)
        #expect(await daemon.note == "theirs")
        #expect(await daemon.settings["model"] == .string("opus")) // all or nothing
        #expect(store.definitions[file]?.theirs?.instructions == "theirs" && store.definitions[file]?.instructions == "mine")
        await store.open(file)
        #expect(await store.saveDefinitions(of: "api") == false) // until you've chosen
        store.resolve(file, keepingMine: true)
        #expect(await store.saveDefinitions(of: "api"))
        #expect(await daemon.note == "mine")
        #expect(await daemon.settings["model"] == .string("sonnet"))
        store.definitions[file]?["model"] = .string("opus")
        store.definitions[file]?["model"] = .string("sonnet")
        #expect(store.unsavedFiles.isEmpty) // since it's back to what's saved
    }

    @Test func aChangeNamesOnlyWhatItChanges() throws {
        let json = #"{"settings":{"env":{"A":"1","B":"2"},"guardrails":{"timeout_secs":60,"max_turns":4}},"instructions":"x","instructions_revision":"r"}"#
        var draft = Draft(try Client.decode(Data(json.utf8)), path: "")
        draft.environment = ["A": "1", "C": "3"]
        draft["guardrails.max_turns"] = .null
        #expect(draft.body == ["set": .object(["env": .object(["B": .null, "C": .string("3")]), "guardrails": .object(["max_turns": .null])])])
    }

    /// The band on an agent's screen has room for one thing, so it can't be the wrong one.
    @Test func theMostPressingThingComesFirst() {
        let now = t0 + 10_000
        func run(_ id: String, _ status: String, _ from: Double, _ to: Double?) -> Session { Session(id: id, agentId: "api", status: status, createdAt: t0 + from, finishedAt: to.map { t0 + $0 }) }
        func standing(_ runs: [Session], paused: Bool = false, tripped: Bool = false, at: Date? = nil, _ questions: [Question] = []) -> Standing? {
            Standing(Snapshot(questions: questions, agents: [Agent(name: "api", paused: paused, circuitTripped: tripped)], sessions: runs), agent: "api", now: at ?? now)
        }
        let failed = run("long", "failed", 0, 7200), fine = run("short", "completed", 3600, 3700), busy = run("now", "running", 9000, nil)
        #expect(standing([failed, fine]) == .failed(failed)) // it started first, but ended last
        #expect(standing([failed, run("retry", "completed", 7300, 7400)]) == nil)
        #expect(standing([failed, busy], tripped: true) == .working(busy))
        #expect(standing([failed], tripped: true) == .stopped(failed))
        #expect(standing([failed], paused: true, at: now + 90_000) == .paused)
        let asked = Question(id: "q", agentId: "api", body: "Drop it?", createdAt: t0)
        #expect(standing([busy], [asked]) == .asking(asked, more: 0))
    }

    /// Someone else's new variable must not go when you save yours, and neither must what you type during a save.
    @Test func onlyWhatWasSentCountsAsSaved() throws {
        func version(_ settings: String) throws -> Definition { try Client.decode(Data(#"{"settings":\#(settings),"instructions":"x","instructions_revision":"r"}"#.utf8)) }
        var draft = Draft(try version(#"{"env":{"A":"1"},"description":"a"}"#), path: "")
        draft.environment = ["A": "2"]
        draft["description"] = .string("b")
        draft.rebase(try version(#"{"env":{"A":"1","B":"9"},"description":"a"}"#))
        #expect(draft.environment == ["A": "2", "B": "9"])
        let sent = draft
        draft["description"] = .string("a") // back to how it was, while that's on its way
        let after = try version(#"{"env":{"A":"2","B":"9"},"description":"b"}"#)
        var lost = draft
        lost.reconcile(sent, after) // the save went through, but its answer never came
        #expect(lost.body == ["set": .object(["description": .string("a")])])
        draft.settle(sent, after)
        #expect(draft["description"] == .string("a") && draft.body == ["set": .object(["description": .string("a")])])
    }

    /// Changing how often a routine runs can't turn a schedule into a different one.
    @Test func schedulesSurviveTheirControls() {
        for cron in ["*/15 * * * *", "0 * * * *", "5 9 * * *", "30 2 * * 1-5", "0 9 * * 0,6", "0 9 * * 3", "0 */4 * * *", "0 9,17 * * *", "0 9 1 * *", "*/7 * * * *", "0 * * * 1"] {
            #expect(Repeat(cron).cron == cron)
        }
        #expect(Repeat("") == .never && Repeat(nil).cron == nil && Repeat("0 9 * * 1-5") == .at(.weekdays, hour: 9, minute: 0))
        #expect(hourAndMinute("9:5").map { [$0.hour, $0.minute] } == [9, 5] && hourAndMinute("0930").map { [$0.hour, $0.minute] } == [9, 30])
        #expect(hourAndMinute("24:00") == nil && hourAndMinute("9:60") == nil && hourAndMinute("") == nil)
    }

    /// The agent's latest run can belong to another thread, and stopping can't be undone.
    @Test func aBusyAgentIsNeverDeleted() async throws {
        let (store, daemon, _) = await open([])
        // It starts work after the app last looked.
        await daemon.work(true)
        #expect(await store.deleteAgent("api") == false)
        #expect(await daemon.posts.isEmpty)
        #expect(store.problems[Store.key(nil, of: "api")]?.bad == true)
        await daemon.work(false)
        #expect(await store.deleteAgent("api"))
        #expect(await daemon.posts == ["/api/agents/api"])
    }

    @Test func stopTargetsTheRunOfTheThreadOnScreen() async throws {
        let (store, daemon, _) = await open([])
        await daemon.run("""
        [{"id":"mine","agent_id":"api","thread_id":"thr_1","trigger":"manual","status":"running","created_at":"2026-12-22T10:00:00.000Z"},
         {"id":"other","agent_id":"api","thread_id":"thr_2","trigger":"manual","status":"running","created_at":"2026-12-22T11:00:00.000Z"}]
        """)
        let state = WindowState(store: store)
        state.show(started: try #require(await store.startThread("api", "One")?.thread))
        #expect(state.selected == "thread:thr_1")
        #expect(state.current()?.id == "mine")
        state.visit(.definition)
        #expect(state.current()?.id == "other")
    }

    /// Escape has to lead back the way you came, but never to a page you've since moved on from.
    @Test func goingBackRetracesYourStepsUntilYouPickOtherWork() async throws {
        let (store, _, _) = await open()
        let state = WindowState(store: store)
        let run = Session(id: "s", agentId: "api", status: "completed", createdAt: t0, finishedAt: t0 + 5)
        state.visit(.definition)
        state.routine = "nightly"
        state.visit(.memory)
        state.visit(.definition) // the one you came from
        #expect(state.page == .definition && state.routine == "nightly")
        state.open(run)
        #expect(state.openRun?.id == "s")
        state.back()
        #expect(state.page == .definition && state.routine == "nightly" && state.opened == nil)
        state.back()
        #expect(state.page == .work)

        state.visit(.definition)
        state.open(run)
        state.pick(run) // on the timeline
        state.back()
        #expect(state.page == .work && state.opened == nil)
    }

    /// The mouse's buttons go through everything you looked at, unlike Escape.
    @Test func backAndForwardWalkWhereYouHaveBeen() async throws {
        let (store, _, _) = await open()
        let state = WindowState(store: store)
        let first = state.selected
        state.move(1)
        let second = state.selected
        #expect(first != second)
        state.open(routine: "nightly", of: "api")
        state.goBack()
        #expect(state.page == .work && state.selected == second)
        state.goBack()
        #expect(state.selected == first && !state.canGoBack)
        state.goForward()
        state.goForward()
        #expect(state.page == .definition && state.routine == "nightly" && !state.canGoForward)
        state.back() // Escape still leads to what was open before
        #expect(state.page == .work && state.selected == second)
        state.goBack() // and counts as going somewhere
        #expect(state.page == .definition)
        state.open(routine: "gone", of: "api") // which is deleted by the time you're back
        state.back()
        state.goBack()
        #expect(state.page == .definition && state.routine == nil)
    }

    private func run(_ id: String, _ agent: String = "api") -> Session { Session(id: id, agentId: agent, status: "completed", createdAt: t0, finishedAt: t0 + 5) }

    /// A drag passes over many runs, and Fleet can send news halfway through.
    @Test func aScrubCountsOnceHoweverManyRunsItPasses() async throws {
        let (store, daemon, _) = await open()
        let state = WindowState(store: store), item = state.selected
        state.scrubbing = true
        state.pick(run("s1"))
        await daemon.ask("c")
        await store.refresh()
        state.pick(run("s2"))
        #expect(!state.canGoBack)
        state.scrubbing = false
        state.goBack()
        #expect(state.opened == nil && state.selected == item && !state.canGoBack)
        state.goForward()
        #expect(state.opened?.id == "s2")
    }

    /// It can take three seconds to send, and by then you can be reading something else.
    @Test(arguments: [Page.definition, .memory, .ops, .summary, .spend]) func anAnswerSentBehindAPageLeavesItOpen(_ page: Page) async throws {
        let (store, _, _) = await open()
        let state = WindowState(store: store)
        choose(store)
        state.visit(page)
        if page == .definition { state.routine = "nightly" }
        try await settle(store)
        #expect(state.page == page && state.routine == (page == .definition ? "nightly" : nil))
        state.back()
        #expect(state.page == .work && state.selected == "question:b" && !state.selectionGone)
    }

    @Test func aRunStaysOpenWhenItsAgentsNextQuestionComesUp() async throws {
        let (store, _, _) = await open()
        let state = WindowState(store: store)
        choose(store)
        state.open(run("s"))
        try await settle(store)
        #expect(state.openRun?.id == "s" && state.selected == "question:b")
    }

    /// A slow link must not open over what you've gone to since, on the same page or another.
    @Test func aLateLinkStaysShut() async throws {
        let (store, _, _) = await open()
        let state = WindowState(store: store)
        func follow(_ id: String) { state.follow({ try await Task.sleep(for: .milliseconds(20)); return { state.open(self.run(id)) } }) { _ in } }
        follow("early")
        state.move(1)
        try await Task.sleep(for: .milliseconds(60))
        #expect(state.opened == nil)
        follow("first")
        follow("second")
        for _ in 0..<200 where state.opened == nil { try await Task.sleep(for: .milliseconds(5)) }
        try await Task.sleep(for: .milliseconds(30))
        #expect(state.opened?.id == "second")
    }

    /// Choosing a routine and turning to its agent happen together, and leaving an agent forgets its routine.
    @Test func goingBackSkipsAgentsThatAreGone() async throws {
        let (store, daemon, _) = await open()
        await daemon.employ(["api", "web"])
        await store.refresh()
        let state = WindowState(store: store)
        state.open(routine: "nightly", of: "web")
        #expect(state.lane == "web" && state.routine == "nightly")
        state.open(run("s", "api"))
        #expect(state.lane == "api" && state.routine == nil)
        state.back()
        #expect(state.page == .definition && state.lane == "web" && state.routine == "nightly")
        state.open(run("s", "api"))
        await daemon.employ(["api"])
        await store.refresh()
        state.back()
        #expect(state.page == .work && state.lane == "api")
        while state.canGoBack {
            state.goBack()
            #expect(state.page == .work && state.lane == "api") // not api's page instead of web's
        }
    }

    @Test func aPageOpenedFromAnAgentThatIsGoneOpensAfresh() async throws {
        let (store, daemon, _) = await open(["a"])
        await daemon.employ(["api", "old", "web"])
        await store.refresh()
        let state = WindowState(store: store)
        state.turn(to: "old")
        state.visit(.summary)
        state.openDefinition(of: "web")
        await daemon.employ(["api", "web"])
        await store.refresh()
        state.visit(.summary)
        #expect(state.page == .summary && state.lane == "web")
    }

    /// The next question can be another agent's, which used to close what you were reading.
    @Test func aRunStaysOpenWhenAnotherAgentsQuestionIsNext() async throws {
        let (store, daemon, _) = await open(["a"])
        await daemon.employ(["api", "web"])
        await daemon.started("One", by: "web")
        await store.refresh()
        let state = WindowState(store: store)
        choose(store)
        state.open(run("s"))
        try await settle(store)
        #expect(state.openRun?.id == "s" && state.lane == "api")
    }

    @Test func escapeLeadsBackHoweverYouWentOn() async throws {
        let (store, daemon, _) = await open(["a"])
        await daemon.employ(["api", "web"])
        await store.refresh()
        let state = WindowState(store: store)
        state.visit(.definition)
        state.visit(.spend)
        state.openDefinition(of: "web") // not api's, which is open further back
        state.back()
        #expect(state.page == .spend && state.lane == "api")
        state.open(run("s"))
        state.ask(true, run("s"))
        state.back()
        #expect(state.page == .spend)
        // Spending is about every agent, so it outlives the one that was selected.
        state.turn(to: "web")
        state.open(run("s"))
        await daemon.employ(["api"])
        await store.refresh()
        state.back()
        #expect(state.page == .spend && state.lane == "api")
    }

    /// The notification can be what opened the app.
    /// A folded phone shows where you are as a stack of screens, and its Back can skip several at once.
    @Test func aStackOfScreensFollowsTheTrail() async throws {
        let daemon = Daemon(["q1"])
        let store = Store(api: daemon), state = WindowState(store: store)
        await store.refresh()
        let run = Session(id: "s1", agentId: "api", status: "completed", createdAt: t0, finishedAt: t0 + 5)
        func names() -> [String] { state.steps.map(\.place.id) }

        state.show(store.snapshot.items.first)
        #expect(state.steps.count == 1)
        state.open(run)
        #expect(names() == ["work/api/question:q1/", "work/api/question:q1/s1"])
        state.open(routine: "nightly", of: "api")
        let deep = names()
        #expect(deep.suffix(2) == ["agent/api/", "agent/api/nightly"] && deep.count == 4)
        state.pop(to: state.steps[2])
        #expect(names() == Array(deep.prefix(3)))
        state.pop(to: state.steps[0])
        #expect(names() == Array(deep.prefix(1)))
        #expect(state.opened == nil && state.page == .work)

        // From the list, a page has nothing under it.
        state.start(at: .summary)
        #expect(names() == ["summary"])
        // Something that's no longer on the way is no way back.
        state.pop(to: WindowState.Step(place: Place(), depth: 3))
        #expect(names() == ["summary"])
    }

    /// Back from what you touched on the monitor leads to the monitor, at the time it showed.
    @Test func whatsOpenedFromTheMonitorLeadsBackToIt() async throws {
        let store = Store(api: Daemon(["q1"])), state = WindowState(store: store)
        await store.refresh()
        state.start(at: .monitor)
        let then = Date.now - 40 * 3600
        state.showTimeline(until: then)
        state.start(at: .monitor)
        state.followNow()
        state.span = .day
        #expect(state.span == .day && !state.isPast)
        state.open(try #require(store.snapshot.questions.first))
        #expect(state.page == .work && state.selected == "question:q1")
        #expect(state.steps.map(\.place.page) == [.monitor, .work])
        state.pop(to: state.steps[0])
        #expect(state.page == .monitor && state.span == .day)
    }

    @Test func pinchingKeepsTheMomentUnderYourFingers() throws {
        let timeline = Timeline(), now = Date.now
        timeline.first = { now - 100 * 3600 }
        timeline.pan(by: -40 * 3600)
        let moment = timeline.axis(now, width: 1).date(0.25)
        func share() -> Double { timeline.axis(now, width: 1).x(moment) }
        timeline.hold(at: 0.25)
        timeline.stretch(to: 9 * 3600)
        #expect(timeline.seconds == 9 * 3600 && abs(share() - 0.25) < 0.001)
        timeline.stretch(to: 20 * 3600)
        timeline.aim()
        timeline.settle()
        #expect(timeline.span == .day && timeline.seconds == Span.day.seconds && abs(share() - 0.25) < 0.001)
        #expect(Span.nearest(2 * 3600) == .hour && Span.nearest(3 * 3600) == .sixHours && Span.nearest(13 * 3600) == .day)
    }

    /// Dragging or picking a span while it's still gliding used to leave the marks behind.
    @Test func whateverComesAfterAPinchStartsFromAnOrdinarySpan() throws {
        let timeline = Timeline(), now = Date.now
        timeline.first = { now - 100 * 3600 }
        func pinch() { timeline.hold(at: 0.5); timeline.stretch(to: 10 * 3600); timeline.aim() }
        pinch()
        timeline.pan(by: -3600)
        let to = try #require(timeline.until)
        #expect(timeline.span == .sixHours && timeline.seconds == Span.sixHours.seconds)
        timeline.pan(by: -3600)
        #expect(abs(try #require(timeline.until).timeIntervalSince(to) + 3600) < 1)
        pinch()
        let turn = timeline.turns
        timeline.span = .hour
        #expect(timeline.seconds == Span.hour.seconds && timeline.turns != turn)
        pinch()
        timeline.followNow()
        #expect(!timeline.isPast && timeline.seconds == timeline.span.seconds)
    }

    @Test func openingSomethingWhileAPinchSettlesLeadsBackToWhereItWasGoing() async throws {
        let store = Store(api: Daemon(["q1"])), state = WindowState(store: store), now = Date.now
        await store.refresh()
        state.start(at: .monitor)
        state.timeline.first = { now - 100 * 3600 }
        state.pan(by: -40 * 3600)
        let moment = state.timeline.axis(now, width: 1).date(0.5)
        state.timeline.hold(at: 0.5)
        state.timeline.stretch(to: 20 * 3600)
        state.timeline.aim()
        state.openDefinition(of: "api")
        state.pop(to: state.steps[0])
        #expect(state.page == .monitor && state.span == .day && abs(state.timeline.axis(now, width: 1).x(moment) - 0.5) < 0.001)
    }

    /// The time on screen can be some seconds old, which mustn't read as the past.
    @Test func pinchingNearNowStaysWithIt() {
        let timeline = Timeline()
        timeline.hold(at: 0.9)
        timeline.stretch(to: 20 * 3600)
        timeline.settle()
        #expect(timeline.span == .day && !timeline.isPast)
    }

    /// Reaching now used to stop a moment short of it, and count as the past.
    @Test func zoomingOutPastNowFollowsIt() {
        let timeline = Timeline(), now = Date.now
        timeline.first = { now - 100 * 3600 }
        timeline.span = .hour
        timeline.pan(by: -300)
        timeline.hold(at: 0.5)
        timeline.stretch(to: 24 * 3600)
        #expect(!timeline.isPast)
        timeline.settle()
        #expect(!timeline.isPast && timeline.span == .day)
        // Barely pinched.
        timeline.hold(at: 0.5)
        timeline.stretch(to: 23 * 3600)
        timeline.settle()
        #expect(!timeline.isPast)
    }

    @Test func lookingCloserAtTheRecentPastStaysThere() throws {
        let timeline = Timeline(), now = Date.now
        timeline.first = { now - 100 * 3600 }
        timeline.span = .day
        timeline.pan(by: -600)
        timeline.hold(at: 0.9)
        timeline.stretch(to: 23.9 * 3600)
        #expect(timeline.isPast)
    }

    /// Opening the first run centers it, so there's already time before it on screen.
    @Test func pinchingBeforeTheFirstRunDoesNotJumpForward() throws {
        let timeline = Timeline(), now = Date.now
        timeline.first = { now - 40 * 3600 }
        timeline.span = .day
        timeline.end(at: now - 28 * 3600)
        timeline.hold(at: 0.5)
        timeline.stretch(to: 23 * 3600)
        #expect(abs(try #require(timeline.until).timeIntervalSince(now - 28.5 * 3600)) < 2)
    }

    /// Little enough can be loaded that nothing earlier can be scrolled to, and what you touched must still stay in sight.
    @Test func lookingCloserAtTheEarlierPartOfAShortHistoryLeavesNow() throws {
        let timeline = Timeline(), now = Date.now, moment = now - 90 * 60
        timeline.first = { now - 2 * 3600 }
        timeline.hold(at: 0.75, end: 0.95)
        timeline.aim(at: .hour)
        timeline.settle()
        let to = try #require(timeline.until)
        #expect(timeline.span == .hour && to > moment && to - 3600 < moment)
    }

    /// Otherwise you could end up looking at hours nobody knows anything about, with no way to scroll out of them.
    @Test func pinchingStopsAtTheFirstRunThatsLoaded() throws {
        let timeline = Timeline(), now = Date.now
        timeline.first = { now - 40 * 3600 }
        timeline.span = .hour
        timeline.pan(by: -100 * 3600)
        #expect(abs(try #require(timeline.until).timeIntervalSince(now - 39 * 3600)) < 2)
        timeline.hold(at: 0.9)
        timeline.stretch(to: 24 * 3600)
        timeline.settle()
        #expect(abs(try #require(timeline.until).timeIntervalSince(now - 16 * 3600)) < 2)
    }

    @Test func answeringWhatTheMonitorLedToGoesBackToIt() async throws {
        let (store, _, _) = await open()
        let state = WindowState(store: store), asked = try #require(store.snapshot.questions.first)
        state.start(at: .monitor)
        state.span = .day
        state.open(asked)
        let settled = state.settled
        choose(store)
        try await settle(store)
        #expect(state.page == .monitor && state.span == .day && state.settled == settled && state.steps.count == 1)
    }

    /// Short runs are a few points wide, so a finger can mean several.
    @Test func aTouchFindsEveryRunUnderTheFinger() {
        var snapshot = Snapshot()
        let runs = [("a", 0.0), ("b", 60), ("c", 1800)].map { Session(id: $0.0, agentId: "api", status: "completed", createdAt: t0 + $0.1, finishedAt: t0 + $0.1 + 5) }
        snapshot.runs = ["api": runs]
        let axis = Axis(from: t0 - 1800, to: t0 + 1800 + 1800, width: 360), row = ScoreRow(agent: "api"), track = Track(snapshot, agent: "api", now: t0 + 3600)
        let x = axis.x(t0 + 62)
        #expect(ScoreMark.near(CGPoint(x: x, y: 2), row, axis, track, reach: 9) == [.run("b"), .run("a")])
        #expect(ScoreMark.near(CGPoint(x: axis.x(t0 + 900), y: 20), row, axis, track, reach: 9).isEmpty)
    }

    /// SwiftUI can hand back a screen it kept from before you settled what was selected.
    @Test func goingBackShowsTheScreenAsItIsNow() async {
        let daemon = Daemon(["q1", "q2"]), store = Store(api: daemon), state = WindowState(store: store)
        await store.refresh()
        state.show(store.snapshot.items.first)
        state.open(routine: "nightly", of: "api")
        let kept = state.steps[state.steps.count - 2]
        store.sendNow([Decision(item: store.snapshot.items[0], action: .answer("Yes"), typed: false)])
        for _ in 0..<200 where !store.pending.isEmpty { try? await Task.sleep(for: .milliseconds(5)) }
        #expect(state.selected == "question:q2")
        state.pop(to: kept)
        #expect(state.page == .definition && state.routine == nil && state.selected == "question:q2")
    }

    /// Starting it again would make a second thread.
    @Test func aThreadCutOffWhileStartingSaysItMayExist() async throws {
        let daemon = Daemon(["q1"]), store = Store(api: daemon)
        await store.refresh()
        await daemon.slow(.milliseconds(200))
        store.drafts[Store.newThread] = "Tidy up"
        async let started = store.startThread("api", "Tidy up")
        try await Task.sleep(for: .milliseconds(30))
        let next = Store(api: daemon)
        next.restore(store.unfinished)
        #expect(next.drafts[Store.newThread] == "Tidy up")
        #expect(next.problems[Store.newThread]?.text.contains("may have been sent") == true)
        _ = await started
        #expect(store.unfinished.isEmpty)
    }

    /// A phone suspends the app mid-load, and that load fails only after you're back and have answered something.
    @Test func aLoadFromBeforeYouLeftCannotCancelAnAnswer() async throws {
        let daemon = Daemon(["q1"]), store = Store(api: daemon, undoDelay: .seconds(60))
        await store.refresh()
        await daemon.slowLists(.milliseconds(80))
        async let old: Void = store.refresh()
        try await Task.sleep(for: .milliseconds(20))
        store.stop()
        choose(store)
        await daemon.stop(true)
        await old
        #expect(store.offline == nil && store.pending.count == 1)
    }

    @Test func aDeletedAgentLeavesNoScreenToGoBackTo() async {
        let daemon = Daemon(["q1"]), store = Store(api: daemon), state = WindowState(store: store)
        await daemon.employ(["api", "web"])
        await store.refresh()
        state.show(store.snapshot.items.first)
        state.openDefinition(of: "web")
        state.open(Session(id: "s1", agentId: "api", status: "completed", createdAt: t0, finishedAt: t0 + 5))
        #expect(state.steps.map(\.place.agent) == ["api", "web", "api"])
        await daemon.employ(["api"])
        await store.refresh()
        #expect(state.steps.map(\.place.agent) == ["api", "api"])
        state.pop(to: state.steps[0])
        #expect(state.page == .work && state.opened == nil && state.selected == "question:q1")
    }

    /// A folded phone turns to what you went to, but not because of news or going back.
    @Test func onlyGoingSomewhereCountsAsAMove() async {
        let daemon = Daemon(["q1"]), store = Store(api: daemon), state = WindowState(store: store)
        await store.refresh()
        await store.refresh()
        #expect(state.moves == 0)
        state.show(store.snapshot.items.first)
        state.open(routine: "nightly", of: "api")
        #expect(state.moves == 2)
        state.pop(to: state.steps[0])
        #expect(state.moves == 2)
    }

    /// iOS can close the app while an answer waits, and the text would be lost with it.
    @Test func whatWasLeftUnfinishedSurvivesClosingTheApp() async throws {
        let daemon = Daemon(["q1", "q2"]), store = Store(api: daemon, undoDelay: .seconds(60))
        await store.refresh()
        #expect(store.unfinished.isEmpty)
        store.decide(Decision(item: store.snapshot.items[0], action: .answer("Keep it"), typed: true))
        store.replyDrafts["thread:t"] = "Half a reply"
        let left = try JSONDecoder().decode(Store.Unfinished.self, from: JSONEncoder().encode(store.unfinished))
        let next = Store(api: daemon)
        next.restore(left)
        #expect(next.drafts == ["question:q1": "Keep it"] && next.replyDrafts == ["thread:t": "Half a reply"])
        #expect(next.notices["question:q1"]?.text.contains("may have been sent") == true)
        #expect(next.pending.isEmpty)
    }

    @Test func aLoginLinkIsReadOnlyFromWhereItIsSafe() {
        #expect(SignIn.read(" https://mac.example.ts.net/auth?nonce=abc\n") == SignIn.Link(origin: URL(string: "https://mac.example.ts.net")!, nonce: "abc", isLocal: false))
        #expect(SignIn.read("http://127.0.0.1:7533/auth?nonce=abc")?.isLocal == true)
        for bad in ["http://mac.example.ts.net/auth?nonce=abc", "https://mac.example.ts.net/auth", "https://mac.example.ts.net/login?nonce=abc",
                    "https://me:pw@mac.example.ts.net/auth?nonce=abc", "http://127.0.0.1.example.com/auth?nonce=abc", "nonsense"] { #expect(SignIn.read(bad) == nil, "\(bad)") }
    }

    @Test func signingInKeepsOnlyTheSession() throws {
        let origin = URL(string: "https://mac.example.ts.net")!
        func reply(_ status: Int, _ cookie: String?) -> HTTPURLResponse? { HTTPURLResponse(url: origin, statusCode: status, httpVersion: nil, headerFields: cookie.map { ["Set-Cookie": $0] }) }
        #expect(try SignIn.secret(in: reply(303, "fleet_session=s3cret; Path=/; HttpOnly; Secure; SameSite=Strict"), from: origin) == "s3cret")
        #expect(throws: FleetError.self) { try SignIn.secret(in: reply(303, "other=1; Path=/"), from: origin) }
        #expect(throws: FleetError.self) { try SignIn.secret(in: reply(200, "fleet_session=s3cret; Path=/"), from: origin) }
        #expect(throws: FleetError.self) { try SignIn.secret(in: reply(401, nil), from: origin) }
    }

    @Test func aLoginFleetNoLongerAcceptsSignsYouOut() async {
        let daemon = Daemon(["q1"]), store = Store(api: daemon)
        await store.refresh()
        #expect(!store.signedOut)
        await daemon.refuse(.refused(status: 401, message: "invalid session"))
        store.drafts["question:q1"] = "Half an answer"
        await store.refresh()
        #expect(store.signedOut)
        store.signIn()
        #expect(!store.signedOut && store.drafts["question:q1"] == "Half an answer")
        store.stop()
    }

    @Test func aNotificationComesBeforeTheFirstItem() async {
        let store = Store(api: Daemon(["a", "b"])), state = WindowState(store: store)
        store.onQuestions = { open, _ in state.show(open.last.map { .question($0) }) }
        await store.refresh()
        #expect(state.selected == "question:b" && !state.canGoBack)
    }

    @Test func aStartedThreadOpensUnlessYouHaveGoneElsewhere() async throws {
        let (store, daemon, _) = await open()
        let state = WindowState(store: store)
        state.show(started: "thr_1")
        await daemon.started("One")
        await store.refresh()
        #expect(state.selected == "thread:thr_1")
        state.show(started: "thr_2")
        state.visit(.ops)
        await daemon.started("Two")
        await store.refresh()
        #expect(state.page == .ops && state.selected == "thread:thr_1")

        await daemon.slow(.milliseconds(40))
        store.drafts[Store.newThread] = "Three"
        async let sent: Void = state.start(store.snapshot.agents[0])
        try await Task.sleep(for: .milliseconds(10))
        state.visit(.spend) // before Fleet has answered
        await sent
        #expect(await daemon.threads.count == 3 && state.page == .spend && state.selected == "thread:thr_1")
    }

    /// Fleet's lists can stay the same while a conversation moves on. One that's covered can wait.
    @Test func theConversationLoadsOnlyWhileYouCanSeeIt() async throws {
        let (store, daemon, _) = await open([])
        await daemon.started("One")
        await store.refresh()
        let state = WindowState(store: store)
        func reads() async throws -> Int { try await Task.sleep(for: .milliseconds(20)); return await daemon.reads }
        #expect(try await reads() == 0)
        state.isOpen = true
        #expect(try await reads() == 1)
        await store.refresh() // which brings nothing new
        #expect(try await reads() == 2)
        state.visit(.spend)
        await store.refresh()
        #expect(try await reads() == 2)
        state.back()
        #expect(try await reads() == 3)
    }

    /// Reading about last night can't lose your place, and can't hide work that's going on now.
    @Test func thePastStaysPutUntilYouLeaveIt() async throws {
        let (store, daemon, _) = await open()
        let old = Date.now.addingTimeInterval(-40 * 3600).formatted(Date.ISO8601FormatStyle(includingFractionalSeconds: true)), recent = Date.now.addingTimeInterval(-600).formatted(Date.ISO8601FormatStyle(includingFractionalSeconds: true))
        await daemon.run("""
        [{"id": "new", "agent_id": "api", "trigger": "manual", "status": "completed", "created_at": "\(recent)", "finished_at": "\(recent)"},
         {"id": "old", "agent_id": "api", "trigger": "manual", "status": "failed", "created_at": "\(old)", "finished_at": "\(old)"}]
        """)
        await store.refresh()
        let state = WindowState(store: store), hour = 3600.0
        state.span = .sixHours
        state.pan(by: -hour)
        let night = try #require(state.until)
        #expect(abs(night.timeIntervalSinceNow + hour) < 5)
        state.pick(try #require(store.snapshot.runs["api"]?.last))
        #expect(state.until == night)
        state.back()
        #expect(state.opened == nil && state.until == night) // only the run closes
        state.visit(.definition)
        state.back()
        #expect(state.until == night)
        state.back()
        #expect(state.until == nil)

        state.pan(by: -1000 * hour) // stops at the first run, 40 hours ago
        let first = try #require(state.until)
        #expect(abs(first.timeIntervalSinceNow + 34 * hour) < 5)
        state.pan(by: 34 * hour - 60)
        #expect(state.until == nil) // catches on now
        state.step(-2)
        let around = try #require(state.until)
        #expect(state.opened?.id == "old" && abs(around.timeIntervalSinceNow + 37 * hour) < 5)
        state.pan(by: -60)
        #expect(state.until == around) // already as early as it goes, so it doesn't jump forward
        state.visit(.definition)
        state.span = .hour
        state.back()
        #expect(state.until == around && state.span == .sixHours)
        state.followNow()
        #expect(state.until == nil && state.opened?.id == "old")
        state.pan(by: -hour)
        state.showActivity()
        #expect(state.until == nil && state.opened == nil)

        let long = Date.now.addingTimeInterval(-8 * hour)
        state.open(Session(id: "long", agentId: "api", status: "running", createdAt: long, startedAt: long))
        #expect(state.until == nil) // it's on screen, though it started before
    }

    /// A near miss used to switch agents, and a question's diamond opened the run beneath it.
    @Test func aClickOpensOnlyWhatItTouches() {
        let run = Session(id: "s", agentId: "api", status: "running", createdAt: t0, startedAt: t0)
        let done = Session(id: "d", agentId: "web", status: "failed", createdAt: t0 + 1800, startedAt: t0 + 1800, finishedAt: t0 + 1810)
        let asked = Question(id: "q", sessionId: "s", agentId: "api", body: "?", createdAt: t0 + 900)
        let snapshot = Snapshot(questions: [asked], agents: [Agent(name: "api"), Agent(name: "web")], sessions: [run, done])
        let rows = [ScoreRow(agent: "api"), ScoreRow(agent: "web")]
        // One point is ten seconds.
        let axis = Axis(from: t0 - 600, to: t0 + 3000, width: 360), now = t0 + 3000
        func track(_ row: ScoreRow) -> Track { Track(snapshot, agent: row.agent, routine: row.routine, now: now) }
        func at(_ x: Double, _ y: Double) -> ScoreMark? { ScoreMark.at(CGPoint(x: x, y: y), rows, axis, track)?.mark }
        #expect(at(100, 20) == .run("s"))
        #expect(at(145, 20) == .question("q")) // over the run, where the diamond is
        #expect(at(300, 20) == .question("q"))
        #expect(at(20, 20) == nil)
        #expect(at(100, 2) == nil) // in the track, but above the mark
        #expect(at(236, 60) == .run("d")) // a four-point mark, just missed
        #expect(at(252, 60) == .run("d")) // its failure mark
        #expect(at(228, 60) == nil && at(264, 60) == nil)
        // Two that end together, of which only the first failed.
        let ended = [done, Session(id: "ok", agentId: "web", status: "completed", createdAt: t0 + 1700, startedAt: t0 + 1700, finishedAt: t0 + 1810)]
        let both = Track(Snapshot(agents: [Agent(name: "web")], sessions: ended), agent: "web", now: now)
        #expect(both.clips.filter(\.failed).map(\.run) == ["d"])
        let earlier = Axis(from: t0 - 7200, to: t0 - 3600, width: 360)
        #expect(ScoreMark.at(CGPoint(x: 359, y: 20), rows, earlier, track) == nil)
    }

    /// Letting go returns to now, so what a drag shows has to be the past alone.
    @Test func scrubbingFindsWhatWasHappening() {
        let short = Session(id: "short", agentId: "api", status: "completed", createdAt: t0, startedAt: t0, finishedAt: t0 + 10)
        let long = Session(id: "long", agentId: "api", status: "running", createdAt: t0 + 600, startedAt: t0 + 600)
        let inside = Session(id: "inside", agentId: "api", status: "completed", createdAt: t0 + 900, startedAt: t0 + 900, finishedAt: t0 + 1200)
        var ops = Agent(name: "ops")
        ops.kind = "ops"
        let snapshot = Snapshot(questions: [Question(id: "q", sessionId: "long", agentId: "api", body: "?", createdAt: t0 + 1500)],
                                agents: [ops, Agent(name: "api")], sessions: [short, long, inside])
        let now = t0 + 3000, track = Track(snapshot, agent: "api", now: now)
        #expect(track.run(at: t0 + 40, slack: 60) == "short")
        #expect(track.run(at: t0 + 300, slack: 60) == nil)
        #expect(track.run(at: t0 + 1000, slack: 60) == "inside")
        #expect(track.run(at: t0 + 1300, slack: 60) == "long")
        let failed = Session(id: "failed", agentId: "web", status: "failed", createdAt: t0, startedAt: t0, finishedAt: t0 + 10)
        #expect(Track(Snapshot(sessions: [failed]), agent: "web", now: now).run(at: t0 + 100, slack: 10, tail: 90) == "failed")
        #expect(LaneState(snapshot, agent: "api", at: t0 + 300, run: nil).text == "Not running")
        #expect(LaneState(snapshot, agent: "api", at: t0 + 1000, run: "inside").text == "Manual run")
        #expect(LaneState(snapshot, agent: "api", at: t0 + 1600, run: "long").tone == .waiting)
        #expect(snapshot.lanes == ["api", "ops"])
    }

    /// One of them takes another's place, so Escape never leads from one to the next.
    @Test func thePagesAboutEveryAgentAreOneSwitch() async {
        let (store, _, _) = await open()
        let state = WindowState(store: store)
        state.openDefinition(of: "api")
        for page in [Page.summary, .spend, .ops, .ops] { state.choose(page); #expect(state.page == page) }
        state.back()
        #expect(state.page == .definition && state.lane == "api")
        state.choose(.summary)
        state.choose(.work) // past the agent, to the threads
        #expect(state.page == .work)
        state.goBack()
        #expect(state.page == .summary)
        state.toggleOps(thread: "thr_1")
        state.choose(.ops) // widens to everything
        #expect(state.page == .ops && state.opsThread == nil)
        // An agent opened from one of them isn't a way back to it once you've picked another.
        state.choose(.work)
        state.choose(.summary)
        state.openDefinition(of: "api")
        state.choose(.spend)
        state.choose(.summary)
        state.toggleOps()
        state.back()
        #expect(state.page == .work)
    }

    /// Its form would otherwise still take ⌘↩ and Escape from out of sight.
    @Test func leavingOpsClosesACorrection() async {
        let (store, _, _) = await open()
        let state = WindowState(store: store)
        state.toggleOps(thread: "thr_1")
        state.correcting = 7
        state.toggleOps() // widens to everything
        #expect(state.page == .ops && state.opsThread == nil && state.correcting == nil)
        state.correcting = 7
        var sent = 0
        state.submits.append((UUID(), nil, { sent += 1 }))
        state.overlay = .search // covers the form
        state.submit?()
        #expect(sent == 0)
        state.overlay = nil
        state.submit?()
        #expect(sent == 1)
        state.turn(to: "api")
        state.openDefinition(of: "ops")
        #expect(state.lane == "ops" && state.keeps(.ops)) // so its filters are there when you come back
        state.back()
        #expect(state.page == .ops && state.lane == "api")
        state.toggleOps()
        #expect(state.page == .work && state.correcting == nil)
    }

    /// Fleet saves the thread first, so saying only that it failed would invite a duplicate.
    @Test func aThreadThatFailedToStartSaysItMayExist() async {
        let (store, daemon, _) = await open()
        await daemon.fail(.refused(status: 422, message: "The folder is missing"), saving: true)
        #expect(await store.startThread("api", "Clean up") == nil)
        #expect(store.problems[Store.newThread]?.text.contains("may have saved the thread") == true)
        #expect(store.failures == 1)
        #expect(store.isSending == false)
    }

    @Test func undoSendsNothingAndRestoresWhatWasTyped() async throws {
        let (store, daemon, _) = await open()
        choose(store, "Only on staging", typed: true)
        store.undoLatest()
        try await Task.sleep(for: .milliseconds(120))
        #expect(await daemon.posts.isEmpty)
        #expect(store.drafts["question:a"] == "Only on staging")
    }

    @Test func changingYourMindSendsOnlyTheLastChoice() async throws {
        let (store, daemon, _) = await open()
        choose(store, "Yes")
        choose(store, "No")
        try await settle(store)
        #expect(await daemon.posts.count == 1)
        #expect(await daemon.answer("a") == "No")
    }

    @Test func sleepingThroughTheDelaySendsNothing() async throws {
        let (store, daemon, clock) = await open()
        choose(store)
        clock.now += 600
        try await settle(store)
        #expect(await daemon.posts.isEmpty)
        #expect(store.notices["question:a"]?.bad == true)
    }

    @Test func answeredElsewhereCancelsAndKeepsTheQuestionOnScreen() async throws {
        let (store, daemon, _) = await open(delay: .seconds(5))
        let state = WindowState(store: store)
        choose(store, "Mine", typed: true)
        await daemon.answerElsewhere("a", "Theirs")
        await store.refresh()
        #expect(store.pending.isEmpty)
        #expect(await daemon.posts.isEmpty)
        #expect(store.drafts["question:a"] == "Mine")
        // Moving on by itself could put the next question under the pointer.
        #expect(state.selected == "question:a")
        #expect(state.selectionGone)
    }

    @Test func aLostReplyIsCheckedAndNeverSentAgain() async throws {
        let (store, daemon, _) = await open()
        let state = WindowState(store: store)
        await daemon.fail(.unclear("timed out"), saving: true)
        choose(store)
        try await settle(store)
        #expect(await daemon.posts.count == 1)
        #expect(store.notices["question:a"] == nil) // Fleet had saved it
        #expect(state.selected == "question:b")

        await daemon.fail(.unclear("timed out"))
        choose(store, "Typed", typed: true)
        try await settle(store)
        #expect(await daemon.posts.count == 2)
        #expect(store.notices["question:b"]?.bad == true)
        #expect(store.drafts["question:b"] == "Typed")
    }

    @Test func aConflictAfterTheAnswerWasSavedCountsAsSent() async throws {
        let (store, daemon, _) = await open()
        await daemon.fail(.refused(status: 409, message: "no free slot"), saving: true)
        choose(store)
        try await settle(store)
        #expect(store.notices["question:a"] == nil)
        #expect(store.failures == 0)
    }

    @Test func aReplyThatMayHaveBeenSavedKeepsItsTextAndSaysSo() async throws {
        let (store, daemon, _) = await open()
        await daemon.fail(.refused(status: 409, message: "no free slot"))
        store.replyDrafts["thread:t"] = "Try again"
        await store.reply(to: "t", item: "thread:t", "Try again")
        #expect(store.replyDrafts["thread:t"] == "Try again")
        #expect(store.replyNotices["thread:t"]?.text == "no free slot\nFleet may have saved this reply, so check the conversation before sending again.")
        #expect(store.failures == 1)
        #expect(await daemon.posts.count == 1)
    }

    @Test func sendingBeforeQuitStaysBusyUntilEveryAnswerIsSaved() async throws {
        let (store, daemon, _) = await open()
        await daemon.slow(.milliseconds(60))
        store.sendNow(store.snapshot.items.map { Decision(item: $0, action: .answer("Yes")) })
        #expect(store.isSending)
        for _ in 0..<200 where store.isSending { try await Task.sleep(for: .milliseconds(5)) }
        #expect(await daemon.answer("a") == "Yes")
        #expect(await daemon.answer("b") == "Yes")
        #expect(await daemon.posts.count == 2)
        #expect(store.failures == 0)
    }

    @Test func onlyQuestionsAskedAfterLaunchAreNew() async throws {
        let daemon = Daemon(["a"])
        let store = Store(api: daemon)
        var new: [[String]] = []
        store.onQuestions = { new.append($1.map(\.id)) }
        await store.refresh()
        await store.refresh()
        #expect(new == [[]])
        await daemon.ask("b")
        await store.refresh()
        #expect(new == [[], ["b"]])
    }
}

extension Daemon {
    fileprivate func started(_ text: String, by agent: String = "api") { threads.append(text); starter = agent }
    fileprivate func ask(_ id: String) { questions[id] = ("Question \(id)?", nil) }
}

struct RuleTests {
    @Test func schedulesReadAsWordsOnlyWhenTheWordsAreExact() {
        #expect(describe(schedule: "*/30 * * * *") == "Every 30 minutes")
        #expect(describe(schedule: "0 9 * * 1-5") == "Weekdays at 09:00")
        #expect(describe(schedule: "15 */4 * * *") == "Every 4 hours at :15")
        #expect(describe(schedule: "5 8,20 * * 0") == "Sundays at 08:05, 20:05")
        // Not evenly spaced, or limited to some hours or dates.
        #expect(describe(schedule: "40 9 * * SUN") == "Sundays at 09:40")
        #expect(describe(schedule: "0 9 * * MON,3") == "Mon, Wed at 09:00")
        #expect(describe(schedule: "0 9 1 * *") == "Day 1 of each month at 09:00")
        for odd in ["*/45 * * * *", "0 9-17 * * *", "0 */5 * * *", "0 9 1 * 1", "0 9 1,15 * *", "0 9 * * 2-4", "0 9 * JAN *"] { #expect(describe(schedule: odd) == odd) }
    }

    /// Two menu items with the same keys leave one of them dead.
    @Test func skippedChecksNeverPassForWork() {
        func run(_ id: String, _ status: String, _ at: Double, outcome: String? = nil) -> Session {
            Session(id: id, agentId: "ops", routineId: "review", status: status, outcome: outcome, createdAt: t0 + at, startedAt: t0 + at, finishedAt: t0 + at + (status == "skipped" ? 0 : 60))
        }
        let all = [run("failed", "failed", 0), run("quiet", "skipped", 300), run("blocked", "skipped", 200, outcome: "blocked")]
        let snapshot = Snapshot(agents: [Agent(name: "ops")], sessions: Array(all.prefix(2)))
        // A check that found nothing a few minutes later mustn't hide the failure.
        #expect(Standing(snapshot, agent: "ops", now: t0 + 400) == .failed(all[0]))
        let track = Track(snapshot, agent: "ops", now: t0 + 400)
        #expect(track.clips.map(\.run) == ["failed"] && track.skips.map(\.run) == ["quiet"])
        #expect(snapshot.session("quiet", of: "ops") == all[1])
        // One that found a problem counts like any other run.
        #expect(Snapshot(sessions: all).runs["ops"]?.map(\.id) == ["failed", "blocked"])
    }

    @Test func tellsYouOncePerIncident() {
        func run(_ id: String, _ status: String, _ at: Double) -> Session { Session(id: id, agentId: "api", status: status, createdAt: t0 + at, startedAt: t0 + at, finishedAt: status == "running" ? nil : t0 + at + 5) }
        func snap(_ runs: [Session]) -> Snapshot { Snapshot(agents: [Agent(name: "api")], sessions: runs) }
        let good = run("a", "completed", 0), bad = run("b", "failed", 10), worse = run("c", "failed", 30)
        var incidents = Incidents()
        #expect(incidents.update(snap([good])).isEmpty)
        #expect(incidents.update(snap([good, bad])).map(\.id) == ["failure:api::"])
        // Trying again, and failing again, is the same incident.
        #expect(incidents.update(snap([good, bad, run("c", "running", 30)])).isEmpty)
        #expect(incidents.update(snap([good, bad, worse])).isEmpty)
        #expect(incidents.update(snap([good, bad, worse, run("d", "completed", 50)])).isEmpty)
        #expect(incidents.open.isEmpty)
        #expect(incidents.update(snap([good, run("e", "failed", 70)])).count == 1)
        // Another routine's failure is news, though the agent has one open already.
        var both = Incidents(), audit = run("f", "failed", 80)
        audit.routineId = "audit"
        _ = both.update(snap([good]))
        #expect(both.update(snap([good, bad])).count == 1)
        #expect(both.update(snap([good, bad, audit])).map(\.id) == ["failure:api::audit"])
        // What was already wrong at launch isn't news.
        var late = Incidents()
        #expect(late.update(snap([bad])).isEmpty && late.open.count == 1)
    }

    @Test func eachRoutineIsItsOwnIncident() throws {
        func work(_ routine: String, _ session: String) -> String { #"{"kind":"outcome","key":"\#(session)","state":"blocked","detail":"","agent":"api","routine":"\#(routine)","revision":1,"session":"\#(session)"}"# }
        func snap(_ items: [String]) throws -> Snapshot { Snapshot([], [], [Agent(name: "api")], [], [], try Client.decode(Data("[\(items.joined(separator: ","))]".utf8))) }
        var incidents = Incidents()
        _ = incidents.update(try snap([]))
        #expect(incidents.update(try snap([work("sync", "s1")])).count == 1)
        // The next run of the same routine is the same trouble. Another routine's isn't.
        #expect(incidents.update(try snap([work("sync", "s2")])).isEmpty)
        let new = incidents.update(try snap([work("sync", "s2"), work("audit", "s3")]))
        #expect(new.count == 1 && new.first?.fleetTells == false)
    }

    @Test func aSummaryIsTakenApartWithoutLosingAnything() {
        let page = SummaryPage("Two fixes are ready.\n\n## Needs you\n\n- **web** asks about `a`.\n- The website is slow.\n\n## Finished\n\n- **api** shipped.\n  - With a detail\n\n## Odd one\n\nJust words.", agents: ["web", "api"])
        #expect(page.headline == "Two fixes are ready." && page.sections.map(\.kind) == [.needsYou, .finished, .other])
        #expect(page.sections[0].items.map(\.agent) == ["web", nil])
        #expect(page.sections[1].items.map(\.text) == ["**api** shipped.\n• With a detail"])
        // What follows the first sentence closely, and a heading with nothing under it, both stay.
        let tight = SummaryPage("A quiet day.\n- **api** needs approval.\n\n## No failures", agents: ["api"])
        #expect(tight.headline == "A quiet day." && tight.sections.map(\.title) == ["", "No failures"] && tight.sections[0].items.first?.agent == "api")
        #expect(SummaryPage("# All checks passed", agents: []).headline == "All checks passed")
        #expect(SummaryPage("# Daily summary\n\nIt went well.", agents: []).headline == "It went well.")
        #expect(SummaryPage("```\ncode\n```", agents: []).sections.first?.text.contains("code") == true)
        #expect(page.sections[2].items.map(\.text) == ["Just words."])
        let long = SummaryPage("It went well. " + String(repeating: "More of it. ", count: 20), agents: [])
        #expect(long.headline == "It went well." && long.rest.hasPrefix("More of it."))
        let bare = SummaryPage("- One\n- Two", agents: [])
        #expect(bare.headline.isEmpty && bare.sections.first?.items.count == 2)
    }

    /// The summary is from this morning, so what an agent waits for now can be something else.
    @Test func aSummaryItemOpensOnlyWhatItIsAbout() {
        func question(_ id: String, _ body: String) -> Item { .question(Question(id: id, sessionId: nil, agentId: "web", status: "pending", body: body, options: [], createdAt: t0)) }
        let tests = question("1", "Two checkout tests fail on main. Fix them here?"), image = question("2", "Upgrade the image library again?")
        let match = { (text: String, agent: String?) in SummaryPage.match(SummaryPage.Item(text: text, agent: agent), [tests, image])?.id }
        #expect(match("**web** asks about two checkout tests that fail.", "web") == tests.id)
        #expect(match("The image library upgrade failed twice.", nil) == image.id)
        #expect(match("**web** wants to change the login page.", "web") == nil)
        #expect(match("**api** has checkout tests that fail.", "api") == nil)
    }

    /// Each message is told once, and not one that a failure's own notification covers.
    @Test @MainActor func onlyNewMessagesAreTold() async {
        func update(_ id: String, _ source: String, run: String? = nil) -> String {
            #"{"id":"\#(id)","session_id":\#(run.map { "\"\($0)\"" } ?? "null"),"agent_id":"api","source":"\#(source)","body":"b","created_at":"2026-12-22T10:00:00.000Z"}"#
        }
        let daemon = Daemon([]), store = Store(api: daemon)
        var told: [[String]] = []
        store.onUpdates = { told.append($0.map(\.id)) }
        // A Fleet that doesn't list messages yet, then one that does.
        await store.refresh()
        await daemon.tell([update("old", "agent")])
        await store.refresh()
        await daemon.run(#"[{"id":"run","agent_id":"api","trigger":"schedule","status":"failed","created_at":"2026-12-22T09:00:00.000Z","finished_at":"2026-12-22T09:01:00.000Z"}]"#)
        await daemon.tell([update("unread", "summary"), update("failed", "daemon", run: "run"), update("ops", "watchdog"), update("new", "agent", run: "run"), update("old", "agent")])
        await store.refresh()
        #expect(told == [[], [], ["new", "ops"]])
        // It's no longer one of the last day's, and comes back when nothing is new.
        await daemon.tell([update("new", "agent")])
        await daemon.summarize()
        await store.refresh()
        await daemon.tell([update("unread2", "summary"), update("new", "agent")])
        await store.refresh()
        #expect(told.suffix(2) == [[], ["unread2"]])
        // You read the summary while Fleet was away, so its reminder is late.
        await daemon.stop(true)
        await store.refresh()
        await store.read(store.summary!)
        await daemon.stop(false)
        await daemon.tell([update("unread3", "summary"), update("last", "agent")])
        await store.refresh()
        #expect(told.last == ["last"])
    }

    /// Another alert about the same agent says nothing about this failure. Fleet cancels runs too, not only you.
    @Test @MainActor func aFailureNothingElseShowsIsTold() async {
        func run(_ id: String, _ status: String, _ minute: Int) -> String {
            #"{"id":"\#(id)","agent_id":"api","trigger":"schedule","status":"\#(status)","created_at":"2026-12-22T09:0\#(minute):00.000Z","finished_at":"2026-12-22T09:0\#(minute):30.000Z"}"#
        }
        func update(_ run: String) -> String {
            #"{"id":"\#(run)","session_id":"\#(run)","agent_id":"api","source":"daemon","body":"b","created_at":"2026-12-22T10:00:00.000Z"}"#
        }
        let daemon = Daemon([]), store = Store(api: daemon)
        var told: [String] = []
        store.onUpdates = { told += $0.map(\.id) }
        await daemon.tell([])
        await store.refresh()
        // The alert is about the latest failure only.
        await daemon.run("[" + [run("first", "failed", 1), run("second", "failed", 2), run("stopped", "cancelled", 0)].joined(separator: ",") + "]")
        await daemon.tell(["second", "first", "stopped"].map(update))
        await store.refresh()
        #expect(told == ["stopped", "first"])
    }

    /// A Fleet that won't take it would otherwise be asked again after every load, which itself causes a load.
    @Test @MainActor func aSummaryThatCannotBeMarkedReadIsTriedOnce() async {
        let daemon = Daemon([]), store = Store(api: daemon)
        await daemon.summarize()
        await store.refresh()
        await store.read(store.summary!)
        for _ in 0..<5 { await store.refresh(); try? await Task.sleep(for: .milliseconds(20)) }
        #expect(await daemon.posts.count == 1)
    }

    @MainActor @Test func undoingAClosureTurnsClosingOffUntilYouAllowItAgain() async throws {
        let daemon = Daemon([]), store = Store(api: daemon, undoDelay: .zero)
        await daemon.letOpsClose()
        await store.refresh()
        let closed = try #require(store.closing?.recent?.first)
        #expect(closed.target == "Queue" && closed.canUndo)
        #expect(await store.undoClosing(closed.id))
        #expect(store.closing?.level == "off" && store.closing?.stoppedBy == 12)
        // It's still listed, but there's nothing left to undo.
        #expect(store.closing?.recent?.map(\.canUndo) == [false])
        let seen = try #require(store.closing)
        // Another undo comes in between the notice and the click, which mustn't count as having seen it.
        await daemon.revise(9)
        await store.refresh()
        #expect(store.closing?.revision == 9)
        #expect(await store.letOpsClose(true, seen: seen))
        #expect(store.closing?.level == "dismiss" && store.closing?.stoppedBy == 0)
        // Fleet can tell whether closing was turned off since this was seen.
        let sent = await daemon.bodies.last
        #expect(sent?["revision"] == JSON.int(4))
        #expect(store.problems.isEmpty)
    }

    @Test func aNotificationReadsWithoutItsMarkdown() {
        #expect(plain("## Two fixes are **ready**\n\nSee [the run](https://example.com) and `main`.") == "Two fixes are ready\nSee the run and main.")
    }

    /// A connection that was just closed could still start a load, which the next one then left everything to.
    @Test @MainActor func aClosedConnectionCannotTakeTheNextOnesLoad() async {
        let store = Store(api: Daemon(["q1"]))
        let old = Task { await store.refresh() }
        old.cancel()
        let new = Task { await store.refresh() }
        await old.value
        await new.value
        #expect(store.loaded && store.snapshot.questions.count == 1)
    }

    /// Something else can have left its load to one whose page you've just closed.
    @Test @MainActor func aLoadThatIsCutOffStillServesWhoeverWaitedForIt() async throws {
        let daemon = Daemon(["q1"]), store = Store(api: daemon)
        await daemon.slowLists(.milliseconds(50))
        let page = Task { await store.refresh() }
        try await Task.sleep(for: .milliseconds(10))
        await store.refresh()
        page.cancel()
        try await Task.sleep(for: .milliseconds(300))
        #expect(store.loaded)
    }

    /// A thread goes on after a run, and later requests aren't what that run was about.
    @Test func aRunShowsOnlyWhatItWasAskedAndSaid() {
        func post(_ id: Int64, _ by: String, _ minutes: Double) -> Post { Post(id: id, authorKind: by == "web" ? "agent" : "operator", authorId: by, kind: "message", body: "", createdAt: t0 + minutes * 60) }
        let run = Session(id: "r", agentId: "web", status: "interrupted", error: "daemon restarted while session was active", createdAt: t0, startedAt: t0, finishedAt: t0 + 600)
        #expect(run.said(in: [post(5, "operator", 20), post(1, "operator", -60), post(2, "web", -50), post(3, "operator", -1), post(4, "web", 5), post(6, "web", 21)]).map(\.id) == [3, 4])
        #expect(run.said(in: [post(1, "operator", -1), post(2, "web", 10.0001), post(3, "operator", 10.0002)]).map(\.id) == [1, 2])
        // A reply can go on with the same run, answered yet or not.
        #expect(run.said(in: [post(1, "operator", -1), post(2, "web", 2), post(3, "operator", 5), post(4, "web", 6), post(5, "operator", 8)]).map(\.id) == [1, 2, 3, 4, 5])
        #expect(run.wasCutShort && !run.failed && run.said.hasPrefix("Fleet restarted"))
    }

    @Test func spendCountsRunsWithoutACostApart() {
        func row(_ day: String, _ agent: String, _ routine: String, cost: Double, tokens: Int64, unpriced: Int = 0) -> Spend.Row {
            Spend.Row(day: day, agentId: agent, routineId: routine, harness: "claude", runs: 1, inputTokens: tokens, outputTokens: 0, costUsd: cost, unpricedRuns: unpriced)
        }
        let spend = Spend(rows: [row("2026-12-23", "web", "", cost: 2, tokens: 10), row("2026-12-22", "ops", "patrol", cost: 0, tokens: 900, unpriced: 1),
                                 row("2026-12-22", "web", "nightly", cost: 3, tokens: 20), row("2026-12-01", "web", "", cost: 99, tokens: 99)], runs: [])
        let days = ["2026-12-22", "2026-12-23"]
        #expect(spend.total(days) == Spend.Total(cost: 5, tokens: 930, runs: 3, unpriced: 1))
        #expect(spend.shares(days, by: .cost).map(\.id) == ["web", "ops"] && spend.shares(days, by: .tokens).map(\.id) == ["ops", "web"])
        #expect(spend.shares(days, by: .cost)[0].parts.map(\.id) == ["nightly", ""])
        #expect([999, 1000, 9_960, 999_600, 62_262_169, 184_783_087].map(short) == ["999", "1.0K", "10K", "1.0M", "62.3M", "185M"])
    }

    @Test func answersTakeTheirPlaceInAThread() throws {
        let json = #"{"thread":{"id":"t","agent_id":"web","title":"T","disposition":"open","revision":1,"created_at":"2026-12-23T10:00:00Z","updated_at":"2026-12-23T10:00:00Z","working":false,"last_failed":false,"needs_you":false,"pending_questions":0,"pending_approvals":0,"post_count":2},"# +
            #""posts":[{"id":1,"author_kind":"operator","author_id":"operator","kind":"message","body":"Go","created_at":"2026-12-23T10:00:00Z"},{"id":2,"author_kind":"agent","author_id":"web","kind":"message","body":"Done","created_at":"2026-12-23T10:30:00Z"}],"# +
            #""settled_questions":[{"agent_id":"web","status":"answered","body":"Sure?","answer":"Yes","created_at":"2026-12-23T10:10:00Z","answered_at":"2026-12-23T10:12:00Z"},{"agent_id":"web","status":"expired","body":"Really?","answer":null,"created_at":"2026-12-23T10:20:00Z","answered_at":null}]}"#
        let talk = try (Client.decode(Data(json.utf8)) as ThreadDetail).talk
        #expect(talk.map(\.body) == ["Go", "Sure?", "Yes", "Really?", "The question closed without an answer.", "Done"])
        #expect(talk.map(\.authorKind) == ["operator", "agent", "operator", "agent", "system", "agent"] && Set(talk.map(\.id)).count == 6)
    }

    @Test func aFullHourKeepsItsFailures() {
        let runs = (0..<40).map { Session(id: "\($0)", agentId: "api", status: $0 == 3 ? "failed" : "completed", createdAt: t0 + Double($0), startedAt: t0 + Double($0), finishedAt: t0 + Double($0) + 1) }
        let crowd = DayCrowd.place(runs, from: t0, width: 600)
        #expect(crowd.cells.count + (crowd.more[0] ?? 0) == 40 && crowd.cells.contains { $0.run.failed })
        #expect(crowd.cells.allSatisfy { $0.box.maxX <= 600 / 25 && $0.box.minY >= 0 })
    }

    @Test func timelineHeightLeavesRoomBelow() {
        let few = Split(content: 200, area: 800, roomy: 310, tight: 240), many = Split(content: 900, area: 800, roomy: 310, tight: 240)
        #expect(few.height(nil) == 200) // every track
        #expect(many.height(nil) == 360) // up to the limit
        #expect(many.height(5) == 80 && many.height(5000) == 560)
        #expect(few.height(5000) == 200) // no gap under the last track
        // Making it taller must never shrink it, however little room there is.
        let tiny = Split(content: 900, area: 460, roomy: 530, tight: 420)
        #expect(tiny.height(5000) >= tiny.height(nil))
        // All the way open stays open when agents are added, and a small window doesn't undo your choice.
        let more = Split(content: 260, area: 800, roomy: 310, tight: 240)
        #expect(more.height(few.choice(200, over: nil)) == 260)
        #expect(tiny.choice(tiny.tallest + 40, over: 500) == 500 && tiny.choice(2000, over: 500) == 500)
    }

    @Test func noTwoShortcutsShareKeys() {
        let keys = Shortcut.allCases.map(\.keys)
        #expect(Set(keys).count == keys.count)
        #expect(Set(Shortcut.groups.flatMap(\.1)) == Set(Shortcut.allCases))
    }

    @Test func aRunReadsAsWhatWasSaidAndDone() throws {
        func event(_ id: Int, _ kind: String, _ text: String, _ payload: String = "null") -> String {
            let payload = payload == "null" ? payload : String(decoding: try! JSONEncoder().encode(payload), as: UTF8.self)
            return #"{"id":\#(id),"seq":\#(id),"kind":"\#(kind)","text":"\#(text)","payload_json":\#(payload),"created_at":"2026-12-22T10:00:00.000Z"}"#
        }
        func tool(_ id: Int, _ name: String, _ input: String) -> String { event(id, "tool", name, #"{"id":"t\#(id)","name":"\#(name)","input":\#(input)}"#) }
        let events = [
            event(1, "trigger", "Long instructions"), event(2, "stdout", "protocol noise"),
            tool(3, "Bash", #"{"command":"go test ./..."}"#), tool(4, "Edit", #"{"file_path":"/work/a.go","new_string":"big"}"#),
            tool(5, "Edit", #"{"file_path":"/work/a.go"}"#), event(6, "assistant", "One test fails."),
            event(7, "tool_result", "exit 1", #"{"tool_use_id":"t3","is_error":true}"#),
        ].joined(separator: ",")
        let record: RunRecord = try Client.decode(Data(#"{"session":{"harness":"claude","workdir":"/work","turns":3,"cost_usd":0.421,"duration_ms":725000},"events":[\#(events)]}"#.utf8))
        let trace = Trace(record)
        #expect(trace.facts == ["claude", "12 min", "3 turns", "$0.42"])
        guard trace.steps.count == 2, case .tools(_, let tools) = trace.steps[0], case .said(_, nil, "One test fails.", _) = trace.steps[1] else {
            Issue.record("Unexpected steps: \(trace.steps)")
            return
        }
        #expect(tools.map(\.target) == ["go test ./...", "a.go", "a.go"])
        // The same file changed twice is one file, and a failure that arrives late still counts.
        #expect(Trace.summary(tools) == "Ran 1 command, changed 1 file")
        #expect(tools.map(\.failed) == [true, false, false])
    }

    @Test func aToolCallShowsWhatCameBackForItAlone() throws {
        let json = #"""
        {"session":{"harness":"claude"},"events":[
         {"id":1,"kind":"tool","text":"Bash","payload_json":"{\"id\":\"a\",\"name\":\"Bash\",\"input\":{\"command\":\"ls /tmp\"}}","created_at":"2026-12-22T10:00:00.000Z"},
         {"id":2,"kind":"tool","text":"Bash","payload_json":"{\"id\":\"b\",\"name\":\"Bash\",\"input\":{\"command\":\"date\"}}","created_at":"2026-12-22T10:00:00.000Z"},
         {"id":3,"kind":"tool_result","text":"","payload_json":"{\"tool_use_id\":\"b\",\"text\":\"Tuesday\",\"chars\":7}","created_at":"2026-12-22T10:00:01.000Z"},
         {"id":4,"kind":"tool_result","text":"","payload_json":"{\"tool_use_id\":\"a\",\"text\":\"one\",\"chars\":9000}","created_at":"2026-12-22T10:00:01.000Z"}]}
        """#
        let record: RunRecord = try Client.decode(Data(json.utf8))
        let first = try #require(ToolDetail(record, "a"))
        #expect(first.input.contains("ls /tmp"))
        #expect(first.result == "one")
        #expect(first.full == 9000)
        #expect(ToolDetail(record, "b")?.full == nil)
        #expect(ToolDetail(record, "missing") == nil)
    }

    /// Agents repeat what strangers wrote, so a link's words can't be trusted to say where it goes.
    @Test func linksSayWhereTheyGo() {
        func shown(_ raw: String) -> [String] { Phrase.parse(raw).map { ($0.isBold ? "b:" : "") + ($0.isCode ? "c:" : "") + $0.text + ($0.link.map { " -> \($0)" } ?? "") } }
        let pull = "https://github.com/acme/gs/pull/528"
        #expect(shown("Merged [#528](\(pull)).") == ["Merged ", "gs#528 -> \(pull)", "."])
        #expect(shown("See \(pull)#issuecomment-9, then (\(pull)).") == ["See ", "gs#528 comment -> \(pull)#issuecomment-9", ", then (", "gs#528 -> \(pull)", ")."])
        #expect(shown("[your bank](https://evil.example/a)") == ["your bank -> https://evil.example/a", " (evil.example/a)"])
        #expect(shown("[#528](https://github.com/acme/gs/pull/52)")[1] == " (gs#52)")
        // Neither opens, and both stay in sight.
        for bad in ["[x](javascript:alert)", "https://github.com@evil.example/a", "http://plain.example", "[x](fleet-run:0a1b2c3d)"] { #expect(shown(bad) == [bad]) }
        #expect(shown("In session 293b480b, not commit 293b480b") == ["In session ", "293b480b -> fleet-run:293b480b", ", not commit 293b480b"])
        // A command stays whole and unlinked, and an odd mark stays as written.
        #expect(shown("**Run `curl \(pull)`** 2 ** 3") == ["b:Run ", "b:c:curl \(pull)", " 2 ** 3"])
    }

    @Test func longParagraphsBreakBetweenSentencesAndLoseNothing() {
        let wall = "Merged v1.2 today. " + String(repeating: "It ran `a. B` for 3.5 s (see x. Y) and passed, e.g. On CI. ", count: 12) + "Done."
        let parts = Block.paragraphs(wall)
        #expect(parts.count > 2 && parts.allSatisfy { $0.count < 420 })
        #expect(parts.joined(separator: " ") == wall)
        #expect(parts.allSatisfy { !$0.hasPrefix("B`") && !$0.hasPrefix("Y)") && !$0.hasPrefix("On CI") })
        #expect(Block.paragraphs("Short. Stays.") == ["Short. Stays."])
    }

    /// A patrol files many entries at once, and anything that isn't filing has to stay in sight.
    @Test func aPatrolsFilingIsOneLine() throws {
        func entry(_ id: Int, _ action: String, _ run: String, _ reason: String = "Patrol", _ more: String = "") throws -> OpsEntry {
            try Client.decode(Data(#"{"id":\#(id),"at":"2026-12-23T19:25:00Z","actor":"ops","action":"\#(action)","reason":"\#(reason)","target":"ops","session":"\#(run)"\#(more)}"#.utf8))
        }
        let all = try [entry(9, "append", "b"), entry(8, "report", "b"), entry(7, "report", "b", "Other"), entry(6, "escalate", "b"), entry(5, "report", "b"), entry(4, "report", "a"), entry(3, "report", "a", "Patrol", #","result":"unconfirmed""#)]
        let groups = OpsGroup.all(all)
        #expect(groups.map { $0.entries.map(\.id) } == [[9, 8, 7], [6], [5], [4], [3]])
        #expect(groups[0].counts == "2 reports, 1 note" && groups[0].reason == "Patrol" && groups[0].reasons.count == 2)
    }

    /// Coloring must never change a command you might copy.
    @Test func coloringCodeKeepsEveryCharacter() {
        let codes = ["dir=$(mktemp -d \"/tmp/a b\"); echo \"${dir}\" # it's done", "if x != 'don\\'t' { run(3.5) } // http://a", "it's `open", "$", ""]
        for code in codes { for language in ["sh", "go", "", "diff", "json"] { #expect(Token.parse(code, language: language).map(\.text).joined() == code) } }
        let shell = Token.parse(codes[0], language: "sh")
        #expect(shell.contains(Token(kind: .string, text: "\"/tmp/a b\"")) && shell.last == Token(kind: .comment, text: "# it's done"))
        #expect(Block.parse("```sh title\nls\n```") == [.code("ls", language: "sh")])
        #expect(Block.parse("---\nname: a\ndescription: b: c\n---\nText") == [.fields([["name", "a"], ["description", "b: c"]]), .text("Text")])
        #expect(Block.parse("---\nText\n---") == [.rule, .text("Text"), .rule])
    }

    @Test func notesReadTablesAndQuotes() {
        #expect(Block.parse("| Step | Time |\n|---|--:|\n| a \\| b | `x|y` |\n\n> one\n> two\n\n---\n| lone") == [
            .table([["Step", "Time"], ["a | b", "`x|y`"]]), .quote("one two"), .rule, .table([["lone"]]),
        ])
    }

    @Test func notesKeepTheirStructure() {
        #expect(Block.parse("# A\n\none\ntwo\n- x\n  more\n  2. y\n```\n# not a heading\n```\nend") == [
            .heading(1, "A"), .text("one two"), .item(depth: 0, mark: "•", "x more"), .item(depth: 1, mark: "2.", "y"),
            .code("# not a heading"), .text("end"),
        ])
        // A chart wherever it's written, and never nothing at all.
        #expect(Block.parse("```metric title=\"Build time\" unit=s target=30\n# old\nMon, 41, cold cache\nTue: 38\nWed 29.5 fixed it\n```\n```metric\nsoon\n```") == [
            .chart(Chart(title: "Build time", unit: "s", target: 30, points: [
                .init(label: "Mon", value: 41, note: "cold cache"), .init(label: "Tue", value: 38), .init(label: "Wed", value: 29.5, note: "fixed it"),
            ])), .code("soon"),
        ])
    }

    @Test func hiddenCharactersInAQuestionAreShown() {
        #expect(clean("rm \u{202E}x\u{1B}[8m\u{200B}") == "rm <U+202E>x␛[8m<U+200B>")
        #expect(clean("one\r\ntwo") == "one\ntwo")
    }

    @Test func findsThePortOnlyAtTheTopLevel() {
        #expect(Endpoint.webPort("bind_host = \"x\"\nweb_port = 7999 # mine\n") == 7999)
        #expect(Endpoint.webPort("[other]\nweb_port = 7999") == nil)
    }

    @Test func trackShowsWorkStoppingWhereItAsked() {
        let run = Session(id: "s", agentId: "api", status: "running", createdAt: t0, startedAt: t0)
        let question = Question(id: "q", sessionId: "s", agentId: "api", body: "?", createdAt: t0 + 60)
        let snapshot = Snapshot(questions: [question], agents: [Agent(name: "api")], sessions: [run])
        let track = Track(snapshot, agent: "api", now: t0 + 600)
        #expect(track.clips.map(\.kind) == [.done, .waiting])
        #expect(track.clips[1].from == t0 + 60 && track.clips[1].to == t0 + 600)
        #expect(track.clips[0].to == t0 + 60)
        #expect(LaneState(snapshot, agent: "api", now: t0 + 600).text == "Waiting 9 min")
    }

    @Test func runsAtTheSameTimeNeverHideEachOther() {
        func run(_ id: String, _ from: Double, _ to: Double) -> Session {
            Session(id: id, agentId: "api", status: "completed", createdAt: t0 + from, startedAt: t0 + from, finishedAt: t0 + to)
        }
        let track = Track(Snapshot(sessions: [run("long", 0, 100), run("inside", 20, 40), run("later", 50, 60), run("alone", 200, 210)]), agent: "api", now: t0 + 300)
        let rows = Dictionary(uniqueKeysWithValues: track.clips.map { ($0.run!, [$0.row, $0.rows]) })
        #expect(rows == ["long": [0, 2], "inside": [1, 2], "later": [1, 2], "alone": [0, 1]])
        let busy = Track(Snapshot(sessions: (0..<6).map { run("\($0)", Double($0), 90) }), agent: "api", now: t0 + 300)
        let bands = busy.clips.map(\.band).sorted { $0.offset < $1.offset }
        #expect(zip(bands, bands.dropFirst()).allSatisfy { $0.offset + $0.height / 2 <= $1.offset - $1.height / 2 })
        #expect(bands.allSatisfy { abs($0.offset) + $0.height / 2 <= 20 })
    }

    @Test func aFailureIsListedOnce() {
        let run = Session(id: "s", agentId: "api", threadId: "t", status: "failed", createdAt: t0, finishedAt: t0 + 5)
        let thread = ThreadSummary(id: "t", agentId: "api", title: "Fix it", updatedAt: t0, lastFailed: true)
        #expect(Snapshot(threads: [thread], agents: [Agent(name: "api")], sessions: [run]).alerts.isEmpty)
        #expect(Snapshot(agents: [Agent(name: "api")], sessions: [run]).alerts.map(\.session) == ["s"])
        #expect(Snapshot(agents: [Agent(name: "api", circuitTripped: true)], sessions: [run]).alerts.map(\.kind) == [.schedule])
    }

    @Test func aClosedThreadNeverAsksForAnything() {
        let review = Review(id: 1, action: "recommend-dismiss", reason: "Done")
        let open = ThreadSummary(id: "t", agentId: "api", title: "Fix it", updatedAt: t0, review: review)
        var closed = open
        closed.disposition = "dismissed"
        #expect(open.needsAttention && open.suggestedClose == "dismissed")
        #expect(!closed.needsAttention && closed.suggestedClose == nil)
        #expect(Snapshot().matches("fix", past: [closed]).count == 1)
        #expect(Snapshot(threads: [open]).matches("fix", past: [closed]).count == 1)
        #expect(Snapshot().matches("", past: [closed]).isEmpty)
    }

    @Test func aFinishedRunWithNoEndTimeDoesNotRunToNow() {
        let run = Session(id: "s", agentId: "api", status: "interrupted", createdAt: t0)
        #expect(run.end(now: t0 + 9999) == t0)
    }

    @Test func closingIsOfferedOnlyForASettledSuggestion() {
        func thread(_ result: String?, working: Bool = false, action: String = "recommend-dismiss") -> ThreadSummary {
            ThreadSummary(id: "t", agentId: "a", title: "T", updatedAt: t0, working: working,
                          review: Review(id: 1, action: action, reason: "r", result: result))
        }
        #expect(thread(nil).suggestedClose == "dismissed")
        #expect(thread(nil, action: "recommend-verify").suggestedClose == "verified")
        #expect(thread(nil, action: "recommend-verify").needsAttention)
        #expect(thread(nil, action: "watching").suggestedClose == nil)
        #expect(thread("failed: x").suggestedClose == nil)
        #expect(thread(nil, working: true).suggestedClose == nil)
    }
}
