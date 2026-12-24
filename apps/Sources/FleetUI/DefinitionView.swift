import FleetKit
import SwiftUI

/// An agent's own screen: what it does on the left, how it runs on the right, all of it changed in place.
struct DefinitionView: View {
    var store: Store
    var state: WindowState
    var agent: String
    var now: Date
    /// The screen of a stack this is, where another of them can show the same agent.
    var step: Place?
    @State private var detail: AgentDetail?
    @State private var updates: [Update] = []
    @State private var charts: [Chart] = []
    @State private var problem: String?
    @State private var showsAll = false
    @State private var isWide = true
    @State private var isRoomy = true
    @State private var isWidest = false
    @Environment(\.isNarrow) private var isNarrow

    var body: some View {
        let unsaved = store.unsaved(of: agent)
        VStack(spacing: 0) {
            header
            if !isNarrow { Situation(store: store, state: state, agent: agent, now: now) }
            ScrollViewReader { scroll in
                ScrollView {
                    // It would cover too much of a small screen if it stayed.
                    if isNarrow, routine == nil { Situation(store: store, state: state, agent: agent, now: now) }
                    VStack(alignment: .leading, spacing: 24) {
                        if current == nil, let found, found.routines?.contains(where: { $0.nextRunAt != nil }) == true || !(store.snapshot.runs[agent] ?? []).isEmpty { DayStrip(store: store, state: state, agent: found, now: now) }
                        page
                    }
                    .padding(.horizontal, Measure.edge).padding(.top, 22).padding(.bottom, 32).frame(maxWidth: .infinity, alignment: .leading).id("top")
                }
                .onChange(of: state.confirming) {
                    guard let asked = state.confirming else { return }
                    // After it's been laid out.
                    Task { scroll.scrollTo(Optional(asked), anchor: .center) }
                }
                .onChange(of: routine) { Task { scroll.scrollTo("top", anchor: .top) } }
            }
            if !unsaved.isEmpty { SaveBar(store: store, state: state, agent: agent, unsaved: unsaved) }
        }
        .foregroundStyle(Theme.text)
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.wide } action: { isWide = $0 }
        .onGeometryChange(for: Bool.self) { $0.size.width >= 1000 } action: { isRoomy = $0 }
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.widest } action: { isWidest = $0 }
        .task(id: Reload(loads: state.page == .definition ? store.loads : nil, routine: routine)) { if state.page == .definition { await load() } }
        .task(id: state.page == .definition ? store.checks : nil) {
            guard state.page == .definition, let fresh = try? await store.metrics(of: agent), !Task.isCancelled, charts != fresh else { return }
            charts = fresh
        }
        .onChange(of: suggestion, initial: true) { state.suggested = suggestion }
        .onDisappear { state.suggested = nil }
    }

    private var routine: String? { if let step { step.routine } else { state.routine } }

    private struct Reload: Equatable {
        /// Nil while another page covers this one.
        var loads: Int?
        var routine: String?
    }

    /// The routine that's open, if it still exists.
    private var current: Routine? { found?.routines?.first { $0.name == routine } }

    private var past: [Session] { detail?.sessions?.map(\.session) ?? [] }

    private var found: Agent? { store.snapshot.agents.first { $0.name == agent } }

    /// Only while it differs from what's in the fields.
    private var suggestion: Limits? {
        guard let fit = detail?.calibration?.suggested, let draft = store.definitions[.agent(agent)] else { return nil }
        let now = draft.limits
        return now.timeoutSecs == fit.timeoutSecs && (fit.maxTurns ?? now.maxTurns) == now.maxTurns && (fit.maxBudgetUsd ?? now.maxBudgetUsd) == now.maxBudgetUsd ? nil : fit
    }

    private func load() async {
        async let own = store.open(.agent(agent))
        // Those with unsaved changes too, so they can't go stale while they're folded away.
        var routines = store.unsaved(of: agent).filter { $0 != .agent(agent) }
        if let routine, found?.routines?.contains(where: { $0.name == routine }) == true, !routines.contains(.routine(routine, agent: agent)) { routines.append(.routine(routine, agent: agent)) }
        for file in routines { await store.open(file) }
        do {
            let fresh = try await store.details(of: agent)
            _ = await own
            if !Task.isCancelled { (detail, problem) = (fresh, nil) }
            // The rest of the page is worth showing even when this can't load.
            if let told = try? await store.updates(of: agent), !Task.isCancelled, updates != told { updates = told }
        } catch { if !Task.isCancelled { problem = (error as? FleetError)?.text ?? "Couldn’t load this agent." } }
    }

    private var header: some View {
        let hasResume = switch Standing(store.snapshot, agent: agent, now: now) { case .stopped, .paused: true; default: false }
        let isHeld = found?.isHeld == true, threads = store.snapshot.items.count { $0.agent == agent }
        return PageHeader(agent: agent, title: agent, isOps: found?.isOps == true) {
            if store.definitions[.agent(agent)] != nil {
                QuietField(label: "Description", text: Binding { store.definitions[.agent(agent)]?["description"].text ?? "" } set: { store.definitions[.agent(agent)]?["description"] = .string($0) },
                           prompt: "What it’s for", size: 14, bare: true)
            } else { Text(verbatim: found?.description ?? "").font(.fleet(14)).frame(height: 24) }
            HStack(spacing: 18) {
                #if os(macOS)
                if threads > 0 { Button(counted(threads, "open thread", "open threads")) { state.list(agent) } }
                #endif
                Button("Notes") { state.visit(.memory) }.tip(.memory, "What \(agent) remembers")
                if found?.isOps == true { Button("What Ops did") { state.toggleOps() }.tip(.ops, "What Ops decided and did") }
            }
            .buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).padding(.top, 3)
        } actions: {
            Group {
                if found?.startsAlone == true { Button("Run now…") { state.confirming = .session(agent) }.tip(.again, "Start \(agent) now") }
                // The band below has the button when that's what it's about.
                if !hasResume {
                    Button(isHeld ? "Resume schedules" : "Pause schedules") { Task { await store.hold(!isHeld, of: agent) } }.tip(.hold, isHeld ? "Let its schedules start runs again" : "Keep its schedules from starting runs")
                }
            }
            .disabled(store.offline != nil || store.working.contains(Store.key(nil, of: agent)))
        } corner: {
            menu
            CloseButton(name: agent, escapes: state.confirming == nil) { state.back() }
        }
    }

    private var menu: some View {
        MoreMenu(name: agent) {
            Button("New Routine…") { state.overlay = .newRoutine(agent) }.tip(.newRoutine)
            #if os(macOS)
            if let path = store.definitions[.agent(agent)]?.path { Button("Show Its File in Finder") { NSWorkspace.shared.activateFileViewerSelecting([URL(filePath: path)]) } }
            #endif
            if found?.isOps == false {
                Divider()
                Button("Delete Agent…") { state.overlay = .deleteAgent(agent) }.help("Delete this agent" + (state.routine == nil ? " (\(Shortcut.delete.keys))" : ""))
            }
        }
        .disabled(store.offline != nil)
    }

    @ViewBuilder private var page: some View {
        let settings = VStack(alignment: .leading, spacing: 10) {
            SectionTitle("Agent settings")
            AgentSettings(store: store, state: state, agent: agent, suggestion: detail?.calibration)
        }
        let watches = WatchList(state: state, watched: store.snapshot.watched.filter { $0.agent == agent }, now: now)
        VStack(alignment: .leading, spacing: 0) {
            Group {
                if let notice = store.problems[Store.key(nil, of: agent)] ?? store.problems[Store.key(.agent(agent))] { NoticeRow(notice: notice) }
                if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) }
                if state.confirming == .session(agent) {
                    ConfirmRow(question: "Run \(agent) now?", detail: "It follows its own instructions once." + (store.unsaved(of: agent).isEmpty ? "" : " Your unsaved changes aren’t used."), verb: "Run now", state: state) { await store.startSession(agent) }
                }
            }
            .padding(.bottom, 14)
            // One thing at a time in the middle. What's beside it is about that thing.
            HStack(alignment: .top, spacing: isWidest ? 56 : Measure.gutter) {
                if isWidest { index.frame(width: 260) }
                VStack(alignment: .leading, spacing: 36) {
                    if let current { RoutinePage(store: store, state: state, routine: current, agent: agent, now: now, hasIndex: isWidest) } else {
                        if !isWidest { routines }
                        runs
                        UpdateList(store: store, state: state, updates: updates, now: now)
                        if !isWide { watches; settings.frame(maxWidth: 440, alignment: .leading) }
                        Measurements(charts: charts)
                        instructions
                    }
                    if let current, !isWide { RoutineAside(store: store, state: state, routine: current, agent: agent, now: now, past: past) }
                }
                .frame(maxWidth: isWidest ? 960 : 820, alignment: .leading)
                if isWide {
                    VStack(alignment: .leading, spacing: 32) {
                        if let current { RoutineAside(store: store, state: state, routine: current, agent: agent, now: now, past: past) } else { watches; settings }
                    }
                    .frame(width: Measure.rail(isWidest))
                }
            }
        }
    }

    /// Always there in a big window, so going from one routine to the next is a single click.
    private var index: some View {
        VStack(alignment: .leading, spacing: 2) {
            Button { state.confirming = nil; state.routine = nil } label: {
                Text("Overview").font(.fleet(14, 600)).padding(.horizontal, 12).frame(maxWidth: .infinity, minHeight: 34, alignment: .leading)
                    .background(current == nil ? Theme.selected : .clear, in: .rect(cornerRadius: 6)).contentShape(.rect)
            }
            .buttonStyle(.plain).accessibilityAddTraits(current == nil ? .isSelected : []).padding(.horizontal, -12)
            Text("Routines").font(.fleet(13, 640)).foregroundStyle(Theme.muted).padding(.top, 16).padding(.bottom, 4).accessibilityAddTraits(.isHeader)
            RoutineList(store: store, state: state, agent: agent, now: now, past: past, isIndex: true)
            LaterList(store: store, later: detail?.oneShots ?? [])
            VStack(alignment: .leading, spacing: 9) { adders }.padding(.top, 14)
        }
    }

    @ViewBuilder private var adders: some View {
        Button("New routine…") { state.overlay = .newRoutine(agent) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).disabled(store.offline != nil).tip(.newRoutine, "Add a routine to \(agent)")
        Button("Run once later…") { state.overlay = .runLater(agent, routine) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).disabled(store.offline != nil).tip(.runLater, "Run \(agent) one time, when you say")
    }

    private var routines: some View {
        VStack(alignment: .leading, spacing: 0) {
            SectionTitle("Routines") { adders }
            RoutineList(store: store, state: state, agent: agent, now: now, past: past, isIndex: isNarrow).padding(.top, 6)
            LaterList(store: store, later: detail?.oneShots ?? [])
        }
    }

    private var instructions: some View {
        VStack(alignment: .leading, spacing: 10) {
            SectionTitle("Instructions")
            FileFrame(name: "agent.md") { WriteButton(store: store, state: state, file: .agent(agent), hasKey: state.routine == nil) } content: { Instructions(store: store, state: state, file: .agent(agent)) }
        }
    }

    @ViewBuilder private var runs: some View {
        if let runs = detail?.sessions, !runs.isEmpty {
            let cost = runs.compactMap(\.cost).reduce(0, +)
            let asking = Set(store.snapshot.questions.compactMap(\.sessionId))
            let shown = showsAll ? runs : Array(runs.prefix(6))
            VStack(alignment: .leading, spacing: 4) {
                SectionTitle("Recent runs", cost > 0 && !isNarrow ? "\(dollars(cost)) over the last \(runs.count)" : nil) {
                    if runs.count > 6 { Button(showsAll ? "Show fewer" : "Show all \(runs.count)") { showsAll.toggle() }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)) }
                }
                let days = shown.contains { !dayName($0.session.start).isEmpty }
                ForEach(shown) { row($0, asking.contains($0.session.id), days) }
                SkippedChecks(store: store, state: state, agent: agent, now: now).padding(.top, 4)
            }
        }
    }

    private func row(_ run: AgentDetail.Run, _ isAsking: Bool, _ hasDays: Bool) -> some View {
        return Button { state.open(run.session) } label: {
            HStack(spacing: 12) {
                RunMark(run: run.session, isAsking: isAsking, isOps: found?.isOps == true, width: 9).frame(width: 12, alignment: .leading)
                // One width, so what each run said starts in the same place.
                Text(verbatim: run.session.routineId ?? store.snapshot.title(of: run.session)).lineLimit(1).frame(width: isNarrow ? nil : isRoomy ? 130 : 100, alignment: .leading)
                if !isNarrow, run.session.isTerminal, run.session.said.lowercased() != run.session.result { Text(verbatim: run.session.said).foregroundStyle(Theme.muted).lineLimit(1).help(run.session.said) }
                // A run that went well needs no word for it.
                if isAsking { if isRoomy { Text("waiting for you").foregroundStyle(Theme.muted).fixedSize() } } else if !["completed", "healthy"].contains(run.session.result) { Text(run.session.result).foregroundStyle(run.session.failed ? Theme.failed : run.session.isExecuting ? Theme.working : Theme.muted).fixedSize() }
                Spacer(minLength: 0)
                Group {
                    if isRoomy, let cost = run.cost, cost > 0 { Text(dollars(cost)).fixedSize() }
                    if !isNarrow { Text(length(run.session, now: now)).frame(width: 70, alignment: .trailing) }
                    Text([dayName(run.session.start), clock(run.session.start)].filter { !$0.isEmpty }.joined(separator: " ")).frame(width: hasDays ? 108 : 42, alignment: .trailing)
                }
                .foregroundStyle(Theme.muted)
            }
            .font(.fleet(13.5)).monospacedDigit().padding(.vertical, 5).contentShape(.rect)
        }
        .buttonStyle(RowStyle()).accessibilityElement(children: .combine).accessibilityHint("Opens this run")
    }
}

