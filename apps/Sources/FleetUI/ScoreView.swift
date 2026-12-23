import FleetKit
import SwiftUI

public enum Span: Double, CaseIterable, Identifiable, Sendable {
    case hour = 1, sixHours = 6, day = 24
    public var id: Self { self }
    public var seconds: Double { rawValue * 3600 }
    public var label: String { "\(Int(rawValue)) h" }

    var tick: Double {
        switch self {
        case .hour: 600
        case .sixHours: 3600
        case .day: 4 * 3600
        }
    }
}

/// Maps moments to positions on the shared time axis.
struct Axis {
    var from, to: Date
    var width: Double

    func x(_ at: Date) -> Double { at.timeIntervalSince(from) / to.timeIntervalSince(from) * width }
    func date(_ x: Double) -> Date { from.addingTimeInterval(x / width * to.timeIntervalSince(from)) }

    func ticks(every step: Double) -> [Date] {
        let midnight = Calendar.current.startOfDay(for: from)
        let first = (from.timeIntervalSince(midnight) / step).rounded(.up)
        return (0..<48).map { midnight.addingTimeInterval((first + Double($0)) * step) }.prefix { $0 < to }.map { $0 }
    }
}

let gutter = 196.0
let margin = 28.0

/// An agent's track, or a smaller one for one of its routines.
struct ScoreRow: Identifiable {
    static let tall = 40.0, short = 20.0
    var agent: String
    var routine: String?
    var height: Double { routine == nil ? Self.tall : Self.short }
    var scale: Double { routine == nil ? 1 : TrackView.routine }
    var id: String { agent + "/" + (routine ?? "") }

    /// Ops has its own timeline on its own page. It's here only when there's nobody else.
    static func lanes(_ snapshot: Snapshot) -> [String] {
        let ops = Set(snapshot.agents.filter(\.isOps).map(\.name)), others = snapshot.lanes.filter { !ops.contains($0) }
        return others.isEmpty ? snapshot.lanes : others
    }

    @MainActor static func all(_ store: Store, _ state: WindowState) -> [ScoreRow] {
        lanes(store.snapshot).flatMap { name in
            let routines = state.showsRoutineTracks ? store.snapshot.agents.first { $0.name == name }?.routines ?? [] : []
            return [ScoreRow(agent: name)] + routines.map { ScoreRow(agent: name, routine: $0.name) }
        }
    }
}

/// A run or question on the timeline.
enum ScoreMark: Hashable {
    case run(String), question(String)

    init?(_ clip: Track.Clip) {
        if let run = clip.run { self = .run(run) } else if let question = clip.question { self = .question(question) } else { return nil }
    }

    /// What's at a point in the tracks. Short runs are only a few points wide, so nearly touching one counts.
    @MainActor static func at(_ point: CGPoint, _ rows: [ScoreRow], _ axis: Axis, _ tracks: (ScoreRow) -> Track) -> (mark: ScoreMark, agent: String)? {
        var top = 0.0
        for row in rows {
            defer { top += row.height }
            guard point.y >= top, point.y < top + row.height else { continue }
            let track = tracks(row), idle = Set(track.skips.map(\.run))
            let near = boxes(row, top, axis, track).filter { if case .run(let id) = $0.0 { !idle.contains(id) } else { true } }.compactMap { mark, box -> (mark: ScoreMark, away: Double)? in
                // Runs at the same time are told apart by height.
                let across = max(box.minX - point.x, point.x - box.maxX, 0), down = max(box.minY - point.y, point.y - box.maxY, 0)
                return across <= 6 && down <= 6 ? (mark, across + down) : nil
            }
            if near.isEmpty {
                let skip = track.skips.map { ($0.run, abs(axis.x($0.at) - point.x)) }.min { $0.1 < $1.1 }
                return skip.flatMap { $0.1 <= 5 ? (.run($0.0), row.agent) : nil }
            }
            // A question's diamond is drawn over the run that asked it.
            let nearest = near.map(\.away).min()
            return (near.last { $0.away == nearest && $0.mark.isQuestion } ?? near.last { $0.away == nearest }).map { ($0.mark, row.agent) }
        }
        return nil
    }

    /// Where it's drawn. A routine's run is on its agent's track too.
    @MainActor func boxes(of agent: String, _ rows: [ScoreRow], _ axis: Axis, _ tracks: (ScoreRow) -> Track) -> [CGRect] {
        var top = 0.0
        return rows.flatMap { row -> [CGRect] in
            defer { top += row.height }
            guard row.agent == agent else { return [] }
            return ScoreMark.boxes(row, top, axis, tracks(row)).filter { $0.0 == self }.map(\.1)
        }
    }

    /// Its name, and the facts about it.
    @MainActor func words(_ store: Store, _ agent: String, now: Date) -> (String, String) {
        switch self {
        case .run(let id):
            guard let run = store.snapshot.session(id, of: agent) else { return ("", "") }
            if run.isQuiet { return (store.snapshot.title(of: run) + " skipped", clock(run.start) + ", " + run.said) }
            let end = run.end(now: now), day = dayName(run.start)
            let when = (day.isEmpty ? "" : day + " ") + clock(run.start) + (run.isTerminal ? " to " + clock(end) : " to now")
            return (store.snapshot.title(of: run), [when, length(run, now: now), run.result].joined(separator: ", "))
        case .question(let id):
            guard let question = store.snapshot.questions.first(where: { $0.id == id }) else { return ("", "") }
            return (cleanLine(question.body), "asked \(clock(question.createdAt)), waiting " + age(question.createdAt, now: now))
        }
    }

