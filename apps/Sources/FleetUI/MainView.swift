import FleetKit
import SwiftUI

/// What one window is showing, apart from the shared selection.
@MainActor @Observable
public final class WindowState {
    public private(set) var page = Page.work { didSet { turns += 1; if page != .ops { correcting = nil } } }
    /// Tells something that took a while to load whether you've gone elsewhere since.
    @ObservationIgnored var turns = 0
    /// Narrows the Ops page to one thread.
    public private(set) var opsThread: String? { didSet { correcting = nil } }
    /// The Ops entry being corrected. What you've written is kept when it closes.
    var correcting: Int64?

    /// Somewhere to come back to.
    private struct Place { var page: Page; var agent: String?; var item: Item?; var run: Session?; var span: Span; var until: Date?; var routine, file: String? }
    /// Where Escape leads, latest last. Picking other work clears it, so nothing old comes back over it.
    private var trail: [Place] = []
    /// How much time the timeline shows. Changing it keeps the middle of a past view in place.
    public var span = Span.sixHours {
        didSet { if let until { end(at: until + (span.seconds - oldValue.seconds) / 2) } }
    }
    /// Where the timeline ends, or nil while it follows now.
    public private(set) var until: Date? { didSet { if isPast != (until != nil) { isPast = until != nil } } }
    /// For the menus, which would otherwise be rebuilt at every step of a scroll.
    public private(set) var isPast = false
    /// A run opened from the timeline or a list.
    public var opened: Session?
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
    public var routine: String? { didSet { if routine != oldValue { writing = nil } } }
    /// While a drag along the timeline is opening one run after another.
    var scrubbing = false
    /// The routine to open once its agent is selected.
    @ObservationIgnored private var agent: String?
    /// Narrows the lists of threads that don't need you.
    public internal(set) var threadFilter = ThreadFilter()
    public var showsClosed = false
    var files: [MemoryFile] = []
    var file: String?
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
    public init(defaults: UserDefaults? = nil) {
        self.defaults = defaults
        known = Set(defaults?.stringArray(forKey: "knownFailures") ?? [])
        showsRoutineTracks = defaults?.bool(forKey: "routineTracksHidden") != true
        showsList = defaults?.bool(forKey: "listHidden") != true
        showsTimeline = defaults?.bool(forKey: "timelineHidden") != true
        trackHeight = defaults?.object(forKey: "timelineHeight") as? Double
    }

    /// The undelivered messages you've already looked at. Only a new one brings the banner back.
    private var known: Set<String>

    func missed(_ store: Store) -> [Update] { store.undelivered.filter { !known.contains($0.id) } }

    func dismissMissed(_ store: Store) {
        known = Set(store.undelivered.map(\.id))
        defaults?.set(known.sorted(), forKey: "knownFailures")
    }

    public func hasFaults(_ store: Store) -> Bool { !store.snapshot.faults.isEmpty || !missed(store).isEmpty }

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

    public func backToNow() {
        closeRun()
        until = nil
    }

    /// Leaves the timeline where it is, so you can go on to the next run.
    func closeRun() {
        confirming = nil
        opened = nil
    }

    private func end(at date: Date) { until = date >= .now ? nil : date }

    /// Shows the hour that ends then, with every run in it.
    func showTimeline(until date: Date, _ store: Store) {
        remember(store)
        page = .work
        (opened, confirming) = (nil, nil)
        (showsTimeline, span) = (true, .hour)
        end(at: date)
    }

    /// Leaves an open run open.
    public func followNow() { until = nil }

    /// Moves the timeline through time. It catches on now, and stops at the first run that's loaded.
    public func pan(by seconds: Double, _ store: Store) {
        let now = Date.now, end = (until ?? now) + seconds
        let first = (store.loadedFrom ?? store.snapshot.runs.values.compactMap { $0.first?.start }.min() ?? now) + span.seconds
        // Opening the first run centers it, which is already past that stop. Going earlier mustn't jump forward.
        let to = max(end, min(first, until ?? now))
        until = to >= now || (seconds > 0 && to >= now - span.seconds / 100) ? nil : to
    }

    /// Moves the timeline only if the run isn't on it.
    private func reveal(_ run: Session) {
        let now = Date.now, to = until ?? now
        if run.start > to || run.end(now: now) < to - span.seconds { end(at: run.start + span.seconds / 2) }
    }

    func focus(_ field: Field) -> Binding<Bool> {
        Binding { self.focusing == field } set: { if !$0, self.focusing == field { self.focusing = nil } }
    }

    /// What was picked on one agent's pages means nothing on another's.
    func changedAgent(_ store: Store) {
        guard agent != store.lane else { return }
        agent = store.lane
        (routine, file) = (nil, nil)
        files = []
        suggested = nil
        writing = nil
        memoryQuery = ""
        confirming = nil
    }

    /// The run on screen. One can also be waiting behind a document.
    public var openRun: Session? { page == .work ? opened : nil }

    /// Opens a document over the work, or goes back to it if that's where you came from.
    public func visit(_ page: Page, _ store: Store) {
        guard page != self.page else { return }
        confirming = nil
        if let at = trail.lastIndex(where: { holds($0, page, store) }) {
            let place = trail[at]
            trail.removeSubrange(at...)
            restore(place, store)
            return
        }
        remember(store)
        writing = nil
        if page == .definition { routine = nil }
        if page == .memory { (file, memoryQuery) = (nil, "") }
        self.page = page
    }

    private func remember(_ store: Store) { trail.append(place(store)) }

    private func place(_ store: Store) -> Place { Place(page: page, agent: store.lane, item: store.shown, run: opened, span: span, until: until, routine: routine, file: file) }

    // MARK: Back and forward

    /// Somewhere you've been, for the mouse's back and forward buttons. Escape only closes what's open, but
    /// these walk through everything you looked at.
    private struct Stop { var id: String; var place: Place; var trail: [Place]; var thread: String? }
    @ObservationIgnored private var here: Stop?
    @ObservationIgnored private var behind: [Stop] = [] { didSet { canGoBack = !behind.isEmpty } }
    @ObservationIgnored private var ahead: [Stop] = [] { didSet { canGoForward = !ahead.isEmpty } }
    public private(set) var canGoBack = false
    public private(set) var canGoForward = false

