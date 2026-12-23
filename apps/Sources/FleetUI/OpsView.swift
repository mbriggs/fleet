import FleetKit
import SwiftUI

/// What Ops decided and did, for every agent or one thread.
struct OpsView: View {
    var store: Store
    var state: WindowState
    var now: Date
    @State private var filter: OpsFilter
    @State private var entries: [OpsEntry]?
    @State private var problem: String?
    @State private var more = false
    @State private var loadingMore = false
    @State private var reloads = 0
    @State private var seen: Set<String> = []
    @State private var picksDay = false
    @State private var isWide = true
    @State private var isWidest = false
    /// The latest entries that pass the filter, whatever the day. The timeline shows these.
    @State private var latest: [OpsEntry] = []
    @State private var latestFor: OpsFilter?
    /// The entry picked on the timeline.
    @State private var picked: Int64?
    /// Picked, but not listed yet.
    @State private var wanted: Int64?
    @State private var seeking: Task<Void, Never>?
    @State private var isAtTop = true
    @Environment(\.accessibilityReduceMotion) private var still

    init(store: Store, state: WindowState, thread: String?, now: Date) {
        (self.store, self.state, self.now) = (store, state, now)
        _filter = State(initialValue: OpsFilter(thread: thread))
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            header
            if filter.thread == nil {
                waiting
                if state.showsTimeline, let ops { OpsStrip(store: store, state: state, ops: ops, entries: latest, isPartial: latest.count == Store.opsLimit, now: now, picked: $picked) { reveal($0) } }
            }
            HStack(alignment: .top, spacing: Measure.gutter) {
                VStack(alignment: .leading, spacing: 0) {
                    // Beside the list when there's room, and always in sight, so a short list isn't mistaken for a quiet day.
                    if !isWide { Wrap(spacing: 18) { filters }.padding(.vertical, 12); Theme.rule.opacity(0.6).frame(height: 1) }
                    history
                }
                .frame(maxWidth: Measure.work(isWidest), alignment: .leading)
                if isWide { ScrollView { rail.padding(.vertical, 22).frame(maxWidth: .infinity, alignment: .leading) }.scrollBounceBehavior(.basedOnSize).scrollIndicators(.never).frame(width: Measure.rail(isWidest)) }
            }
            .padding(.horizontal, Measure.edge).frame(maxWidth: .infinity, alignment: .leading)
        }
        .foregroundStyle(Theme.text)
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.wide } action: { isWide = $0 }
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.widest } action: { isWidest = $0 }
        .background {
            // The form's own Cancel goes away when you scroll past it.
            if state.correcting != nil { Button("") { state.correcting = nil }.keyboardShortcut(.cancelAction).opacity(0).focusable(false).accessibilityHidden(true) }
        }
        .task(id: Load(filter: filter, reloads: reloads)) {
            await load(before: nil)
            if !Task.isCancelled, let wanted { seek(wanted) }
        }
        .task(id: Follow(filter: undated, reloads: reloads, loads: state.page == .ops ? store.loads : nil)) { await follow() }
    }

    private struct Load: Equatable { var filter: OpsFilter; var reloads: Int }
    private struct Follow: Equatable { var filter: OpsFilter; var reloads: Int; var loads: Int? }

    private var undated: OpsFilter { var all = filter; all.day = ""; return all }

    /// Keeps the timeline current, and the list too unless you've scrolled down it.
    private func follow() async {
        guard filter.thread == nil, state.page == .ops else { return }
        let mine = undated
        guard let found = try? await store.opsHistory(mine, limit: Store.opsLimit), !Task.isCancelled, mine == undated else { return }
        if latest != found { latest = found }
        latestFor = mine
        updateListed()
        if isAtTop { addNew() }
    }

    /// Puts what's new at the top. Called only when that doesn't move what you're reading.
    private func addNew() {
        guard filter.day.isEmpty, latestFor == filter, let entries else { return }
        let first = entries.first?.id ?? 0, new = latest.filter { $0.id > first }
        if !new.isEmpty { self.entries = new + entries }
    }

    /// An entry changes after it's made: its result comes in, or you correct it.
    private func updateListed() {
        guard latestFor == undated, let entries else { return }
        let fresh = Dictionary(latest.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a }), now = entries.map { fresh[$0.id] ?? $0 }
        if now != entries { self.entries = now }
    }

    /// Goes to an entry in the list, loading back to it if it isn't there yet.
    private func reveal(_ id: Int64) {
        picked = id
        if !filter.day.isEmpty, entries?.contains(where: { $0.id == id }) != true { (wanted, filter.day) = (id, ""); return }
        seek(id)
    }

    /// Loads back to the entry and shows it. Only the last one asked for counts, as when you drag across several.
    private func seek(_ id: Int64) {
        wanted = id
        seeking?.cancel()
        seeking = Task {
            addNew()
            while !Task.isCancelled, more, problem == nil, let entries, !entries.contains(where: { $0.id == id }), let last = entries.last?.id, last > id { await load(before: last) }
            guard !Task.isCancelled, wanted == id else { return }
            wanted = nil
            if entries?.contains(where: { $0.id == id }) == true { scroll = Scroll(to: id, turn: scroll.turn + 1) }
        }
    }

    private struct Scroll: Equatable { var to: Int64 = 0; var turn = 0 }
    @State private var scroll = Scroll()

    private func load(before: Int64?) async {
        let mine = filter
        loadingMore = before != nil
        defer { loadingMore = false }
        do {
            let page = try await store.opsHistory(mine, before: before)
            // Another request may have loaded the same page first.
            guard !Task.isCancelled, filter == mine, before == nil || entries?.last?.id == before else { return }
            entries = before == nil ? page : (entries ?? []) + page
            if let id = state.correcting, entries?.contains(where: { $0.id == id }) != true { state.correcting = nil }
            seen.formUnion(page.compactMap(\.agent).filter { !$0.isEmpty })
            (more, problem) = (page.count == Store.opsPage, nil)
        } catch {
            guard !Task.isCancelled, filter == mine else { return }
            // What's listed belongs to an earlier filter.
            if before == nil { (entries, state.correcting) = (nil, nil) }
            problem = (error as? FleetError)?.text ?? "Couldn’t load the history."
        }
    }

    private func startsDay(_ entry: OpsEntry, _ all: [OpsEntry]) -> Bool {
        guard let at = all.firstIndex(where: { $0.id == entry.id }), at > 0 else { return true }
        return !Calendar.current.isDate(all[at - 1].at, inSameDayAs: entry.at)
    }

    private func day(of entry: OpsEntry) -> String { dayName(entry.at).isEmpty ? "Today" : dayName(entry.at) }

    private var ops: Agent? { store.snapshot.agents.first(where: \.isOps) }

    private var header: some View {
        let about = filter.thread.flatMap { id in store.snapshot.threads.first { $0.id == id } ?? store.past?.first { $0.id == id } }
        return PageHeader(agent: ops?.name ?? "ops", title: filter.thread == nil ? "Ops" : "Ops on " + (about.map { cleanLine($0.title) } ?? "this thread"), isOps: true, open: ops.map { ops in { state.openDefinition(of: ops.name, store) } }, hasKey: store.lane == ops?.name) {
            Text(verbatim: filter.thread == nil ? checks : "What it decided and did here").font(.fleet(13)).foregroundStyle(Theme.muted).padding(.top, 2)
        } actions: {
            if filter.thread != nil { Button("Show everything") { state.toggleOps(store) }.tip(.ops, "What Ops did on every thread") }
            if let ops { Button("Settings") { state.openDefinition(of: ops.name, store) }.help("How Ops runs, its limits and its routines") }
        } corner: { CloseButton(name: "Ops", escapes: state.confirming == nil && state.correcting == nil) { state.back(store) } }
    }

    /// When it last looked at the other agents, and when it will again.
    private var checks: String {
        guard let ops else { return "No agent is set up as Ops" }
        let runs = store.snapshot.runs[ops.name] ?? []
        let next = ops.isHeld ? nil : (ops.routines ?? []).filter { !$0.paused && !$0.circuitTripped }.compactMap(\.nextRunAt).filter { $0 > now }.min()
        let last = runs.contains(where: \.isExecuting) ? "Checking now" : (runs + (store.snapshot.skips[ops.name] ?? [])).max { $0.end(now: now) < $1.end(now: now) }.map { "Last checked \(age($0.end(now: now), now: now)) ago" } ?? "Hasn’t run yet"
        return last + (ops.isHeld ? ", paused" : next.map { ", next at " + clock($0) } ?? "")
    }

    /// Only what still waits for you. The history below keeps suggestions long after they're settled.
    @ViewBuilder private var waiting: some View {
        let asks = store.snapshot.threads.filter { $0.opsVerdict != nil }, standing = ops.flatMap { Standing(store.snapshot, agent: $0.name, now: now) }
        // While Ops itself is stopped or waiting on you, that comes first.
        let isDown = switch standing { case .asking, .stopped, .routineStopped, .failed, .paused: true; default: false }
        if let ops, isDown || asks.isEmpty { Situation(store: store, state: state, agent: ops.name, now: now) }
        if let first = asks.first {
            let failed = first.opsVerdict == "Ops action unconfirmed"
            Band(color: failed ? Theme.failed.opacity(0.13) : Theme.yellow.opacity(0.3)) {
                if failed { Rectangle().fill(Theme.failed).frame(width: 10, height: 10) } else { Diamond().stroke(Theme.text, lineWidth: 1.4).frame(width: 12, height: 12) }
            } words: {
                Text(verbatim: "\(first.opsVerdict!): \(cleanLine(first.title))").font(.fleet(14, 620)).lineLimit(2)
                Text(verbatim: first.agentId + (asks.count > 1 ? ", with \(asks.count - 1) more after it" : "")).font(.fleet(12.5))
            } action: {
                Button { state.showActivity(); store.select(.thread(first)) } label: { Onward("Review").contentShape(.rect) }.buttonStyle(.plain).help("Open this thread")
            }
        }
    }

    private var history: some View {
        ScrollViewReader { reader in ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                if let problem { NoticeRow(notice: Notice(text: problem, bad: true)).padding(.vertical, 14) }
                if let entries {
                    if entries.isEmpty { Text(filter.isOn ? "Nothing matches." : "Ops hasn’t done anything yet.").font(.fleet(14)).foregroundStyle(Theme.muted).padding(.vertical, 22) }
                    ForEach(entries) { entry in
                        if startsDay(entry, entries) { SectionTitle(day(of: entry)).padding(.top, 22).padding(.bottom, 2) } else { Theme.rule.opacity(0.6).frame(height: 1).padding(.leading, 28) }
                        OpsRow(store: store, state: state, entry: entry, hasThread: filter.thread == nil) { reloads += 1 }
                            .padding(.horizontal, 10).background(picked == entry.id ? Theme.ops.opacity(0.14) : .clear, in: .rect(cornerRadius: 6)).padding(.horizontal, -10)
                    }
                    if more { Button("Show older") { Task { await load(before: entries.last?.id) } }.buttonStyle(FleetButton(look: .plain, ink: Theme.text)).disabled(loadingMore).padding(.vertical, 14) }
                }
            }
            .padding(.bottom, 28).padding(.leading, 10).padding(.trailing, 12).frame(maxWidth: .infinity, alignment: .leading)
        }
        // Room for a picked entry's color to reach past its mark.
        .padding(.leading, -10)
        .onScrollGeometryChange(for: Bool.self) { $0.contentOffset.y < 8 } action: { isAtTop = $1 }
        .onChange(of: scroll) { withAnimation(still ? nil : .snappy(duration: 0.22)) { reader.scrollTo(scroll.to, anchor: .top) } }
        }
    }

    private var rail: some View {
        VStack(alignment: .leading, spacing: 26) {
            VStack(alignment: .leading, spacing: 5) {
                SectionTitle("Show") { clear }.padding(.bottom, 5)
                SettingRow(label: "Agent") { agents.frame(height: 24) }
                SettingRow(label: "What it did") { actions.frame(height: 24) }
                SettingRow(label: "Day") { day.frame(height: 24) }
                SettingRow(label: "Corrected") { corrected("Only those").frame(height: 24) }
            }
            let watched = store.snapshot.threads.filter { $0.opsNote != nil && $0.id != filter.thread }
            if !watched.isEmpty {
                VStack(alignment: .leading, spacing: 4) {
                    SectionTitle("Keeping an eye on")
                    ForEach(watched) { thread in
                        Button { state.showActivity(); store.select(.thread(thread)) } label: {
                            VStack(alignment: .leading, spacing: 1) {
                                Text(verbatim: cleanLine(thread.title)).font(.fleet(13.5, 560)).lineLimit(2)
                                Text(verbatim: thread.agentId + (thread.review?.revisit.flatMap { $0.isEmpty ? nil : ", until " + cleanLine($0) } ?? "")).font(.fleet(12.5)).foregroundStyle(Theme.muted).lineLimit(2)
                            }
                            .multilineTextAlignment(.leading).padding(.vertical, 6).frame(maxWidth: .infinity, alignment: .leading).contentShape(.rect)
                        }
                        .buttonStyle(RowStyle()).help("Open this thread")
                    }
                }
            }
        }
    }

    @ViewBuilder private var filters: some View {
        agents
        actions
        day
        corrected("Corrected only")
        clear
    }

    private var agents: some View { choice("Agent", [("", "Every agent")] + names.map { ($0, $0) }, $filter.agent) }
    private var actions: some View { choice("What it did", [("", "Everything")] + OpsEntry.names, $filter.action) }

    @ViewBuilder private var clear: some View {
        let isNarrowed = !filter.agent.isEmpty || !filter.action.isEmpty || !filter.day.isEmpty || filter.corrected
        if isNarrowed { Button("Clear") { filter = OpsFilter(thread: filter.thread) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).help("Show everything again") }
    }

    private func corrected(_ label: String) -> some View {
        Button { filter.corrected.toggle() } label: {
            HStack(spacing: 6) {
                Image(systemName: filter.corrected ? "checkmark.square.fill" : "square").font(.system(size: 13)).accessibilityHidden(true)
                Text(label).font(.fleet(13, filter.corrected ? 600 : 500))
            }
            .contentShape(.rect)
        }
        .buttonStyle(.plain).accessibilityLabel("Corrected only").accessibilityAddTraits(filter.corrected ? .isSelected : [])
    }

    /// Also agents that were deleted since, once the history has shown them.
    private var names: [String] { seen.union(store.snapshot.agents.map(\.name)).sorted() }

    /// Fleet files them by UTC day.
    private var day: some View {
        let form = Date.ISO8601FormatStyle(timeZone: .gmt).year().month().day()
        let picked = Binding { (try? Date(filter.day, strategy: form)) ?? .now } set: { filter.day = $0.formatted(form); picksDay = false }
        return Button { picksDay = true } label: {
            HStack(spacing: 6) {
                Text(filter.day.isEmpty ? "Any day" : filter.day + " UTC").font(.fleet(13, filter.day.isEmpty ? 500 : 600))
                Image(systemName: "chevron.down").font(.system(size: 8, weight: .bold)).foregroundStyle(Theme.muted)
            }
            .contentShape(.rect)
        }
        .buttonStyle(.plain).fixedSize().accessibilityLabel(filter.day.isEmpty ? "Day, any" : "Day, " + filter.day)
        .popover(isPresented: $picksDay) {
            VStack(alignment: .leading, spacing: 10) {
                DatePicker("Day in UTC", selection: picked, in: ...Date.now, displayedComponents: .date).datePickerStyle(.graphical).labelsHidden()
                    .environment(\.timeZone, .gmt)
                if !filter.day.isEmpty { Button("Any day") { filter.day = ""; picksDay = false }.buttonStyle(FleetButton(look: .plain)) }
            }
            .padding(14)
        }
    }

    private func choice(_ label: String, _ all: [(String, String)], _ value: Binding<String>) -> some View {
        let name = all.first { $0.0 == value.wrappedValue }?.1 ?? value.wrappedValue
        return Menu {
            ForEach(all, id: \.0) { id, name in Toggle(name, isOn: Binding { value.wrappedValue == id } set: { _ in value.wrappedValue = id }) }
        } label: {
            HStack(spacing: 6) {
                Text(name).font(.fleet(13, value.wrappedValue.isEmpty ? 500 : 600))
                Image(systemName: "chevron.down").font(.system(size: 8, weight: .bold)).foregroundStyle(Theme.muted)
            }
            .contentShape(.rect)
        }
        .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).fixedSize().accessibilityLabel("\(label), \(name)")
    }
}