    private var isQuestion: Bool { if case .question = self { true } else { false } }

    private static func boxes(_ row: ScoreRow, _ top: Double, _ axis: Axis, _ track: Track) -> [(ScoreMark, CGRect)] {
        track.clips.compactMap { clip in
            guard let mark = ScoreMark(clip), var box = Marks.box(clip, axis, mid: top + row.height / 2, scale: row.scale) else { return nil }
            if mark.isQuestion, clip.from >= axis.from {
                let half = Marks.diamond(row.scale) / 2, x = min(axis.x(clip.from), axis.width - half)
                box = box.union(CGRect(x: x - half, y: box.midY - half, width: half * 2, height: half * 2))
            }
            if clip.failed, clip.to <= axis.to {
                box = box.union(Marks.failure(clip.to, clip.band, axis, mid: top + row.height / 2, scale: row.scale))
            }
            return (mark, box)
        } + track.skips.compactMap { skip in
            skip.at >= axis.from && skip.at <= axis.to ? (.run(skip.run), Marks.tick(skip.at, axis, mid: top + row.height / 2, scale: row.scale)) : nil
        }
    }
}

/// Where the pointer is and how far the tracks have scrolled. Only what depends on them reads them, since
/// rebuilding every track that often would be wasted work.
@MainActor @Observable
private final class Glance {
    var pointer: CGPoint?
    var scrolled = 0.0
    var height = 0.0
    /// The time held under the pointer while you drag along the tracks.
    var moment: Date?
    /// How long one point is, in seconds.
    @ObservationIgnored var point = 0.0

    /// The run drawn at the moment on a track. Marks are at least a few points wide, and a failure's is wider.
    func run(on track: Track) -> String? { moment.flatMap { track.run(at: $0, slack: 4 * point, tail: 13 * point) } }
}

/// Dragging moves through the runs of the track it starts on. The names show that moment until you let go.
private struct Scrubs: ViewModifier {
    var store: Store
    var state: WindowState
    var glance: Glance
    var axis: Axis
    /// The track at the start of a drag.
    var track: (CGPoint) -> (agent: String, track: Track)?
    /// Unlike the end of a drag, this also reports one that's interrupted.
    @GestureState private var dragging = false
    @State private var over: String?
    @State private var opening: Task<Void, Never>?
    @State private var next: (id: String, agent: String, over: String?)?

    func body(content: Content) -> some View {
        content
            .gesture(DragGesture(minimumDistance: 4).onChanged { move(from: $0.startLocation, to: $0.location) }.updating($dragging) { _, on, _ in on = true })
            .onChange(of: dragging) { if !dragging { release() } }
            .onDisappear { opening?.cancel(); release() }
    }

    private func move(from start: CGPoint, to point: CGPoint) {
        if !state.scrubbing { state.scrubbing = true }
        let moment = axis.date(min(max(point.x, 0), axis.width)), held = track(start)
        glance.point = axis.to.timeIntervalSince(axis.from) / max(axis.width, 1)
        (glance.pointer, glance.moment) = (nil, moment)
        show(held.flatMap { glance.run(on: $0.track) }, held?.agent)
    }

    private func release() {
        (glance.moment, over) = (nil, nil)
        // The run you let go on needn't wait.
        if opening?.isCancelled == false { opening?.cancel(); open() }
        opening = nil
        if state.scrubbing { state.scrubbing = false }
    }

    /// Waits a moment, so sweeping past a run doesn't load it.
    private func show(_ id: String?, _ agent: String?) {
        guard id != over else { return }
        over = id
        opening?.cancel()
        (opening, next) = (nil, nil)
        guard let id, let agent, state.opened?.id != id else { return }
        next = (id, agent, store.selected)
        opening = Task {
            try? await Task.sleep(for: .milliseconds(90))
            guard !Task.isCancelled else { return }
            opening = nil
            open()
        }
    }

    /// Unless you've gone elsewhere since.
    private func open() {
        guard let (id, agent, selected) = next else { return }
        next = nil
        guard store.selected == selected, state.page == .work, state.overlay == nil, state.showsTimeline, let run = store.snapshot.runs[agent]?.first(where: { $0.id == id }) else { return }
        if store.lane != agent { store.select(lane: agent) }
        state.pick(run)
    }
}

/// The tracks as last worked out. Pointing and scrolling need them many times a second, and they only change
/// with the runs or the clock.
@MainActor
private final class Tracks {
    private var snapshot = Snapshot(), now = Date.distantPast, made: [String: Track] = [:]

    func track(_ row: ScoreRow, _ snapshot: Snapshot, _ now: Date) -> Track {
        // Comparing a snapshot with itself is quick, since both share their storage.
        if now != self.now || snapshot != self.snapshot { (self.snapshot, self.now, made) = (snapshot, now, [:]) }
        if let track = made[row.id] { return track }
        let track = Track(snapshot, agent: row.agent, routine: row.routine, now: now)
        made[row.id] = track
        return track
    }
}

