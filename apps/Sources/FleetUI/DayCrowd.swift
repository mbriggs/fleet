import FleetKit
import SwiftUI

/// Every run of the last day as its agent's mark, stacked in the hour it started. Its color says how it went.
struct DayCrowd: View {
    var store: Store
    var state: WindowState
    var now: Date
    var isShown: Bool
    @Environment(\.dynamicTypeSize) private var textSize
    @State private var width = 0.0
    @State private var pointer: CGPoint?
    @State private var landed = false
    @Environment(\.accessibilityReduceMotion) private var still

    /// From roomy to busy. Each is a whole number of pixels for every part of a mark, on a Retina screen.
    nonisolated static let sides = [35.0, 28.0, 21.0, 17.5, 14.0], gap = 4.0, hours = 25, tallest = 176.0

    struct Cell: Identifiable {
        var run: Session
        var column: Int
        var box: CGRect
        var id: String { run.id }
    }

    struct Crowd {
        var cells: [Cell] = []
        /// Runs that didn't fit, by hour.
        var more: [Int: Int] = [:]
        var height = 0.0
        var side = 28.0
    }

    /// The start of the hour that the first column stands for. A whole day touches 25 of them.
    nonisolated static func first(_ now: Date) -> Date {
        let hour = Calendar.current.dateInterval(of: .hour, for: now)?.start ?? now
        return hour - Double(hours - 1) * 3600
    }

    /// Fills each hour from the ground up, oldest first. `box` counts from the ground.
    nonisolated static func place(_ runs: [Session], from: Date, now: Date = .now, asking: Set<String> = [], width: Double) -> Crowd {
        let column = width / Double(hours)
        // A phone's columns are narrower than the smallest of the usual marks.
        let sides = column < sides.last! + gap ? [28.0 / 3, 7] : sides
        let byHour = Dictionary(grouping: runs) { run in
            // One from before belongs where it ended, or to now if it hasn't.
            let at = run.start >= from ? run.start : run.end(now: now)
            return min(max(Int(at.timeIntervalSince(from) / 3600), 0), hours - 1)
        }
        // What went wrong or needs you is never what's left out while there's room for it.
        func rank(_ run: Session) -> Int { run.isParked || asking.contains(run.id) ? 0 : run.failed ? 1 : run.isExecuting ? 2 : 3 }
        let busiest = byHour.values.map(\.count).max() ?? 0
        func down(_ side: Double) -> Int { Int(tallest / (side + gap)) }
        // One on top of the other, and side by side only in a day too busy for that.
        let ways = (1...3).flatMap { across in sides.map { (across: across, side: $0) } }.filter { column >= Double($0.across) * ($0.side + gap) }
        let (across, side) = ways.first { busiest <= $0.across * down($0.side) } ?? ways.last ?? (1, sides.last!)
        let down = down(side), step = side + gap, room = across * down
        var crowd = Crowd(height: step, side: side)
        for (hour, runs) in byHour {
            let runs = runs.sorted { $0.start < $1.start }
            let kept = runs.count <= room ? runs : runs.enumerated().sorted { (rank($0.element), -$0.offset) < (rank($1.element), -$1.offset) }.prefix(room).map(\.element).sorted { $0.start < $1.start }
            if runs.count > room { crowd.more[hour] = runs.count - room }
            for (index, run) in kept.enumerated() {
                let row = index / across
                crowd.height = max(crowd.height, Double(row + 1) * step)
                crowd.cells.append(Cell(run: run, column: hour, box: CGRect(x: Double(hour) * column + Double(index % across) * step, y: Double(row) * step, width: side, height: side)))
            }
        }
        return crowd
    }