/// What kind of thing Ops did, in the color and shape it has in the list and on the timeline.
struct OpsMark: View {
    var store: Store
    var entry: OpsEntry

    /// Green is what Ops did itself, solid if it changed something. Yours are in the text's own color.
    @ViewBuilder var body: some View {
        if entry.failed { Rectangle().fill(Theme.failed).frame(width: 10, height: 10) } else {
            switch entry.action {
            case "escalate", "ask", "notify", "recommend-dismiss":
                if isWaiting { WaitingMark() } else { Diamond().stroke(Theme.ops, lineWidth: 1.4).frame(width: 10, height: 10) }
            case "correct", "accept": Rectangle().fill(Theme.text).frame(width: 10, height: 10)
            case "watching", "report": Rectangle().strokeBorder(Theme.ops, lineWidth: 1.6).frame(width: 10, height: 10)
            default: Rectangle().fill(Theme.ops).frame(width: 10, height: 10)
            }
        }
    }

    /// Whether this very entry is what its thread still waits on.
    private var isWaiting: Bool { store.snapshot.threads.contains { $0.id == entry.thread && $0.opsVerdict != nil && $0.review?.id == entry.id } }
}

private struct OpsRow: View {
    var store: Store
    var state: WindowState
    var entry: OpsEntry
    /// False when every entry is about the same thread.
    var hasThread: Bool
    var changed: () -> Void
    @State private var problem: String?