/// One track per agent on a shared time axis. The names always show the present, whatever time the tracks show.
struct ScoreView: View {
    var store: Store
    var state: WindowState
    var now: Date
    var split: Split
    @State private var glance = Glance()
    @State private var tracks = Tracks()
    @Environment(\.accessibilityReduceMotion) private var still

    private var to: Date { min(state.until ?? now, now) }
    private var from: Date { to.addingTimeInterval(-state.span.seconds) }

    var body: some View {
        let rows = ScoreRow.all(store, state)
        VStack(spacing: 0) {
            ScoreHeader(store: store, state: state, glance: glance, tracks: tracks, from: from, to: to, now: now).timelineBand()
            // More agents than this scroll, so the question below always keeps its room.
            ScrollViewReader { reader in
                ScrollView {
                    VStack(spacing: 0) { ForEach(rows) { row in if let routine = row.routine { track(routine, of: row.agent) } else { lane(row.agent) } } }
                        .overlay(alignment: .topLeading) { ScoreCursor(store: store, state: state, glance: glance, tracks: tracks, from: from, to: to, now: now) }
                }
                .scrollBounceBehavior(.basedOnSize).scrollIndicators(.visible)
                .onScrollGeometryChange(for: [Double].self) { [$0.contentOffset.y, $0.containerSize.height] } action: { _, new in (glance.scrolled, glance.height) = (new[0], new[1]) }
                .overlay { Unseen(store: store, glance: glance, rows: rows, now: now) { id in withAnimation(still ? nil : .snappy(duration: 0.22)) { reader.scrollTo(id, anchor: .center) } } }
                .onChange(of: store.lane) { if let lane = store.lane { reader.scrollTo(ScoreRow(agent: lane).id) } }
            }
            .modifier(TrackHeight(state: state, split: split))
        }
        #if os(macOS)
        .background(SidewaysScroll(isOn: state.page == .work && state.overlay == nil) { pan($0, $1) })
        #endif
        .background(Theme.well)
        .background {
            // Escape closes a run first. With nothing open, it leaves the past.
            if state.isPast, state.opened == nil, state.page == .work, state.confirming == nil, state.overlay == nil {
                Button("") { state.back(store) }.keyboardShortcut(.cancelAction).opacity(0).focusable(false).accessibilityHidden(true)
            }
        }
    }

    /// Moves the tracks with your fingers: `points` to the right shows earlier.
    private func pan(_ points: Double, _ width: Double) {
        state.pan(by: -points / max(width - gutter - margin, 1) * state.span.seconds, store)
    }

    private func isOps(_ agent: String) -> Bool { store.snapshot.agents.contains { $0.name == agent && $0.isOps } }

    private func track(_ routine: String, of agent: String) -> some View {
        HStack(spacing: 0) {
            Button { state.open(routine: routine, of: agent, store) } label: {
                Text(verbatim: cleanLine(routine)).font(.fleet(12)).foregroundStyle(Theme.muted).lineLimit(1)
                    .padding(.leading, 59).padding(.trailing, 10).frame(width: gutter, height: ScoreRow.short, alignment: .leading).contentShape(.rect)
            }
            .buttonStyle(.plain).accessibilityHint("Opens this routine")
            TrackView(track: tracks.track(ScoreRow(agent: agent, routine: routine), store.snapshot, now), from: from, to: to, scale: TrackView.routine, isOps: isOps(agent))
                .equatable().accessibilityHidden(true)
        }
        .padding(.trailing, margin).frame(height: ScoreRow.short).background(isOps(agent) ? Theme.ops.opacity(0.1) : .clear)
        .overlay(alignment: .bottom) { Theme.rule.opacity(0.35).frame(height: 1) }
    }

    private func lane(_ agent: String) -> some View {
        let runs = store.snapshot.runs[agent] ?? []
        let failures = runs.count { $0.failed && $0.start > now.addingTimeInterval(-state.span.seconds) }
        let selected = store.lane == agent, ops = isOps(agent)
        return HStack(spacing: 0) {
            Button { state.openDefinition(of: agent, store) } label: {
                HStack(spacing: 11) {
                    Glyph(agent, size: 28, color: ops ? Theme.ops : Theme.text)
                    VStack(alignment: .leading, spacing: 0) {
                        Text(agent).font(.fleet(13.5, 640)).foregroundStyle(Theme.text)
                        LaneStatus(store: store, glance: glance, tracks: tracks, agent: agent, now: now)
                    }
                    .lineLimit(1)
                }
                .padding(.leading, 20).frame(width: gutter, height: ScoreRow.tall, alignment: .leading).contentShape(.rect)
            }
            .buttonStyle(.plain).help("Open \(agent)" + (selected ? " (\(Shortcut.definition.keys))" : ""))
            .accessibilityElement(children: .combine)
            .accessibilityValue(failures > 0 ? "\(counted(failures, "failed run", "failed runs")) in the last \(counted(Int(state.span.rawValue), "hour", "hours"))" : "")
            .accessibilityAction(named: "Open latest run") {
                if let run = runs.last { store.select(lane: agent); state.open(run) }
            }
            .accessibilityAddTraits(selected ? .isSelected : [])
            TrackView(track: tracks.track(ScoreRow(agent: agent), store.snapshot, now), from: from, to: to, isOps: ops)
                .equatable()
                .accessibilityHidden(true)
        }
        .padding(.trailing, margin)
        .frame(height: ScoreRow.tall)
        .background(ops ? Theme.ops.opacity(selected ? 0.26 : 0.1) : selected ? Theme.selected : .clear)
        .overlay(alignment: .top) { if ops { Theme.rule.frame(height: 1) } }
        .overlay(alignment: .bottom) { Theme.rule.opacity(0.6).frame(height: 1) }
    }
}