extension Draft {
    /// The limits in the fields, to compare with what Fleet suggests.
    var limits: Limits {
        Limits(timeoutSecs: Int(self["guardrails.timeout_secs"].double ?? 0), maxBudgetUsd: self["guardrails.max_budget_usd"].double, maxTurns: self["guardrails.max_turns"].double.map { Int($0) })
    }
}

/// A heading, and what you can do about the whole section.
struct SectionTitle<Actions: View>: View {
    var title: String
    var note: String?
    var actions: Actions

    init(_ title: String, _ note: String? = nil, @ViewBuilder actions: () -> Actions) { (self.title, self.note, self.actions) = (title, note, actions()) }

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 12) {
            Text(title).font(.fleet(16, 640, width: 95)).accessibilityAddTraits(.isHeader)
            if let note { Text(note).font(.fleet(13)).foregroundStyle(Theme.muted) }
            Spacer(minLength: 0)
            actions
        }
        .foregroundStyle(Theme.text)
    }
}

extension SectionTitle where Actions == EmptyView { init(_ title: String) { self.init(title) { EmptyView() } } }

/// Turns instructions into an editor where they are, and back.
struct WriteButton: View {
    var store: Store
    var state: WindowState
    var file: FleetFile
    /// False while the shortcut would edit something else.
    var hasKey: Bool

