import FleetKit
import SwiftUI

/// The work is always there. A document opens over it.
public enum Page: Sendable { case work, definition, memory, ops, summary, spend
    /// Only on a phone. Elsewhere it's part of the window.
    case monitor
}

/// Changes when the agent has run again, which is when its notes can have changed.
private struct Reload: Equatable {
    var agent: String
    var runs: [Session]
    var file: String?
    var saved: Bool
    var isOpen: Bool
}

/// What's scheduled to run a single time.
struct LaterList: View {
    var store: Store
    var later: [AgentDetail.Later]

    var body: some View {
        if !later.isEmpty {
            Text("Once").font(.fleet(13, 640)).padding(.top, 18).padding(.bottom, 4).accessibilityAddTraits(.isHeader)
            ForEach(later) { one in
                HStack(alignment: .firstTextBaseline, spacing: 14) {
                    Text(one.runAt.formatted(.dateTime.weekday().day().month()) + ", " + clock(one.runAt)).foregroundStyle(Theme.muted)
                    let words = cleanLine([one.routineId, one.promptOverride].compactMap { $0 }.joined(separator: ": "))
                    Text(verbatim: words.isEmpty ? "Its own instructions" : words).lineLimit(1).help(words)
                    Spacer(minLength: 0)
                    Button("Cancel") { Task { await store.cancel(one) } }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).disabled(store.offline != nil || store.working.contains("later:" + one.id)).help("Don’t run this")
                }
                .font(.fleet(13.5)).padding(.vertical, 4)
                if let notice = store.problems["later:" + one.id] { NoticeRow(notice: notice) }
            }
        }
    }
}

/// Every routine of an agent, each leading to its own page.
struct RoutineList: View {
    var store: Store
    var state: WindowState
    var agent: String
    var now: Date
    /// Newest first, and further back than the timeline goes.
    var past: [Session] = []
    /// Down the side of the page, with room for little more than names.
    var isIndex = false

    var body: some View {
        let found = store.snapshot.agents.first { $0.name == agent }
        let routines = found?.routines ?? []
        VStack(alignment: .leading, spacing: isIndex ? 2 : 0) {
            if routines.isEmpty { Text("None yet. A routine is something \(agent) does on a schedule, or whenever you ask.").font(.fleet(14)).foregroundStyle(Theme.muted) }
            ForEach(routines) { row($0, of: found) }
        }
    }

    private func row(_ routine: Routine, of found: Agent?) -> some View {
        let runs = history(of: routine.name, store.snapshot.runs[agent] ?? [], past), hasFailed = runs.last?.failed == true
        let draft = store.definitions[.routine(routine.name, agent: agent)], isMoved = draft?.changes("schedule") == true
        let schedule = (isMoved ? draft?["schedule"].text : routine.schedule).flatMap { $0.isEmpty ? nil : describe(schedule: $0) } ?? "Only when asked"
        let isHeld = routine.paused || found?.isHeld == true || routine.circuitTripped, about = draft?["description"].text ?? routine.description
        let isOpen = state.routine == routine.name, isStopped = routine.circuitTripped || found?.circuitTripped == true
        // Until it's saved, the old schedule is still what happens.
        let coming = isMoved && !isHeld ? "Once you save" : next(routine, of: found, agent), tone = isMoved && !isHeld ? Theme.nowText : isStopped ? Theme.failed : Theme.muted
        return Button { state.confirming = nil; state.writing = nil; state.routine = routine.name } label: {
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                VStack(alignment: .leading, spacing: 2) {
                    HStack(alignment: .firstTextBaseline, spacing: 8) {
                        Text(verbatim: cleanLine(routine.name)).font(.fleet(14, 600))
                        if draft?.isChanged == true { Circle().fill(Theme.now).frame(width: 7, height: 7).offset(y: -1).accessibilityLabel("Unsaved changes") }
                        if !isIndex { Text(schedule).font(.fleet(13)).foregroundStyle(isMoved ? Theme.nowText : Theme.muted) }
                    }
                    if isIndex { Text(isHeld ? coming : schedule).font(.fleet(12.5)).foregroundStyle(isHeld ? tone : isMoved ? Theme.nowText : Theme.muted) } else if !about.isEmpty { Text(verbatim: cleanLine(about)).font(.fleet(13)).foregroundStyle(Theme.muted) }
                }
                Spacer(minLength: 0)
                if isIndex { if hasFailed { Rectangle().fill(Theme.failed).frame(width: 7, height: 7).help("Its last run failed").accessibilityLabel("Last run failed") } } else {
                    if !runs.isEmpty { Outcomes(runs: Array(runs.suffix(7)), asking: Set(store.snapshot.questions.compactMap(\.sessionId)), isOps: found?.isOps == true).alignmentGuide(.firstTextBaseline) { $0[.bottom] - 1 } }
                    Text(coming).font(.fleet(13)).foregroundStyle(tone)
                }
            }
            .lineLimit(1).padding(.vertical, isIndex ? 7 : 10).padding(.horizontal, 12).background(isOpen ? Theme.selected : .clear, in: .rect(cornerRadius: 6)).contentShape(.rect)
        }
        .buttonStyle(.plain).padding(.horizontal, -12).help(cleanLine(about)).accessibilityAddTraits(isOpen ? .isSelected : [])
        .overlay(alignment: .bottom) { if !isIndex { Theme.rule.opacity(0.6).frame(height: 1) } }
    }
}

