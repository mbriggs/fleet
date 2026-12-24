import Foundation
import Testing
@testable import FleetKit

/// The real daemon, for what a stand-in can't tell: whether the apps and Fleet still agree on what they send.
/// bin/verify and `make mac-test` set FLEET_BIN to the build to run.
private final class Fleet: Sendable {
    let home = URL(filePath: "/tmp/fleet-kit-" + UUID().uuidString.prefix(8))
    private let bin: String
    private nonisolated(unsafe) var process = Process()

    init(_ bin: String) async throws { self.bin = bin; try await start() }

    func start() async throws {
        let top = URL(filePath: #filePath).deletingLastPathComponent().appending(path: "../../..").standardizedFileURL
        process = Process()
        process.executableURL = top.appending(path: "bin/test-daemon")
        process.arguments = [home.path]
        process.environment = ProcessInfo.processInfo.environment.merging(["FLEET_BIN": bin]) { $1 }
        (process.standardOutput, process.standardError) = (FileHandle.nullDevice, FileHandle.nullDevice)
        try process.run()
        try await until("Fleet answers") {
            guard process.isRunning else { throw TooLong(description: "Fleet stopped while starting") }
            guard let client = try? client() else { return false }
            return (try? await client.get("/api/health") as Health) != nil
        }
    }

    func stop() { if process.isRunning { process.terminate(); process.waitUntilExit() } }

    /// Without one, the app would go to the Fleet you really use.
    private func port() throws -> UInt16 { try #require(UInt16(String(contentsOf: home.appending(path: "port"), encoding: .utf8).trimmingCharacters(in: .newlines))) }

    func client() throws -> Client {
        let endpoint = try Endpoint.local(environment: ["FLEET_HOME": home.path, "FLEET_PORT": String(port())])
        return Client { endpoint }
    }

    /// The link that `fleet open --remote` prints, except that it leads straight to this Mac.
    func link() async throws -> String {
        struct Reply: Decodable { var nonce: String }
        let reply: Reply = try Client.decode(try await client().post("/api/auth/nonce", [:]))
        return "http://127.0.0.1:\(try port())/auth?nonce=\(reply.nonce)"
    }

    deinit { stop(); try? FileManager.default.removeItem(at: home) }
}

private struct TooLong: Error, CustomStringConvertible { var description: String }

/// Agents take a moment, so this looks again until it's true.
@MainActor private func until(_ what: String, within limit: Duration = .seconds(15), _ isTrue: () async throws -> Bool) async throws {
    let end = ContinuousClock.now + limit
    while try await !isTrue() {
        guard ContinuousClock.now < end else { throw TooLong(description: "Waited too long until " + what) }
        try await Task.sleep(for: .milliseconds(50))
    }
}

private let bin = ProcessInfo.processInfo.environment["FLEET_BIN"]

@Suite(.enabled(if: bin != nil, "FLEET_BIN names no build to test against"))
@MainActor struct DaemonTests {
    private func withFleet(_ test: (Fleet, Store) async throws -> Void) async throws {
        let fleet = try await Fleet(bin!), store = Store(api: try fleet.client(), undoDelay: .zero)
        await store.refresh()
        try #require(store.loaded && store.offline == nil)
        try await test(fleet, store)
        // It shuts down once nothing holds it, which must not be any sooner.
        withExtendedLifetime(fleet) {}
    }

    private func run(_ agent: String, _ store: Store) async throws -> Session {
        await store.startSession(agent)
        try await until("\(agent) is done") { await store.refresh(); return store.snapshot.runs[agent]?.last.map { !$0.isExecuting } ?? false }
        return try #require(store.snapshot.runs[agent]?.last)
    }

    @Test func aLinkLetsAPhoneInOnce() async throws {
        let fleet = try await Fleet(bin!), link = try await fleet.link()
        let endpoint = try await SignIn.open(link)
        let store = Store(api: Client { endpoint })
        store.start()
        defer { store.stop() }
        try await until("the phone has loaded") { store.loaded }
        #expect(store.offline == nil && store.snapshot.agents.count == 4)
        await #expect { try await SignIn.open(link) } throws: { ($0 as? FleetError)?.isSignedOut == true }

        // A login that Fleet doesn't know has to be told apart from a Fleet that's out of reach.
        let stranger = Store(api: Client { Endpoint(url: endpoint.url, pass: .session("made up")) })
        stranger.start()
        defer { stranger.stop() }
        try await until("the stranger is turned away") { stranger.signedOut }
        #expect(!stranger.loaded)
        withExtendedLifetime(fleet) {}
    }

    /// Only the live connection says that anything changed here, since nothing asks for a refresh.
    @Test func aQuestionArrivesByItselfAndTheAnswerReachesItsAgent() async throws { try await withFleet { fleet, store in
        store.start()
        defer { store.stop() }
        try await Task.sleep(for: .milliseconds(500))
        try await fleet.client().post("/api/agents/asker/run", [:])
        try await until("the question shows") { !store.snapshot.questions.isEmpty }
        let question = store.snapshot.questions[0]
        #expect(question.agentId == "asker" && question.options == ["Include it", "Split it"])
        try await until("the agent is parked") { store.snapshot.runs["asker"]?.last?.isParked == true }
        store.decide(Decision(item: .question(question), action: .answer("Split it")))
        try await until("the agent has gone on") { store.snapshot.runs["asker"]?.contains { $0.summary?.contains("Split it") == true } == true }
        #expect(store.snapshot.questions.isEmpty && store.notices.isEmpty && store.failures == 0)
    } }

    @Test func itComesBackByItselfAfterFleetRestarts() async throws { try await withFleet { fleet, store in
        store.start()
        defer { store.stop() }
        try await Task.sleep(for: .milliseconds(500))
        fleet.stop()
        try await until("the app notices") { store.offline != nil }
        #expect(!store.signedOut)
        try await fleet.start()
        try await until("it's connected again", within: .seconds(40)) { store.offline == nil }
    } }

    @Test func everyPageCanReadWhatFleetSends() async throws { try await withFleet { _, store in
        let done = try await run("worker", store), broken = try await run("broken", store)
        #expect(done.status == "completed" && done.summary == "The disk is half full")
        #expect(broken.failed && broken.trouble?.contains("The build volume is full") == true)

        #expect(try await store.details(of: "worker").sessions?.first?.id == done.id)
        #expect(try await store.trace(of: done.id).steps.contains { if case .tools(_, let used) = $0 { used.map(\.target) == ["df -h"] } else { false } })
        #expect(try await store.log(of: done.id).raw.contains("half full"))
        #expect(try await store.metrics(of: "worker").first?.points.first?.value == 50)
        let notes = try await store.memory(of: "worker").own
        #expect(try await store.read(#require(notes.first)).contains("The disk is half full"))
        #expect(try await store.search(memory: "disk").contains { $0.path == MemoryFile.notes(of: "worker") })
        #expect(try await store.updates().contains { $0.body == "The disk is fine" && $0.agentId == "worker" })
        #expect(try await run("ops", store).summary == "Asked for a check")
        #expect(try await store.opsHistory(OpsFilter()).contains { $0.action == "run" && $0.reason == "The disk may be full" })
        #expect(store.closing?.level == "off" && store.closing?.recent == [])
        // These agents spend nothing, so this only shows that the page loads.
        _ = try await store.spend(days: 7)
        await store.loadPast()
        #expect(store.pastProblem == nil)
    } }

    @Test func aThreadCanBeStartedAnsweredAndClosed() async throws { try await withFleet { _, store in
        let started = try #require(await store.startThread("worker", "Look at the disk", title: "Disk"))
        let id = try #require(started.thread)
        @MainActor func thread() -> ThreadSummary? { store.snapshot.threads.first { $0.id == id } }
        try await until("the thread rests") { await store.refresh(); return thread()?.working == false }
        await store.reply(to: id, item: "thread:" + id, "And the memory?")
        #expect(store.replyNotices.isEmpty)
        // A reply goes on with the same run.
        try await until("the agent has answered it") { (try await store.api.get("/api/threads/" + id) as ThreadDetail).posts.count == 4 }
        try await until("the thread rests again") { await store.refresh(); return thread()?.working == false }
        let last = try #require(store.snapshot.runs["worker"]?.last)
        #expect(try await store.posts(before: last).map(\.body) == ["Look at the disk", "The disk is half full", "And the memory?", "The disk is half full"])
        let open = try #require(thread())
        store.decide(Decision(item: .thread(open), action: .resolve(disposition: "verified", reason: "Seen", revision: open.revision)))
        try await until("the thread is closed") { await store.loadPast(); return store.past?.contains { $0.id == id } == true }
        #expect(thread() == nil && store.notices.isEmpty)
    } }

    /// Neither may write over what an agent wrote in the meantime.
    @Test func savingNeverWritesOverANewerVersion() async throws { try await withFleet { fleet, store in
        let other = Store(api: try fleet.client()), note = FleetFile.memory("agents/worker.md"), agent = FleetFile.agent("worker")
        await other.refresh()
        for one in [store, other] { #expect(await one.edit(note)); #expect(await one.open(agent)) }
        store.edits[note]?.text = "Mine\n"
        #expect(await store.save(note))
        other.edits[note]?.text = "Theirs\n"
        #expect(await !other.save(note))
        #expect(other.edits[note]?.theirs?.content == "Mine\n")
        #expect(await other.replaceTheirs(note))
        #expect(try await store.read(MemoryFile("agents/worker.md")) == "Theirs\n")

        store.definitions[agent]?["description"] = .string("Watches the disk")
        #expect(await store.saveDefinitions(of: "worker"))
        #expect(store.snapshot.agents.first { $0.name == "worker" }?.description == "Watches the disk")
        store.definitions[agent]?.instructions = "echo one\n"
        #expect(await store.saveDefinitions(of: "worker"))
        other.definitions[agent]?.instructions = "echo two\n"
        #expect(await !other.saveDefinitions(of: "worker"))
        #expect(other.definitions[agent]?.theirs != nil)
    } }

    @Test func agentsAndRoutinesCanBeManaged() async throws { try await withFleet { _, store in
        @MainActor func routine(_ name: String) -> Routine? { store.snapshot.agents.first { $0.name == "worker" }?.routines?.first { $0.name == name } }
        #expect(await store.createRoutine("weekly", from: Template.routines[0], schedule: "0 4 * * 1", description: "Looks again", for: "worker"))
        #expect(routine("weekly")?.schedule == "0 4 * * 1")
        await store.hold(true, "weekly", of: "worker")
        #expect(routine("weekly")?.paused == true)
        await store.hold(false, "weekly", of: "worker")
        #expect(routine("weekly")?.paused == false)
        #expect(await store.deleteRoutine("weekly", of: "worker"))
        #expect(routine("weekly") == nil)

        await store.run("nightly", of: "worker")
        try await until("the routine ran") { await store.refresh(); return store.snapshot.runs["worker"]?.contains { $0.routineId == "nightly" && $0.status == "completed" } == true }

        #expect(await store.schedule("worker", routine: nil, at: .now + 3600, saying: "Later"))
        let later = try #require(try await store.details(of: "worker").oneShots?.first)
        #expect(later.promptOverride == "Later")
        await store.cancel(later)
        #expect(try await store.details(of: "worker").oneShots?.isEmpty != false)

        #expect(await store.deleteAgent("broken"))
        #expect(!store.snapshot.agents.contains { $0.name == "broken" })
        #expect(store.problems.isEmpty)
    } }
}
