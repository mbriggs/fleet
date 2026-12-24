#if os(macOS)
import FleetKit
import SwiftUI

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
        next = (id, agent, state.selected)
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
        guard state.selected == selected, state.page == .work, state.overlay == nil, state.showsTimeline, let run = store.snapshot.runs[agent]?.first(where: { $0.id == id }) else { return }
        state.pick(run)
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

    var body: some View {
        let shown = state.timeline.axis(now, width: 1), from = shown.from, to = shown.to
        let rows = ScoreRow.all(store, state)
        VStack(spacing: 0) {
            ScoreHeader(store: store, state: state, glance: glance, tracks: tracks, from: from, to: to, now: now).timelineBand()
            // More agents than this scroll, so the question below always keeps its room.
            ScrollViewReader { reader in
                ScrollView {
                    VStack(spacing: 0) { ForEach(rows) { row in if let routine = row.routine { track(routine, of: row.agent, from, to) } else { lane(row.agent, from, to) } } }
                        .overlay(alignment: .topLeading) { ScoreCursor(store: store, state: state, glance: glance, tracks: tracks, from: from, to: to, now: now) }
                }
                .scrollBounceBehavior(.basedOnSize).scrollIndicators(.visible)
                .onScrollGeometryChange(for: [Double].self) { [$0.contentOffset.y, $0.containerSize.height] } action: { _, new in (glance.scrolled, glance.height) = (new[0], new[1]) }
                .overlay { Unseen(store: store, glance: glance, rows: rows, now: now) { id in withAnimation(still ? nil : .snappy(duration: 0.22)) { reader.scrollTo(id, anchor: .center) } } }
                .onChange(of: state.lane) { if let lane = state.lane { reader.scrollTo(ScoreRow(agent: lane).id) } }
            }
            .modifier(TrackHeight(state: state, split: split))
        }
        .background(SidewaysScroll(isOn: state.page == .work && state.overlay == nil) { pan($0, $1) })
        .background {
            // Escape closes a run first. With nothing open, it leaves the past.
            if state.isPast, state.opened == nil, state.page == .work, state.confirming == nil, state.overlay == nil {
                Button("") { state.back() }.keyboardShortcut(.cancelAction).opacity(0).focusable(false).accessibilityHidden(true)
            }
        }
    }

    /// Moves the tracks with your fingers: `points` to the right shows earlier.
    private func pan(_ points: Double, _ width: Double) {
        state.pan(by: -points / max(width - gutter - margin, 1) * state.span.seconds)
    }

    private func isOps(_ agent: String) -> Bool { store.snapshot.isOps(agent) }

    private func track(_ routine: String, of agent: String, _ from: Date, _ to: Date) -> some View {
        HStack(spacing: 0) {
            Button { state.open(routine: routine, of: agent) } label: {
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

    private func lane(_ agent: String, _ from: Date, _ to: Date) -> some View {
        let runs = store.snapshot.runs[agent] ?? []
        let failures = runs.count { $0.failed && $0.start > now.addingTimeInterval(-state.span.seconds) }
        let selected = state.lane == agent, ops = isOps(agent)
        return HStack(spacing: 0) {
            Button { state.openDefinition(of: agent) } label: {
                HStack(spacing: 11) {
                    Glyph(agent, size: 28, color: Theme.agent(agent, isOps: ops))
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
                if let run = runs.last { state.open(run) }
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
                SpanPicker(timeline: state.timeline)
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
                TimeLabels(axis: axis, isPast: state.timeline.isPast, start: start, pointer: pointer, moment: glance.moment)
                Color.clear.contentShape(.rect).modifier(Scrubs(store: store, state: state, glance: glance, axis: axis) { _ in
                    (state.lane.flatMap { ScoreRow.lanes(store.snapshot).contains($0) ? $0 : nil } ?? ScoreRow.lanes(store.snapshot).first).map { ($0, tracks.track(ScoreRow(agent: $0), store.snapshot, now)) }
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
            Text(status.text).font(.fleet(12, status.tone == .quiet ? 400 : 480)).foregroundStyle(status.tone.color)
        }
    }

    private var status: LaneState {
        guard let moment = glance.moment else { return LaneState(store.snapshot, agent: agent, now: now) }
        if let first = store.loadedFrom, moment < first { return LaneState("Not loaded", .quiet) }
        return LaneState(store.snapshot, agent: agent, at: moment, run: glance.run(on: tracks.track(ScoreRow(agent: agent), store.snapshot, now)))
    }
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
        guard let found else { return }
        found.mark.visit(store.snapshot, of: found.agent) { state.pick($0) } question: { state.pick($0) }
    }

    /// The runs of the thread on the page, and what they're asking.
    private var related: [(mark: ScoreMark, agent: String)] {
        guard state.page == .work, state.shown != nil, let detail = state.detail else { return [] }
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
#endif
