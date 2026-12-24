import FleetKit
import SwiftUI

/// Where a window is. The item and run are kept as they were last listed, so they stay readable after they've left
/// the lists. Moving on by itself could put the next question under the pointer.
struct Place: Equatable {
    var page = Page.work
    /// The run and the item are always this agent's.
    var agent: String?
    var item: Item?
    /// A run opened from the timeline or a list. One can also be waiting behind a document.
    var run: Session?
    var routine, file: String?
    /// Narrows the Ops page to one thread.
    var opsThread: String?

    /// What was picked on one agent's pages means nothing on another's.
    mutating func enter(_ agent: String?) {
        if agent != self.agent { (self.agent, routine, file) = (agent, nil, nil) }
        if let run, run.agentId != agent { self.run = nil }
    }

    /// An agent with nothing open stays selected.
    mutating func select(_ item: Item?) {
        self.item = item
        enter(item?.agent ?? agent)
    }

    /// The same whichever agent is selected.
    var isFleetwide: Bool { page.isFleetwide }

    /// Names what's on screen.
    var id: String {
        switch page {
        case .work: "work/\(agent ?? "")/\(item?.id ?? "")/\(run?.id ?? "")"
        case .definition: "agent/\(agent ?? "")/\(routine ?? "")"
        case .memory: "notes/\(agent ?? "")/\(file ?? "")"
        case .ops: "ops/\(opsThread ?? "")"
        case .summary: "summary"
        case .spend: "spend"
        case .monitor: "monitor"
        }
    }
}

/// What one window shows, and how you move through it.
@MainActor @Observable
public final class WindowState {
    @ObservationIgnored let store: Store
    @ObservationIgnored private let conversation: Conversation

    // MARK: Where it is

    private(set) var place = Place() { didSet { settle(from: oldValue) } }
    public var page: Page { place.page }
    public var opsThread: String? { place.opsThread }
    public var lane: String? { place.agent }
    /// The selected agent, unless it was deleted.
    public var agent: Agent? { store.snapshot.agents.first { $0.name == place.agent } }
    /// The selected item, or nil when the agent has nothing open.
    public var shown: Item? { place.item }
    public var selected: String? { place.item?.id }
    /// True when the selected item was closed somewhere else.
    public var selectionGone: Bool { selected.map { id in !store.snapshot.items.contains { $0.id == id } } ?? false }
    public var opened: Session? { place.run }
    /// The run on screen.
    public var openRun: Session? { page == .work ? opened : nil }
    public var routine: String? { get { place.routine } set { go { place.routine = newValue } } }
    var file: String? { get { place.file } set { go { place.file = newValue } } }
    public var detail: ThreadDetail? { conversation.detail }
    var detailProblem: String? { conversation.problem }
    /// The conversation loads only while the window is open.
    var isOpen = false { didSet { watch() } }

    /// The Ops entry being corrected. What you've written is kept when it closes.
    var correcting: Int64?