    var body: some View {
        let on = state.writing == file
        Button(on ? "Done" : "Edit") { state.writing = on ? nil : file }
            .buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).disabled(store.definitions[file] == nil).help(on ? "Keep the changes unsaved for now (Esc)" : "Edit these instructions" + (hasKey ? " (\(Shortcut.edit.keys))" : ""))
            .accessibilityLabel(on ? "Done editing" : "Edit instructions")
    }
}

struct Instructions: View {
    var store: Store
    var state: WindowState
    var file: FleetFile

    var body: some View {
        if let draft = store.definitions[file] {
            VStack(alignment: .leading, spacing: 12) {
                if draft.theirs != nil { clash }
                if state.writing == file {
                    let text = draft.instructions
                    // Wrapped lines take room too, so this counts characters as well.
                    let lines = text.components(separatedBy: "\n").reduce(0) { $0 + 1 + $1.count / 84 }
                    PlainEditor(text: Binding { store.definitions[file]?.instructions ?? "" } set: { store.definitions[file]?.instructions = $0 }, active: true, label: "Instructions for \(file.name)") { state.writing = nil }
                        .frame(height: min(max(Double(lines) * 15.5 + 40, 140), 480))
                        .background(Theme.raised, in: .rect(cornerRadius: 4)).overlay { RoundedRectangle(cornerRadius: 4).strokeBorder(Theme.rule) }
                } else if draft.instructions.isEmpty {
                    Text("None yet.").font(.fleet(14)).foregroundStyle(Theme.muted)
                } else { Notes(text: draft.instructions, lazy: false) }
                if let theirs = draft.theirs {
                    Text("What they say now").font(.fleet(13, 640)).foregroundStyle(Theme.text)
                    Notes(text: theirs.instructions, lazy: false)
                }
            }
        }
    }