/// A routine's runs, oldest first.
private func history(of routine: String, _ current: [Session], _ past: [Session]) -> [Session] {
    let seen = Set(current.map(\.id))
    return (past.filter { !seen.contains($0.id) } + current).filter { $0.routineId == routine }.sorted { $0.start < $1.start }
}

/// What a routine is told to do, and the buttons that start and stop it.
struct RoutinePage: View {
    var store: Store
    var state: WindowState
    var routine: Routine
    var agent: String
    var now: Date
    /// The other routines are listed beside it, so it needs no way back to them.
    var hasIndex: Bool

    var body: some View {
        let file = FleetFile.routine(routine.name, agent: agent), key = Store.key(routine.name, of: agent), held = routine.paused || routine.circuitTripped
        let found = store.snapshot.agents.first { $0.name == agent }
        VStack(alignment: .leading, spacing: 18) {
            #if os(macOS)
            if !hasIndex {
                Button { state.confirming = nil; state.routine = nil } label: { HStack(spacing: 5) { Image(systemName: "chevron.left").font(.system(size: 10, weight: .semibold)); Text(agent) } }
                    .buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).help("Back to \(agent)").accessibilityLabel("Back to \(agent)")
            }
            #endif
            HStack(alignment: .firstTextBaseline, spacing: 16) {
                VStack(alignment: .leading, spacing: 3) {
                    Text(verbatim: cleanLine(routine.name)).font(.fleet(20, 660, width: 94)).accessibilityAddTraits(.isHeader)
                    Text([routine.schedule.flatMap { $0.isEmpty ? nil : describe(schedule: $0) } ?? "Only when asked", next(routine, of: found, agent)].filter { !$0.isEmpty }.joined(separator: ". "))
                        .font(.fleet(13.5)).foregroundStyle(routine.circuitTripped ? Theme.failed : Theme.muted)
                }
                Spacer(minLength: 0)
                Group {
                    Button("Run now…") { state.confirming = .routine(routine.name, agent: agent) }.tip(.again, "Start \(cleanLine(routine.name)) now")
                    Button(held ? "Resume" : "Pause") { Task { await store.hold(!held, routine.name, of: agent) } }.tip(.holdRoutine, held ? "Let its schedule start it again" : "Keep its schedule from starting it")
                    Menu {
                        Button("Delete Routine…") { state.confirming = .deleteRoutine(routine.name, agent: agent) }.tip(.delete, "Delete this routine")
                    } label: { Image(systemName: "ellipsis").font(.system(size: 13, weight: .semibold)).foregroundStyle(Theme.muted).frame(width: 26, height: 20).contentShape(.rect) }
                        .menuStyle(.button).menuIndicator(.hidden).fixedSize().help("More").accessibilityLabel("More for \(routine.name)")
                }
                .buttonStyle(FleetButton(look: .plain, ink: Theme.text)).disabled(store.offline != nil || store.working.contains(key))
            }
            ForEach([key, Store.key(file)], id: \.self) { if let notice = store.problems[$0] { NoticeRow(notice: notice) } }
            if state.confirming == .routine(routine.name, agent: agent) {
                ConfirmRow(question: "Run \(routine.name) now?", detail: "\(agent) starts right away. The schedule stays the same." + (store.unsaved(of: agent).isEmpty ? "" : " Your unsaved changes aren’t used."), verb: "Run now", state: state) {
                    await store.run(routine.name, of: agent)
                }
            }
            if state.confirming == .deleteRoutine(routine.name, agent: agent) {
                ConfirmRow(question: "Delete \(routine.name)?", detail: "Its instructions and schedule are deleted. You can’t undo that. Past runs stay.", verb: "Delete routine", state: state) {
                    if await store.deleteRoutine(routine.name, of: agent) {
                        store.forget(file)
                        if state.routine == routine.name { state.routine = nil }
                    }
                }
            }
            FileFrame(name: routine.name + ".md") { WriteButton(store: store, state: state, file: file, hasKey: true) } content: { Instructions(store: store, state: state, file: file) }
        }
        .frame(maxWidth: Notes.measure + 56, alignment: .leading)
    }
}

