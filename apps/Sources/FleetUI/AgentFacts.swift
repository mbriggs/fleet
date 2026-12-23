import FleetKit
import SwiftUI

/// What the agent told you, wherever else it reached you.
struct UpdateList: View {
    var store: Store
    var state: WindowState
    var updates: [Update]
    var now: Date
    /// Says who sent each, when they aren't all from one agent.
    var namesAgent = false
    @State private var showsAll = false
    @State private var open: Set<String> = []

    var body: some View {
        if !updates.isEmpty {
            VStack(alignment: .leading, spacing: 4) {
                SectionTitle("Messages to you") {
                    if updates.count > 4 { Button(showsAll ? "Show fewer" : "Show all \(updates.count)") { showsAll.toggle() }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)) }
                }
                ForEach(showsAll ? updates : Array(updates.prefix(4))) { row($0) }
            }
        }
    }

    private func row(_ update: Update) -> some View {
        let isOpen = open.contains(update.id)
        return VStack(alignment: .leading, spacing: 8) {
            Button { open.formSymmetricDifference([update.id]) } label: {
                HStack(alignment: .firstTextBaseline, spacing: 10) {
                    Image(systemName: "chevron.right").font(.system(size: 9, weight: .semibold)).foregroundStyle(Theme.muted).rotationEffect(.degrees(isOpen ? 90 : 0)).accessibilityHidden(true)
                    if namesAgent, let agent = update.agentId { Text(verbatim: agent).font(.fleet(13.5, 600)).fixedSize() }
                    Text(preview(update.body, size: 13.5)).lineSpacing(3).lineLimit(2).multilineTextAlignment(.leading)
                    Spacer(minLength: 0)
                    if update.undelivered != nil { Text("Not delivered").foregroundStyle(Theme.failed).fixedSize() }
                    Text([dayName(update.createdAt), clock(update.createdAt)].filter { !$0.isEmpty }.joined(separator: " ")).foregroundStyle(Theme.muted).monospacedDigit().fixedSize()
                }
                .font(.fleet(13.5)).padding(.vertical, 5).contentShape(.rect)
            }
            .buttonStyle(RowStyle()).accessibilityValue(isOpen ? "Open" : "")
            if isOpen {
                VStack(alignment: .leading, spacing: 10) {
                    Notes(text: update.body, lazy: false).fixedSize(horizontal: false, vertical: true)
                    if let why = update.undelivered { NoticeRow(notice: Notice(text: why.isEmpty ? "It couldn’t be delivered." : "It couldn’t be delivered: " + why, bad: true)) }
                    if let run = update.sessionId, !run.isEmpty {
                        Button("Open run") { Task { do { state.open(try await store.session(run), from: store) } catch { store.report((error as? FleetError)?.text ?? "Couldn’t open the run.", "update:" + update.id) } } }
                            .buttonStyle(FleetButton(look: .plain, ink: Theme.muted))
                        if let notice = store.problems["update:" + update.id] { NoticeRow(notice: notice) }
                    }
                }
                .padding(.leading, 19).padding(.bottom, 10)
            }
        }
    }
}

/// What the agent keeps an eye on, healthy or not, so quiet is never taken for unwatched.
struct WatchList: View {
    var state: WindowState
    var watched: [Trouble]
    var now: Date
    @State private var showsFine = false

    var body: some View {
        if !watched.isEmpty {
            VStack(alignment: .leading, spacing: 4) {
                SectionTitle("What it watches").padding(.bottom, 4)
                let fine = watched.count(where: \.isHealthy)
                ForEach(watched.filter { !$0.isHealthy }) { row($0) }
                if fine > 0 {
                    // Good news takes one line until you ask for more.
                    Button { showsFine.toggle() } label: {
                        HStack(alignment: .firstTextBaseline, spacing: 10) {
                            Rectangle().fill(Theme.done).frame(width: 9, height: 9).accessibilityHidden(true)
                            Text(fine < watched.count ? "\(fine) others are fine" : fine == 1 ? "1 check, and it’s fine" : "All \(fine) checks are fine")
                            Spacer(minLength: 0)
                            Image(systemName: "chevron.right").font(.system(size: 9, weight: .semibold)).foregroundStyle(Theme.muted).rotationEffect(.degrees(showsFine ? 90 : 0)).accessibilityHidden(true)
                        }
                        .font(.fleet(13.5)).padding(.vertical, 4).contentShape(.rect)
                    }
                    .buttonStyle(RowStyle()).accessibilityValue(showsFine ? "Open" : "")
                    if showsFine { ForEach(watched.filter(\.isHealthy)) { row($0) }.padding(.leading, 19) }
                }
            }
        }
    }