    private var clash: some View {
        VStack(alignment: .leading, spacing: 9) {
            Text("These changed while you were editing").font(.fleet(14, 620)).foregroundStyle(Theme.text)
            Text("Yours aren’t saved. What they say now is below, so you can copy from it.").font(.fleet(13)).foregroundStyle(Theme.muted)
            HStack(spacing: 8) {
                Button("Save mine over them") { store.resolve(file, keepingMine: true); state.save() }.tip(.replace)
                Button("Drop mine") { store.resolve(file, keepingMine: false); state.writing = nil }.tip(.useTheirs)
            }
            .buttonStyle(FleetButton(look: .outline)).disabled(store.offline != nil)
        }
        .padding(14).frame(maxWidth: .infinity, alignment: .leading).overlay { Rectangle().strokeBorder(Theme.text, lineWidth: 1.2) }
    }
}

/// Stays in sight while anything is unsaved, wherever you've scrolled.
private struct SaveBar: View {
    var store: Store
    var state: WindowState
    var agent: String
    var unsaved: [FleetFile]

    var body: some View {
        let busy = unsaved.contains { store.working.contains(Store.key($0)) }, clashes = unsaved.contains { store.definitions[$0]?.theirs != nil }
        let hidden = unsaved.first { store.definitions[$0]?.theirs != nil && state.clash() == nil }
        let failed = unsaved.compactMap { store.problems[Store.key($0)] }.first
        Group {
            if state.confirming == .discard(.agent(agent)) {
                ConfirmRow(question: "Discard your changes to \(names)?", detail: "Everything since the last save is lost.", verb: "Discard", state: state) {
                    // A field puts back what it couldn't read as it loses the keyboard.
                    leaveText()
                    store.discardDefinitions(of: agent)
                    state.discards += 1
                    state.writing = nil
                }
            } else {
                HStack(spacing: 14) {
                    Circle().fill(Theme.now).frame(width: 8, height: 8).accessibilityHidden(true)
                    if let failed { NoticeRow(notice: failed) } else {
                        Text(clashes ? (hidden.map { "The instructions of \(short($0)) changed elsewhere." } ?? "Choose which instructions to keep first.") : "Unsaved changes to \(names). Runs that start after you save use them.").font(.fleet(13)).foregroundStyle(Theme.text).lineLimit(2)
                    }
                    Spacer(minLength: 0)
                    if let hidden { Button("Show them") { state.show(hidden) }.buttonStyle(FleetButton(look: .outline)) }
                    Button("Discard…") { state.confirming = .discard(.agent(agent)) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).disabled(busy)
                    Button { state.save() } label: { SaveLabel(busy: busy) }
                        .buttonStyle(FleetButton(look: .solid)).disabled(busy || clashes || store.offline != nil).fixedSize().tip(.save, "Save these changes")
                }
            }
        }
        .padding(.horizontal, Measure.edge).padding(.vertical, 11).frame(maxWidth: .infinity, alignment: .leading)
        .background(Theme.now.opacity(0.13)).background(Theme.raised).overlay(alignment: .top) { Theme.now.frame(height: 2) }
    }

    private var names: String { unsaved.map(short).formatted(.list(type: .and)) }

    private func short(_ file: FleetFile) -> String { if case .routine(let name, _) = file { name } else { agent } }
}

/// How long a run took, or has taken so far.
func length(_ run: Session, now: Date) -> String {
    let seconds = Int(run.end(now: now).timeIntervalSince(run.start))
    return seconds < 60 ? "\(max(seconds, 0)) s" : seconds < 3600 ? "\(seconds / 60) min" : "\(seconds / 3600) h \(seconds / 60 % 60) min"
}