/// How a routine is set up and how it's been going.
struct RoutineAside: View {
    var store: Store
    var state: WindowState
    var routine: Routine
    var agent: String
    var now: Date
    var past: [Session]

    var body: some View {
        let runs = history(of: routine.name, store.snapshot.runs[agent] ?? [], past).suffix(8).reversed(), asking = Set(store.snapshot.questions.compactMap(\.sessionId))
        VStack(alignment: .leading, spacing: 10) {
            SectionTitle("Routine settings")
            RoutineSettings(store: store, state: state, routine: routine.name, agent: agent) { EmptyView() }
        }
        VStack(alignment: .leading, spacing: 4) {
            SectionTitle("Its runs").padding(.bottom, 4)
            if runs.isEmpty { Text("None yet.").font(.fleet(13.5)).foregroundStyle(Theme.muted) }
            ForEach(Array(runs)) { run in
                Button { state.open(run) } label: {
                    HStack(spacing: 10) {
                        RunMark(run: run, isAsking: asking.contains(run.id), isOps: state.agent?.isOps == true, width: 9).frame(width: 12, alignment: .leading)
                        Text([dayName(run.start), clock(run.start)].filter { !$0.isEmpty }.joined(separator: " "))
                        Spacer(minLength: 0)
                        if !["completed", "healthy"].contains(run.result) { Text(run.result).foregroundStyle(run.failed ? Theme.failed : Theme.muted) }
                        Text(length(run, now: now)).foregroundStyle(Theme.muted).frame(width: 60, alignment: .trailing)
                    }
                    .font(.fleet(13.5)).monospacedDigit().lineLimit(1).padding(.vertical, 5).contentShape(.rect)
                }
                .buttonStyle(RowStyle()).help(run.said).accessibilityElement(children: .combine).accessibilityHint("Opens this run")
            }
            SkippedChecks(store: store, state: state, agent: agent, routine: routine.name, now: now)
        }
    }
}

/// When a routine runs next, or why it won't.
private func next(_ routine: Routine, of found: Agent?, _ agent: String) -> String {
    if found?.circuitTripped == true { return "Stopped with \(agent) after failing" }
    if found?.paused == true { return "Paused with \(agent)" }
    if routine.circuitTripped { return "Stopped after failing" }
    if routine.paused { return "Paused" }
    guard let at = routine.nextRunAt else { return "" }
    let calendar = Calendar.current
    if calendar.isDateInToday(at) { return "Next at " + clock(at) }
    if calendar.isDateInTomorrow(at) { return "Next tomorrow at " + clock(at) }
    return "Next \(at.formatted(.dateTime.weekday().day().month())) at " + clock(at)
}

struct MemoryView: View {
    var store: Store
    @Bindable var state: WindowState
    var agent: String
    var now: Date
    @State private var own: [MemoryFile] = []
    @State private var shared: [MemoryFile] = []
    @State private var others: [MemoryFile] = []
    @State private var showsOthers = false
    @State private var text: String?
    @State private var problem: String?
    @State private var hits: [Hit]?
    @State private var searchProblem: String?
    @FocusState private var finding: Bool
    #if os(macOS)
    private static let inset = 6.0
    #else
    private static let inset = 20.0
    #endif

    /// A search can open any agent's file.
    private var file: MemoryFile {
        let path = state.file ?? MemoryFile.first(for: agent)
        return (own + shared + others).first { $0.path == path } ?? MemoryFile(path)
    }