/// Today needs no name.
func dayName(_ date: Date) -> String {
    let calendar = Calendar.current
    if calendar.isDateInToday(date) { return "" }
    return calendar.isDateInYesterday(date) ? "Yesterday" : date.formatted(.dateTime.weekday().day().month())
}

/// The day the tracks start on, and whether some of them is missing. Fleet returns a limited amount, and an
/// empty track would claim that nothing happened.
func startLabel(_ from: Date, isPast: Bool, loadedFrom: Date?) -> String {
    let missing = loadedFrom.flatMap { $0 > from ? "not loaded before " + (Calendar.current.isDate($0, inSameDayAs: from) ? "" : (dayName($0).isEmpty ? "today" : dayName($0)) + " ") + clock($0) : nil }
    let day = dayName(from).isEmpty && isPast ? "Today" : dayName(from)
    let text = [day, missing ?? ""].filter { !$0.isEmpty }.joined(separator: ", ")
    return text.prefix(1).uppercased() + text.dropFirst()
}

/// How much time the timeline shows.
struct SpanPicker: View {
    var state: WindowState

    /// The keys that lead to it from the span on screen, which move one at a time.
    private func step(to span: Span) -> String {
        let all = Span.allCases, by = all.firstIndex(of: span)! - all.firstIndex(of: state.span)!
        return by == 1 ? " (\(Shortcut.wider.keys))" : by == -1 ? " (\(Shortcut.narrower.keys))" : ""
    }

    var body: some View {
        HStack(spacing: 0) {
            ForEach(Span.allCases) { span in
                let on = state.span == span
                Button { state.span = span } label: {
                    Text(span.label).font(.fleet(12, 560)).foregroundStyle(on ? Theme.ground : Theme.muted)
                        .frame(width: 40, height: 21).background(on ? Theme.accent : .clear).contentShape(.rect)
                }
                .buttonStyle(.plain).accessibilityAddTraits(on ? .isSelected : [])
                .accessibilityLabel("Show \(Int(span.rawValue)) \(span == .hour ? "hour" : "hours")")
                .help("Show \(Int(span.rawValue)) \(span == .hour ? "hour" : "hours")" + step(to: span))
            }
        }
        .clipShape(.rect(cornerRadius: 4))
        .overlay { RoundedRectangle(cornerRadius: 4).strokeBorder(Theme.rule) }
    }
}

extension View {
    /// The strip the timeline's controls and times sit on, set apart from the tracks below it.
    func timelineBand() -> some View {
        frame(height: 28).padding(.vertical, 4).background(Theme.band).overlay(alignment: .bottom) { Theme.rule.frame(height: 1) }
    }
}

/// The times along the top of the tracks.
struct TimeLabels: View {
    var state: WindowState
    var axis: Axis
    var start: String
    var pointer: Double?
    var moment: Date?

    var body: some View {
        ZStack(alignment: .topLeading) {
            Color.clear
        let first = start.isEmpty ? 20.0 : Double(start.count) * 6 + 30
        // While the tracks follow now, their end says so.
        let last = axis.width - (state.until == nil ? 40 : 20)
        Text(start).font(.fleet(11.5, 560)).foregroundStyle(Theme.muted).lineLimit(1).fixedSize().frame(height: 28)
        ForEach(axis.ticks(every: state.span.tick), id: \.self) { tick in
            let x = axis.x(tick)
            let midnight = Calendar.current.startOfDay(for: tick) == tick, room = midnight ? 25.0 : 0
            if x > first + room, x < last - room, pointer.map({ abs(x - $0) > 44 }) ?? true {
                if midnight {
                    Text(dayName(tick).isEmpty ? "Today" : dayName(tick)).font(.fleet(11.5, 560)).foregroundStyle(Theme.muted).fixedSize().position(x: x, y: 14)
                } else {
                    Text(clock(tick)).font(.time(11)).foregroundStyle(Theme.muted).position(x: x, y: 14)
                }
            }
        }
        if state.until == nil, pointer.map({ axis.width - $0 > 44 }) ?? true {
            Text("Now").font(.fleet(11.5, 650)).foregroundStyle(Theme.text).fixedSize().position(x: axis.width - 2, y: 14)
        }
        if let pointer {
            Text(clock(moment ?? axis.date(pointer))).font(.time(11)).foregroundStyle(Theme.text)
                .padding(.horizontal, 6).background(Theme.band).fixedSize().position(x: min(max(pointer, 22), axis.width - 2), y: 14)
        }
        }
    }
}