    /// The stretch of time its tracks show.
    let timeline = Timeline()
    public var span: Span { get { timeline.span } set { timeline.span = newValue } }
    public var until: Date? { timeline.until }
    /// For the menus, which would otherwise be rebuilt at every step of a scroll.
    public var isPast: Bool { timeline.isPast }
    public enum Overlay: Equatable, Sendable { case search, newThread, shortcuts, log(Session), edit(FleetFile), newRoutine(String), runLater(String, String?), newAgent, deleteAgent(String), alert(Trouble), correct(ThreadSummary), faults }
    /// Covers the window, and turns off what's behind it.
    public var overlay: Overlay?
    public var searching: Bool { overlay == .search }
    public var isEditing: Bool { if case .edit = overlay { true } else { false } }
    public var confirming: Confirming?
    /// Limits that Fleet worked out from past runs, while the agent's screen offers them.
    public var suggested: Limits?
    /// The instructions being edited in place. Your text stays when this closes.
    var writing: FleetFile?
    /// Whether the settings that rarely change are unfolded.
    var showsMore = false
    var showsMoreOfRoutine = false
    /// Counts them, so fields can go back to how they were.
    var discards = 0
    /// What ⌘↩ does in each open form, and the panel the form is in.
    @ObservationIgnored var submits: [(id: UUID, panel: Overlay?, action: () -> Void)] = []
    /// Only for a form that nothing covers.
    public var submit: (() -> Void)? { submits.last { $0.panel == overlay }?.action }
    /// What a thread's text field is for, when it isn't a reply.
    public var resolving: (item: String, disposition: String)?
    /// Chosen instead of the agent's default, by item.
    var newAgent: String?
    var newTitle = ""
    /// Whether tool calls start unfolded.
    public var showsSteps = false
    // Half-filled forms stay here, so closing one or opening Help over it loses nothing. A form is
    // cleared only if it still says what was sent.
    var routineForms: [String: RoutineForm] = [:]
    var agentForm = AgentForm()
    var corrections: [Int64: Correction] = [:]
    /// Adds to an agent's one running conversation instead of starting a thread.
    var ongoing = false
    /// Counts openings of the New thread panel, so a thread that finishes starting leaves a later one alone.
    var composition = 0
    /// Narrows the lists of threads that don't need you.
    public internal(set) var threadFilter = ThreadFilter()
    public var showsClosed = false
    var files: [MemoryFile] = []
    var memoryQuery = ""
    public enum Field: Sendable { case reply, answer, find }
    /// The text field to move the keyboard into, until that field takes it.
    public var focusing: Field?
    /// False while the menu bar panel has the keyboard, so its keys can't answer what's behind it.
    public var hasKeyboard = true
    var query = ""
    public var showsList: Bool { didSet { defaults?.set(!showsList, forKey: "listHidden") } }
    /// Adds a track for each routine under its agent.
    public var showsRoutineTracks: Bool { didSet { defaults?.set(!showsRoutineTracks, forKey: "routineTracksHidden") } }
    public var showsTimeline: Bool {
        didSet {
            defaults?.set(!showsTimeline, forKey: "timelineHidden")
            if !showsTimeline { backToNow() }
        }
    }
    /// Whether this page has a timeline to show or hide.
    public var hasTimeline: Bool { page == .work || (page == .ops && opsThread == nil) }
    /// How tall you made the tracks, or nil for the usual height.
    var trackHeight: Double?
    /// The room there was when last drawn.
    @ObservationIgnored var split = Split()
    @ObservationIgnored private let defaults: UserDefaults?

    /// Remembers what's hidden in `defaults`, if there are any.
    public init(store: Store, defaults: UserDefaults? = nil) {
        self.store = store
        self.defaults = defaults
        conversation = Conversation(store: store)
        known = Set(defaults?.stringArray(forKey: "knownFailures") ?? [])
        showsRoutineTracks = defaults?.bool(forKey: "routineTracksHidden") != true
        showsList = defaults?.bool(forKey: "listHidden") != true
        showsTimeline = defaults?.bool(forKey: "timelineHidden") != true
        trackHeight = defaults?.object(forKey: "timelineHeight") as? Double
        timeline.first = { [weak store] in store.flatMap { $0.loadedFrom ?? $0.snapshot.runs.values.compactMap { $0.first?.start }.min() } }
        store.onChange = { [weak self] in self?.changed($0) }
        if store.loaded { changed(.loaded) }
    }

    /// The undelivered messages you've already looked at. Only a new one brings the banner back.
    private var known: Set<String>

    func missed() -> [Update] { store.undelivered.filter { !known.contains($0.id) } }

    func dismissMissed() {
        known = Set(store.undelivered.map(\.id))
        defaults?.set(known.sorted(), forKey: "knownFailures")
    }

    public func hasFaults() -> Bool { !store.snapshot.faults.isEmpty || !missed().isEmpty }

    /// Makes the tracks a row taller or shorter.
    public func resize(_ rows: Double) {
        trackHeight = split.choice(split.height(trackHeight) + rows * ScoreRow.tall, over: trackHeight)
        keepHeight()
    }

    /// Back to every track, up to a limit.
    public func fit() {
        trackHeight = nil
        keepHeight()
    }

    func keepHeight() { defaults?.set(trackHeight, forKey: "timelineHeight") }