    var body: some View {
        HStack(alignment: .top, spacing: 14) {
            OpsMark(store: store, entry: entry).frame(width: 14, height: 20).accessibilityHidden(true)
            content
        }
        .foregroundStyle(Theme.text).textSelection(.enabled).padding(.vertical, 14)
    }

    private var content: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                Text(entry.title).font(.fleet(14.5, 640)).layoutPriority(1)
                if let agent = entry.agent, !agent.isEmpty { HStack(spacing: 5) { Glyph(agent, size: 11, color: Theme.muted); Text(verbatim: agent) }.font(.fleet(13)).foregroundStyle(Theme.muted) }
                if entry.corrected == true { Text("Corrected").font(.fleet(12.5, 600)) }
                Text(clock(entry.at)).font(.fleet(13)).monospacedDigit().foregroundStyle(Theme.muted)
                Spacer(minLength: 0)
            }
            .lineLimit(1)
            if hasThread, let about { Text(verbatim: about).font(.fleet(13.5, 560)).lineLimit(1) }
            Notes(text: entry.reason, lazy: false, size: 14)
            ForEach(details, id: \.0) { name, text in
                Text("\(Text(name).foregroundStyle(Theme.muted)) \(Text(message(text, size: 13)))").font(.fleet(13)).lineSpacing(4).fixedSize(horizontal: false, vertical: true).frame(maxWidth: Notes.measure, alignment: .leading)
            }
            if entry.failed, let result = entry.result { Text(verbatim: cleanLine(result)).font(.fleet(13)).foregroundStyle(Theme.failed) }
            if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) }
            HStack(spacing: 18) {
                if hasThread, let thread = entry.thread, !thread.isEmpty { Button("Open thread") { go { let thread = try await store.thread(thread); return { store.select(.thread(thread)); state.showActivity() } } } }
                if let run = entry.followUp ?? entry.session, !run.isEmpty {
                    Button(entry.followUp == nil ? "Open run" : "Open follow-up") { go { let run = try await store.session(run); return { store.select(lane: run.agentId); state.open(run, from: store) } } }
                }
                if entry.canCorrect, state.correcting != entry.id { Button("Correct…") { state.correcting = entry.id }.help("Tell Ops what it got wrong") }
                // Corrections name the entry they're about.
                Text((entry.parent ?? 0) > 0 ? "about #\(entry.parent!)" : "#\(entry.id)").font(.fleet(12)).foregroundStyle(Theme.muted)
            }
            .buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).padding(.top, 2)
            if state.correcting == entry.id {
                CorrectionForm(store: store, state: state, id: entry.id, agent: entry.agent, thread: entry.thread, cancel: { state.correcting = nil }) { if state.correcting == entry.id { state.correcting = nil }; changed() }
                    .padding(14).frame(maxWidth: 640, alignment: .leading).overlay { Rectangle().strokeBorder(Theme.text, lineWidth: 1.2) }.padding(.top, 8)
            }
        }
    }

    private var remembered: String {
        switch entry.scope {
        case "fleet": " (every agent)"
        case "workspace": " (\(entry.agent ?? "the agent"))"
        case "ops": " (Ops)"
        default: ""
        }
    }

    private var about: String? { entry.thread.flatMap { id in store.snapshot.threads.first { $0.id == id } ?? store.past?.first { $0.id == id } }.map { cleanLine($0.title) } }

    private var details: [(String, String)] {
        [("Evidence:", entry.evidence), ("Expected:", entry.expected), ("Look again when", entry.revisit), ("Asked:", entry.question),
         ("Remembered:", entry.preference.map { $0.isEmpty ? "" : $0 + remembered }), ("Follow-up is", entry.followUpStatus)].compactMap { name, text in text.flatMap { $0.isEmpty ? nil : (name, $0) } }
    }

    /// Leaves this page once what it leads to has loaded, unless you've gone elsewhere by then.
    private func go(_ load: @escaping () async throws -> () -> Void) {
        // A later link wins over this one.
        state.turns += 1
        let turn = state.turns
        Task {
            do { let leave = try await load(); if state.turns == turn, state.overlay == nil { leave() } } catch { problem = (error as? FleetError)?.text ?? "Couldn’t open it." }
        }
    }
}