private struct ScoreHeader: View {
    var store: Store
    var state: WindowState
    var glance: Glance
    var tracks: Tracks
    var from, to, now: Date

    private var start: String { startLabel(from, isPast: state.until != nil, loadedFrom: store.loadedFrom) }

    var body: some View {
        HStack(spacing: 0) {
            HStack(spacing: 8) {
                SpanPicker(state: state)
                if store.snapshot.agents.contains(where: { $0.routines?.isEmpty == false }) {
                    Button { state.showsRoutineTracks.toggle() } label: {
                        Image(systemName: "list.bullet.indent").font(.system(size: 12, weight: .medium)).foregroundStyle(state.showsRoutineTracks ? Theme.text : Theme.muted)
                            .frame(width: 26, height: 21).contentShape(.rect)
                    }
                    .buttonStyle(.plain).tip(.tracks, state.showsRoutineTracks ? "Hide routines" : "Show routines")
                    .accessibilityLabel("Routine tracks").accessibilityAddTraits(state.showsRoutineTracks ? .isSelected : [])
                }
            }
            .padding(.leading, 20).frame(width: gutter, alignment: .leading)
            GeometryReader { area in
                let axis = Axis(from: from, to: to, width: area.size.width)
                let pointer = (glance.moment.map(axis.x) ?? glance.pointer.map { Double($0.x) }).map { min(max($0, 0), axis.width) }
                TimeLabels(state: state, axis: axis, start: start, pointer: pointer, moment: glance.moment)
                Color.clear.contentShape(.rect).modifier(Scrubs(store: store, state: state, glance: glance, axis: axis) { _ in
                    (store.lane.flatMap { ScoreRow.lanes(store.snapshot).contains($0) ? $0 : nil } ?? ScoreRow.lanes(store.snapshot).first).map { ($0, tracks.track(ScoreRow(agent: $0), store.snapshot, now)) }
                })
            }
            .accessibilityElement(children: .ignore).accessibilityLabel("Timeline")
            .accessibilityValue([start, "\(clock(from)) to \(state.isPast ? clock(to) : "now")"].filter { !$0.isEmpty }.joined(separator: ", "))
        }
        .padding(.trailing, margin)
    }
}

private struct LaneStatus: View {
    var store: Store
    var glance: Glance
    var tracks: Tracks
    var agent: String
    var now: Date

    var body: some View {
        let status = status
        HStack(spacing: 6) {
            if status.tone == .waiting { WaitingMark() }
            Text(status.text).font(.fleet(12, status.tone == .quiet ? 400 : 480)).foregroundStyle(color(status.tone))
        }
    }

    private var status: LaneState {
        guard let moment = glance.moment else { return LaneState(store.snapshot, agent: agent, now: now) }
        if let first = store.loadedFrom, moment < first { return LaneState("Not loaded", .quiet) }
        return LaneState(store.snapshot, agent: agent, at: moment, run: glance.run(on: tracks.track(ScoreRow(agent: agent), store.snapshot, now)))
    }

    private func color(_ tone: LaneState.Tone) -> Color {
        switch tone {
        case .quiet: Theme.muted
        case .plain, .waiting: Theme.text
        case .active: Theme.working
        case .failed: Theme.failed
        }
    }
}

struct WaitingMark: View {
    var body: some View { Diamond().fill(Theme.yellow).overlay { Diamond().stroke(Theme.text, lineWidth: 1) }.frame(width: 9, height: 9).accessibilityHidden(true) }
}

/// Names whoever is waiting for you on a track that's scrolled out of sight.
private struct Unseen: View {
    var store: Store
    var glance: Glance
    var rows: [ScoreRow]
    var now: Date
    var show: (String) -> Void
    static let thick = 22.0

    var body: some View {
        let waiting = waiting
        VStack(spacing: 0) {
            strip(hidden(waiting) { $0 < glance.scrolled + $1 }, up: true)
            Spacer(minLength: 0)
            strip(hidden(waiting) { $0 > glance.scrolled + glance.height - $1 }, up: false)
        }
    }

    /// Each agent with a question, and the middle of its track.
    private var waiting: [(agent: String, at: Double)] {
        let asking = Set(store.snapshot.questions.map(\.agentId))
        var top = 0.0
        return rows.compactMap { row in
            defer { top += row.height }
            return row.routine == nil && asking.contains(row.agent) ? (row.agent, top + row.height / 2) : nil
        }
    }

    /// Once the strip shows, it also covers a little of the tracks.
    private func hidden(_ waiting: [(agent: String, at: Double)], _ beyond: (Double, Double) -> Bool) -> [String] {
        guard glance.height > 0, waiting.contains(where: { beyond($0.at, 0) }) else { return [] }
        return waiting.filter { beyond($0.at, Unseen.thick) }.map(\.agent)
    }

