import FleetKit
import SwiftUI

/// The work is always there. A document opens over it.
public enum Page: Sendable { case work, definition, memory, ops, summary, spend }

/// Changes when the agent has run again, which is when its notes can have changed.
private struct Reload: Equatable {
    var agent: String
    var runs: [Session]
    var file: String?
    var saved: Bool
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

/// Every routine. The selected one opens where it is, with everything about it.
struct RoutineList: View {
    var store: Store
    var state: WindowState
    var agent: String
    var now: Date
    /// Newest first, and further back than the timeline goes.
    var past: [Session] = []

    var body: some View {
        let found = store.snapshot.agents.first { $0.name == agent }
        let routines = found?.routines ?? []
        VStack(alignment: .leading, spacing: 0) {
            if routines.isEmpty { Text("None yet. A routine is something \(agent) does on a schedule, or whenever you ask.").font(.fleet(14)).foregroundStyle(Theme.muted) }
            ForEach(routines) { row($0, of: found).id("routine:" + $0.name) }
        }
    }

    private func row(_ routine: Routine, of found: Agent?) -> some View {
        let current = store.snapshot.runs[agent] ?? [], seen = Set(current.map(\.id))
        let runs = (past.filter { !seen.contains($0.id) }.reversed() + current).filter { $0.routineId == routine.name }.sorted { $0.start < $1.start }, last = runs.last
        let draft = store.definitions[.routine(routine.name, agent: agent)], isMoved = draft?.changes("schedule") == true
        let schedule = isMoved ? draft?["schedule"].text : routine.schedule
        let isHeld = routine.paused || found?.isHeld == true || routine.circuitTripped, about = draft?["description"].text ?? routine.description
        let isOpen = state.routine == routine.name, isStopped = routine.circuitTripped || found?.circuitTripped == true
        return VStack(alignment: .leading, spacing: 0) {
            Button { state.confirming = nil; state.writing = nil; state.routine = isOpen ? nil : routine.name } label: {
                HStack(alignment: .firstTextBaseline, spacing: 9) {
                    Image(systemName: "chevron.right").font(.system(size: 9, weight: .bold)).foregroundStyle(Theme.muted)
                        .rotationEffect(.degrees(isOpen ? 90 : 0)).frame(width: 10).accessibilityHidden(true)
                    VStack(alignment: .leading, spacing: 2) {
                        HStack(alignment: .firstTextBaseline, spacing: 10) {
                            Text(verbatim: cleanLine(routine.name)).font(.fleet(14, 620))
                            if draft?.isChanged == true { Circle().fill(Theme.now).frame(width: 7, height: 7).offset(y: -1).accessibilityLabel("Unsaved changes") }
                            Text(schedule.flatMap { $0.isEmpty ? nil : describe(schedule: $0) } ?? "Only when asked").font(.fleet(13)).foregroundStyle(isMoved ? Theme.nowText : Theme.muted)
                            Spacer(minLength: 0)
                            if !runs.isEmpty { Outcomes(runs: Array(runs.suffix(7)), asking: Set(store.snapshot.questions.compactMap(\.sessionId)), isOps: found?.isOps == true).alignmentGuide(.firstTextBaseline) { $0[.bottom] - 1 } }
                            // Until it's saved, the old schedule is still what happens.
                            Text(isMoved && !isHeld ? "Once you save" : next(routine, of: found)).font(.fleet(13)).foregroundStyle(isMoved && !isHeld ? Theme.nowText : isStopped ? Theme.failed : Theme.muted)
                        }
                        if !isOpen, !about.isEmpty || last?.failed == true {
                            HStack(alignment: .firstTextBaseline, spacing: 10) {
                                Text(verbatim: cleanLine(about)).foregroundStyle(Theme.muted)
                                Spacer(minLength: 0)
                                if last?.failed == true { Text("Last run failed").foregroundStyle(Theme.failed) }
                            }
                            .font(.fleet(13))
                        }
                    }
                    .lineLimit(1)
                }
                .padding(.vertical, 10).contentShape(.rect)
            }
            .buttonStyle(.plain).accessibilityValue(isOpen ? "Open" : "").accessibilityAddTraits(isOpen ? .isSelected : [])
            if isOpen { opened(routine, last).padding(.leading, 19).padding(.bottom, 18) }
        }
        .padding(.horizontal, 12).background(isOpen ? Theme.drawer : .clear, in: .rect(cornerRadius: 6)).padding(.horizontal, -12)
        .overlay(alignment: .bottom) { if !isOpen { Theme.rule.opacity(0.6).frame(height: 1) } }
    }

