#if os(iOS)
import FleetKit
import SwiftUI

/// Every agent's runs on one time axis. Drag sideways to move through time, pinch to change how much of it shows,
/// and touch a mark to open it. Only the times and marks read where the timeline is, so nothing else is made again
/// as it moves.
struct PhoneMonitor: View {
    var store: Store
    var state: WindowState
    var now: Date
    @State private var tracks = Tracks()
    @State private var motion = Motion()
    @State private var width = 300.0
    @Environment(\.accessibilityReduceMotion) private var still

    private var timeline: Timeline { state.timeline }

    var body: some View {
        let rows = ScoreRow.all(store, state)
        VStack(alignment: .leading, spacing: 0) {
            header
            Times(store: store, timeline: timeline, now: now, width: width)
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    ForEach(rows) { row in
                        VStack(alignment: .leading, spacing: 0) {
                            if let routine = row.routine { name(routine, of: row.agent) } else { name(row.agent) }
                            MarkRow(store: store, state: state, row: row, track: tracks.track(row, store.snapshot, now), now: now, width: width, look: look)
                        }
                        .padding(.horizontal, Measure.edge).padding(row.routine == nil ? .top : .bottom, row.routine == nil ? 6 : 4)
                        .overlay(alignment: .top) { if row.routine == nil { Theme.rule.opacity(0.6).frame(height: 1) } }
                    }
                }
                .padding(.bottom, 24)
                .overlay(alignment: .trailing) { if !timeline.isPast { Theme.now.frame(width: 2).padding(.trailing, Measure.edge).allowsHitTesting(false).accessibilityHidden(true) } }
            }
            .scrollBounceBehavior(.basedOnSize)
        }
        .foregroundStyle(Theme.text).contentShape(.rect)
        .onGeometryChange(for: Double.self) { $0.size.width - 2 * Measure.edge } action: { width = max($0, 1) }
        .gesture(Sideways { pan($0) })
        .gesture(Pinch { pinch($0) })
        .onDisappear { motion.stop(); timeline.settle() }
        .toolbar {
            if rows.contains(where: { row in store.snapshot.agents.contains { $0.name == row.agent && $0.routines?.isEmpty == false } }) {
                ToolbarOverflowMenu {
                    Button(state.showsRoutineTracks ? "Hide Routines" : "Show Routines", systemImage: "list.bullet.indent") { state.showsRoutineTracks.toggle() }
                }
            }
        }
    }

    // MARK: Names

    private var header: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(headline).font(.fleet(Measure.headline, 700, width: 88)).fixedSize(horizontal: false, vertical: true).accessibilityAddTraits(.isHeader)
            HStack(spacing: 8) {
                SpanPicker(timeline: timeline, height: 32)
                Spacer(minLength: 0)
                // Its room is kept, so nothing moves as you leave the present.
                Button { timeline.followNow() } label: { Image(systemName: "arrow.right.to.line").font(.system(size: 15, weight: .semibold)).foregroundStyle(Theme.now).frame(width: 44, height: 44).contentShape(.rect) }
                    .buttonStyle(.plain).opacity(timeline.isPast ? 1 : 0).disabled(!timeline.isPast).accessibilityHidden(!timeline.isPast).accessibilityLabel("Now").padding(.trailing, -12)
            }
        }
        .padding(.horizontal, Measure.edge).padding(.top, 14)
    }

    private var headline: String {
        let lanes = Set(ScoreRow.lanes(store.snapshot))
        let waiting = Set(store.snapshot.questions.compactMap(\.agentId)).intersection(lanes).count
        let working = lanes.count { store.snapshot.runs[$0]?.contains(where: \.isExecuting) == true }
        let parts = [waiting > 0 ? "\(waiting) waiting for you" : "", working > 0 ? "\(working) working" : ""].filter { !$0.isEmpty }
        return parts.isEmpty ? "Everyone is idle" : parts.joined(separator: ", ")
    }

    private func name(_ agent: String) -> some View {
        let status = LaneState(store.snapshot, agent: agent, now: now)
        return Button { state.openDefinition(of: agent) } label: {
            HStack(spacing: 8) {
                Glyph(agent, size: 18, color: Theme.agent(agent, isOps: store.snapshot.isOps(agent)))
                Text(verbatim: agent).font(.fleet(14, 640))
                HStack(spacing: 6) {
                    if status.tone == .waiting { WaitingMark() }
                    Text(status.text).font(.fleet(12.5, status.tone == .quiet ? 400 : 480)).foregroundStyle(status.tone.color)
                }
                Spacer(minLength: 0)
            }
            .lineLimit(1).frame(minHeight: 36, alignment: .bottom).contentShape(.rect)
        }
        .buttonStyle(.plain).accessibilityElement(children: .combine).accessibilityHint("Opens this agent")
        .accessibilityAction(named: "Open latest run") { if let run = store.snapshot.runs[agent]?.last { state.open(run) } }
    }

    private func name(_ routine: String, of agent: String) -> some View {
        Button { state.open(routine: routine, of: agent) } label: {
            Text(verbatim: cleanLine(routine)).font(.fleet(12)).foregroundStyle(Theme.muted).lineLimit(1).frame(maxWidth: .infinity, minHeight: 20, alignment: .bottomLeading).contentShape(.rect)
        }
        .buttonStyle(.plain).accessibilityHint("Opens this routine")
    }

    // MARK: Moving

    private func pan(_ change: Sideways.Change) {
        switch change {
        case .began: motion.stop(); timeline.stop()
        case .moved(let points): timeline.pan(by: -points / width * timeline.seconds)
        case .ended(let speed):
            guard !still, abs(speed) > 60 else { return }
            var speed = speed
            glide { passed in
                let before = timeline.until
                timeline.pan(by: -speed * passed / width * timeline.seconds)
                // Slows down as fast as a list does.
                speed *= pow(0.998, passed * 1000)
                return abs(speed) > 12 && timeline.until != before
            }
        }
    }

    private func pinch(_ change: Pinch.Change) {
        switch change {
        case .began(let x): motion.stop(); timeline.hold(at: (x - Measure.edge) / width)
        case .scaled(let by): timeline.stretch(to: timeline.seconds / by)
        case .ended: timeline.aim(); land()
        }
    }

    /// Goes one span closer to a moment.
    private func look(closer share: Double) {
        guard let at = Span.allCases.firstIndex(of: timeline.span), at > 0 else { return }
        timeline.hold(at: share, end: 0.95)
        timeline.aim(at: Span.allCases[at - 1])
        land()
    }

    /// Glides the rest of the way to the span it's headed for.
    private func land() {
        guard !still, let target = timeline.target else { timeline.settle(); return }
        let from = timeline.seconds
        var passed = 0.0
        glide { step in
            passed += step
            guard passed < 0.28 else { timeline.settle(); return false }
            timeline.stretch(to: from * pow(target.seconds / from, 1 - pow(1 - passed / 0.28, 3)))
            return true
        }
    }

    /// Goes on by itself until something else moves the timeline.
    private func glide(_ step: @escaping (Double) -> Bool) {
        let turn = timeline.turns
        motion.run { timeline.turns == turn && step($0) }
    }
}