    @ViewBuilder private func strip(_ agents: [String], up: Bool) -> some View {
        if let next = up ? agents.last : agents.first {
            Button { show(ScoreRow(agent: next).id) } label: {
                HStack(spacing: 7) {
                    Image(systemName: up ? "chevron.up" : "chevron.down").font(.system(size: 9, weight: .bold)).foregroundStyle(Theme.muted).frame(width: 28).accessibilityHidden(true)
                    WaitingMark()
                    if agents.count == 1 {
                        Text(next).font(.fleet(12.5, 620)).foregroundStyle(Theme.text)
                        Text(LaneState(store.snapshot, agent: next, now: now).text).font(.fleet(12)).foregroundStyle(Theme.muted)
                    } else {
                        Text(agents.joined(separator: ", ") + " are waiting for you").font(.fleet(12.5, 560)).foregroundStyle(Theme.text)
                    }
                    Spacer(minLength: 0)
                }
                .lineLimit(1).padding(.leading, 20).padding(.trailing, margin).frame(height: Unseen.thick).background(Theme.raised).contentShape(.rect)
                .overlay(alignment: up ? .bottom : .top) { Theme.rule.frame(height: 1) }
            }
            .buttonStyle(.plain).accessibilityHint(up ? "Scrolls up to it" : "Scrolls down to it")
        }
    }
}

/// The now line, what's under the pointer, and the pointer handling for every track at once.
private struct ScoreCursor: View {
    var store: Store
    var state: WindowState
    var glance: Glance
    var tracks: Tracks
    var from, to, now: Date
    private func track(_ row: ScoreRow) -> Track { tracks.track(row, store.snapshot, now) }

    var body: some View {
        GeometryReader { area in
            let axis = Axis(from: from, to: to, width: area.size.width), rows = ScoreRow.all(store, state)
            let found = glance.pointer.flatMap { ScoreMark.at($0, rows, axis, track) }
            ZStack(alignment: .topLeading) {
                if state.until == nil { Theme.now.frame(width: 2).offset(x: axis.width - 1) }
                if let pointer = glance.pointer, found == nil { Theme.muted.opacity(0.5).frame(width: 1).offset(x: min(max(pointer.x, 0), axis.width)) }
                if let moment = glance.moment { Theme.text.frame(width: 1.5).offset(x: min(max(axis.x(moment), 0), axis.width) - 0.75) }
                let related = related.flatMap { $0.mark.boxes(of: $0.agent, rows, axis, track) }
                // Fainter than the ring around a run you've opened.
                rings(Self.joined(related), state.opened == nil ? 1 : 0.4)
                if let opened = state.opened { rings(ScoreMark.run(opened.id).boxes(of: opened.agentId, rows, axis, track)) }
                if let found {
                    let boxes = found.mark.boxes(of: found.agent, rows, axis, track)
                    rings(boxes)
                    if let pointer = glance.pointer { note(found, boxes, pointer, axis, rows.map(\.height).reduce(0, +)) }
                }
                Color.clear.contentShape(.rect)
                    .onContinuousHover { phase in
                        if case .active(let at) = phase { glance.pointer = at } else { glance.pointer = nil }
                    }
                    .onTapGesture { at in open(ScoreMark.at(at, rows, axis, track)) }
                    .modifier(Scrubs(store: store, state: state, glance: glance, axis: axis) { at in
                        var top = 0.0
                        return rows.first { row in top += row.height; return at.y < top }.map { ($0.agent, track($0)) }
                    })
            }
        }
        .padding(.leading, gutter).padding(.trailing, margin)
    }

    private func open(_ found: (mark: ScoreMark, agent: String)?) {
        switch found?.mark {
        case .run(let id):
            guard let agent = found?.agent, let run = store.snapshot.session(id, of: agent) else { return }
            store.select(lane: agent)
            state.pick(run)
        case .question(let id): if let question = store.snapshot.questions.first(where: { $0.id == id }) { state.pick(question, store) }
        case nil: break
        }
    }

    /// The runs of the thread on the page, and what they're asking.
    private var related: [(mark: ScoreMark, agent: String)] {
        guard state.page == .work, store.shown != nil, let detail = store.detail else { return [] }
        let runs = detail.sessions ?? [], ids = Set(runs.map(\.id))
        return runs.map { (.run($0.id), $0.agentId) } + store.snapshot.questions.filter { $0.sessionId.map(ids.contains) == true }.map { (.question($0.id), $0.agentId ?? detail.thread.agentId) }
    }

    /// One box around marks that touch, such as a run and what it's asking.
    private static func joined(_ boxes: [CGRect]) -> [CGRect] {
        boxes.sorted { $0.minX < $1.minX }.reduce(into: []) { out, box in
            if let at = out.lastIndex(where: { $0.insetBy(dx: -2, dy: 0).intersects(box) }) { out[at] = out[at].union(box) } else { out.append(box) }
        }
    }

    private func rings(_ boxes: [CGRect], _ strength: Double = 1) -> some View {
        Path { path in for box in boxes { path.addRoundedRect(in: box.insetBy(dx: -2.5, dy: -2.5), cornerSize: CGSize(width: 2, height: 2)) } }
            .stroke(Theme.text.opacity(strength), lineWidth: 1.5).clipShape(Rectangle().inset(by: -4)).allowsHitTesting(false)
    }

