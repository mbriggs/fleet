import FleetKit
import SwiftUI

/// What matters most about an agent right now, across the top of its screen.
struct Situation: View {
    var store: Store
    var state: WindowState
    var agent: String
    var now: Date

    var body: some View {
        switch Standing(store.snapshot, agent: agent, now: now) {
        case .asking(let question, let more):
            Band(color: Theme.yellow, ink: Theme.ink) {
                Diamond().fill(Theme.ink).frame(width: 12, height: 12)
            } words: {
                Text(verbatim: cleanLine(question.body)).font(.fleet(15, 610, width: 95)).lineLimit(2)
                Text("Asked \(age(question.createdAt, now: now)) ago" + (more > 0 ? ", with \(more) more after it" : "")).font(.fleet(12.5))
            } action: {
                Button("Answer") { state.showActivity(); state.pick(question, store) }.buttonStyle(FleetButton(look: .solid, ink: Theme.ink, ground: Theme.paper))
                    .help("Go to this question" + (store.snapshot.questions.first?.id == question.id ? " (\(Shortcut.oldest.keys))" : ""))
            }
        case .working(let run):
            Band(color: Theme.working.opacity(0.12)) {
                Rectangle().fill(Theme.working).frame(width: 14, height: 8)
            } words: {
                Text("Working on \(run.routineId ?? store.snapshot.title(of: run))").font(.fleet(14, 620)).lineLimit(1)
                Text("For \(length(run, now: now))").font(.fleet(12.5)).monospacedDigit()
            } action: {
                Button("Watch") { state.open(run, from: store) }.buttonStyle(FleetButton(look: .outline))
            }
        case .stopped(let last):
            red("Stopped after failing", last) { resume }
        case .routineStopped(let routine):
            red("\(routine) stopped after failing", store.snapshot.runs[agent]?.last { $0.routineId == routine && $0.failed }) {
                Button("Resume \(routine)") { Task { await store.hold(false, routine, of: agent) } }.buttonStyle(FleetButton(look: .outline)).disabled(store.offline != nil)
                    .help("Let its schedule start it again" + (state.routine == routine ? " (\(Shortcut.holdRoutine.keys))" : ""))
            }
        case .failed(let run):
            red("\(run.routineId ?? store.snapshot.title(of: run)) failed \(age(run.end(now: now), now: now)) ago", run) {
                Button("See why") { state.open(run, from: store) }.buttonStyle(FleetButton(look: .outline))
            }
        case .paused:
            Band(color: Theme.field) {
                HStack(spacing: 3) { ForEach(0..<2, id: \.self) { _ in Rectangle().fill(Theme.text).frame(width: 3, height: 11) } }
            } words: { Text("Its schedules are paused").font(.fleet(14, 620)) } action: { resume }
        case nil: EmptyView()
        }
    }

    private var resume: some View {
        Button("Resume schedules") { Task { await store.hold(false, of: agent) } }.buttonStyle(FleetButton(look: .outline)).disabled(store.offline != nil)
            // On the Ops page the shortcut does nothing, since it acts on the selected agent.
            .help("Let its schedules start runs again" + (state.page == .ops ? "" : " (\(Shortcut.hold.keys))"))
    }

    private func red(_ title: String, _ run: Session?, @ViewBuilder action: () -> some View) -> some View {
        Band(color: Theme.failed.opacity(0.13)) { Rectangle().fill(Theme.failed).frame(width: 10, height: 10) } words: {
            Text(verbatim: title).font(.fleet(14, 620)).lineLimit(1)
            if let run { reason(run) }
        } action: { action() }
    }

    @ViewBuilder private func reason(_ run: Session) -> some View {
        if let error = run.error, !error.isEmpty { Text(verbatim: cleanLine(error)).font(.fleet(13)).lineLimit(2) }
    }
}

/// The agent's last day and what's coming next, drawn as on the timeline. Point at a mark to read about it,
/// and click it to open it.
struct DayStrip: View {
    private static let past = 24 * 3600.0, ahead = 6 * 3600.0
    var store: Store
    var state: WindowState
    var agent: Agent
    var now: Date
    @State private var width = 1.0
    @State private var pointer: CGPoint?

    private enum Found { case mark(ScoreMark), next(Routine, Date) }

