import FleetKit
import SwiftUI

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

/// The tracks as last worked out. Pointing and scrolling need them many times a second, and they only change
/// with the runs or the clock.
@MainActor
final class Tracks {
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

    /// Everything on one track that a finger could mean, nearest first. Checks that found nothing count only when there's nothing else, or when you ask for all.
    @MainActor static func near(_ point: CGPoint, _ row: ScoreRow, _ axis: Axis, _ track: Track, reach: Double, all: Bool = false) -> [ScoreMark] {
        let idle = Set(track.skips.map(\.run))
        var found: [(mark: ScoreMark, away: Double, isIdle: Bool)] = []
        for (mark, box) in boxes(row, 0, axis, track) {
            let away = max(box.minX - point.x, point.x - box.maxX, 0)
            guard away <= reach, !found.contains(where: { $0.mark == mark }) else { continue }
            found.append((mark, away, { if case .run(let id) = mark { idle.contains(id) } else { false } }()))
        }
        let real = found.filter { !$0.isIdle }
        return (all || real.isEmpty ? found : real).enumerated().sorted { ($0.element.away, $0.offset) < ($1.element.away, $1.offset) }.map(\.element.mark)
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

    /// Hands over what it stands for, if that's still listed.
    func visit(_ snapshot: Snapshot, of agent: String, run open: (Session) -> Void, question ask: (Question) -> Void) {
        switch self {
        case .run(let id): if let run = snapshot.session(id, of: agent) { open(run) }
        case .question(let id): if let question = snapshot.questions.first(where: { $0.id == id }) { ask(question) }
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
    var timeline: Timeline
    var height = 21.0

    /// The keys that lead to it from the span on screen, which move one at a time.
    private func step(to span: Span) -> String {
        let all = Span.allCases, by = all.firstIndex(of: span)! - all.firstIndex(of: timeline.span)!
        return by == 1 ? " (\(Shortcut.wider.keys))" : by == -1 ? " (\(Shortcut.narrower.keys))" : ""
    }

    var body: some View {
        HStack(spacing: 0) {
            ForEach(Span.allCases) { span in
                let on = timeline.span == span
                Button { timeline.span = span } label: {
                    Text(span.label).font(.fleet(12, 560)).foregroundStyle(on ? Theme.ground : Theme.muted)
                        .frame(width: height < 30 ? 40 : 48, height: height).background(on ? Theme.text : .clear).contentShape(.rect)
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
        frame(height: 28).padding(.vertical, 4).overlay(alignment: .bottom) { Theme.rule.frame(height: 1) }
    }
}

/// The times along the top of the tracks.
struct TimeLabels: View {
    var axis: Axis
    var isPast: Bool
    var start: String
    var pointer: Double?
    var moment: Date?

    var body: some View {
        ZStack(alignment: .topLeading) {
            Color.clear
        // On a phone, text can be set much larger, and then only some of the times fit.
        let grown = TypeSize.of(11.5) / 11.5, tick = Span.nearest(axis.to.timeIntervalSince(axis.from)).tick
        let step = grown > 1 ? (48 * grown / max(tick / axis.to.timeIntervalSince(axis.from) * axis.width, 1)).rounded(.up) : 1
        let first = start.isEmpty ? 20.0 : (Double(start.count) * 6 + 30) * grown
        // While the tracks follow now, their end says so.
        let last = axis.width - (!isPast ? 40 : 20) * grown
        Text(start).font(.fleet(11.5, 560)).foregroundStyle(Theme.muted).lineLimit(1).fixedSize().frame(height: 28)
        ForEach(axis.ticks(every: tick * step), id: \.self) { tick in
            let x = axis.x(tick)
            let midnight = Calendar.current.startOfDay(for: tick) == tick, room = midnight ? 25.0 * grown : 0
            if x > first + room, x < last - room, pointer.map({ abs(x - $0) > 44 }) ?? true {
                if midnight {
                    Text(dayName(tick).isEmpty ? "Today" : dayName(tick)).font(.fleet(11.5, 560)).foregroundStyle(Theme.muted).fixedSize().position(x: x, y: 14)
                } else {
                    Text(clock(tick)).font(.time(11)).foregroundStyle(Theme.muted).position(x: x, y: 14)
                }
            }
        }
        if !isPast, pointer.map({ axis.width - $0 > 44 }) ?? true {
            Text("Now").font(.fleet(11.5, 650)).foregroundStyle(Theme.text).fixedSize().position(x: axis.width - 2, y: 14)
        }
        if let pointer {
            Text(clock(moment ?? axis.date(pointer))).font(.time(11)).foregroundStyle(Theme.text)
                .padding(.horizontal, 6).background(Theme.ground, in: .capsule).fixedSize().position(x: min(max(pointer, 22), axis.width - 2), y: 14)
        }
        }
    }
}

extension LaneState.Tone {
    var color: Color {
        switch self {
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
                marks.cut.fill(Theme.ground)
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