    var body: some View {
        Group {
            #if os(iOS)
            if isNarrow {
                VStack(spacing: 0) {
                    HStack(spacing: 0) { finder; chooser.padding(.top, 14).padding(.trailing, Measure.edge) }.padding(.leading, 10).padding(.bottom, 8)
                    if state.memoryQuery.allSatisfy(\.isWhitespace) { page } else {
                        ScrollView { LazyVStack(alignment: .leading, spacing: 1) { results }.padding(.horizontal, 10) }
                    }
                }
            } else { columns }
            #else
            columns
            #endif
        }
        .onChange(of: file.path) { text = nil }
        .onChange(of: state.focusing, initial: true) { if state.focusing == .find { finding = true; state.focusing = nil } }
        .task(id: Reload(agent: agent, runs: store.snapshot.runs[agent] ?? [], file: state.file, saved: state.overlay == nil, isOpen: state.page == .memory)) { if state.page == .memory { await load() } }
        .task(id: state.memoryQuery) { await search() }
    }

    #if os(iOS)
    @Environment(\.isNarrow) private var isNarrow

    /// The files, folded up beside the search.
    private var chooser: some View {
        Menu {
            Section(agent) { ForEach(own) { pick($0) } }
            Section("Shared") { ForEach(shared) { pick($0) } }
            if !others.isEmpty { Section("Other agents") { ForEach(others) { pick($0) } } }
        } label: { Label("Choose a file", systemImage: "folder").labelStyle(.iconOnly).frame(width: 44, height: 44) }
        .tint(Theme.text)
    }

    private func pick(_ item: MemoryFile) -> some View {
        Toggle(own.contains(item) || shared.contains(item) ? name(item) : cleanLine(item.path), isOn: Binding { item.path == file.path } set: { _ in state.file = item.path })
    }
    #endif