    /// Leaves an open run open.
    public func followNow() { timeline.followNow() }

    public func pan(by seconds: Double) { timeline.pan(by: seconds) }

    /// Moves the timeline only if the run isn't on it.
    private func reveal(_ run: Session) {
        let now = Date.now, to = until ?? now
        if run.start > to || run.end(now: now) < to - span.seconds { timeline.end(at: run.start + span.seconds / 2) }
    }

    func focus(_ field: Field) -> Binding<Bool> {
        Binding { self.focusing == field } set: { if !$0, self.focusing == field { self.focusing = nil } }
    }

    // MARK: Moving

    /// Escape leads back along the trail. Back and Forward go through everything you looked at.
    private struct Spot { var place: Place; var span: Span; var until: Date? }
    private struct Route { var spot: Spot; var trail: [Spot] }
    /// Latest last. Picking other work clears it, so nothing old comes back over it.
    private var trail: [Spot] = []
    @ObservationIgnored private var behind: [Route] = [] { didSet { canGoBack = !behind.isEmpty } }
    @ObservationIgnored private var ahead: [Route] = [] { didSet { canGoForward = !ahead.isEmpty } }
    public private(set) var canGoBack = false
    public private(set) var canGoForward = false
    /// Tells something that took a while to load whether you've gone elsewhere since.
    @ObservationIgnored private(set) var turns = 0
    /// Counts what you settled while it was on screen, for a window that then goes back to its list.
    private(set) var settled = 0
    /// Counts what you did to go somewhere, for a window that then turns from its list to that.
    private(set) var moves = 0
    @ObservationIgnored private var isMoving = false
    /// While a drag along the timeline opens one run after another. Only where that ends counts as going somewhere.
    var scrubbing = false {
        didSet {
            if scrubbing, !oldValue { origin = route }
            if !scrubbing, let origin { self.origin = nil; record(from: origin) }
        }
    }
    @ObservationIgnored private var origin: Route?
    /// A thread you started that isn't listed yet.
    @ObservationIgnored private var arriving: String?

    private var spot: Spot { Spot(place: place, span: span, until: until) }
    private var route: Route { Route(spot: spot, trail: trail) }

    /// Everything you do that moves the window goes through here, so it counts once however many steps it takes.
    private func go(shows: Bool = true, _ move: () -> Void) {
        guard !isMoving else { move(); return }
        // Back leads to where a pinch was going, not to somewhere along the way.
        timeline.stop()
        let from = route
        (isMoving, arriving) = (true, nil)
        turns += 1
        if shows { moves += 1 }
        move()
        isMoving = false
        watch()
        record(from: from)
    }

    private func record(from: Route) {
        // Before the first load there was nothing to come back to.
        guard from.spot.place != Place(), !scrubbing, from.spot.place.id != place.id else { return }
        behind = (behind + [from]).suffix(50)
        ahead = []
    }

    /// Lets go of what belonged to the place you left. Forms and drafts stay.
    private func settle(from old: Place) {
        if old.agent != place.agent { (files, suggested, memoryQuery, confirming) = ([], nil, "", nil) }
        if old.agent != place.agent || old.routine != place.routine { writing = nil }
        if old.page != place.page || old.opsThread != place.opsThread { correcting = nil }
        if !isMoving { watch() }
    }

    private func watch() { conversation.show(place.item, isOpen: isOpen && page == .work) }

    private func changed(_ change: Store.Change) {
        let items = store.snapshot.items
        switch change {
        case .loaded:
            if let arriving, let item = items.first(where: { $0.id == "thread:" + arriving }) {
                go { showActivity(); place.select(item) }
            } else if let selected, let fresh = items.first(where: { $0.id == selected }) {
                if place.item != fresh { place.item = fresh }
            } else if selected == nil, lane == nil {
                place.select(items.first)
            }
            conversation.load()
        case .finished(let id, let at):
            // So Escape can't lead back to something that's settled.
            for i in trail.indices where trail[i].place.item?.id == id { trail[i].place.item = items.first { $0.agent == trail[i].place.agent } }
            guard selected == id else { return }
            // On a phone, that's where you came to it from.
            if page == .work, opened == nil, let at = trail.lastIndex(where: { $0.place.page == .monitor }) {
                go {
                    let spot = trail[at]
                    trail.removeSubrange(at...)
                    restore(spot)
                }
                return
            }
            if page == .work, opened == nil { settled += 1 }
            let from = route
            // You're reading something about this agent, so this stays with it.
            place.select(page == .work && opened == nil ? (items.isEmpty ? nil : items[min(at, items.count - 1)]) : items.first { $0.agent == lane })
            record(from: from)
        }
    }

