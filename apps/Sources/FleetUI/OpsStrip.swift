import FleetKit
import SwiftUI

/// What Ops did, on the same time axis as the agents' timeline, over the checks that led to it. Click a mark
/// to go to its entry, or drag along the marks to go through them.
struct OpsStrip: View {
    private static let tall = ScoreRow.tall, reach = 9.0
    var store: Store
    var state: WindowState
    var ops: Agent
    /// Newest first.
    var entries: [OpsEntry]
    /// Whether there are older ones that didn't fit.
    var isPartial: Bool
    var now: Date
    @Binding var picked: Int64?
    var reveal: (Int64) -> Void
    @State private var pointer: CGPoint?
    @State private var moment: Date?
    @GestureState private var dragging = false

    private enum Found: Equatable { case entry(Int64), run(ScoreMark) }

    private var row: ScoreRow { ScoreRow(agent: ops.name, routine: "") }

    var body: some View {
        let to = min(state.until ?? now, now), from = to - state.span.seconds
        let track = Track(store.snapshot, agent: ops.name, now: now)
        let missing = [store.loadedFrom, isPartial ? entries.last?.at : nil].compactMap { $0 }.max()
        HStack(alignment: .top, spacing: 0) {
            VStack(alignment: .leading, spacing: 0) {
                SpanPicker(state: state).frame(height: 28).padding(.vertical, 4)
                Text("What it did").font(.fleet(13.5, 640)).frame(height: Self.tall)
                Text("Checks").font(.fleet(12.5)).foregroundStyle(Theme.muted).frame(height: ScoreRow.short)
            }
            .padding(.leading, Measure.edge).frame(width: gutter, alignment: .leading)
            GeometryReader { area in
                let axis = Axis(from: from, to: to, width: area.size.width), marks = Self.place(entries, axis)
                let found = pointer.flatMap { find($0, axis, marks, track) }
                let at = moment.map { min(max(axis.x($0), 0), axis.width) }
                VStack(spacing: 0) {
                    TimeLabels(state: state, axis: axis, start: startLabel(from, isPast: state.until != nil, loadedFrom: missing), pointer: at ?? pointer.map { min(max($0.x, 0), axis.width) }, moment: moment).frame(height: 28).padding(.vertical, 4)
                    ZStack(alignment: .topLeading) {
                        Theme.rule.frame(height: 1).offset(y: Self.tall / 2)
                        ForEach(marks, id: \.entry.id) { mark in OpsMark(store: store, entry: mark.entry).position(mark.at) }
                        TrackView(track: track, from: from, to: to, scale: TrackView.routine, isOps: true).equatable().frame(height: ScoreRow.short).offset(y: Self.tall)
                        if state.until == nil { Theme.now.frame(width: 2).offset(x: axis.width - 1) }
                        if let at { Theme.text.frame(width: 1.5).offset(x: at - 0.75) }
                        if let mark = marks.first(where: { $0.entry.id == picked }) { ring(mark.box) }
                        if let found, moment == nil { ForEach(Array(boxes(found, axis, marks, track).enumerated()), id: \.offset) { ring($1) } }
                        Color.clear.contentShape(.rect)
                            .onContinuousHover { if case .active(let at) = $0 { pointer = at } else { pointer = nil } }
                            .onTapGesture { open(find($0, axis, marks, track)) }
                            .gesture(DragGesture(minimumDistance: 4).updating($dragging) { _, on, _ in on = true }.onChanged { drag in
                                let x = min(max(drag.location.x, 0), axis.width)
                                (pointer, moment) = (nil, axis.date(x))
                                if let near = marks.min(by: { abs($0.at.x - x) < abs($1.at.x - x) }), abs(near.at.x - x) <= 14, near.entry.id != picked { reveal(near.entry.id) }
                            })
                        if let found, let pointer, moment == nil { note(found, pointer.x, axis.width) }
                    }
                    .frame(height: Self.tall + ScoreRow.short)
                }
            }
            .padding(.trailing, margin)
        }
        .onChange(of: dragging) { if !dragging { moment = nil } }
        .frame(height: 36 + Self.tall + ScoreRow.short + 6, alignment: .top)
        .background(alignment: .top) { Color.clear.timelineBand() }
        .overlay(alignment: .bottom) { Theme.rule.frame(height: 1) }
        #if os(macOS)
        .background(SidewaysScroll(isOn: state.page == .ops && state.overlay == nil) { points, width in
            state.pan(by: -points / max(width - gutter - margin, 1) * state.span.seconds, store)
        })
        #endif
        .background(Theme.well)
        // What it points at goes over the list.
        .zIndex(1)
        .accessibilityElement(children: .ignore).accessibilityLabel("What Ops did, by time").accessibilityValue(counted(entries.count { $0.at >= from && $0.at <= to }, "entry", "entries") + ", listed below")
    }