    private func row(_ one: Trouble) -> some View {
        Button { state.overlay = .alert(one) } label: {
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                if !one.isHealthy { Rectangle().strokeBorder(Theme.failed, lineWidth: 1.6).frame(width: 9, height: 9).accessibilityHidden(true) }
                Text(verbatim: one.name).lineLimit(1).truncationMode(.middle)
                Spacer(minLength: 0)
                Text(words(one)).foregroundStyle(one.isHealthy ? Theme.muted : Theme.failed).monospacedDigit().fixedSize()
            }
            .font(.fleet(13.5)).padding(.vertical, 4).contentShape(.rect)
        }
        .buttonStyle(RowStyle()).help(one.detail.isEmpty ? "Details" : cleanLine(one.detail)).accessibilityElement(children: .combine).accessibilityHint("Shows details, and lets you stop watching it")
    }

    private func words(_ one: Trouble) -> String {
        if one.isHealthy { return one.at.map { "fine \(age($0, now: now)) ago" } ?? "fine" }
        return one.state + (one.lastHealthy.map { ", fine \(age($0, now: now)) ago" } ?? "")
    }
}

/// The numbers the agent records, each with its latest value and shape. Click one for the whole chart.
struct Measurements: View {
    var charts: [Chart]
    @State private var showsAll = false
    @State private var open: Set<String> = []

    var body: some View {
        if !charts.isEmpty {
            VStack(alignment: .leading, spacing: 4) {
                SectionTitle("Measurements") {
                    if charts.count > 6 { Button(showsAll ? "Show fewer" : "Show all \(charts.count)") { showsAll.toggle() }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)) }
                }
                ForEach(showsAll ? charts : Array(charts.prefix(6))) { chart in
                    let isOpen = open.contains(chart.id)
                    Button { open.formSymmetricDifference([chart.id]) } label: {
                        HStack(spacing: 12) {
                            Image(systemName: "chevron.right").font(.system(size: 9, weight: .semibold)).foregroundStyle(Theme.muted).rotationEffect(.degrees(isOpen ? 90 : 0)).accessibilityHidden(true)
                            Text(verbatim: cleanLine(chart.title)).lineLimit(1).truncationMode(.middle)
                            Spacer(minLength: 0)
                            if chart.points.count > 1, !isOpen { Spark(values: chart.points.map(\.value)).stroke(Theme.muted, style: StrokeStyle(lineWidth: 1.3, lineJoin: .round)).frame(width: 90, height: 16).accessibilityHidden(true) }
                            Text(verbatim: chart.figure(chart.points.last?.value ?? 0)).monospacedDigit().lineLimit(1).frame(minWidth: 84, alignment: .trailing).fixedSize()
                        }
                        .font(.fleet(13.5)).padding(.vertical, 5).contentShape(.rect)
                    }
                    .buttonStyle(RowStyle()).accessibilityValue(isOpen ? "Open" : "")
                    if isOpen { ChartView(chart: chart).padding(.leading, 21).padding(.bottom, 12) }
                }
            }
        }
    }
}

/// A line through some numbers, drawn to fit.
private struct Spark: Shape {
    var values: [Double]

    func path(in area: CGRect) -> Path {
        let low = values.min() ?? 0, high = values.max() ?? 0, step = area.width / Double(max(values.count - 1, 1))
        return Path { path in
            path.addLines(values.enumerated().map { CGPoint(x: Double($0) * step, y: high > low ? area.maxY - ($1 - low) / (high - low) * area.height : area.midY) })
        }
    }
}