    private var columns: some View {
        HStack(alignment: .top, spacing: 0) {
            VStack(spacing: 0) {
                finder
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 1) { if state.memoryQuery.allSatisfy(\.isWhitespace) { files } else { results } }
                        .padding(.horizontal, 10).padding(.vertical, 14)
                }
            }
            .frame(width: gutter)
            page
        }
    }

    private var page: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) } else if let text { document(text) }
            }
            .padding(.top, 18).padding(.bottom, 24).padding(.trailing, Measure.edge).padding(.leading, Self.inset).frame(maxWidth: .infinity, alignment: .leading)
        }
        .id(file.path)
    }

    private var finder: some View {
        TextField(text: $state.memoryQuery) { Text("Find in notes").foregroundStyle(Theme.muted) }
            .textFieldStyle(.plain).font(.fleet(13)).foregroundStyle(Theme.text).focused($finding)
            .onKeyPress(.escape) { if state.memoryQuery.isEmpty { finding = false } else { state.memoryQuery = "" }; return .handled }
            .onSubmit { if let first = hits?.first { state.file = first.path } }
            .padding(.leading, 10).padding(.trailing, 28).frame(height: 28)
            .overlay(alignment: .trailing) {
                if !state.memoryQuery.isEmpty {
                    Button { state.memoryQuery = "" } label: { Image(systemName: "xmark").font(.system(size: 9, weight: .bold)).foregroundStyle(Theme.muted).frame(width: 28, height: 28).contentShape(.rect) }
                        .buttonStyle(.plain).help("Clear (Esc)").accessibilityLabel("Clear search")
                }
            }
            .background(Theme.field, in: .rect(cornerRadius: 6)).padding(.horizontal, 10).padding(.top, 14)
            .tip(.find, "Search every agent’s notes")
    }

    @ViewBuilder private func document(_ text: String) -> some View {
        let edited = FleetFile.memory(file.path)
        HStack(alignment: .firstTextBaseline, spacing: 18) {
            Text(verbatim: summary(text)).lineLimit(1).truncationMode(.middle)
            Spacer(minLength: 0)
            if text.allSatisfy(\.isWhitespace) { EditButton(store: store, state: state, file: edited) }
        }
        .font(.fleet(12.5)).foregroundStyle(Theme.muted)
        if let notice = store.problems[Store.key(edited)] { NoticeRow(notice: notice) }
        if text.allSatisfy(\.isWhitespace) {
            Text("Nothing here yet").font(.fleet(21, 610, width: 92)).foregroundStyle(Theme.text)
            Text(file.path == MemoryFile.notes(of: agent) ? "What \(agent) saves here, it reads at the start of every session. You can write the first note yourself."
                : file.path == "MEMORY.md" ? "Every agent reads this at the start of a session." : "Agents can add to this as they work.").font(.fleet(14)).foregroundStyle(Theme.muted)
        } else {
            FileFrame(name: file.path) { EditButton(store: store, state: state, file: edited) } content: { Notes(text: text) }
        }
    }

    private func summary(_ text: String) -> String {
        let changed = file.updatedAt.map { "updated \(age($0, now: now)) ago" }
        // The frame below has the name.
        return [text.allSatisfy(\.isWhitespace) ? cleanLine(file.path) : nil, file.bytes > 0 ? file.bytes.formatted(.byteCount(style: .file)) : nil, changed].compactMap { $0 }.joined(separator: ", ")
    }

    @ViewBuilder private var files: some View {
        if !agent.isEmpty {
            heading(agent)
            ForEach(own) { row($0.path, name($0)) }
        }
        heading("Shared").padding(.top, agent.isEmpty ? 0 : 20)
        ForEach(shared) { row($0.path, name($0)) }
        if !others.isEmpty {
            Button { showsOthers.toggle(); list() } label: {
                HStack(spacing: 6) {
                    Text("Other agents").font(.fleet(13, 640))
                    Image(systemName: "chevron.right").font(.system(size: 8, weight: .bold)).rotationEffect(.degrees(showsOthers ? 90 : 0)).accessibilityHidden(true)
                }
                .foregroundStyle(showsOthers ? Theme.text : Theme.muted).padding(.horizontal, 10).padding(.bottom, 5).contentShape(.rect)
            }
            .buttonStyle(.plain).padding(.top, 20).accessibilityValue(showsOthers ? "Shown" : "Hidden")
            if showsOthers { ForEach(others) { row($0.path, cleanLine($0.path.replacing("agents/", with: "", maxReplacements: 1).replacing(".md", with: ""))) } }
        }
    }

    @ViewBuilder private var results: some View {
        if let searchProblem { NoticeRow(notice: Notice(text: searchProblem, bad: true)).padding(.horizontal, 10) } else if let hits {
            heading(hits.isEmpty ? "No matches" : counted(hits.count, "match", "matches"))
            ForEach(Array(hits.enumerated()), id: \.offset) { _, hit in
                row(hit.path, cleanLine(hit.path.hasSuffix(".md") ? String(hit.path.dropLast(3)) : hit.path), cleanLine(hit.snippet))
            }
        }
    }

    private func search() async {
        let query = state.memoryQuery
        guard !query.allSatisfy(\.isWhitespace) else { (hits, searchProblem) = (nil, nil); list(); return }
        try? await Task.sleep(for: .milliseconds(180))
        guard !Task.isCancelled else { return }
        do {
            let found = try await store.search(memory: query)
            if !Task.isCancelled { (hits, searchProblem) = (found, nil); list() }
        } catch {
            if !Task.isCancelled { searchProblem = (error as? FleetError)?.text ?? "Couldn’t search." }
        }
    }

    /// What the shortcuts move through, which is whatever's listed.
    private func list() {
        var seen: Set<String> = []
        state.files = hits.map { $0.map { MemoryFile($0.path) }.filter { seen.insert($0.path).inserted } } ?? own + shared + (showsOthers ? others : [])
    }

    private func load() async {
        do {
            let files = try await store.memory(of: agent)
            guard !Task.isCancelled else { return }
            (own, shared, others) = files
            list()
            let shown = file, fresh = try await store.read(shown)
            guard !Task.isCancelled else { return }
            (text, problem) = (fresh, nil)
        } catch {
            if !Task.isCancelled { problem = (error as? FleetError)?.text ?? "Couldn't load the notes." }
        }
    }

    private func heading(_ title: String) -> some View {
        Text(title).font(.fleet(13, 640)).foregroundStyle(Theme.text).padding(.horizontal, 10).padding(.bottom, 5).accessibilityAddTraits(.isHeader)
    }

    private func row(_ path: String, _ title: String, _ snippet: String? = nil) -> some View {
        let on = path == file.path
        return Button {
            state.file = path
            #if os(iOS)
            if isNarrow { state.memoryQuery = "" }
            #endif
        } label: {
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 6) {
                    Text(verbatim: title).font(.fleet(13.5, on ? 580 : 440)).foregroundStyle(Theme.text).lineLimit(1)
                    if store.edits[.memory(path)]?.isChanged == true { Circle().fill(Theme.muted).frame(width: 6, height: 6).accessibilityLabel("Unsaved changes") }
                }
                if let snippet { Text(verbatim: snippet).font(.fleet(12)).foregroundStyle(Theme.muted).lineLimit(3) }
            }
            .multilineTextAlignment(.leading).padding(.horizontal, 10).padding(.vertical, 6).frame(maxWidth: .infinity, alignment: .leading)
            .background(on ? Theme.selected : .clear, in: .rect(cornerRadius: 6)).contentShape(.rect)
        }
        .buttonStyle(.plain).help(cleanLine(path)).accessibilityAddTraits(on ? .isSelected : [])
    }

    private func name(_ item: MemoryFile) -> String {
        if item.path == MemoryFile.notes(of: agent) || item.path == "MEMORY.md" { return "Notes" }
        let short = item.path.hasPrefix("agents/\(agent)/") ? String(item.path.dropFirst("agents/\(agent)/".count)) : item.path
        return cleanLine(short.hasSuffix(".md") ? String(short.dropLast(3)) : short)
    }
}