struct Correction: Equatable { var reason = "", remember = "", scope = "ops", ask = "" }

/// Tells Ops what it should have done, and optionally what to remember or ask.
struct CorrectionForm: View {
    var store: Store
    var state: WindowState
    var id: Int64
    var agent, thread: String?
    var cancel: () -> Void
    var done: () -> Void
    @State private var revision: Int64?

    var body: some View {
        let form = Binding { state.corrections[id] ?? Correction() } set: { state.corrections[id] = $0 }
        let key = Store.correcting(id)
        VStack(alignment: .leading, spacing: 12) {
            Field("What should Ops have done?", text: form.reason, focused: true)
            Field("Something to remember, if you like", text: form.remember)
            if !form.wrappedValue.remember.isEmpty {
                HStack(spacing: 10) {
                    Text("Remembered by").font(.fleet(12.5)).foregroundStyle(Theme.muted)
                    Choices(all: ["ops", "workspace", "fleet"], picked: form.scope) { $0 == "ops" ? "Ops" : $0 == "fleet" ? "Every agent" : agent ?? "The agent" }
                }
            }
            if let agent, revision != nil { Field("A question for \(agent), if you like. It answers without changing anything.", text: form.ask) }
            if let notice = store.problems[key] { NoticeRow(notice: notice) }
            HStack(spacing: 14) {
                SubmitButton(state: state, verb: "Save correction", ready: !trim(form.wrappedValue.reason).isEmpty && store.offline == nil && !store.working.contains(key), action: save)
                Button("Cancel", action: cancel).buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).keyboardShortcut(.cancelAction).help("Cancel (Esc)")
            }
        }
        // A question goes only to the thread as it was when you started writing.
        .task { if let thread, !thread.isEmpty { revision = try? await store.thread(thread).revision } }
    }

    private func trim(_ text: String) -> String { text.trimmingCharacters(in: .whitespacesAndNewlines) }

    private func save() {
        guard let form = state.corrections[id], !trim(form.reason).isEmpty else { return }
        Task {
            guard await store.correct(id, trim(form.reason), remember: trim(form.remember), scope: form.scope, redirect: trim(form.ask), revision: revision ?? 0) else { return }
            guard state.corrections[id] == form else { return }
            state.corrections[id] = nil
            done()
        }
    }
}