    /// One line about the mark. It keeps clear of everywhere the mark is drawn, if there's room in sight.
    private func note(_ found: (mark: ScoreMark, agent: String), _ boxes: [CGRect], _ pointer: CGPoint, _ axis: Axis, _ height: Double) -> some View {
        let (title, facts) = found.mark.words(store, found.agent, now: now), tall = 26.0, x = pointer.x, right = x > axis.width / 2
        let here = boxes.min { abs($0.midY - pointer.y) < abs($1.midY - pointer.y) } ?? .zero, all = boxes.reduce(here) { $0.union($1) }
        // Tracks that scroll may have a strip over either end.
        let edge = height > glance.height + 1 ? Unseen.thick : 0
        let top = glance.scrolled + edge, bottom = max(glance.scrolled + glance.height - edge - tall, top)
        let y = [all.maxY + 6, all.minY - 6 - tall, here.maxY + 6, here.minY - 6 - tall].first { $0 >= top && $0 <= bottom } ?? bottom
        return HStack(spacing: 10) {
            Text(verbatim: title).font(.fleet(12.5, 620)).foregroundStyle(Theme.text).truncationMode(.tail)
            Text(verbatim: facts).font(.fleet(12)).foregroundStyle(Theme.muted).fixedSize()
        }
        .lineLimit(1).padding(.horizontal, 10).frame(height: tall)
        .background(Theme.raised, in: .rect(cornerRadius: 5)).overlay { RoundedRectangle(cornerRadius: 5).strokeBorder(Theme.rule) }
        .frame(width: max(right ? x + 12 : axis.width - x + 12, 0), alignment: right ? .trailing : .leading)
        .offset(x: right ? 0 : x - 12, y: y).allowsHitTesting(false).accessibilityHidden(true)
    }
}

#if os(macOS)
/// Reports scrolling sideways over this view, which SwiftUI's own scroll view would ignore.
struct SidewaysScroll: NSViewRepresentable {
    var isOn: Bool
    var move: (_ points: Double, _ width: Double) -> Void

    final class Catcher: NSView {
        var isOn = false
        var move: (Double, Double) -> Void = { _, _ in }
        private var monitor: Any?
        /// Whether the gesture under way is sideways, once it's clear.
        private var sideways: Bool?

        isolated deinit { stop() }

        func stop() {
            if let monitor { NSEvent.removeMonitor(monitor) }
            monitor = nil
        }

        override func viewDidMoveToWindow() {
            stop()
            guard window != nil else { return }
            monitor = NSEvent.addLocalMonitorForEvents(matching: .scrollWheel) { [weak self] event in
                // AppKit calls this on the main thread, though it isn't declared to.
                nonisolated(unsafe) let scrolled = event
                return MainActor.assumeIsolated { self?.takes(scrolled) } == true ? nil : event
            }
        }

        func takes(_ event: NSEvent) -> Bool {
            guard isOn, event.window === window, bounds.contains(convert(event.locationInWindow, from: nil)) else { sideways = nil; return false }
            let x = event.scrollingDeltaX, y = event.scrollingDeltaY
            // A mouse wheel has no phases, so each turn stands alone. A trackpad gesture keeps its first direction, even as it glides on.
            if event.phase.contains(.began) || (event.phase.isEmpty && event.momentumPhase.isEmpty) { sideways = nil }
            if sideways == nil, x != 0 || y != 0 { sideways = abs(x) > abs(y) }
            guard sideways == true else { return false }
            if x != 0 { move(event.hasPreciseScrollingDeltas ? x : x * 12, bounds.width) }
            return true
        }
    }

    func makeNSView(context: Context) -> Catcher { Catcher() }
    func updateNSView(_ view: Catcher, context: Context) { (view.isOn, view.move) = (isOn, move) }
    static func dismantleNSView(_ view: Catcher, coordinator: ()) { view.stop() }
}
#endif

/// Equatable, so pointing at the timeline doesn't redraw every track.
struct TrackView: View, Equatable {
    nonisolated static let shortest = 4.0
    var track: Track
    var from, to: Date
    /// A routine's marks are drawn small, so the agent's own track leads.
    var scale = 1.0
    /// Ops has its own color.
    var isOps = false
    /// False where the time of a failure wouldn't fit.
    var hasLabel = true
    nonisolated static let routine = 0.45

    var body: some View {
        // A Canvas would take about 90 MB of graphics memory each time these redraw, even in a covered window.
        GeometryReader { area in
            let marks = Marks(track, Axis(from: from, to: to, width: area.size.width), height: area.size.height, scale: scale, hasLabel: hasLabel)
            ZStack(alignment: .topLeading) {
                marks.line.fill(Theme.rule)
                if let label = marks.label {
                    Text(label.text).font(.fleet(label.size, 560)).foregroundStyle(Theme.failed).fixedSize()
                        .frame(width: label.width, height: area.size.height, alignment: .leading).offset(x: label.x)
                }
                marks.waiting.fill(Theme.waiting)
                marks.waiting.stroke(Theme.waitingEdge, style: StrokeStyle(lineWidth: 1.2, dash: [4, 3]))
                marks.quiet.fill((isOps ? Theme.ops : Theme.done).opacity(0.5))
                marks.done.fill(isOps ? Theme.ops : Theme.done)
                marks.cut.fill(Theme.well)
                marks.cut.stroke(Theme.muted, lineWidth: 1.4)
                marks.active.fill(Theme.working)
                // Striped as well as blue, so color isn't the only sign.
                marks.stripes.stroke(Theme.ground.opacity(0.45), lineWidth: 2)
                marks.failed.fill(Theme.failed)
                marks.questions.fill(Theme.yellow)
                marks.questions.stroke(Theme.text, lineWidth: scale < 1 ? 1 : 1.4)
            }
            // A mark at the far edge would spill over the agent's name.
            .frame(width: area.size.width, height: area.size.height, alignment: .topLeading).clipped()
        }
    }
}