/// A line drawn as one shape, since a charting framework would cost far more memory.
extension Chart {
    func figure(_ value: Double) -> String { value.formatted(.number.precision(.significantDigits(1...4))) + (unit.isEmpty ? "" : " " + cleanLine(unit)) }
}

struct ChartView: View {
    var chart: Chart
    @State private var at: Int?

    var body: some View {
        let values = chart.points.map(\.value), all = values + [chart.target].compactMap { $0 }
        let low = all.min() ?? 0, high = max(all.max() ?? 1, low + 0.000_001)
        VStack(alignment: .leading, spacing: 8) {
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                Text(verbatim: cleanLine(chart.title)).font(.fleet(14, 620)).foregroundStyle(Theme.text)
                Text(verbatim: figure(at.map { values[$0] } ?? values.last ?? 0)).font(.fleet(14)).foregroundStyle(Theme.text)
                if let target = chart.target { Text(verbatim: "target " + figure(target)).font(.fleet(12.5)).foregroundStyle(Theme.muted) }
                if let point = at.map({ chart.points[$0] }) {
                    Text(verbatim: cleanLine(point.label + (point.note.map { ", " + $0 } ?? ""))).font(.fleet(12.5)).foregroundStyle(Theme.muted).lineLimit(1)
                }
            }
            .frame(maxWidth: 600, alignment: .leading)
            GeometryReader { area in
                let width = area.size.width, step = width / Double(max(values.count - 1, 1))
                let y = { (value: Double) in 90 - (value - low) / (high - low) * 88 }
                Path { p in
                    for (i, value) in values.enumerated() {
                        let to = CGPoint(x: Double(i) * step, y: y(value))
                        if i == 0 { p.move(to: to); if values.count == 1 { p.addLine(to: CGPoint(x: width, y: to.y)) } } else { p.addLine(to: to) }
                    }
                }
                .stroke(Theme.text, lineWidth: 1.5)
                if let target = chart.target { Theme.muted.frame(height: 1).opacity(0.6).offset(y: y(target)) }
                if let at { Circle().fill(Theme.text).frame(width: 7, height: 7).offset(x: Double(at) * step - 3.5, y: y(values[at]) - 3.5) }
                Color.clear.contentShape(.rect).onContinuousHover { phase in
                    if case .active(let point) = phase, step > 0 { at = min(max(Int((point.x / step).rounded()), 0), values.count - 1) } else { at = nil }
                }
            }
            .frame(maxWidth: 600).frame(height: 92)
            .onChange(of: chart) { at = nil }
            HStack { Text(verbatim: cleanLine(chart.points.first?.label ?? "")); Spacer(); Text(verbatim: cleanLine(chart.points.last?.label ?? "")) }
                .font(.fleet(12)).foregroundStyle(Theme.muted).frame(maxWidth: 600)
        }
        .padding(.top, 14).accessibilityElement(children: .ignore)
        .accessibilityLabel("\(chart.title), \(figure(values.last ?? 0)), from \(figure(values.min() ?? 0)) to \(figure(values.max() ?? 0))")
    }

    private func figure(_ value: Double) -> String { chart.figure(value) }
}