/// Corrects the suggestion on the thread it's about.
struct CorrectOps: View {
    var store: Store
    var state: WindowState
    var thread: ThreadSummary

    var body: some View {
        Overlay(title: "Correct Ops", width: 560, escapes: false, close: { state.overlay = nil }) {
            VStack(alignment: .leading, spacing: 14) {
                VStack(alignment: .leading, spacing: 4) {
                    Text(verbatim: cleanLine(thread.title)).font(.fleet(13)).foregroundStyle(Theme.muted)
                    Text(message(((thread.opsVerdict ?? thread.opsNote).map { $0 + ": " } ?? "") + (thread.review?.reason ?? ""))).font(.fleet(14)).lineSpacing(3).fixedSize(horizontal: false, vertical: true)
                }
                if let review = thread.review {
                    CorrectionForm(store: store, state: state, id: review.id, agent: thread.agentId, thread: thread.id, cancel: { state.overlay = nil }) {
                        if state.overlay == .correct(thread) { state.overlay = nil }
                    }
                }
            }
            .foregroundStyle(Theme.text).padding(20)
        }
    }
}

/// A check or a run that needs a look, and the way to say it's dealt with.
struct AlertPanel: View {
    var store: Store
    var state: WindowState
    var alert: Trouble
    @State private var problem: String?