    var body: some View {
        let from = now - Self.past, to = now + Self.ahead, axis = Axis(from: from, to: to, width: width), row = ScoreRow(agent: agent.name)
        let track = Track(store.snapshot, agent: agent.name, now: now), found = pointer.flatMap { find($0, axis, track) }
        VStack(alignment: .leading, spacing: 1) {
            ZStack(alignment: .topLeading) {
                TrackView(track: track, from: from, to: to, isOps: agent.isOps, hasLabel: false).equatable()
                ForEach(coming(to), id: \.0.name) { _, at in
                    Rectangle().fill(Theme.ground).overlay { Rectangle().strokeBorder(agent.isOps ? Theme.ops : Theme.done, lineWidth: 1.4) }.frame(width: 8, height: 14).offset(x: place(at, axis), y: 13)
                }
                Rectangle().fill(Theme.now).frame(width: 2).offset(x: axis.x(now) - 1)
                Path { path in for box in boxes(found, row, axis, track) { path.addRoundedRect(in: box.insetBy(dx: -2.5, dy: -2.5), cornerSize: CGSize(width: 2, height: 2)) } }.stroke(Theme.text, lineWidth: 1.5)
                Color.clear.contentShape(.rect)
                    .onContinuousHover { if case .active(let at) = $0 { pointer = at } else { pointer = nil } }
                    .onTapGesture { open(find($0, axis, track)) }
            }
            .frame(height: row.height)
            ZStack(alignment: .topLeading) {
                Color.clear.frame(height: 16)
                if let found, let pointer { note(found, near: pointer.x) } else {
                    ForEach(hours(from, to), id: \.self) { at in
                        if abs(axis.x(at) - axis.x(now)) > 36, axis.x(at) > 22, axis.x(at) < width - 22 { Text(clock(at)).foregroundStyle(Theme.muted).frame(width: 44).offset(x: axis.x(at) - 22) }
                    }
                    Text("Now").fontWeight(.semibold).foregroundStyle(Theme.nowText).frame(width: 44).offset(x: axis.x(now) - 22)
                }
            }
            .font(.time(10))
        }
        .onGeometryChange(for: Double.self) { $0.size.width } action: { width = max($0, 1) }
        .accessibilityElement(children: .ignore).accessibilityLabel("The last 24 hours")
        .accessibilityValue("\(counted(track.clips.count { $0.run != nil && $0.to > from }, "run", "runs")), listed under Recent runs")
    }

    private func coming(_ to: Date) -> [(Routine, Date)] {
        agent.isHeld ? [] : (agent.routines ?? []).compactMap { routine in
            guard !routine.paused, !routine.circuitTripped, let at = routine.nextRunAt, at > now, at < to else { return nil }
            return (routine, at)
        }
    }

    private func place(_ at: Date, _ axis: Axis) -> Double { min(axis.x(at), axis.width - 8) }

    private func find(_ point: CGPoint, _ axis: Axis, _ track: Track) -> Found? {
        if let (routine, at) = coming(axis.to).first(where: { abs(place($0.1, axis) + 4 - point.x) <= 8 }), point.x > axis.x(now) { return .next(routine, at) }
        return ScoreMark.at(point, [ScoreRow(agent: agent.name)], axis) { _ in track }.map { .mark($0.mark) }
    }

    private func boxes(_ found: Found?, _ row: ScoreRow, _ axis: Axis, _ track: Track) -> [CGRect] {
        switch found {
        case .mark(let mark): mark.boxes(of: agent.name, [row], axis) { _ in track }
        case .next(_, let at): [CGRect(x: place(at, axis), y: 13, width: 8, height: 14)]
        case nil: []
        }
    }

    private func note(_ found: Found, near x: Double) -> some View {
        let words = switch found {
        case .mark(let mark): mark.words(store, agent.name, now: now)
        case .next(let routine, let at): (routine.name, "next at " + clock(at))
        }
        let isRight = x > width / 2
        return HStack(spacing: 8) {
            Text(verbatim: words.0).font(.fleet(12.5, 620)).foregroundStyle(Theme.text)
            Text(verbatim: words.1).font(.fleet(12)).foregroundStyle(Theme.muted).fixedSize()
        }
        .lineLimit(1).frame(width: max(isRight ? min(x + 60, width) : width - max(x - 60, 0), 0), alignment: isRight ? .trailing : .leading).offset(x: isRight ? 0 : max(x - 60, 0))
    }

    private func open(_ found: Found?) {
        switch found {
        case .mark(.run(let id)): if let run = store.snapshot.session(id, of: agent.name) { state.open(run, from: store) }
        case .mark(.question(let id)): if let question = store.snapshot.questions.first(where: { $0.id == id }) { state.showActivity(); state.pick(question, store) }
        case .next(let routine, _): state.open(routine: routine.name, of: agent.name, store)
        case nil: break
        }
    }