    var body: some View {
        let from = Self.first(now), isOps = Set(store.snapshot.agents.filter(\.isOps).map(\.name))
        let asking = Set(store.snapshot.questions.compactMap(\.sessionId))
        let runs = store.snapshot.runs.values.joined().filter { $0.end(now: now) >= now - 24 * 3600 }
        let crowd = Self.place(Array(runs), from: from, now: now, asking: asking, width: width), height = crowd.height + (crowd.more.isEmpty ? 0 : 16)
        let found = pointer.flatMap { at in crowd.cells.first { flip($0.box, height).insetBy(dx: -2, dy: -2).contains(at) } }
        VStack(alignment: .leading, spacing: 3) {
            ZStack(alignment: .topLeading) {
                ForEach(0..<Self.hours, id: \.self) { hour in
                    ZStack(alignment: .topLeading) {
                        ForEach(crowd.cells.filter { $0.column == hour }) { cell in
                            let box = flip(cell.box, height)
                            let waits = cell.run.isParked || asking.contains(cell.run.id)
                            // Yellow alone would be lost on a white page. Two of them must still read as two.
                            let edge = crowd.side < 14 ? 1.0 : 1.5
                            if waits { Theme.yellow.frame(width: box.width + 2 * edge, height: box.height + 2 * edge).offset(x: box.minX - edge, y: box.minY - edge) }
                            Glyph(cell.run.agentId, size: crowd.side, color: color(cell.run, isOps.contains(cell.run.agentId), asking)).offset(x: box.minX, y: box.minY)
                        }
                        if let more = crowd.more[hour] { Text("+\(more)").font(.time(11)).foregroundStyle(Theme.text).fixedSize().offset(x: Double(hour) * width / Double(Self.hours)) }
                    }
                    .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
                    .offset(y: landed || still ? 0 : -26).opacity(landed || still ? 1 : 0)
                    .animation(landed && !still ? .spring(duration: 0.42, bounce: 0.28).delay(Double(hour) * 0.02) : nil, value: landed)
                }
                if let found { Rectangle().strokeBorder(Theme.text, lineWidth: 1.5).frame(width: crowd.side + 8, height: crowd.side + 8).offset(x: found.box.minX - 4, y: height - found.box.maxY - 4) }
                Color.clear.contentShape(.rect)
                    .onContinuousHover { if case .active(let at) = $0 { pointer = at } else { pointer = nil } }
                    .onTapGesture { at in if let hit = crowd.cells.first(where: { flip($0.box, height).insetBy(dx: -2, dy: -2).contains(at) }) { state.open(hit.run) } else {
                        let hour = Int(at.x / max(width, 1) * Double(Self.hours))
                        // A phone has no timeline to show them on.
                        #if os(macOS)
                        if at.y < 18, crowd.more[hour] != nil { state.showTimeline(until: from + Double(hour + 1) * 3600) }
                        #endif
                    } }
            }
            .frame(height: height)
            VStack(alignment: .leading, spacing: 5) {
                Theme.rule.frame(height: 1)
                hours(from)
            }
            Group { if let found { Text(verbatim: words(found.run, asking)).lineLimit(1) } else { count(Array(runs), asking, isOps) } }
                .font(.fleet(13.5, 520)).monospacedDigit().foregroundStyle(Theme.text).frame(maxWidth: .infinity, alignment: .leading).padding(.top, 9)
        }
        .onGeometryChange(for: Double.self) { $0.size.width } action: { width = $0 }
        // Once they're spread out, so they only fall and never slide.
        .task(id: isShown && width > 0) { if isShown, width > 0 { landed = true } }
        .accessibilityElement(children: .ignore).accessibilityLabel("Runs in the last 24 hours").accessibilityValue(counted(runs.count, "run", "runs") + ", \(runs.count(where: \.failed)) failed")
    }

    private func flip(_ box: CGRect, _ height: Double) -> CGRect { CGRect(x: box.minX, y: height - box.maxY, width: box.width, height: box.height) }

    private func color(_ run: Session, _ isOps: Bool, _ asking: Set<String>) -> Color {
        run.isParked || asking.contains(run.id) ? Theme.ink : run.failed ? Theme.failed : run.isExecuting ? Theme.working : isOps ? Theme.ops : Theme.done
    }

    private func hours(_ from: Date) -> some View {
        let every = width > 640 ? 3 : textSize > .xLarge ? 12 : 6
        return ZStack(alignment: .topLeading) {
            ForEach(0..<Self.hours, id: \.self) { index in
                let at = from + Double(index) * 3600, hour = Calendar.current.component(.hour, from: at)
                // The last label is now, so it needs the room before it.
                if hour % every == 0, index < Self.hours - 2 {
                    Text(hour == 0 ? at.formatted(.dateTime.weekday(width > 640 ? .wide : .abbreviated)) : clock(at)).font(hour == 0 ? .fleet(12, 640) : .time(11)).foregroundStyle(hour == 0 ? Theme.text : Theme.muted)
                        .fixedSize().offset(x: Double(index) * width / Double(Self.hours))
                }
            }
            Text("Now").font(.fleet(12, 640)).foregroundStyle(Theme.nowText).fixedSize().frame(maxWidth: .infinity, alignment: .trailing)
        }
        .frame(maxWidth: .infinity, alignment: .leading).frame(height: 16)
    }

    private func words(_ run: Session, _ asking: Set<String>) -> String {
        let how = run.isParked || asking.contains(run.id) ? "waiting for you" : run.isExecuting ? "working" : run.failed ? "failed" : run.result
        return "\(cleanLine(run.agentId)): \(store.snapshot.title(of: run)), \(how), \([dayName(run.start), clock(run.start)].filter { !$0.isEmpty }.joined(separator: " "))"
    }

    /// Says what the colors mean by using them.
    private func count(_ runs: [Session], _ asking: Set<String>, _ ops: Set<String>) -> some View {
        let waits = { (run: Session) in run.isParked || asking.contains(run.id) }
        let waiting = runs.count(where: waits), others = runs.filter { !waits($0) }, failed = others.count(where: \.failed), working = others.count(where: \.isExecuting)
        let skips = store.snapshot.skips.values.reduce(0) { $0 + $1.count { $0.start >= now - 24 * 3600 } }
        let done = others.filter { !$0.failed && !$0.isExecuting }, byOps = done.count { ops.contains($0.agentId) }
        return Wrap(spacing: 16) {
            Text("\(done.count - byOps) finished").foregroundStyle(Theme.done)
            if byOps > 0 { Text("\(byOps) by Ops").foregroundStyle(Theme.ops) }
            if failed > 0 { Text("\(failed) failed").foregroundStyle(Theme.failed) }
            if waiting > 0 { HStack(spacing: 6) { WaitingMark(); Text("\(waiting) waiting for you") } }
            if working > 0 { Text("\(working) working").foregroundStyle(Theme.working) }
            if skips > 0 { Text("\(counted(skips, "check", "checks")) found nothing to do").foregroundStyle(Theme.muted) }
            if let from = store.loadedFrom, from > now - 24 * 3600 { Text("Runs before \(clock(from)) aren’t loaded").foregroundStyle(Theme.muted) }
        }
    }
}
