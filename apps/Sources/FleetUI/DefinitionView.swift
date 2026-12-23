import FleetKit
import SwiftUI

/// An agent's own screen: what it does on the left, how it runs on the right, all of it changed in place.
struct DefinitionView: View {
    var store: Store
    var state: WindowState
    var agent: String
    var now: Date
    @State private var detail: AgentDetail?
    @State private var updates: [Update] = []
    @State private var charts: [Chart] = []
    @State private var problem: String?
    @State private var showsAll = false
    @State private var isWide = true
    @State private var isRoomy = true
    @State private var isWidest = false

    var body: some View {
        let unsaved = store.unsaved(of: agent)
        VStack(spacing: 0) {
            header
            Situation(store: store, state: state, agent: agent, now: now)
            ScrollViewReader { scroll in
                ScrollView {
                    VStack(alignment: .leading, spacing: 24) {
                        if let found, found.routines?.contains(where: { $0.nextRunAt != nil }) == true || !(store.snapshot.runs[agent] ?? []).isEmpty { DayStrip(store: store, state: state, agent: found, now: now) }
                        page
                    }
                    .padding(.horizontal, Measure.edge).padding(.top, 22).padding(.bottom, 32).frame(maxWidth: .infinity, alignment: .leading)
                }
                .onChange(of: state.confirming) {
                    guard let asked = state.confirming else { return }
                    // After it's been laid out.
                    Task { scroll.scrollTo(Optional(asked), anchor: .center) }
                }
                .onChange(of: state.routine, initial: true) { if let routine = state.routine { Task { scroll.scrollTo("routine:" + routine) } } }
            }
            if !unsaved.isEmpty { SaveBar(store: store, state: state, agent: agent, unsaved: unsaved) }
        }
        .foregroundStyle(Theme.text)
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.wide } action: { isWide = $0 }
        .onGeometryChange(for: Bool.self) { $0.size.width >= 1000 } action: { isRoomy = $0 }
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.widest } action: { isWidest = $0 }
        .task(id: Reload(loads: store.loads, routine: state.routine)) { await load() }
        .onChange(of: suggestion, initial: true) { state.suggested = suggestion }
        .onDisappear { state.suggested = nil }
    }

    private struct Reload: Equatable {
        var loads: Int
        var routine: String?
    }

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
        if let routine = state.routine, found?.routines?.contains(where: { $0.name == routine }) == true, !routines.contains(.routine(routine, agent: agent)) { routines.append(.routine(routine, agent: agent)) }
        for file in routines { await store.open(file) }
        do {
            let fresh = try await store.details(of: agent)
            _ = await own
            if !Task.isCancelled { (detail, problem) = (fresh, nil) }
            // The rest of the page is worth showing even when these can't load.
            async let told = store.updates(of: agent), measured = store.metrics(of: agent)
            if let told = try? await told, !Task.isCancelled, updates != told { updates = told }
            if let measured = try? await measured, !Task.isCancelled, charts != measured { charts = measured }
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
                if threads > 0 { Button(counted(threads, "open thread", "open threads")) { state.list(agent) } }
                Button("Notes") { state.visit(.memory, store) }.tip(.memory, "What \(agent) remembers")
                if found?.isOps == true { Button("What Ops did") { state.toggleOps(store) }.tip(.ops, "What Ops decided and did") }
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
            CloseButton(name: agent, escapes: state.confirming == nil) { state.back(store) }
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
            if isWide {
                HStack(alignment: .top, spacing: isWidest ? 56 : Measure.gutter) {
                    // What it's for, then how it's doing.
                    if isWidest {
                        VStack(alignment: .leading, spacing: 32) { routines; instructions }.frame(maxWidth: 600, alignment: .leading)
                        VStack(alignment: .leading, spacing: 32) { runs; facts }.frame(maxWidth: 900, alignment: .leading)
                    } else { VStack(alignment: .leading, spacing: 32) { work }.frame(maxWidth: 820, alignment: .leading) }
                    VStack(alignment: .leading, spacing: 32) { watches; settings }.frame(width: Measure.rail)
                }
            } else {
                VStack(alignment: .leading, spacing: 32) { routines; instructions; settings.frame(maxWidth: 440, alignment: .leading); watches; runs; facts }
            }
        }
    }

    @ViewBuilder private var work: some View { routines; instructions; runs; facts }

    @ViewBuilder private var facts: some View {
        UpdateList(store: store, state: state, updates: updates, now: now)
        Measurements(charts: charts)
    }

    private var routines: some View {
        VStack(alignment: .leading, spacing: 0) {
            SectionTitle("Routines") {
                Button("Run once later…") { state.overlay = .runLater(agent, state.routine) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).disabled(store.offline != nil).tip(.runLater, "Run \(agent) one time, when you say")
                Button("New routine…") { state.overlay = .newRoutine(agent) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).disabled(store.offline != nil).tip(.newRoutine, "Add a routine to \(agent)")
            }
            RoutineList(store: store, state: state, agent: agent, now: now, past: detail?.sessions?.map(\.session) ?? []).padding(.top, 6)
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
            let shown = showsAll ? runs : Array(runs.prefix(6)), longest = shown.filter { !asking.contains($0.id) }.map { $0.session.end(now: now).timeIntervalSince($0.session.start) }.max() ?? 1
            VStack(alignment: .leading, spacing: 4) {
                SectionTitle("Recent runs", cost > 0 ? "\(dollars(cost)) over the last \(runs.count)" : nil) {
                    if runs.count > 6 { Button(showsAll ? "Show fewer" : "Show all \(runs.count)") { showsAll.toggle() }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)) }
                }
                let days = shown.contains { !dayName($0.session.start).isEmpty }
                ForEach(shown) { row($0, longest, asking.contains($0.session.id), days) }
                SkippedChecks(store: store, state: state, agent: agent, now: now).padding(.top, 4)
            }
        }
    }

    private func row(_ run: AgentDetail.Run, _ longest: Double, _ isAsking: Bool, _ hasDays: Bool) -> some View {
        let share = run.session.end(now: now).timeIntervalSince(run.session.start) / max(longest, 1)
        return Button { state.open(run.session, from: store) } label: {
            HStack(spacing: 12) {
                // As long as the run was, next to the others.
                RunMark(run: run.session, isAsking: isAsking, isOps: found?.isOps == true, width: 6 + 50 * share).frame(width: 56, alignment: .leading)
                Text(verbatim: run.session.routineId ?? store.snapshot.title(of: run.session)).lineLimit(1).layoutPriority(1)
                if run.session.isTerminal, run.session.said.lowercased() != run.session.result { Text(verbatim: run.session.said).foregroundStyle(Theme.muted).lineLimit(1).help(run.session.said) }
                // A finished run needs no word for it.
                if isAsking { if isRoomy { Text("waiting for you").foregroundStyle(Theme.muted).fixedSize() } } else if run.session.result != "completed" { Text(run.session.result).foregroundStyle(run.session.failed ? Theme.failed : run.session.isExecuting ? Theme.working : Theme.muted).fixedSize() }
                Spacer(minLength: 0)
                Group {
                    if isRoomy, let cost = run.cost, cost > 0 { Text(dollars(cost)).fixedSize() }
                    Text(length(run.session, now: now)).frame(width: 70, alignment: .trailing)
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
                Button("Save mine over them") { store.resolve(file, keepingMine: true); state.save(store) }.tip(.replace)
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
        let hidden = unsaved.first { store.definitions[$0]?.theirs != nil && state.clash(store) == nil }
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
                    if let hidden { Button("Show them") { state.show(hidden, store) }.buttonStyle(FleetButton(look: .outline)) }
                    Button("Discard…") { state.confirming = .discard(.agent(agent)) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).disabled(busy)
                    Button { state.save(store) } label: { HStack(spacing: 10) { Text(busy ? "Saving" : "Save"); Text(Shortcut.save.keys).font(.time(11)).opacity(0.75).accessibilityHidden(true) } }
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