    /// Names what's on screen. It stays the same through a scrub, so only where that ends counts.
    func stop(_ store: Store) -> String? {
        guard store.loaded, !scrubbing else { return nil }
        return switch page {
        case .work: "work/\(store.lane ?? "")/\(store.selected ?? "")/\(opened?.id ?? "")"
        case .definition: "agent/\(store.lane ?? "")/\(routine ?? "")"
        case .memory: "notes/\(store.lane ?? "")/\(file ?? "")"
        case .ops: "ops/\(opsThread ?? "")"
        case .summary: "summary"
        case .spend: "spend"
        }
    }

    /// Call once things have settled, since going somewhere can take more than one step.
    func arrived(_ store: Store) {
        guard let id = stop(store) else { return }
        let now = Stop(id: id, place: place(store), trail: trail, thread: opsThread)
        if let here, here.id != id {
            behind = (behind + [here]).suffix(50)
            ahead = []
        }
        here = now
    }

    public func goBack(_ store: Store) {
        arrived(store)
        while let stop = behind.popLast() { if go(to: stop, store) { if let here { ahead.append(here) }; here = stop; return } }
    }

    public func goForward(_ store: Store) {
        arrived(store)
        while let stop = ahead.popLast() { if go(to: stop, store) { if let here { behind.append(here) }; here = stop; return } }
    }

    /// False for an agent that has been deleted, or where you already are.
    private func go(to stop: Stop, _ store: Store) -> Bool {
        if stop.id == here?.id { return false }
        if let agent = stop.place.agent, !store.snapshot.lanes.contains(agent) { return false }
        (confirming, writing) = (nil, nil)
        var stop = stop
        if let name = stop.place.routine, store.snapshot.agents.first(where: { $0.name == stop.place.agent })?.routines?.contains(where: { $0.name == name }) != true {
            // Its routine was deleted, so this shows the agent without it.
            stop.place.routine = nil
        }
        if store.lane == stop.place.agent, store.selected != stop.place.item?.id { store.select(stop.place.item) }
        restore(stop.place, store)
        (trail, opsThread) = (stop.trail, stop.thread)
        return true
    }

    /// For a shortcut or button that both opens and closes.
    public func toggle(_ page: Page, _ store: Store) { if page == self.page { back(store) } else { visit(page, store) } }

    /// Closes what's open and shows what was there before it.
    public func back(_ store: Store) {
        confirming = nil
        writing = nil
        if let place = trail.popLast() { restore(place, store) } else if page != .work { page = .work } else if opened != nil { closeRun() } else { until = nil }
    }

    private func restore(_ place: Place, _ store: Store) {
        if store.lane != place.agent, let agent = place.agent {
            store.select(lane: agent)
            store.select(place.item)
        }
        changedAgent(store)
        (routine, file) = (place.routine, place.file)
        // Changing the span moves the end, so the end comes last.
        (page, opened, span) = (place.page, place.run, place.span)
        until = place.until
    }

    /// The document stays loaded while something opened from it shows, so it's as you left it.
    func keeps(_ page: Page, _ store: Store) -> Bool { page == self.page || trail.contains { holds($0, page, store) } }

    /// The Ops page is the same whichever agent is selected.
    private func holds(_ place: Place, _ page: Page, _ store: Store) -> Bool { place.page == page && (page == .ops || page == .summary || page == .spend || place.agent == store.lane) }

    /// Opens what's under the pointer, without moving the timeline.
    func pick(_ run: Session) { (trail, opened, confirming) = ([], run, nil) }

    func pick(_ question: Question, _ store: Store) {
        trail = []
        closeRun()
        store.select(.question(question))
    }

    /// Forgets the way back, before turning to another agent.
    public func leave() {
        trail = []
        backToNow()
    }

    /// Turns to another agent. A document that's open shows that agent's instead.
    public func turn(to agent: String, _ store: Store) {
        leave()
        store.select(lane: agent)
    }

    /// Shows a routine in its agent's definition.
    public func open(routine name: String, of agent: String, _ store: Store) {
        visit(.definition, store)
        confirming = nil
        if store.lane != agent { store.select(lane: agent) }
        changedAgent(store)
        routine = name
    }

    public func openDefinition(of agent: String, _ store: Store) {
        visit(.definition, store)
        if store.lane != agent { store.select(lane: agent) }
    }

    /// Everything Ops did, or what it did on one thread. Opening it as it already is closes it.
    public func toggleOps(thread: String? = nil, _ store: Store) {
        if page == .ops, opsThread == thread { back(store); return }
        visit(.ops, store)
        opsThread = thread
    }

    public func open(note path: String, _ store: Store) {
        visit(.memory, store)
        (file, memoryQuery) = (path, "")
    }

    public func open(_ alert: Trouble, _ store: Store) {
        if alert.kind == .schedule {
            if let routine = alert.routine { open(routine: routine, of: alert.agent, store) } else { openDefinition(of: alert.agent, store) }
        } else { overlay = .alert(alert) }
    }

    /// Lists one agent's threads in the drawer.
    func list(_ agent: String) {
        showsList = true
        threadFilter.agent = agent
    }

    /// Narrows the thread lists to the selected agent, or widens them again.
    public func toggleFilter(_ store: Store) {
        showsList = true
        threadFilter.agent = threadFilter.agent == store.lane ? nil : store.lane
    }

    /// What the drawer lists, in order. All that's open while it's hidden.
    func visible(_ store: Store) -> [Item] {
        guard showsList else { return store.snapshot.items }
        return store.snapshot.items.filter { $0.needsYou || threadFilter.keeps($0) } + (showsClosed ? (store.past ?? []).map(Item.thread).filter(threadFilter.keeps) : [])
    }