private struct Times: View {
    var store: Store
    var timeline: Timeline
    var now: Date
    var width: Double

    var body: some View {
        let axis = timeline.axis(now, width: width)
        TimeLabels(axis: axis, isPast: timeline.isPast, start: startLabel(axis.from, isPast: timeline.isPast, loadedFrom: store.loadedFrom))
            .frame(height: 28).padding(.vertical, 2).padding(.horizontal, Measure.edge)
            .overlay(alignment: .bottom) { Theme.rule.frame(height: 1) }
            .accessibilityElement(children: .ignore).accessibilityLabel("Timeline").accessibilityValue("\(clock(axis.from)) to \(timeline.isPast ? clock(axis.to) : "now")")
            .accessibilityAdjustableAction { timeline.pan(by: ($0 == .increment ? 0.5 : -0.5) * timeline.seconds) }
    }
}

private struct MarkRow: View {
    var store: Store
    var state: WindowState
    var row: ScoreRow
    var track: Track
    var now: Date
    var width: Double
    /// Looks closer at a share of the way along.
    var look: (Double) -> Void
    /// What to choose from, when several marks are under your finger.
    @State private var crowd: [ScoreMark] = []
    @Environment(\.accessibilityVoiceOverEnabled) private var hasVoiceOver

    var body: some View {
        let axis = state.timeline.axis(now, width: width)
        // Worked out only for VoiceOver, since this is drawn again at every step of a drag.
        let heard = hasVoiceOver ? ScoreMark.near(CGPoint(x: axis.width, y: 0), row, axis, track, reach: .infinity, all: true) : []
        TrackView(track: track, from: axis.from, to: axis.to, scale: row.scale, isOps: store.snapshot.isOps(row.agent)).equatable()
            .frame(height: row.height).contentShape(.rect).onTapGesture { touch($0, axis) }
            .accessibilityElement(children: .ignore).accessibilityLabel((row.routine.map(cleanLine) ?? row.agent) + ", timeline").accessibilityValue(counted(heard.count, "mark", "marks")).accessibilityHint("Lists them, latest first")
            .accessibilityAddTraits(.isButton).accessibilityAction { crowd = heard }.accessibilityHidden(heard.isEmpty)
            .confirmationDialog("Which one?", isPresented: Binding { !crowd.isEmpty } set: { if !$0 { crowd = [] } }, titleVisibility: .visible) {
                ForEach(crowd, id: \.self) { mark in
                    let (title, facts) = mark.words(store, row.agent, now: now)
                    Button(title + ", " + facts) { open(mark) }
                }
            }
    }