    /// Opens a document over the work, or goes back to it if that's where you came from.
    public func visit(_ page: Page) { visit(page, of: lane) }

    private func visit(_ page: Page, of agent: String?) {
        guard page != self.page else { return }
        go {
            (confirming, writing) = (nil, nil)
            if let at = trail.lastIndex(where: { holds($0.place, page, of: agent) }) {
                let spot = trail[at]
                trail.removeSubrange(at...)
                restore(spot)
                return
            }
            trail.append(spot)
            var next = place
            next.page = page
            if page == .definition { next.routine = nil }
            if page == .memory { (next.file, memoryQuery) = (nil, "") }
            place = next
        }
    }

    /// Opens a page about every agent, or about one, with nothing under it.
    func start(at page: Page, of agent: String? = nil) {
        go {
            showActivity()
            if let agent { enter(agent) }
            (place.page, place.opsThread, place.routine, place.file) = (page, nil, nil, nil)
        }
    }

    /// For a shortcut or button that both opens and closes.
    public func toggle(_ page: Page) { if page == self.page { back() } else { visit(page) } }

    /// Goes to the threads, or to a page about every agent. One of them takes another's place, so going back
    /// from any of them leads to where you were before the first.
    public func choose(_ page: Page) {
        guard page != self.page || (page == .ops && opsThread != nil) else { return }
        go {
            (confirming, writing) = (nil, nil)
            if page != .work {
                if let first = trail.firstIndex(where: { $0.place.page.isFleetwide }) { trail.removeSubrange(first...) } else if !self.page.isFleetwide { trail.append(spot) }
                (place.page, place.opsThread) = (page, nil)
            } else if let at = trail.lastIndex(where: { $0.place.page == .work && exists($0.place) }) {
                let spot = trail[at]
                trail.removeSubrange(at...)
                restore(spot)
            } else { (place.page, trail) = (.work, []) }
        }
    }

    /// Closes what's open and shows what was there before it.
    public func back() {
        go {
            (confirming, writing) = (nil, nil)
            while let spot = trail.popLast() {
                guard exists(spot.place) else { continue }
                restore(spot)
                return
            }
            if page != .work { place.page = .work } else if opened != nil { closeRun() } else { followNow() }
        }
    }

    /// One screen of a stack: the page it shows, and where on the trail it is.
    struct Step: Hashable {
        var place: Place
        var depth: Int
        /// What a run or routine lies over, where nothing on the trail says so.
        var isUnder = false

        /// By what it shows, so news about it doesn't push it again. A page keeps its place while you look around in it.
        private var name: String {
            switch place.page {
            case .work: "work/" + (place.run.map(\.id) ?? "")
            case .definition: place.id
            case .memory: "notes/" + (place.agent ?? "")
            case .ops, .summary, .spend, .monitor: place.id
            }
        }
        static func == (a: Step, b: Step) -> Bool { a.depth == b.depth && a.name == b.name }
        func hash(into hasher: inout Hasher) { hasher.combine(depth); hasher.combine(name) }
    }

    /// The way here, for a window that shows it as a stack of screens. A run lies over its thread, and a routine over its agent.
    var steps: [Step] {
        var steps: [Step] = []
        for (depth, place) in (trail.map(\.place) + [place]).enumerated() where depth == trail.count || exists(place) {
            var under = place
            if place.page == .definition { under.routine = nil } else if depth == 0, place.page == .work { under.run = nil }
            if under != place, steps.last?.place.id != under.id { steps.append(Step(place: under, depth: depth, isUnder: true)) }
            steps.append(Step(place: place, depth: depth))
        }
        return steps
    }