    private func opened(_ routine: Routine, _ last: Session?) -> some View {
        let file = FleetFile.routine(routine.name, agent: agent), key = Store.key(routine.name, of: agent), held = routine.paused || routine.circuitTripped
        return VStack(alignment: .leading, spacing: 16) {
            HStack(spacing: 18) {
                Group {
                    Button("Run now…") { state.confirming = .routine(routine.name, agent: agent) }.tip(.again, "Start \(cleanLine(routine.name)) now")
                    Button(held ? "Resume" : "Pause") { Task { await store.hold(!held, routine.name, of: agent) } }.tip(.holdRoutine, held ? "Let its schedule start it again" : "Keep its schedule from starting it")
                    Menu {
                        Button("Delete Routine…") { state.confirming = .deleteRoutine(routine.name, agent: agent) }.tip(.delete, "Delete this routine")
                    } label: { Image(systemName: "ellipsis").font(.system(size: 13, weight: .semibold)).foregroundStyle(Theme.muted).frame(width: 26, height: 20).contentShape(.rect) }
                        .menuStyle(.button).menuIndicator(.hidden).fixedSize().help("More").accessibilityLabel("More for \(routine.name)")
                }
                .buttonStyle(FleetButton(look: .plain, ink: Theme.text)).disabled(store.offline != nil || store.working.contains(key))
                Spacer(minLength: 0)
                if let last {
                    Button { state.open(last, from: store) } label: {
                        HStack(spacing: 6) {
                            Text("Last run \(age(last.start, now: now)) ago, \(last.result)").foregroundStyle(last.failed ? Theme.failed : Theme.muted)
                            Image(systemName: "arrow.right").font(.system(size: 10)).foregroundStyle(Theme.muted)
                        }
                        .font(.fleet(13)).contentShape(.rect)
                    }
                    .buttonStyle(.plain).help("Open this run")
                }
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
            RoutineSettings(store: store, state: state, routine: routine.name, agent: agent) {
                VStack(alignment: .leading, spacing: 8) {
                    HStack(alignment: .firstTextBaseline) {
                        Text("Instructions").font(.fleet(13, 640)).accessibilityAddTraits(.isHeader)
                        Spacer(minLength: 0)
                        WriteButton(store: store, state: state, file: file, hasKey: true)
                    }
                    Instructions(store: store, state: state, file: file)
                }
            }
        }
    }

    private func next(_ routine: Routine, of found: Agent?) -> String {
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

    /// A search can open any agent's file.
    private var file: MemoryFile {
        let path = state.file ?? MemoryFile.first(for: agent)
        return (own + shared + others).first { $0.path == path } ?? MemoryFile(path)
    }

    var body: some View {
        HStack(alignment: .top, spacing: 0) {
            VStack(spacing: 0) {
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
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 1) { if state.memoryQuery.allSatisfy(\.isWhitespace) { files } else { results } }
                        .padding(.horizontal, 10).padding(.vertical, 14)
                }
            }
            .frame(width: gutter)
            ScrollView {
                VStack(alignment: .leading, spacing: 14) {
                    if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) } else if let text { document(text) }
                }
                .padding(.top, 18).padding(.bottom, 24).padding(.trailing, 28).padding(.leading, 6).frame(maxWidth: .infinity, alignment: .leading)
            }
            .id(file.path)
        }
        .onChange(of: file.path) { text = nil }
        .onChange(of: state.focusing, initial: true) { if state.focusing == .find { finding = true; state.focusing = nil } }
        .task(id: Reload(agent: agent, runs: store.snapshot.runs[agent] ?? [], file: state.file, saved: state.overlay == nil)) { await load() }
        .task(id: state.memoryQuery) { await search() }
    }

    @ViewBuilder private func document(_ text: String) -> some View {
        let edited = FleetFile.memory(file.path)
        HStack(alignment: .firstTextBaseline, spacing: 18) {
            Text(verbatim: summary(text)).lineLimit(1).truncationMode(.middle)
            Spacer(minLength: 0)
            EditButton(store: store, state: state, file: edited)
        }
        .font(.fleet(12.5)).foregroundStyle(Theme.muted)
        if let notice = store.problems[Store.key(edited)] { NoticeRow(notice: notice) }
        if text.allSatisfy(\.isWhitespace) {
            Text("Nothing here yet").font(.fleet(21, 610, width: 92)).foregroundStyle(Theme.text)
            Text(file.path == MemoryFile.notes(of: agent) ? "What \(agent) saves here, it reads at the start of every session. You can write the first note yourself."
                : file.path == "MEMORY.md" ? "Every agent reads this at the start of a session." : "Agents can add to this as they work.").font(.fleet(14)).foregroundStyle(Theme.muted)
        } else {
            Notes(text: text)
        }
    }

    private func summary(_ text: String) -> String {
        let changed = file.updatedAt.map { "updated \(age($0, now: now)) ago" }
        return [cleanLine(file.path), file.bytes > 0 ? file.bytes.formatted(.byteCount(style: .file)) : nil, changed].compactMap { $0 }.joined(separator: ", ")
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
        return Button { state.file = path } label: {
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

/// Anything longer than a line that an agent wrote or reads.
struct Notes: View {
    /// About 80 letters, past which it's hard to find the next line.
    static let measure = 600.0
    var text: String
    /// Long files build only what's on screen. Posts are short, and a list needs their exact height.
    var lazy = true
    var ink = Theme.text
    var size = 14.5
    /// Sets off how a long message opens, which is usually its point.
    var leads = false
    var links = Theme.working

    var body: some View {
        var parts = Block.parse(text)
        let opens = leads && text.count > 360 && { if case .text(let first)? = parts.first { opening(&parts, first) } else { false } }()
        let blocks = Array(parts.flatMap(broken).enumerated())
        Group {
            if lazy { LazyVStack(alignment: .leading, spacing: 0) { rows(blocks, opens) } } else { VStack(alignment: .leading, spacing: 0) { rows(blocks, opens) } }
        }
        .font(.fleet(size)).foregroundStyle(ink).textSelection(.enabled)
    }

    /// Puts the first sentence on its own, unless it's too long to stand out.
    private func opening(_ parts: inout [Block], _ first: String) -> Bool {
        let sentences = Block.sentences(first)
        guard let lead = sentences.first, lead.count <= 220 else { return false }
        if sentences.count > 1 { parts.replaceSubrange(0..<1, with: [.text(lead), .text(sentences.dropFirst().joined(separator: " "))]) }
        return parts.count > 1
    }

    private func broken(_ block: Block) -> [Block] {
        switch block {
        case .text(let text): Block.paragraphs(text).map(Block.text)
        case .quote(let text): Block.paragraphs(text).map(Block.quote)
        default: [block]
        }
    }

    private func rows(_ blocks: [(offset: Int, element: Block)], _ opens: Bool) -> some View {
        ForEach(blocks, id: \.offset) { at, block in
            row(block, isLead: opens && at == 0).padding(.top, at == 0 ? 0 : gap(blocks[at - 1].element, block)).fixedSize(horizontal: false, vertical: true)
        }
    }

    /// Lines of one list sit close, and a heading sits closer to what it's over than to what came before.
    private func gap(_ above: Block, _ below: Block) -> Double {
        switch (above, below) {
        case (_, .heading(let level, _)): level < 3 ? 24 : 18
        case (.heading, _): 7
        case (.item, .item(let depth, _, _)): depth > 0 ? 5 : 8
        case (.quote, .quote): 6
        case (.text, .item): 8
        case (.rule, _), (_, .rule): 16
        case (.table, _), (_, .table), (.code, _), (_, .code), (.chart, _), (_, .chart): 14
        default: 11
        }
    }

    private func words(_ raw: String) -> some View { Text(message(raw, size: size, links: links)).lineSpacing(size * 0.32) }

    @ViewBuilder private func row(_ block: Block, isLead: Bool) -> some View {
        switch block {
        case .heading(let level, let text):
            let size = level == 1 ? size + 4.5 : level == 2 ? size + 2 : size
            Text(message(text, size: size, bold: 660, links: links)).font(.fleet(size, 660, width: level == 1 ? 94 : 100)).frame(maxWidth: Self.measure, alignment: .leading).accessibilityAddTraits(.isHeader)
        case .item(let depth, let mark, let text):
            HStack(alignment: .firstTextBaseline, spacing: 9) {
                Text(verbatim: mark).monospacedDigit().foregroundStyle(ink.opacity(0.6)).frame(minWidth: 12, alignment: .trailing)
                words(text)
            }
            .padding(.leading, Double(depth) * 21).frame(maxWidth: Self.measure, alignment: .leading)
        case .code(let text):
            Text(verbatim: clean(text)).font(.system(size: size - 2, design: .monospaced)).lineSpacing(4)
                .padding(12).padding(.trailing, 44).frame(maxWidth: Self.measure, alignment: .leading).background(Theme.muted.opacity(0.09), in: .rect(cornerRadius: 6))
                .overlay(alignment: .topTrailing) {
                    Button("Copy") { copyText(text) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).padding(.top, 10).padding(.trailing, 12).accessibilityLabel("Copy code")
                }
        case .chart(let chart): ChartView(chart: chart).frame(maxWidth: Self.measure, alignment: .leading)
        case .table(let rows): TableView(rows: rows, size: size - 1, links: links)
        case .quote(let text):
            words(text).foregroundStyle(ink.opacity(0.75)).padding(.leading, 14).overlay(alignment: .leading) { Theme.rule.frame(width: 1) }.frame(maxWidth: Self.measure, alignment: .leading)
        case .rule: Theme.rule.opacity(0.7).frame(maxWidth: Self.measure).frame(height: 1)
        case .text(let text): words(text).font(.fleet(size, isLead ? 570 : 400)).frame(maxWidth: Self.measure, alignment: .leading)
        }
    }
}

/// The names of the columns on top, then a line between rows. Numbers line up on the right.
private struct TableView: View {
    var rows: [[String]]
    var size: Double
    var links: Color

    var body: some View {
        let count = rows.map(\.count).max() ?? 0, right = (0..<count).map(isNumbers)
        Grid(alignment: .topLeading, horizontalSpacing: 20, verticalSpacing: 0) {
            ForEach(Array(rows.enumerated()), id: \.offset) { at, row in
                if at > 0 { Theme.rule.opacity(at == 1 ? 1 : 0.6).frame(height: 1).gridCellUnsizedAxes(.horizontal) }
                GridRow {
                    ForEach(0..<count, id: \.self) { column in
                        let text = column < row.count ? row[column] : ""
                        Text(message(text, size: size, links: links)).font(.fleet(size, at == 0 ? 600 : 400)).monospacedDigit().foregroundStyle(at == 0 ? Theme.muted : Theme.text)
                            .lineSpacing(3).multilineTextAlignment(right[column] ? .trailing : .leading).fixedSize(horizontal: false, vertical: true)
                            .gridColumnAlignment(right[column] ? .trailing : .leading).padding(.vertical, 7)
                    }
                }
            }
        }
        .frame(maxWidth: 760, alignment: .leading)
    }

    private func isNumbers(_ column: Int) -> Bool {
        let cells = rows.dropFirst().compactMap { column < $0.count ? $0[column] : nil }.filter { !$0.isEmpty }
        return !cells.isEmpty && cells.allSatisfy { $0.count < 14 && $0.contains(where: \.isNumber) && $0.allSatisfy { !$0.isLetter || "msMGKBhk".contains($0) } && !$0.contains("#") }
    }
}