/// Where a track's marks go, with one path for each color.
private struct Marks {
    var quiet = Path(), line = Path(), waiting = Path(), done = Path(), cut = Path(), active = Path(), stripes = Path(), failed = Path(), questions = Path()
    var label: (text: String, size: Double, x: Double, width: Double)?

    static func diamond(_ scale: Double) -> Double { scale < 1 ? 10 : 18 }

    static func box(_ clip: Track.Clip, _ axis: Axis, mid: Double, scale: Double) -> CGRect? {
        guard clip.to >= axis.from, clip.from <= axis.to else { return nil }
        let from = max(axis.x(clip.from), 0), to = min(axis.x(clip.to), axis.width)
        return CGRect(x: min(from, axis.width - TrackView.shortest), y: mid + (clip.band.offset - clip.band.height / 2) * scale,
                      width: max(to - from, TrackView.shortest), height: clip.band.height * scale)
    }

    /// Shorter and thinner than any run.
    static func tick(_ at: Date, _ axis: Axis, mid: Double, scale: Double) -> CGRect {
        let tall = scale < 1 ? 4.0 : 6.0
        return CGRect(x: min(axis.x(at), axis.width - 1.5), y: mid - tall / 2, width: 1.5, height: tall)
    }

    static func failure(_ at: Date, _ band: (offset: Double, height: Double), _ axis: Axis, mid: Double, scale: Double) -> CGRect {
        let side = band.height * scale
        return CGRect(x: min(axis.x(at), axis.width - side) - 1, y: mid + band.offset * scale - side / 2, width: side, height: side)
    }

    init(_ track: Track, _ axis: Axis, height area: Double, scale: Double, hasLabel: Bool) {
        guard axis.width > 0, area > 0 else { return }
        let mid = area / 2, height = 14.0 * scale
        for skip in track.skips where skip.at >= axis.from && skip.at <= axis.to { quiet.addRect(Marks.tick(skip.at, axis, mid: mid, scale: scale)) }
        let boxes: [(kind: Track.Kind, cutShort: Bool, box: CGRect)] = track.clips.compactMap { clip in
            Marks.box(clip, axis, mid: mid, scale: scale).map { (clip.kind, clip.cutShort, $0) }
        }
        for (kind, cutShort, box) in boxes {
            switch kind {
            // Many overlapping runs make very thin marks, which a full inset would turn inside out.
            case .waiting: waiting.addRect(box.insetBy(dx: 0.6, dy: min(0.6, box.height / 4)))
            case .done where cutShort: cut.addRect(box.insetBy(dx: 0.7, dy: min(0.7, box.height / 4)))
            case .done: done.addRect(box)
            case .active:
                active.addRect(box)
                for x in stride(from: box.minX - height, to: box.maxX, by: 7) {
                    // Each stripe ends at its own run's edges.
                    let from = max(0, (box.minX - x) / height), to = min(1, (box.maxX - x) / height)
                    guard from < to else { continue }
                    stripes.move(to: CGPoint(x: x + from * height, y: box.maxY - from * box.height))
                    stripes.addLine(to: CGPoint(x: x + to * height, y: box.maxY - to * box.height))
                }
            }
        }
        // The line stops for the label, which has to stay readable on any background.
        var parts = [0...max(axis.width, 0)]
        let failures = track.clips.filter { $0.failed && $0.to >= axis.from && $0.to <= axis.to }
        if hasLabel, let at = failures.map(\.to).max() {
            let text = "Failed " + clock(at), size = scale < 1 ? 10.5 : 11.5
            let x = min(axis.x(at), axis.width - height) + height + 5, width = Double(text.count) * size * 0.5
            let frame = CGRect(x: x - 4, y: mid - size, width: width + 8, height: size * 2)
            if x + width < axis.width, !boxes.contains(where: { $0.box.intersects(frame) }) {
                label = (text, size, x, width)
                parts = [0...frame.minX, frame.maxX...max(axis.width, frame.maxX)]
            }
        }
        for part in parts { line.addRect(CGRect(x: part.lowerBound, y: mid - 0.5, width: part.upperBound - part.lowerBound, height: 1)) }
        for clip in failures {
            failed.addRect(Marks.failure(clip.to, clip.band, axis, mid: mid, scale: scale))
        }
        for at in track.questions where at >= axis.from && at <= axis.to {
            let size = Marks.diamond(scale)
            let offset = track.clips.first { $0.run == nil && $0.from == at }?.band.offset ?? 0
            questions.addPath(Diamond().path(in: CGRect(x: min(axis.x(at), axis.width - size / 2) - size / 2, y: mid + offset * scale - size / 2, width: size, height: size)))
        }
    }
}