    /// Goes straight back to one of the steps, and does nothing for any other.
    func pop(to step: Step) {
        // As it is now, since the one passed in can have been kept from before some news.
        guard let step = steps.last(where: { $0 == step }), step != steps.last else { return }
        go(shows: false) {
            (confirming, writing) = (nil, nil)
            let spot = trail.indices.contains(step.depth) ? trail[step.depth] : nil
            trail.removeSubrange(min(step.depth, trail.count)...)
            if step.isUnder { place = current(step.place) } else if let spot { restore(spot) }
        }
    }

    public func goBack() { travel(from: \.behind, to: \.ahead) }
    public func goForward() { travel(from: \.ahead, to: \.behind) }

    private func travel(from: ReferenceWritableKeyPath<WindowState, [Route]>, to: ReferenceWritableKeyPath<WindowState, [Route]>) {
        timeline.stop()
        let here = route
        while var next = self[keyPath: from].popLast() {
            guard exists(next.spot.place) else { continue }
            next.spot.place = current(next.spot.place)
            guard next.spot.place.id != here.spot.place.id else { continue }
            self[keyPath: to].append(here)
            (confirming, writing, arriving) = (nil, nil, nil)
            turns += 1
            trail = next.trail
            restore(next.spot)
            return
        }
    }

    private func isGone(_ agent: String?) -> Bool { agent.map { !store.snapshot.lanes.contains($0) } ?? false }

    /// False for a page about an agent that was deleted.
    private func exists(_ place: Place) -> Bool { place.isFleetwide || !isGone(place.agent) }

    /// As it's listed now, and without an agent or routine that was deleted.
    private func current(_ place: Place) -> Place {
        var place = place
        if isGone(place.agent) {
            let agent = isGone(lane) ? store.snapshot.lanes.first : lane
            place.item = store.snapshot.items.first { $0.agent == agent }
            place.enter(agent)
        }
        if let item = store.snapshot.items.first(where: { $0.id == place.item?.id }) { place.item = item }
        if let name = place.routine, store.snapshot.agents.first(where: { $0.name == place.agent })?.routines?.contains(where: { $0.name == name }) != true { place.routine = nil }
        return place
    }

    private func restore(_ spot: Spot) {
        place = current(spot.place)
        timeline.restore(spot.span, spot.until)
    }

    /// The document stays loaded while something opened from it shows, so it's as you left it.
    func keeps(_ page: Page) -> Bool { page == self.page || trail.contains { holds($0.place, page, of: lane) } }

    private func holds(_ place: Place, _ page: Page, of agent: String?) -> Bool { place.page == page && (place.isFleetwide || place.agent == agent) }

    /// Leaves any other page or run for the work.
    public func showActivity() {
        go {
            trail = []
            place.page = .work
            backToNow()
        }
    }

    public func show(_ item: Item?) {
        go {
            showActivity()
            place.select(item)
        }
    }

    /// Shows a thread you started, as soon as it's listed. Going anywhere else first cancels that.
    func show(started thread: String) {
        go {
            showActivity()
            if let item = store.snapshot.items.first(where: { $0.id == "thread:" + thread }) { place.select(item) } else { arriving = thread }
        }
    }

    public func backToNow() {
        closeRun()
        followNow()
    }

    /// Leaves the timeline where it is, so you can go on to the next run.
    private func closeRun() {
        go {
            confirming = nil
            place.run = nil
        }
    }

    /// Turns to another agent and its most pressing item. A document that's open shows that agent's instead.
    public func turn(to agent: String) {
        go {
            trail = []
            backToNow()
            enter(agent)
        }
    }

    private func enter(_ agent: String) {
        var next = place
        next.item = store.snapshot.items.first { $0.agent == agent }
        next.enter(agent)
        place = next
    }

    /// The next agent in the timeline's order.
    public func turn(by step: Int) {
        let lanes = store.snapshot.lanes
        guard !lanes.isEmpty else { return }
        let at = lane.flatMap(lanes.firstIndex(of:)).map { $0 + step } ?? 0
        turn(to: lanes[min(max(at, 0), lanes.count - 1)])
    }