    /// Moves through whichever list the page shows.
    public func move(_ by: Int, _ store: Store) {
        func next(_ all: [String], _ now: String?) -> String? {
            all.isEmpty ? nil : all[(now.flatMap(all.firstIndex(of:)).map { $0 + by + all.count } ?? (by > 0 ? 0 : all.count - 1)) % all.count]
        }
        confirming = nil
        switch page {
        case .work, .ops, .summary, .spend: showActivity(); store.moveItem(by, in: visible(store))
        case .definition: routine = next(store.agent?.routines?.map(\.name) ?? [], routine)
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
    public func editable(_ store: Store) -> FleetFile? {
        switch page {
        case .work, .ops, .summary, .spend: nil
        case .definition where routine == nil: store.agent.map { .agent($0.name) }
        case .definition: store.agent?.routines?.first { $0.name == routine }.map { .routine($0.name, agent: store.lane!) }
        case .memory: (file ?? files.first?.path).map { .memory($0) }
        }
    }

    public func zoom(_ by: Int) {
        let all = Span.allCases, at = all.firstIndex(of: span)! + by
        if all.indices.contains(at) { span = all[at] }
    }

    /// The open run, else the latest of the conversation on screen. An agent can be on other threads
    /// too, so its latest run counts only when no conversation shows.
    public func current(_ store: Store) -> Session? {
        if page == .ops || page == .summary || page == .spend { return nil }
        let runs = store.lane.flatMap { store.snapshot.runs[$0] } ?? []
        if let opened = openRun { return runs.first { $0.id == opened.id } ?? opened }
        var mine = runs
        if page == .work, let shown = store.shown {
            let thread: String? = switch shown {
            case .thread(let t): t.id
            case .question(let q): store.detail?.thread.id ?? runs.first { $0.id == q.sessionId }?.threadId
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
    public func asked(_ store: Store) -> Question? {
        guard let shown = store.shown, !store.selectionGone else { return nil }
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

    /// Leaves any other page or run for whatever gets selected.
    public func showActivity() {
        trail = []
        page = .work
        backToNow()
    }

    /// Opens the selected agent's run before or after the one that's open.
    public func step(_ by: Int, _ store: Store) {
        guard let lane = openRun?.agentId ?? store.lane ?? store.snapshot.lanes.first, let runs = store.snapshot.runs[lane], !runs.isEmpty else { return }
        let at = openRun.flatMap { run in runs.firstIndex { $0.id == run.id } } ?? runs.count
        guard at + by < runs.count else { backToNow(); return }
        let run = runs[max(at + by, 0)]
        if store.lane != lane { store.select(lane: lane) }
        if opened != nil, page == .work { turn(to: run) } else { open(run) }
    }

    /// Comes back to the document it was opened from, if `source` is given.
    /// Turns from the open run to another, keeping the way back.
    func turn(to run: Session) {
        confirming = nil
        opened = run
        reveal(run)
    }

    func open(_ run: Session, from source: Store? = nil) {
        if let source, page != .work { remember(source) } else { trail = [] }
        page = .work
        confirming = nil
        opened = run
        reveal(run)
    }
}

public struct MainView: View {
    var store: Store
    @Bindable var state: WindowState
    var leading: Double
    @Environment(\.accessibilityReduceMotion) private var still

    /// `leading` leaves room for the window's own buttons.
    public init(store: Store, state: WindowState, leading: Double = 18) {
        self.store = store
        self.state = state
        self.leading = leading
    }

    /// A link in what an agent wrote. Runs open here, and the rest in the browser.
    private func follow(_ link: URL) -> OpenURLAction.Result {
        guard link.scheme == "fleet-run" else { return link.scheme == "https" ? .systemAction : .discarded }
        let id = String(link.absoluteString.dropFirst("fleet-run:".count)), turn = state.turns
        Task {
            // Nothing opens over a page you've gone to since.
            if let run = try? await store.session(id), state.turns == turn { state.open(run, from: store) }
        }
        return .handled
    }

    public var body: some View {
        // Nothing on screen changes faster than a minute unless Fleet says so.
        TimelineView(.periodic(from: .now, by: 20)) { context in
            GeometryReader { area in
                let list = state.showsList && store.loaded
                ZStack(alignment: .topLeading) {
                    VStack(spacing: 0) {
                        if store.loaded { loaded(now: context.date, height: area.size.height - 86 - Pane.gap) } else { Starting(store: store) }
                    }
                    .frame(maxWidth: .infinity, maxHeight: .infinity).padding([.trailing, .bottom], Pane.gap)
                    .safeAreaInset(edge: .top, spacing: 0) { Masthead(store: store, state: state, now: context.date, leading: list ? Pane.gap : leading) }
                    .padding(.leading, list ? Drawer.width + Pane.gap * 2 : Pane.gap)
                    if list { Drawer(store: store, state: state, now: context.date).padding(8).transition(.move(edge: .leading)) }
                }
                .animation(still ? nil : .snappy(duration: 0.22), value: list)
                .animation(still ? nil : .snappy(duration: 0.22), value: state.showsTimeline)
            }
        }
        .disabled(state.overlay != nil).accessibilityHidden(state.overlay != nil)
        .environment(\.openURL, OpenURLAction(handler: follow))
        #if os(macOS)
        // The window is clear, so this shows what's behind it. Regular glass, because clear glass barely blurs
        // while the window is in front, and text behind then runs into the list.
        .background { Theme.sheet.glassEffect(.regular, in: .rect).ignoresSafeArea() }
        #else
        .background(Theme.ground)
        #endif
        .overlay {
            switch state.overlay {
            case .search: SearchView(store: store, state: state)
            case .newThread: NewThread(store: store, state: state)
            case .shortcuts: ShortcutList(state: state)
            case .log(let run): LogView(store: store, state: state, run: run)
            case .edit(let file): EditorPanel(store: store, state: state, file: file)
            case .runLater(let agent, let routine): RunLater(store: store, state: state, agent: agent, routine: routine)
            case .newRoutine(let agent): NewRoutine(store: store, state: state, agent: agent)
            case .newAgent: NewAgent(store: store, state: state)
            case .deleteAgent(let name): DeleteAgent(store: store, state: state, name: name)
            case .alert(let alert): AlertPanel(store: store, state: state, alert: alert)
            case .faults: FaultPanel(store: store, state: state)
            case .correct(let thread): CorrectOps(store: store, state: state, thread: thread)
            case nil: EmptyView()
            }
        }
        .onAppear { store.showsDetail = true }
        .onDisappear { store.showsDetail = false }
        .onChange(of: store.lane) { state.changedAgent(store) }
        .task(id: state.stop(store)) {
            try? await Task.sleep(for: .milliseconds(40))
            if !Task.isCancelled { state.arrived(store) }
        }
        .onChange(of: state.page, initial: true) { store.holdsAgent = state.page != .work }
        .onChange(of: store.selected) { if state.opened?.agentId != store.lane { state.closeRun() } }
    }

    @ViewBuilder private func loaded(now: Date, height: Double) -> some View {
        // In a small window the tracks and the question scroll, so the conversation keeps some room.
        let asking = if case .question(let question)? = store.shown { state.opened == nil || state.opened?.id == question.sessionId } else { false }
        let reviewing = if case .thread(let thread)? = store.shown, state.opened == nil { thread.opsVerdict != nil } else { false }
        let banners = (store.offline != nil || state.hasFaults(store) ? 1 : 0) + (store.lane.map { store.problems[Store.key(nil, of: $0)] != nil } == true ? 1 : 0)
        let split = Split(content: ScoreRow.all(store, state).map(\.height).reduce(0, +), area: height - SplitHandle.thick - Double(banners) * (34 + Pane.gap), roomy: asking ? 530 : reviewing ? 420 : 310, tight: asking ? 420 : 240)
        let _ = state.split = split
        if let offline = store.offline {
            Banner(text: offline + " Reconnecting. What you see may be out of date.")
        } else if state.hasFaults(store) {
            FaultBanner(store: store, state: state)
        }
        if let agent = store.lane, let notice = store.problems[Store.key(nil, of: agent)] { Banner(text: agent + ": " + notice.text) }
        // What a document covers stays as it was, down to where you'd scrolled. Turned off, it can't take a key or a click.
        ZStack(alignment: .topLeading) {
            VStack(spacing: 0) { work(now: now, split: split) }.shown(state.page == .work)
            if let agent = store.lane, state.keeps(.definition, store) {
                DefinitionView(store: store, state: state, agent: agent, now: now).background(alignment: .top) { Glow(store: store) }.pane().id("definition:" + agent).shown(state.page == .definition)
            }
            if state.keeps(.ops, store) {
                OpsView(store: store, state: state, thread: state.opsThread, now: now).pane().id(state.opsThread).shown(state.page == .ops)
            }
            if state.keeps(.spend, store) { SpendView(store: store, state: state, now: now).pane().shown(state.page == .spend) }
            if state.keeps(.summary, store) { SummaryView(store: store, state: state, now: now).pane().shown(state.page == .summary) }
            if state.keeps(.memory, store) {
                Document(title: "Notes", state: state, store: store) { MemoryView(store: store, state: state, agent: store.lane ?? "", now: now) }.background(alignment: .top) { Glow(store: store) }.pane().id("memory:" + (store.lane ?? "")).shown(state.page == .memory)
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
    }

    @ViewBuilder private func work(now: Date, split: Split) -> some View {
        if state.showsTimeline { ScoreView(store: store, state: state, now: now, split: split).pane(); SplitHandle(state: state) }
        VStack(spacing: 0) { conversation(now: now, split: split) }.background(alignment: .top) { Glow(store: store) }.pane()
    }

    @ViewBuilder private func conversation(now: Date, split: Split) -> some View {
        if let run = state.opened {
            // As last loaded, so one that's still going stays current.
            RunHeader(store: store, state: state, run: current(run), now: now)
        } else if let item = store.shown { ThreadHeader(store: store, state: state, item: item, now: now).id(item.id) }
        // Not over a run it has nothing to do with.
        if case .question(let question) = store.shown, state.opened == nil || state.opened?.id == question.sessionId { WithTrackHeight(state: state, split: split) { tracks in QuestionSheet(store: store, question: question, now: now, shortcuts: state.hasKeyboard && state.page == .work, focus: state.focus(.answer), onFocus: { state.confirming = nil }, limit: max(split.area - tracks - 240, 160)) } }
        ZStack(alignment: .topLeading) {
            ThreadView(store: store, state: state, now: now).shown(state.opened == nil)
            if let run = state.opened { RunView(store: store, state: state, run: current(run), now: now).id(run.id) }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
    }

    private func current(_ run: Session) -> Session { store.snapshot.runs[run.agentId]?.first { $0.id == run.id } ?? run }
}

extension View {
    /// Keeps a covered view's place without letting it be seen, clicked, typed in or read aloud.
    fileprivate func shown(_ on: Bool) -> some View { opacity(on ? 1 : 0).disabled(!on).allowsHitTesting(on).accessibilityHidden(!on) }
}

/// Something to read or edit, over the work it's about.
private struct Document<Content: View>: View {
    var title: String
    var state: WindowState
    var store: Store
    @ViewBuilder var content: Content

    var body: some View {
        VStack(spacing: 0) {
            HStack {
                Text(title).font(.fleet(13, 640)).foregroundStyle(Theme.text).accessibilityAddTraits(.isHeader)
                Spacer(minLength: 0)
                Button { state.back(store) } label: {
                    Image(systemName: "xmark").font(.system(size: 12, weight: .semibold)).foregroundStyle(Theme.muted).frame(width: 28, height: 28).contentShape(.rect)
                }
                .buttonStyle(.plain).keyboardShortcut(state.confirming == nil && state.correcting == nil ? .cancelAction : nil).help("Close (Esc)").accessibilityLabel("Close \(title)")
            }
            .padding(.leading, 28).padding(.trailing, 16).frame(height: 38)
            .overlay(alignment: .bottom) { Theme.rule.opacity(0.6).frame(height: 1) }
            content.frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        }
    }
}

private struct Starting: View {
    var store: Store

    var body: some View {
        VStack(spacing: 10) {
            if let offline = store.offline {
                Text(verbatim: store.notRunning ? offline : "Fleet returned an error").font(.fleet(21, 610, width: 92))
                Text(store.notRunning ? "To start it, run `fleet restart` in a terminal. This window connects by itself."
                    : "\(offline) Trying again.")
                    .font(.fleet(14)).foregroundStyle(Theme.muted).multilineTextAlignment(.center)
            }
        }
        .foregroundStyle(Theme.text).frame(maxWidth: 440, maxHeight: .infinity).frame(maxWidth: .infinity)
    }
}

struct Banner: View {
    var text: String
    var leads = false

    var body: some View {
        HStack(spacing: 9) {
            Rectangle().fill(Theme.failed).frame(width: 9, height: 9)
            Text(verbatim: text).font(.fleet(13, 560)).foregroundStyle(Theme.text).lineLimit(1)
            if leads { Image(systemName: "chevron.right").font(.system(size: 9, weight: .semibold)).foregroundStyle(Theme.muted) }
            Spacer(minLength: 0)
        }
        .padding(.horizontal, 20).padding(.vertical, 8).contentShape(.rect)
        .background(Theme.failed.opacity(0.12)).background(Theme.ground).clipShape(.rect(cornerRadius: 12)).padding(.bottom, Pane.gap)
    }
}

/// A solid, rounded surface. The desktop shows between one and the next.
enum Pane {
    static let gap = 8.0, corner = 16.0
}

extension View {
    fileprivate func pane() -> some View { background(Theme.ground).clipShape(.rect(cornerRadius: Pane.corner)) }
}

/// The selected agent's color at the top of its page, fading out before the text.
private struct Glow: View {
    var store: Store
    @Environment(\.colorScheme) private var scheme

    var body: some View {
        if let agent = store.lane {
            let color = Theme.agent(agent, isOps: store.agent?.isOps == true)
            LinearGradient(colors: [color.opacity(scheme == .dark ? 0.12 : 0.13), color.opacity(0)], startPoint: .top, endPoint: .bottom).frame(height: 130).allowsHitTesting(false)
        }
    }
}

extension View {
    /// Glass for a small group of controls over the page.
    fileprivate func floating() -> some View { frame(height: 36).background(Theme.veil, in: .capsule).glassEffect(.regular, in: .capsule) }
}

struct Masthead: View {
    var store: Store
    @Bindable var state: WindowState
    var now: Date
    var leading: Double

    var body: some View {
        HStack(spacing: 8) {
            if !state.showsList {
                PaneButton(symbol: "sidebar.left", label: "Show threads (\(Shortcut.drawer.keys))", ink: Theme.muted) { state.showsList = true }.padding(.horizontal, 4).floating()
            }
            // These pages are about every agent, so naming the one you came from would mislead.
            if state.page != .ops, state.page != .summary, state.page != .spend {
                HStack(spacing: 10) {
                    if let agent = store.lane { title(agent) }
                    // Agents share some notes, so this stays without one.
                    if store.loaded {
                        PaneButton(symbol: "note.text", label: "Notes (\(Shortcut.memory.keys))", ink: state.page == .memory ? Theme.text : Theme.muted) { state.toggle(.memory, store) }
                            .accessibilityAddTraits(state.page == .memory ? .isSelected : [])
                    }
                }
                .padding(.leading, store.lane == nil ? 4 : 12).padding(.trailing, 6).floating()
            }
            Spacer(minLength: 0)
            if !state.showsList, !store.snapshot.questions.isEmpty { badge }
            // None of these is about the agent on the left, so they sit apart.
            if store.loaded {
                HStack(spacing: 6) {
                    if store.summary != nil || store.snapshot.agents.contains(where: \.isOps) { SummaryButton(store: store, state: state) }
                    let onSpend = state.page == .spend, ink = onSpend ? Theme.text : Theme.muted
                    BarButton(title: "Spend", ink: ink) { state.toggle(.spend, store) } mark: { Image(systemName: "chart.bar").font(.system(size: 12, weight: .medium)).foregroundStyle(ink) }
                        .tip(.spend, onSpend ? "Close spend" : "What runs cost").accessibilityAddTraits(onSpend ? .isSelected : [])
                    if let ops = store.snapshot.agents.first(where: \.isOps)?.name {
                        let on = state.page == .ops, now = LaneState(store.snapshot, agent: ops, now: now)
                        BarButton(title: "Ops", ink: on ? Theme.text : Theme.ops) { state.toggleOps(store) } mark: {
                            HStack(spacing: 7) {
                                // It has no track of its own on the timeline, so this is where its trouble shows.
                                if now.tone == .waiting || now.tone == .failed { ToneMark(tone: now.tone) }
                                Glyph(ops, size: 16, color: Theme.ops)
                            }
                        }
                        .tip(.ops, on ? "Close Ops" : now.tone == .waiting || now.tone == .failed ? "Ops: " + now.text : "What Ops decided and did").accessibilityAddTraits(on ? .isSelected : []).accessibilityValue(now.text)
                    }
                }
                .padding(.horizontal, 8).floating()
            }
            // Keeps its place on pages without a timeline, so the buttons beside it never move.
            PaneButton(symbol: "rectangle.topthird.inset.filled", label: (state.showsTimeline ? "Hide timeline" : "Show timeline") + " (\(Shortcut.timeline.keys))",
                       ink: state.showsTimeline ? Theme.text : Theme.muted) { state.showsTimeline.toggle() }.padding(.horizontal, 4).floating().shown(state.hasTimeline)
        }
        .padding(.leading, leading).padding(.trailing, 12).frame(height: 52)
    }

    private var badge: some View {
        Button { state.showActivity(); store.select(store.snapshot.items.first) } label: {
            Text(counted(store.snapshot.questions.count, "question", "questions")).font(.fleet(13, 640))
                .foregroundStyle(Theme.ink).padding(.horizontal, 10).frame(height: 26)
                // A plain background would stretch up behind the title bar.
                .background(Theme.yellow, ignoresSafeAreaEdges: [])
        }
        .buttonStyle(.plain).tip(.oldest, "Go to the oldest question").lineLimit(1).fixedSize()
    }

    /// The name opens the agent's own screen, and the arrow beside it switches agents.
    private func title(_ agent: String) -> some View {
        let now = LaneState(store.snapshot, agent: agent, now: now), on = state.page == .definition
        return HStack(spacing: 0) {
            Button { state.toggle(.definition, store) } label: {
                HStack(spacing: 10) {
                    Glyph(agent, size: 21, color: Theme.agent(agent, isOps: store.agent?.isOps == true))
                    Text(verbatim: agent).font(.fleet(15, 640)).foregroundStyle(Theme.text)
                    if !store.unsaved(of: agent).isEmpty { Circle().fill(Theme.now).frame(width: 7, height: 7).help("Unsaved changes").accessibilityLabel("Unsaved changes") }
                }
                .frame(height: 30).contentShape(.rect)
            }
            .buttonStyle(.plain).tip(.definition, "\(on ? "Close" : "Open") \(agent)").accessibilityAddTraits(on ? .isSelected : [])
            chooser(agent)
            condition(now).padding(.leading, 8)
        }
        .lineLimit(1).fixedSize()
    }

    private func chooser(_ agent: String) -> some View {
        Menu {
            ForEach(store.snapshot.lanes, id: \.self) { name in
                Toggle(name, isOn: Binding { name == agent } set: { _ in state.turn(to: name, store) })
            }
            if let found = store.agent {
                Divider()
                Button("New Routine…") { state.overlay = .newRoutine(agent) }.tip(.newRoutine)
                Button(found.isHeld ? "Resume Schedules" : "Pause Schedules") { Task { await store.hold(!found.isHeld, of: agent) } }.tip(.hold)
                Divider()
                Button("Ops…") { state.toggleOps(store) }.tip(.ops)
                Button("New Agent…") { state.overlay = .newAgent }.tip(.newAgent)
            }
        } label: {
            Image(systemName: "chevron.down").font(.system(size: 9, weight: .bold)).foregroundStyle(Theme.muted).frame(width: 26, height: 30).contentShape(.rect)
        }
        .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).fixedSize()
        .help("Switch agent (\(Shortcut.previousAgent.keys) and \(Shortcut.nextAgent.keys))").accessibilityLabel("Switch agent")
    }

    /// Quieter than the name. The mark carries the urgency, so the words don't have to.
    private func condition(_ now: LaneState) -> some View {
        HStack(spacing: 7) {
            ToneMark(tone: now.tone)
            Text(now.text).font(.fleet(12, 420)).foregroundStyle(Theme.muted)
        }
    }
}

private struct ToneMark: View {
    var tone: LaneState.Tone

    @ViewBuilder var body: some View {
        switch tone {
        case .waiting: Diamond().fill(Theme.yellow).overlay { Diamond().stroke(Theme.text, lineWidth: 1) }.frame(width: 9, height: 9)
        case .active: Rectangle().fill(Theme.working).frame(width: 9, height: 5)
        case .failed: Rectangle().fill(Theme.failed).frame(width: 7, height: 7)
        case .quiet, .plain: EmptyView()
        }
    }
}

private struct PaneButton: View {
    var symbol, label: String
    var ink: Color
    var action: () -> Void

    var body: some View {
        Button(action: action) {
            Image(systemName: symbol).font(.system(size: 14)).foregroundStyle(ink).frame(width: 28, height: 26).contentShape(.rect)
        }
        .buttonStyle(.plain).help(label).accessibilityLabel(label)
    }
}

/// A question is solid, a thread that needs you is outlined, and a failure is a square.
struct Mark: View {
    var item: Item

    var body: some View {
        Group {
            switch item {
            case .question:
                Diamond().fill(Theme.yellow).overlay { Diamond().stroke(Theme.text, lineWidth: 1.2) }.frame(width: 13, height: 13)
            case .thread(let t) where t.isClosed:
                Image(systemName: t.disposition == "verified" ? "checkmark" : "minus").font(.system(size: 9, weight: .bold)).foregroundStyle(Theme.muted)
            case .thread(let t) where t.lastFailed:
                Rectangle().fill(Theme.failed).frame(width: 10, height: 10)
            case .thread(let t) where t.needsAttention:
                Diamond().stroke(Theme.text, lineWidth: 1.2).frame(width: 13, height: 13)
            case .thread(let t) where t.working && t.needsYou:
                Diamond().fill(Theme.yellow).overlay { Diamond().stroke(Theme.text, lineWidth: 1.2) }.frame(width: 11, height: 11)
            case .thread(let t) where t.working:
                Rectangle().fill(Theme.working).frame(width: 12, height: 6)
            case .thread:
                Circle().stroke(Theme.muted, lineWidth: 1.2).frame(width: 8, height: 8)
            }
        }
        .frame(width: 16, height: 16).accessibilityHidden(true)
    }
}

struct ItemRow: View {
    var item: Item
    var now: Date
    var selected = false
    var isOps = false

    var body: some View {
        HStack(alignment: .top, spacing: 8) {
            Mark(item: item)
            // The age shares the second line, so the title gets the full width.
            VStack(alignment: .leading, spacing: 3) {
                Text(verbatim: item.title).font(.fleet(13.5, item.needsYou ? 580 : 440)).foregroundStyle(Theme.text).lineLimit(2)
                HStack(spacing: 8) {
                    HStack(spacing: 5) {
                        if let agent = item.agent { Glyph(agent, size: 11, color: Theme.agent(agent, isOps: isOps)) }
                        Text(verbatim: detail).lineLimit(1)
                    }
                    Spacer(minLength: 0)
                    Text(age(item.at, now: now)).lineLimit(1).fixedSize()
                }
                .font(.fleet(12)).foregroundStyle(Theme.muted)
            }
        }
        .multilineTextAlignment(.leading)
        .padding(.vertical, 9).padding(.horizontal, 10)
        .background(selected ? Theme.text.opacity(0.08) : .clear)
        .contentShape(.rect)
        .accessibilityElement(children: .combine)
        .accessibilityAddTraits(selected ? .isSelected : [])
    }

    private var detail: String {
        let agent = item.agent ?? "Fleet"
        switch item {
        case .question: return agent + ", question"
        case .thread(let t):
            if let verdict = t.opsVerdict { return agent + ", " + verdict }
            if t.isClosed { return agent + ", " + t.disposition }
            if t.lastFailed { return agent + ", failed" }
            if t.disposition != "open" { return agent + ", " + t.disposition }
            return !t.working ? agent : agent + (t.needsYou ? ", waiting for you" : ", working")
        }
    }
}

/// Everything open, down the full height of the window.
struct Drawer: View {
    static let width = 280.0
    var store: Store
    var state: WindowState
    var now: Date
    @State private var hovered: String?

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: 4) {
                Spacer()
                PaneButton(symbol: "square.and.pencil", label: "New thread (\(Shortcut.newThread.keys))", ink: Theme.text) { state.overlay = .newThread }
                PaneButton(symbol: "sidebar.left", label: "Hide threads (\(Shortcut.drawer.keys))", ink: Theme.muted) { state.showsList = false }
            }
            .padding(.trailing, 8).frame(height: 36).padding(.bottom, 8)
            Button { state.overlay = .search } label: {
                HStack(spacing: 8) {
                    Image(systemName: "magnifyingglass").font(.system(size: 11))
                    Text("Search").font(.fleet(13))
                    Spacer(minLength: 0)
                    Text("⌘K").font(.time(11)).accessibilityHidden(true)
                }
                .foregroundStyle(Theme.muted).padding(.horizontal, 10).frame(height: 30)
                .background(Theme.text.opacity(0.06), in: .rect(cornerRadius: 6)).contentShape(.rect)
            }
            .buttonStyle(.plain).tip(.search).padding(.horizontal, 12)
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 1) {
                    let urgent = store.snapshot.items.filter(\.needsYou), others = store.snapshot.items.filter { !$0.needsYou }
                    let rest = others.filter(state.threadFilter.keeps)
                    heading("Needs you").padding(.top, 18)
                    if urgent.isEmpty { Text("Nothing is waiting for you.").font(.fleet(13)).foregroundStyle(Theme.muted).padding(.horizontal, 10) }
                    ForEach(urgent) { row($0) }
                    if !store.snapshot.alerts.isEmpty {
                        heading("Alerts").padding(.top, 22)
                        ForEach(store.snapshot.alerts) { alert($0) }
                    }
                    if !others.isEmpty || state.showsClosed || state.threadFilter.isOn {
                        HStack(alignment: .firstTextBaseline) { heading("Open threads"); Spacer(minLength: 0); filter }.padding(.top, 22)
                        ForEach(rest) { row($0) }
                        if rest.isEmpty { quiet(others.isEmpty ? "None." : "None match.") }
                    }
                    closed
                }
                .padding(.horizontal, 8).padding(.bottom, 14)
            }
            .scrollBounceBehavior(.basedOnSize)
        }
        .frame(width: Self.width)
        // A tint on the window's glass. Its own would be a second blur as tall as the window.
        .background(Theme.veil).clipShape(.rect(cornerRadius: Pane.corner))
        .overlay { RoundedRectangle(cornerRadius: Pane.corner).strokeBorder(Theme.text.opacity(0.08)) }
    }

    private func quiet(_ text: String) -> some View { Text(text).font(.fleet(13)).foregroundStyle(Theme.muted).padding(.horizontal, 10) }

    private var filter: some View {
        @Bindable var state = state
        return Menu {
            Picker("Show", selection: $state.threadFilter.kind) { ForEach(ThreadFilter.Kind.allCases, id: \.self) { Text($0.rawValue).tag($0) } }.pickerStyle(.inline)
            Picker("Agent", selection: $state.threadFilter.agent) {
                Text("Every agent").tag(String?.none)
                ForEach(store.snapshot.lanes, id: \.self) { Text($0).tag(Optional($0)) }
            }
            .pickerStyle(.inline)
        } label: {
            HStack(spacing: 5) {
                if state.threadFilter.isOn { Text(state.threadFilter.name).font(.fleet(12)).lineLimit(1) }
                Image(systemName: "line.3.horizontal.decrease").font(.system(size: 11, weight: .medium))
            }
            .foregroundStyle(state.threadFilter.isOn ? Theme.text : Theme.muted).padding(.trailing, 10).contentShape(.rect)
        }
        .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).fixedSize()
        .help("Filter threads (\(Shortcut.onlyAgent.keys) for this agent’s)").accessibilityLabel("Filter threads, \(state.threadFilter.isOn ? state.threadFilter.name : "showing all")")
    }

    @ViewBuilder private var closed: some View {
        Button { state.showsClosed.toggle() } label: {
            HStack(spacing: 6) {
                Text("Closed threads").font(.fleet(13, 640))
                Image(systemName: "chevron.right").font(.system(size: 8, weight: .bold)).rotationEffect(.degrees(state.showsClosed ? 90 : 0)).accessibilityHidden(true)
            }
            .foregroundStyle(state.showsClosed ? Theme.text : Theme.muted).padding(.horizontal, 10).padding(.vertical, 5).contentShape(.rect)
        }
        .buttonStyle(.plain).padding(.top, 18).tip(.closed, state.showsClosed ? "Hide closed threads" : "Show closed threads").accessibilityAddTraits(.isHeader).accessibilityValue(state.showsClosed ? "Shown" : "Hidden")
        if state.showsClosed {
            let past = (store.past ?? []).map(Item.thread).filter(state.threadFilter.keeps)
            Group {
                ForEach(past) { row($0) }
                if let problem = store.pastProblem { quiet(problem) } else if store.past == nil { quiet("Loading.") } else if past.isEmpty { quiet(state.threadFilter.isOn ? "None match." : "None.") }
                if store.pastIsPartial { quiet("Older threads aren’t listed.").padding(.top, 6) }
            }
            .task(id: store.snapshot.threads) { await store.loadPast() }
        }
    }

    private func isOps(_ agent: String?) -> Bool { store.snapshot.agents.contains { $0.isOps && $0.name == agent } }

    private func alert(_ alert: Trouble) -> some View {
        Button { state.open(alert, store) } label: {
            HStack(alignment: .top, spacing: 8) {
                Rectangle().stroke(Theme.failed, lineWidth: 1.5).frame(width: 9, height: 9).frame(width: 16, height: 16).accessibilityHidden(true)
                VStack(alignment: .leading, spacing: 3) {
                    Text(verbatim: alert.title).font(.fleet(13.5, 500)).foregroundStyle(Theme.text).lineLimit(2)
                    HStack(spacing: 8) {
                        HStack(spacing: 5) { Glyph(alert.agent, size: 11, color: Theme.agent(alert.agent, isOps: isOps(alert.agent))); Text(verbatim: alert.agent).lineLimit(1) }
                        Spacer(minLength: 0)
                        if let at = alert.at { Text(age(at, now: now)).fixedSize() }
                    }
                    .font(.fleet(12)).foregroundStyle(Theme.muted)
                }
            }
            .multilineTextAlignment(.leading).padding(.vertical, 9).padding(.horizontal, 10).contentShape(.rect)
        }
        .buttonStyle(.plain).background(hovered == alert.id ? Theme.text.opacity(0.04) : .clear).clipShape(.rect(cornerRadius: 6))
        .help("Open this alert" + (store.snapshot.alerts.first?.id == alert.id ? " (\(Shortcut.alert.keys))" : ""))
        .onHover { if $0 { hovered = alert.id } else if hovered == alert.id { hovered = nil } }
    }

    private func heading(_ title: String) -> some View {
        Text(title).font(.fleet(13, 640)).foregroundStyle(Theme.text).padding(.horizontal, 10).padding(.bottom, 5)
            .accessibilityAddTraits(.isHeader)
    }

    private func row(_ item: Item) -> some View {
        Button { state.showActivity(); store.select(item) } label: { ItemRow(item: item, now: now, selected: store.selected == item.id && state.page != .summary && state.page != .spend && state.page != .ops, isOps: isOps(item.agent)) }
            // A row that moves between sections would otherwise keep showing what it said in the first.
            .buttonStyle(.plain).id((item.needsYou ? "needs:" : "rest:") + item.id)
            .background(hovered == item.id ? Theme.text.opacity(0.04) : .clear)
            .clipShape(.rect(cornerRadius: 6))
            .onHover { if $0 { hovered = item.id } else if hovered == item.id { hovered = nil } }
    }
}

public struct ThreadFilter: Equatable {
    enum Kind: String, CaseIterable { case any = "Any thread", working = "Working", delivered = "Delivered", reviewed = "Reviewed by Ops" }
    var kind = Kind.any
    public internal(set) var agent: String?
    var isOn: Bool { kind != .any || agent != nil }
    var name: String { [kind == .any ? nil : kind.rawValue, agent].compactMap { $0 }.joined(separator: ", ") }

    func keeps(_ item: Item) -> Bool {
        guard case .thread(let t) = item, agent == nil || t.agentId == agent else { return false }
        return switch kind {
        case .any: true
        case .working: t.working
        case .delivered: t.disposition == "delivered"
        case .reviewed: t.review != nil
        }
    }
}

struct SearchView: View {
    var store: Store
    @Bindable var state: WindowState
    @State private var cursor = 0
    @State private var notes: [String] = []

    /// Agents, routines and notes come up only by name, so typing stays quick.
    private enum Found: Identifiable {
        case item(Item), agent(String), routine(String, String), note(String), inside(String)
        var id: String {
            switch self {
            case .item(let item): item.id
            case .agent(let name): "agent:" + name
            case .routine(let name, let agent): "routine:" + agent + ":" + name
            case .note(let path): "note:" + path
            case .inside: "inside"
            }
        }
    }

    private var found: [Found] {
        let items = store.snapshot.matches(state.query, past: store.past ?? []).map(Found.item)
        let words = state.query.lowercased().split(whereSeparator: \.isWhitespace)
        guard !words.isEmpty else { return items }
        func fits(_ name: String) -> Bool { let name = name.lowercased(); return words.allSatisfy { name.contains($0) } }
        let agents = store.snapshot.lanes.filter(fits).map(Found.agent)
        let routines = store.snapshot.agents.flatMap { agent in (agent.routines ?? []).filter { fits($0.name) }.map { Found.routine($0.name, agent.name) } }
        return agents + routines + items + notes.filter(fits).prefix(8).map(Found.note) + [.inside(state.query)]
    }
    @FocusState private var focused: Bool

    var body: some View {
        let found = found
        ZStack(alignment: .top) {
            Color.black.opacity(0.35).contentShape(.rect).onTapGesture(perform: close).accessibilityHidden(true)
            VStack(spacing: 0) {
                HStack(spacing: 12) {
                    TextField(text: $state.query) { Text("Threads, agents, routines and notes").foregroundStyle(Theme.muted) }
                        .textFieldStyle(.plain).font(.fleet(18)).foregroundStyle(Theme.text).focused($focused)
                        .onKeyPress(.downArrow) { cursor = min(cursor + 1, max(found.count - 1, 0)); return .handled }
                        .onKeyPress(.upArrow) { cursor = max(cursor - 1, 0); return .handled }
                        .onKeyPress(.escape) { close(); return .handled }
                        .onSubmit { if found.indices.contains(cursor) { open(found[cursor]) } }
                    Button("Close", action: close).buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).keyboardShortcut(.cancelAction).help("Close (Esc)")
                }
                .padding(16)
                Theme.rule.frame(height: 1)
                ScrollViewReader { scroll in
                    Capped(limit: 380) {
                        ScrollView {
                            LazyVStack(spacing: 0) {
                                ForEach(Array(found.enumerated()), id: \.element.id) { index, one in
                                    Button { open(one) } label: { row(one, on: index == cursor) }.buttonStyle(.plain)
                                }
                                if found.isEmpty {
                                    Text("Nothing is open.").font(.fleet(13.5)).foregroundStyle(Theme.muted).padding(20)
                                }
                            }
                            .padding(6)
                        }
                    }
                    .onChange(of: cursor) { if found.indices.contains(cursor) { scroll.scrollTo(found[cursor].id) } }
                }
            }
            .frame(maxWidth: 560)
            .background(Theme.ground, in: .rect(cornerRadius: 10)).clipShape(.rect(cornerRadius: 10))
            .shadow(color: .black.opacity(0.3), radius: 24, y: 10).padding(.top, 72)
            .accessibilityAddTraits(.isModal)
        }
        .onAppear { focused = true }
        .task { await store.loadPast() }
        .task { notes = await store.notePaths() }
        .onChange(of: state.query) { cursor = 0 }
    }

    @ViewBuilder private func row(_ found: Found, on: Bool) -> some View {
        switch found {
        case .item(let item): ItemRow(item: item, now: .now, selected: on)
        case .agent(let name): place(name, "Agent", on)
        case .routine(let name, let agent): place(name, agent + ", routine", on)
        case .note(let path): place(path, "Notes", on)
        case .inside(let words): place("Search inside notes for “\(words)”", nil, on)
        }
    }

    private func place(_ name: String, _ kind: String?, _ on: Bool) -> some View {
        VStack(alignment: .leading, spacing: 3) {
            Text(verbatim: cleanLine(name)).font(.fleet(13.5, 440)).foregroundStyle(Theme.text).lineLimit(1).truncationMode(.middle)
            if let kind { Text(verbatim: cleanLine(kind)).font(.fleet(12)).foregroundStyle(Theme.muted).lineLimit(1) }
        }
        .padding(.leading, 34).padding(.trailing, 10).padding(.vertical, 9).frame(maxWidth: .infinity, alignment: .leading)
        .background(on ? Theme.selected : .clear).contentShape(.rect).accessibilityElement(children: .combine).accessibilityAddTraits(on ? .isSelected : [])
    }

    private func open(_ found: Found) {
        let words = state.query
        close()
        switch found {
        case .item(let item):
            state.showActivity()
            store.select(item)
        case .agent(let name):
            state.turn(to: name, store)
            state.visit(.definition, store)
        case .routine(let name, let agent): state.open(routine: name, of: agent, store)
        case .note(let path): state.open(note: path, store)
        case .inside:
            state.visit(.memory, store)
            state.memoryQuery = words
        }
    }

    private func close() {
        state.overlay = nil
        state.query = ""
    }
}

extension Store {
    /// The selected agent, unless it was deleted.
    public var agent: Agent? { snapshot.agents.first { $0.name == lane } }
}