    /// A finger covers more than one short run, so it asks which, or looks closer when there are too many to list.
    private func touch(_ point: CGPoint, _ axis: Axis) {
        let close = ScoreMark.near(point, row, axis, track, reach: 9)
        let found = close.isEmpty ? Array(ScoreMark.near(point, row, axis, track, reach: 24).prefix(1)) : close
        // It may still be moving, and what you touched then is somewhere else by the time it stops.
        state.timeline.stop()
        if found.count > 5, state.span != .hour { look(state.timeline.axis(now, width: 1).x(axis.date(point.x))) } else if found.count > 1 { crowd = found } else if let only = found.first { open(only) }
    }

    private func open(_ mark: ScoreMark) { mark.visit(store.snapshot, of: row.agent) { state.open($0) } question: { state.open($0) } }
}

/// Calls back before each frame until told to stop.
@MainActor
private final class Motion: NSObject {
    private var link: CADisplayLink?
    private var step: ((Double) -> Bool)?
    private var last = 0.0

    func run(_ step: @escaping (Double) -> Bool) {
        stop()
        self.step = step
        let link = CADisplayLink(target: self, selector: #selector(tick))
        link.preferredFrameRateRange = CAFrameRateRange(minimum: 60, maximum: 120, preferred: 120)
        link.add(to: .main, forMode: .common)
        (self.link, last) = (link, CACurrentMediaTime())
    }

    func stop() {
        link?.invalidate()
        (link, step) = (nil, nil)
    }

    @objc private func tick(_ link: CADisplayLink) {
        // No more than a few frames, since it stands still while the app is away.
        let passed = min(max(link.targetTimestamp - last, 0), 0.05)
        last = link.targetTimestamp
        if step?(passed) != true, self.link === link { stop() }
    }
}

/// Dragging sideways, which leaves dragging up and down to the list and the edge of the screen to Back.
private struct Sideways: UIGestureRecognizerRepresentable {
    enum Change { case began, moved(Double), ended(Double) }
    var act: (Change) -> Void

    final class Coordinator: NSObject, UIGestureRecognizerDelegate {
        func gestureRecognizerShouldBegin(_ gesture: UIGestureRecognizer) -> Bool {
            guard let pan = gesture as? UIPanGestureRecognizer, let view = pan.view else { return false }
            let speed = pan.velocity(in: view), start = pan.location(in: view).x - pan.translation(in: view).x
            return abs(speed.x) > abs(speed.y) && start > 24
        }
        // Otherwise a drag to the right would go back a page.
        func gestureRecognizer(_ gesture: UIGestureRecognizer, shouldBeRequiredToFailBy other: UIGestureRecognizer) -> Bool { other is UIPanGestureRecognizer && !(other is UIScreenEdgePanGestureRecognizer) }
    }

    func makeCoordinator(converter: CoordinateSpaceConverter) -> Coordinator { Coordinator() }

    func makeUIGestureRecognizer(context: Context) -> UIPanGestureRecognizer {
        let pan = UIPanGestureRecognizer()
        pan.maximumNumberOfTouches = 1
        pan.delegate = context.coordinator
        return pan
    }

    func handleUIGestureRecognizerAction(_ pan: UIPanGestureRecognizer, context: Context) {
        switch pan.state {
        case .began: act(.began)
        case .changed:
            act(.moved(pan.translation(in: pan.view).x))
            pan.setTranslation(.zero, in: pan.view)
        case .ended: act(.ended(pan.velocity(in: pan.view).x))
        default: break
        }
    }
}

private struct Pinch: UIGestureRecognizerRepresentable {
    enum Change { case began(Double), scaled(Double), ended }
    var act: (Change) -> Void

    final class Coordinator: NSObject, UIGestureRecognizerDelegate {
        // Two fingers can also scroll the list, and that mustn't stop a pinch.
        func gestureRecognizer(_ gesture: UIGestureRecognizer, shouldRecognizeSimultaneouslyWith other: UIGestureRecognizer) -> Bool { other.view is UIScrollView }
    }

    func makeCoordinator(converter: CoordinateSpaceConverter) -> Coordinator { Coordinator() }

    func makeUIGestureRecognizer(context: Context) -> UIPinchGestureRecognizer {
        let pinch = UIPinchGestureRecognizer()
        pinch.delegate = context.coordinator
        return pinch
    }

    func handleUIGestureRecognizerAction(_ pinch: UIPinchGestureRecognizer, context: Context) {
        switch pinch.state {
        case .began: act(.began(context.converter.localLocation.x))
        case .changed:
            act(.scaled(pinch.scale))
            pinch.scale = 1
        case .ended, .cancelled, .failed: act(.ended)
        default: break
        }
    }
}
#endif