    /// After the selected agent was deleted.
    func leaveAgent() {
        go {
            showActivity()
            place = Place()
            place.select(store.snapshot.items.first)
            if lane == nil { place.enter(store.snapshot.lanes.first) }
        }
    }

    public func openDefinition(of agent: String) {
        go {
            visit(.definition, of: agent)
            if lane != agent { enter(agent) }
        }
    }

    /// Shows a routine in its agent's definition.
    public func open(routine name: String, of agent: String) {
        go {
            openDefinition(of: agent)
            confirming = nil
            place.routine = name
        }
    }

    /// Everything Ops did, or what it did on one thread. Opening it as it already is closes it.
    public func toggleOps(thread: String? = nil) {
        if page == .ops, opsThread == thread { back(); return }
        #if os(macOS)
        if thread == nil { choose(.ops); return }
        #endif
        go {
            visit(.ops)
            place.opsThread = thread
        }
    }

    public func open(note path: String) {
        go {
            visit(.memory)
            place.file = path
            memoryQuery = ""
        }
    }

    public func open(_ alert: Trouble) {
        if alert.kind == .schedule {
            if let routine = alert.routine { open(routine: routine, of: alert.agent) } else { openDefinition(of: alert.agent) }
        } else { overlay = .alert(alert) }
    }

    /// Opens a run. Escape leads back to the document it was opened from, also after going on to other runs.
    func open(_ run: Session) {
        go {
            #if os(macOS)
            let staysUnder = false
            #else
            // A phone's Back is the only way to the thread that linked to it, and to what led there.
            let staysUnder = opened == nil && (lane != run.agentId || !trail.isEmpty)
            #endif
            if page != .work || staysUnder { trail.append(spot) } else if opened == nil { trail = [] }
            show(run)
            reveal(run)
        }
    }

    /// Opens what's under the pointer, without moving the timeline.
    func pick(_ run: Session) {
        go {
            trail = []
            show(run)
        }
    }

    func pick(_ question: Question) {
        #if os(iOS)
        // There, what led to the run it's from is still under it.
        if !trail.isEmpty { open(question); return }
        #endif
        go {
            trail = []
            closeRun()
            place.select(.question(question))
        }
    }

    /// Opens a question over the page that led to it.
    func open(_ question: Question) {
        go {
            trail.append(spot)
            place.page = .work
            closeRun()
            place.select(.question(question))
        }
    }

    private func show(_ run: Session) {
        confirming = nil
        if lane != run.agentId { enter(run.agentId) }
        (place.page, place.run) = (.work, run)
    }

    /// Opens the selected agent's run before or after the one that's open.
    public func step(_ by: Int) {
        guard let lane = lane ?? store.snapshot.lanes.first, let runs = store.snapshot.runs[lane], !runs.isEmpty else { return }
        let at = openRun.flatMap { run in runs.firstIndex { $0.id == run.id } } ?? runs.count
        guard at + by < runs.count else { backToNow(); return }
        open(runs[max(at + by, 0)])
    }

    /// Shows the hour that ends then, with every run in it.
    func showTimeline(until date: Date) {
        go {
            trail.append(spot)
            place.page = .work
            closeRun()
            (showsTimeline, span) = (true, .hour)
            timeline.end(at: date)
        }
    }

    /// Goes where a link leads once that has loaded, unless you've gone elsewhere or picked another by then.
    func follow(_ load: @escaping () async throws -> () -> Void, failed: @escaping (String) -> Void) {
        turns += 1
        let turn = turns, panel = overlay
        Task {
            do {
                let arrive = try await load()
                guard turns == turn, overlay == panel else { return }
                overlay = nil
                arrive()
            } catch { if turns == turn { failed((error as? FleetError)?.text ?? "Couldn’t open it.") } }
        }
    }

    func follow(run id: String, failed: @escaping (String) -> Void) {
        follow({ [store] in let run = try await store.session(id); return { self.open(run) } }, failed: failed)
    }

    func follow(thread id: String, failed: @escaping (String) -> Void) {
        follow({ [store] in let thread = try await store.thread(id); return { self.show(.thread(thread)) } }, failed: failed)
    }

