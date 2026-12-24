import FleetKit
import SwiftUI

/// What the agents' runs used and cost.
struct SpendView: View {
    static let reach = 90
    var store: Store
    var state: WindowState
    var now: Date
    @State private var spend: Spend?
    @State private var problem: String?
    @State private var days = 30
    @State private var measure = Spend.Measure.cost
    @State private var pointed: Int?
    @State private var isWide = true
    @Environment(\.isNarrow) private var isNarrow

    var body: some View {
        VStack(spacing: 0) {
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    hero
                    VStack(alignment: .leading, spacing: 34) {
                        if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) }
                        if let spend { content(spend) }
                    }
                    .padding(.horizontal, Measure.edge).padding(.top, 28).padding(.bottom, 40).frame(maxWidth: .infinity, alignment: .leading)
                }
            }
        }
        .foregroundStyle(Theme.text)
        // The width offered, not the width taken: columns too wide for it would otherwise keep themselves.
        .frame(minWidth: 0, maxWidth: .infinity)
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.wide } action: { isWide = $0 }
        .onChange(of: days) { pointed = nil }
        .task(id: state.page == .spend ? store.loads : nil) {
            guard state.page == .spend else { return }
            do {
                let fresh = try await store.spend(days: Self.reach)
                if !Task.isCancelled { problem = nil; if fresh != spend { spend = fresh } }
            } catch { if !Task.isCancelled { problem = (error as? FleetError)?.text ?? "Couldn’t load what runs used." } }
        }
    }

    /// The top, in the same shape as the daily summary's: what it comes to, then each day.
    private var hero: some View {
        let span = Spend.days(days, now: now), total = spend?.total(span)
        return VStack(alignment: .leading, spacing: 26) {
            Hero(hasActions: false) {
                Image(systemName: "chart.bar.fill").font(.system(size: Measure.crest * 0.71)).foregroundStyle(Theme.spendBar).frame(width: Measure.crest, height: Measure.crest * 0.89).accessibilityHidden(true)
            } words: {
                Group {
                    Text(total.map { ($0.runs == 0 ? "No spend" : words($0) + (measure == .tokens ? " tokens" : "")) + " in the last \(days) days" } ?? "Spend").font(.fleet(Measure.headline, 700, width: 88)).monospacedDigit()
                        .fixedSize(horizontal: false, vertical: true).accessibilityAddTraits(.isHeader)
                    if let spend, let total {
                        Text((measure == .cost ? short(total.tokens) + " tokens" : dollars(total.cost)) + " over " + counted(total.runs, "run", "runs") + ". Today " + words(spend.total(Spend.days(1, now: now))) + (days == 7 ? "" : ", last 7 days " + words(spend.total(Spend.days(7, now: now)))) + ".")
                            .font(.fleet(13.5)).monospacedDigit().foregroundStyle(Theme.spendMuted).fixedSize(horizontal: false, vertical: true)
                    }
                    if !isWide { choices.padding(.top, 6) }
                }
            } corner: {
                if isWide { choices }
                CloseButton(name: "Spend", escapes: state.overlay == nil, ink: Theme.paper) { state.back() }
            }
            if let spend, let total, total.runs > 0 { chart(spend, span).padding(.trailing, Measure.edge - 20) }
        }
        .foregroundStyle(Theme.paper).padding(.leading, Measure.edge).padding(.trailing, 20).padding(.top, 22).padding(.bottom, 20)
        .frame(maxWidth: .infinity, alignment: .leading).crowned(Theme.spend)
    }

    private var choices: some View {
        let row = isWide ? AnyLayout(HStackLayout(spacing: 8)) : AnyLayout(Wrap())
        return row {
            Choice(options: Spend.Measure.allCases, picked: $measure) { $0.rawValue }.accessibilityLabel("Measure")
            Choice(options: [7, 30, 90], picked: $days) { "\($0) days" }.accessibilityLabel("Days")
        }
    }

    @ViewBuilder private func content(_ spend: Spend) -> some View {
        let span = Spend.days(days, now: now), total = spend.total(span)
        if total.runs == 0 { Text("No run used any tokens in the last \(days) days.").foregroundStyle(Theme.muted) } else {
            let columns = isWide ? AnyLayout(HStackLayout(alignment: .top, spacing: Measure.gutter)) : AnyLayout(VStackLayout(alignment: .leading, spacing: 34))
            columns {
                agents(spend.shares(span, by: measure)).frame(maxWidth: 700, alignment: .leading)
                runs(spend.runs.filter { span.contains(Spend.day($0)) }).frame(maxWidth: 480, alignment: .leading)
            }
            VStack(alignment: .leading, spacing: 4) {
                if total.unpriced > 0 { Text("\(counted(total.unpriced, "run", "runs")) reported tokens and no cost, so the real cost is higher than shown.") }
                Text("Costs are what each agent’s own tool reports. On a subscription, they show what you’d have paid by the token and not an extra bill.")
                Text("Tokens include what was read from the cache, which costs much less than the rest.")
            }
            .font(.fleet(12.5)).foregroundStyle(Theme.muted).fixedSize(horizontal: false, vertical: true)
        }
    }

    private func words(_ total: Spend.Total) -> String { measure == .cost ? total.cost > 0 || total.unpriced == 0 ? dollars(total.cost) : "No cost" : short(total.tokens) }

    /// Ops at the bottom in its own color, so what it costs to look after the others shows.
    private func chart(_ spend: Spend, _ span: [String]) -> some View {
        let ops = Set(store.snapshot.agents.filter(\.isOps).map(\.name))
        let bars = span.map { day in (ops: spend.total([day]) { ops.contains($0.agentId) }, all: spend.total([day])) }
        let top = max(bars.map { measure.of($0.all) }.max() ?? 0, 0.000_001), height = 130.0
        return VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 10) {
                if let at = pointed, span.indices.contains(at) {
                    Text(date(span[at])).fontWeight(.semibold)
                    Text("\(words(bars[at].all)), \(counted(bars[at].all.runs, "run", "runs"))").foregroundStyle(Theme.spendMuted)
                } else {
                    Text("Each day").font(.fleet(15.5, 640))
                    if !ops.isEmpty { HStack(spacing: 5) { Theme.spendBar.frame(width: 9, height: 9); Text("Agents"); Theme.barOps.frame(width: 9, height: 9).padding(.leading, 8); Text("Ops") }.foregroundStyle(Theme.spendMuted) }
                }
            }
            .font(.fleet(13)).monospacedDigit().frame(height: 20)
            HStack(alignment: .bottom, spacing: days > 40 ? 2 : 4) {
                ForEach(Array(bars.enumerated()), id: \.offset) { at, bar in
                    let mine = measure.of(bar.ops) / top * height, rest = measure.of(bar.all) / top * height - mine
                    VStack(spacing: 0) {
                        Theme.spendBar.frame(height: max(rest, 0))
                        Theme.barOps.frame(height: max(mine, 0))
                    }
                    .clipShape(.rect(topLeadingRadius: 2, topTrailingRadius: 2)).frame(maxWidth: 24, maxHeight: height, alignment: .bottom).opacity(pointed == nil || pointed == at ? 1 : 0.45)
                    .frame(maxWidth: .infinity).contentShape(.rect)
                }
            }
            .frame(height: height).overlay(alignment: .bottom) { Theme.heroRule.frame(height: 1).offset(y: 1) }
            .overlay { GeometryReader { area in Color.clear.contentShape(.rect).onContinuousHover { phase in
                if case .active(let point) = phase { pointed = min(max(Int(point.x / max(area.size.width, 1) * Double(span.count)), 0), span.count - 1) } else { pointed = nil }
            } } }
            HStack { Text(date(span[0])); Spacer(); Text("Today") }.font(.fleet(12)).foregroundStyle(Theme.spendMuted)
        }
        .accessibilityElement(children: .ignore).accessibilityLabel("Each day").accessibilityValue("At most \(measure == .cost ? dollars(top) : short(Int64(top)) + " tokens") in a day")
    }

    private func date(_ day: String) -> String {
        guard let date = try? Date(day, strategy: .iso8601.year().month().day()) else { return day }
        return date.formatted(Date.FormatStyle(timeZone: .gmt).weekday(.abbreviated).month(.abbreviated).day())
    }

    private func agents(_ shares: [Spend.Share]) -> some View {
        let most = max(shares.map { measure.of($0.total) }.max() ?? 0, 0.000_001)
        return VStack(alignment: .leading, spacing: 14) {
            SectionTitle("By agent")
            ForEach(shares) { agent in
                let isOps = store.snapshot.isOps(agent.id)
                VStack(alignment: .leading, spacing: 5) {
                    Button { state.openDefinition(of: agent.id) } label: {
                        VStack(alignment: .leading, spacing: 6) {
                            HStack(spacing: 9) {
                                Glyph(agent.id, size: 15, color: Theme.agent(agent.id, isOps: isOps))
                                Text(verbatim: agent.id).font(.fleet(14, 620))
                                if agent.parts.count == 1, let only = agent.parts.first, !only.id.isEmpty { Text(verbatim: only.id).font(.fleet(13)).foregroundStyle(Theme.muted).lineLimit(1) }
                                numbers(agent.total)
                            }
                            if measure.of(agent.total) > 0 {
                                (isOps ? Theme.ops : Theme.done).frame(height: 3).scaleEffect(x: measure.of(agent.total) / most, anchor: .leading)
                            }
                        }
                        .contentShape(.rect)
                    }
                    .buttonStyle(.plain).help("Open \(agent.id)")
                    if agent.parts.count > 1 {
                        ForEach(agent.parts) { part in
                            let row = HStack(spacing: 9) { Text(verbatim: part.id.isEmpty ? "Without a routine" : part.id).lineLimit(1); numbers(part.total) }.font(.fleet(13)).foregroundStyle(Theme.muted).contentShape(.rect)
                            if store.snapshot.agents.contains(where: { $0.name == agent.id && $0.routines?.contains { $0.name == part.id } == true }) {
                                Button { state.open(routine: part.id, of: agent.id) } label: { row }.buttonStyle(.plain).help("Open \(part.id)")
                            } else { row }
                        }
                        .padding(.leading, 24)
                    }
                }
            }
        }
    }

    private func numbers(_ total: Spend.Total) -> some View {
        HStack(spacing: 0) {
            Spacer(minLength: 8)
            // Only what you're measuring by, where there's no room for all three.
            if !isNarrow { Text(counted(total.runs, "run", "runs")).foregroundStyle(Theme.muted).frame(width: 74, alignment: .trailing) }
            if !isNarrow || measure == .tokens { Text(short(total.tokens)).foregroundStyle(measure == .tokens ? Theme.text : Theme.muted).frame(width: 74, alignment: .trailing) }
            if !isNarrow || measure == .cost { Text(total.cost > 0 || total.unpriced == 0 ? dollars(total.cost) : "No cost").foregroundStyle(measure == .cost && total.cost > 0 ? Theme.text : Theme.muted).frame(width: 78, alignment: .trailing) }
        }
        .font(.fleet(13)).monospacedDigit().lineLimit(1)
    }

    @ViewBuilder private func runs(_ all: [Spend.Run]) -> some View {
        if !all.isEmpty {
            VStack(alignment: .leading, spacing: 4) {
                SectionTitle("Most expensive runs").padding(.bottom, 4)
                ForEach(all.prefix(10)) { run in
                    Button { state.follow(run: run.id) { problem = $0 } } label: {
                        HStack(spacing: 10) {
                            Glyph(run.agentId, size: 14, color: Theme.agent(run.agentId, isOps: store.snapshot.isOps(run.agentId)))
                            Text(verbatim: cleanLine(!run.title.isEmpty ? run.title : run.routineId.isEmpty ? "Manual run" : run.routineId)).lineLimit(1)
                            Text([dayName(run.createdAt), clock(run.createdAt)].filter { !$0.isEmpty }.joined(separator: " ")).foregroundStyle(Theme.muted).fixedSize()
                            Spacer(minLength: 0)
                            Text(dollars(run.costUsd)).fixedSize()
                        }
                        .font(.fleet(13.5)).monospacedDigit().padding(.vertical, 5).contentShape(.rect)
                    }
                    .buttonStyle(RowStyle()).help("\(run.agentId), \(short(run.inputTokens + run.outputTokens)) tokens")
                }
            }
        }
    }
}

/// A few choices side by side, one of them on, over the page's own color.
private struct Choice<Option: Hashable>: View {
    var options: [Option]
    @Binding var picked: Option
    var name: (Option) -> String

    var body: some View {
        HStack(spacing: 0) {
            ForEach(options, id: \.self) { option in
                let on = option == picked
                Button { picked = option } label: {
                    Text(name(option)).font(.fleet(12.5, 560)).foregroundStyle(on ? Theme.spend : Theme.spendMuted).padding(.horizontal, 11).frame(height: 26).background(on ? Theme.paper : .clear).contentShape(.rect)
                }
                .buttonStyle(.plain).accessibilityAddTraits(on ? .isSelected : [])
            }
        }
        .fixedSize().clipShape(.rect(cornerRadius: 5)).overlay { RoundedRectangle(cornerRadius: 5).strokeBorder(Theme.heroRule) }.accessibilityElement(children: .contain)
    }
}