    /// Every six hours, by the clock.
    private func hours(_ from: Date, _ to: Date) -> [Date] {
        var all: [Date] = []
        Calendar.current.enumerateDates(startingAfter: from, matching: DateComponents(minute: 0, second: 0), matchingPolicy: .nextTime) { at, _, stop in
            guard let at, at < to else { stop = true; return }
            if Calendar.current.component(.hour, from: at) % 6 == 0 { all.append(at) }
        }
        return all
    }
}

/// How a run went, in the color and shape it has everywhere else.
struct RunMark: View {
    var run: Session
    var isAsking: Bool
    var isOps: Bool
    var width = 12.0

    var body: some View {
        if isAsking || run.isParked {
            Diamond().fill(Theme.yellow).overlay { Diamond().stroke(Theme.text, lineWidth: 1) }.frame(width: 10, height: 10)
        } else if run.isQuiet {
            Rectangle().fill((isOps ? Theme.ops : Theme.done).opacity(0.5)).frame(width: 2, height: 8).frame(width: 12)
        } else if run.wasCutShort {
            Rectangle().strokeBorder(Theme.muted, lineWidth: 1.4).frame(width: width, height: 8)
        } else {
            Rectangle().fill(run.failed ? Theme.failed : run.isExecuting ? Theme.working : isOps ? Theme.ops : Theme.done).frame(width: width, height: 8)
        }
    }
}

/// A routine's latest runs, oldest first, so a bad patch shows without opening anything.
struct Outcomes: View {
    var runs: [Session]
    var asking: Set<String>
    var isOps: Bool

    var body: some View {
        let failed = runs.count(where: \.failed)
        HStack(spacing: 3) { ForEach(runs) { RunMark(run: $0, isAsking: asking.contains($0.id), isOps: isOps, width: 6) } }
            .accessibilityElement().accessibilityLabel(failed == 0 ? "None of its last \(runs.count) failed" : "\(failed) of its last \(runs.count) failed")
            .help(failed == 0 ? "Its last \(counted(runs.count, "run", "runs"))" : "\(failed) of its last \(counted(runs.count, "run", "runs")) failed")
    }
}

/// How many checks found nothing to do, so a quiet routine doesn't look like a dead one.
struct SkippedChecks: View {
    var store: Store
    var state: WindowState
    var agent: String
    var routine: String?
    var now: Date
    @State private var isOpen = false

    var body: some View {
        let skips = (store.snapshot.skips[agent] ?? []).filter { routine == nil || $0.routineId == routine }
        if let last = skips.last {
            VStack(alignment: .leading, spacing: 2) {
                Button { isOpen.toggle() } label: {
                    HStack(spacing: 8) {
                        Image(systemName: "chevron.right").font(.system(size: 9, weight: .semibold)).rotationEffect(.degrees(isOpen ? 90 : 0)).accessibilityHidden(true)
                        Text("\(counted(skips.count, "skipped check", "skipped checks")) in 24 h, last \(age(last.start, now: now)) ago").lineLimit(1)
                    }
                    .font(.fleet(13)).monospacedDigit().foregroundStyle(Theme.muted).padding(.vertical, 5).contentShape(.rect)
                }
                .buttonStyle(.plain).help("Checks that found nothing to do, so the agent didn’t start").accessibilityValue(isOpen ? "Open" : "")
                if isOpen {
                    ForEach(skips.suffix(12).reversed()) { skip in
                        HStack(spacing: 10) {
                            Text(clock(skip.start)).fixedSize()
                            if routine == nil, let name = skip.routineId { Text(verbatim: cleanLine(name)).fixedSize() }
                            Text(verbatim: skip.said).foregroundStyle(Theme.muted).lineLimit(1).help(skip.said)
                        }
                        .font(.fleet(13)).monospacedDigit().padding(.leading, 17).padding(.vertical, 3)
                    }
                    if skips.count > 12 { Text("The latest 12. Point at a tick on the timeline for the others.").font(.fleet(12.5)).foregroundStyle(Theme.muted).padding(.leading, 17).padding(.top, 2) }
                }
            }
        }
    }
}

/// Lights up a whole row under the pointer, since the whole row can be clicked.
struct RowStyle: ButtonStyle {
    @State private var pointed = false

    func makeBody(configuration: Configuration) -> some View {
        configuration.label.padding(.horizontal, 8).background(Theme.selected.opacity(configuration.isPressed ? 0.8 : pointed ? 0.45 : 0), in: .rect(cornerRadius: 4)).padding(.horizontal, -8).onHover { pointed = $0 }
    }
}