    // MARK: Lists

    /// Lists one agent's threads in the drawer.
    func list(_ agent: String) {
        showsList = true
        threadFilter.agent = agent
    }

    /// Narrows the thread lists to the selected agent, or widens them again.
    public func toggleFilter() {
        showsList = true
        threadFilter.agent = threadFilter.agent == lane ? nil : lane
    }

    /// What the drawer lists, in order. All that's open while it's hidden.
    func visible() -> [Item] {
        guard showsList else { return store.snapshot.items }
        return store.snapshot.items.filter { $0.needsYou || threadFilter.keeps($0) } + (showsClosed ? (store.past ?? []).map(Item.thread).filter(threadFilter.keeps) : [])
    }

    /// Moves through whichever list the page shows.
    public func move(_ by: Int) {
        func next(_ all: [String], _ now: String?) -> String? {
            all.isEmpty ? nil : all[(now.flatMap(all.firstIndex(of:)).map { $0 + by + all.count } ?? (by > 0 ? 0 : all.count - 1)) % all.count]
        }
        confirming = nil
        switch page {
        case .work, .ops, .summary, .spend, .monitor:
            let items = visible()
            guard !items.isEmpty else { showActivity(); return }
            let at = items.firstIndex { $0.id == selected }.map { $0 + by } ?? 0
            show(items[(at + items.count) % items.count])
        case .definition: routine = next(agent?.routines?.map(\.name) ?? [], routine)
        case .memory: file = next(files.map(\.path), file ?? files.first?.path)
        }
    }

    /// Asks for the reason a thread can be closed.
    public func resolve(_ disposition: String, _ item: Item) {
        guard case .thread = item else { return }
        showActivity()
        resolving = (item.id, disposition)
        focusing = .reply
    }

    /// What Edit opens on this page.
    public func editable() -> FleetFile? {
        switch page {
        case .work, .ops, .summary, .spend, .monitor: nil
        case .definition where routine == nil: agent.map { .agent($0.name) }
        case .definition: agent?.routines?.first { $0.name == routine }.map { .routine($0.name, agent: lane!) }
        case .memory: (file ?? files.first?.path).map { .memory($0) }
        }
    }

    public func zoom(_ by: Int) {
        let all = Span.allCases, at = all.firstIndex(of: span)! + by
        if all.indices.contains(at) { span = all[at] }
    }

    /// The open run, else the latest of the conversation on screen. An agent can be on other threads
    /// too, so its latest run counts only when no conversation shows.
    public func current() -> Session? {
        if page.isFleetwide { return nil }
        let runs = lane.flatMap { store.snapshot.runs[$0] } ?? []
        if let opened = openRun { return runs.first { $0.id == opened.id } ?? opened }
        var mine = runs
        if page == .work, let shown = shown {
            let thread: String? = switch shown {
            case .thread(let t): t.id
            case .question(let q): detail?.thread.id ?? runs.first { $0.id == q.sessionId }?.threadId
            }
            mine = runs.filter { run in
                if let thread { return run.threadId == thread }
                if case .question(let q) = shown { return run.id == q.sessionId }
                return false
            }
        }
        return mine.last { $0.isExecuting } ?? mine.last
    }

    /// The question on screen, or the one the open thread's run has stopped for.
    public func asked() -> Question? {
        guard let shown = shown, !selectionGone else { return nil }
        if case .question(let question) = shown { return question }
        // By the thread itself, since the page or an open run can be about something else.
        guard case .thread(let thread) = shown else { return nil }
        let runs = Set((store.snapshot.runs[thread.agentId] ?? []).filter { $0.threadId == thread.id }.map(\.id))
        return store.snapshot.questions.first { $0.sessionId.map(runs.contains) == true }
    }

    /// Shows the run and asks before stopping or retrying it.
    public func ask(_ stopping: Bool, _ run: Session) {
        open(run)
        confirming = stopping ? .stop(run.id) : .retry(run.id)
    }
}

extension Page {
    /// About every agent.
    public var isFleetwide: Bool { self == .ops || self == .summary || self == .spend || self == .monitor }
}