    var body: some View {
        @Bindable var store = store
        let text = store.drafts[default: alert.id].trimmingCharacters(in: .whitespacesAndNewlines)
        Overlay(title: "\(alert.agent): \(alert.title)", width: 560, close: { state.overlay = nil }) {
            VStack(alignment: .leading, spacing: 14) {
                if !alert.detail.isEmpty { Text(message(alert.detail)).font(.fleet(14)).lineSpacing(3).textSelection(.enabled).fixedSize(horizontal: false, vertical: true) }
                if let at = alert.at { Text(age(at, now: .now) + " ago").font(.fleet(12.5)).foregroundStyle(Theme.muted) }
                if let run = alert.session, !run.isEmpty {
                    Button("Open run") {
                        Task {
                            do {
                                let run = try await store.session(run)
                                store.select(lane: run.agentId)
                                state.open(run)
                                state.overlay = nil
                            } catch { problem = (error as? FleetError)?.text ?? "Couldn’t open the run." }
                        }
                    }
                    .buttonStyle(FleetButton(look: .plain, ink: Theme.text))
                }
                if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) }
                if let verb = alert.verb {
                    Field(alert.kind == .coverage ? "Why stop watching this?" : "Why doesn’t this need anything more?", text: $store.drafts[default: alert.id], focused: true)
                    if let notice = store.problems[alert.id] { NoticeRow(notice: notice) }
                    SubmitButton(state: state, verb: verb, ready: !text.isEmpty && store.offline == nil && !store.working.contains(alert.id)) {
                        let reason = store.drafts[default: alert.id].trimmingCharacters(in: .whitespacesAndNewlines)
                        guard !reason.isEmpty else { return }
                        Task {
                            guard await store.settle(alert, reason) else { return }
                            guard store.drafts[default: alert.id].trimmingCharacters(in: .whitespacesAndNewlines) == reason else { return }
                            store.drafts[alert.id] = nil
                            if state.overlay == .alert(alert) { state.overlay = nil }
                        }
                    }
                }
            }
            .foregroundStyle(Theme.text).padding(20).frame(maxWidth: .infinity, alignment: .leading)
        }
        .onAppear { store.clearProblem(alert.id) }
    }
}