    struct Mark {
        var entry: OpsEntry
        var at: CGPoint
        var box: CGRect { CGRect(x: at.x - 5, y: at.y - 5, width: 10, height: 10) }
    }

    /// Marks that would touch go above or below each other.
    static func place(_ entries: [OpsEntry], _ axis: Axis) -> [Mark] {
        let levels = [tall / 2, tall / 2 - 13, tall / 2 + 13]
        var taken = levels.map { _ in -Double.infinity }
        return entries.filter { $0.at >= axis.from && $0.at <= axis.to }.sorted { $0.at < $1.at }.map { entry in
            let x = min(max(axis.x(entry.at), 5), max(axis.width - 6, 5))
            let level = taken.firstIndex { x - $0 >= 13 } ?? taken.indices.min { taken[$0] < taken[$1] }!
            taken[level] = x
            return Mark(entry: entry, at: CGPoint(x: x, y: levels[level]))
        }
    }

    private func find(_ point: CGPoint, _ axis: Axis, _ marks: [Mark], _ track: Track) -> Found? {
        if point.y >= Self.tall { return ScoreMark.at(CGPoint(x: point.x, y: point.y - Self.tall), [row], axis) { _ in track }.map { .run($0.mark) } }
        let away = { (mark: Mark) in hypot(mark.at.x - point.x, mark.at.y - point.y) }
        return marks.min { away($0) < away($1) }.flatMap { away($0) <= Self.reach + 5 ? .entry($0.entry.id) : nil }
    }

    private func boxes(_ found: Found, _ axis: Axis, _ marks: [Mark], _ track: Track) -> [CGRect] {
        switch found {
        case .entry(let id): marks.filter { $0.entry.id == id }.map(\.box)
        case .run(let mark): mark.boxes(of: ops.name, [row], axis) { _ in track }.map { $0.offsetBy(dx: 0, dy: Self.tall) }
        }
    }

    private func ring(_ box: CGRect) -> some View {
        let box = box.insetBy(dx: -3, dy: -3)
        return RoundedRectangle(cornerRadius: 2).stroke(Theme.text, lineWidth: 1.5).frame(width: box.width, height: box.height).offset(x: box.minX, y: box.minY).allowsHitTesting(false)
    }

    private func open(_ found: Found?) {
        switch found {
        case .entry(let id): reveal(id)
        case .run(.run(let id)): if let run = store.snapshot.session(id, of: ops.name) { state.open(run, from: store) }
        case .run(.question(let id)): if let question = store.snapshot.questions.first(where: { $0.id == id }) { state.showActivity(); state.pick(question, store) }
        case nil: break
        }
    }

    private func words(_ found: Found) -> (String, String) {
        switch found {
        case .entry(let id):
            guard let entry = entries.first(where: { $0.id == id }) else { return ("", "") }
            let about = entry.thread.flatMap { id in store.snapshot.threads.first { $0.id == id } }.map { ": " + cleanLine($0.title) } ?? ""
            return (entry.title + about, [entry.agent ?? "", clock(entry.at)].filter { !$0.isEmpty }.joined(separator: ", "))
        case .run(let mark): return mark.words(store, ops.name, now: now)
        }
    }

    private func note(_ found: Found, _ x: Double, _ width: Double) -> some View {
        let (title, facts) = words(found), right = x > width / 2
        return HStack(spacing: 10) {
            Text(verbatim: title).font(.fleet(12.5, 620)).foregroundStyle(Theme.text)
            Text(verbatim: facts).font(.fleet(12)).foregroundStyle(Theme.muted).fixedSize()
        }
        .lineLimit(1).padding(.horizontal, 10).frame(height: 26)
        .background(Theme.raised, in: .rect(cornerRadius: 5)).overlay { RoundedRectangle(cornerRadius: 5).strokeBorder(Theme.rule) }
        .frame(width: max(right ? x + 12 : width - x + 12, 0), alignment: right ? .trailing : .leading)
        .offset(x: right ? 0 : x - 12, y: Self.tall + ScoreRow.short + 4).allowsHitTesting(false)
    }
}
