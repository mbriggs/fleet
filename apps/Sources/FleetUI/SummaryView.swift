import FleetKit
import SwiftUI

/// What Ops wrote about the last day, beside the facts it's drawn from. Fleet sends it to you later unless
/// you've read it here.
struct SummaryView: View {
    var store: Store
    var state: WindowState
    var now: Date
    @State private var updates: [Update] = []
    @State private var isWide = true
    @State private var isWidest = false
    @Environment(\.isNarrow) private var isNarrow

    private var ops: Agent? { store.snapshot.agents.first(where: \.isOps) }
    /// The routine that writes it, going by its name.
    private var routine: Routine? { ops?.routines?.first { $0.name.contains("summary") } }

    var body: some View {
        let page = store.summary.map { SummaryPage($0.body, agents: store.snapshot.lanes) }
        ScrollView {
            VStack(alignment: .leading, spacing: 0) {
                hero(page)
                if let notice = store.problems["summary"] { NoticeRow(notice: notice).padding(.horizontal, Measure.edge).padding(.top, 20) }
                if let page {
                    ForEach(page.sections.filter { $0.kind == .needsYou }) { needs($0) }
                    let watching = page.sections.filter { $0.kind == .watching }, others = page.sections.filter { $0.kind != .needsYou && $0.kind != .watching }
                    let columns = isWide ? AnyLayout(HStackLayout(alignment: .top, spacing: Measure.gutter)) : AnyLayout(VStackLayout(alignment: .leading, spacing: 34))
                    columns {
                        ForEach([others, watching].filter { !$0.isEmpty }, id: \.first?.id) { group in
                            VStack(alignment: .leading, spacing: 34) { ForEach(group) { section($0) } }.frame(maxWidth: .infinity, alignment: .leading)
                        }
                        // Beside the rest when there's room, so each time stays near its message.
                        if isWidest { messages.frame(maxWidth: .infinity, alignment: .leading) }
                    }
                    .padding(.horizontal, Measure.edge).padding(.top, 30).padding(.bottom, isWidest ? 40 : 0)
                    if !isWidest { messages.frame(maxWidth: Measure.work, alignment: .leading).padding(.horizontal, Measure.edge).padding(.top, 38).padding(.bottom, 40) }
                } else { VStack(alignment: .leading, spacing: 34) { setUp; messages }.frame(maxWidth: Measure.work, alignment: .leading).padding(.horizontal, Measure.edge).padding(.top, 30).padding(.bottom, 40) }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .foregroundStyle(Theme.text)
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.wide } action: { isWide = $0 }
        .onGeometryChange(for: Bool.self) { $0.size.width >= 1240 } action: { isWidest = $0 }
        .task(id: state.page == .summary ? store.loads : nil) {
            guard state.page == .summary, let found = try? await store.updates(since: .now - 24 * 3600, limit: 100), !Task.isCancelled, found != updates else { return }
            updates = found
        }
        .task(id: Reading(version: store.summary?.updatedAt, isOpen: state.page == .summary)) { await read() }
    }

    private struct Reading: Equatable { var version: Date?; var isOpen: Bool }

    /// Counts as read once it's been in front of you for a moment.
    private func read() async {
        guard state.page == .summary, let summary = store.summary, summary.isUnread else { return }
        var seconds = 0
        while seconds < 2 {
            try? await Task.sleep(for: .seconds(1))
            guard !Task.isCancelled else { return }
            seconds = isInFront ? seconds + 1 : 0
        }
        await store.read(summary)
    }

    private var isInFront: Bool {
        #if os(macOS)
        state.overlay == nil && NSApp.isActive && state.hasKeyboard
        #else
        state.overlay == nil
        #endif
    }

    private var standing: String {
        guard let summary = store.summary else { return next ?? "What happened in the last day, in a minute" }
        let name = cleanLine(summary.agentId), day = dayName(summary.updatedAt)
        let sent = summary.deliveredAt.map { ", sent to you at " + clock($0) } ?? ""
        return (summary.updatedAt.timeIntervalSince(summary.createdAt) > 60 ? "Updated" : "Written") + " by \(name) " + (day.isEmpty ? "today" : day.lowercased() == "yesterday" ? "yesterday" : "on " + day) + " at " + clock(summary.updatedAt) + sent
    }

    private var next: String? { routine?.nextRunAt.map { "The first one comes " + (Calendar.current.isDate($0, inSameDayAs: now) ? "today" : "on " + $0.formatted(.dateTime.weekday(.wide))) + " at " + clock($0) } }

    private var messages: some View { UpdateList(store: store, state: state, updates: updates, now: now, namesAgent: true) }

    // MARK: How the day went

    private func hero(_ page: SummaryPage?) -> some View {
        let headline = page.map { $0.headline.isEmpty ? "Daily summary" : $0.headline } ?? (routine == nil ? "Ops can tell you about your day" : "There’s no summary yet")
        return VStack(alignment: .leading, spacing: 30) {
            Hero(hasActions: store.summary?.sessionId.isEmpty == false) {
                Button { if let ops { state.openDefinition(of: ops.name) } } label: { Glyph(ops?.name ?? "ops", size: Measure.crest, color: Theme.barOps).contentShape(.rect) }
                    .buttonStyle(.plain).disabled(ops == nil).help("Open \(ops?.name ?? "Ops")").accessibilityLabel("Open Ops").padding(.top, 5)
            } words: {
                Group {
                    let size = headline.count > 90 ? min(25, Measure.headline) : Measure.headline
                    Text(message(headline, size: size, bold: 760, width: 88, links: Theme.paper)).font(.fleet(size, 700, width: 88))
                        .lineSpacing(1).fixedSize(horizontal: false, vertical: true).frame(maxWidth: 820, alignment: .leading).accessibilityAddTraits(.isHeader)
                    if let rest = page?.rest, !rest.isEmpty { Text(message(rest, size: 15, links: Theme.paper)).font(.fleet(15)).lineSpacing(4.5).fixedSize(horizontal: false, vertical: true).frame(maxWidth: 660, alignment: .leading) }
                    Text(verbatim: standing).font(.fleet(13.5)).foregroundStyle(Theme.heroMuted)
                }
                .textSelection(.enabled)
            } corner: {
                if let run = store.summary?.sessionId, !run.isEmpty {
                    Button("Open run") { state.follow(run: run) { store.report($0, "summary") } }
                        .buttonStyle(FleetButton(look: .outline, ink: Theme.paper)).help("The run that wrote this")
                }
                CloseButton(name: "Daily summary", escapes: state.overlay == nil, ink: Theme.paper) { state.back() }
            }
            DayCrowd(store: store, state: state, now: now, isShown: state.page == .summary).padding(.trailing, Measure.edge - 20)
        }
        .foregroundStyle(Theme.paper).padding(.leading, Measure.edge).padding(.trailing, 20).padding(.top, 22).padding(.bottom, 20)
        .frame(maxWidth: .infinity, alignment: .leading).crowned(Theme.hero)
    }

    // MARK: What it says

    /// The one part that asks something of you, so it takes the whole width in the color that means so.
    private func needs(_ section: SummaryPage.Section) -> some View {
        let left = store.snapshot.items.filter(\.needsYou)
        return VStack(alignment: .leading, spacing: 14) {
            HStack(alignment: .firstTextBaseline, spacing: 14) {
                Text(message(section.title, size: 23, bold: 700, width: 90)).font(.fleet(23, 700, width: 90)).accessibilityAddTraits(.isHeader)
                Text(left.isEmpty ? "Nothing is waiting any more" : "\(left.count) still waiting").font(.fleet(13.5, 520)).monospacedDigit()
            }
            if section.items.isEmpty { if !section.text.isEmpty { Notes(text: section.text, lazy: false, ink: Theme.ink, size: 15, links: Theme.ink) } } else if isWidest, (2...4).contains(section.items.count) {
                // Side by side while they fit.
                HStack(alignment: .top, spacing: 40) {
                    ForEach(Array(section.items.enumerated()), id: \.offset) { _, item in
                        VStack(alignment: .leading, spacing: 12) {
                            Theme.ink.opacity(0.8).frame(height: 1)
                            link(item, left) { verb in
                                HStack(alignment: .top, spacing: 14) {
                                    mark(item, .needsYou, size: 30)
                                    VStack(alignment: .leading, spacing: 9) {
                                        Text(message(item.text, size: 16, links: nil)).font(.fleet(16)).lineSpacing(4.5).fixedSize(horizontal: false, vertical: true)
                                        if let verb { Onward(verb) }
                                    }
                                    Spacer(minLength: 0)
                                }
                            }
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                    }
                }
                .padding(.top, 2).padding(.bottom, 10)
            } else {
                VStack(alignment: .leading, spacing: 0) {
                    ForEach(Array(section.items.enumerated()), id: \.offset) { index, item in
                        if index > 0 { Theme.ink.opacity(0.18).frame(height: 1) }
                        link(item, left) { verb in
                            HStack(alignment: isNarrow ? .top : .center, spacing: 16) {
                                mark(item, .needsYou, size: 26)
                                VStack(alignment: .leading, spacing: 8) {
                                    Text(message(item.text, size: 16, links: nil)).font(.fleet(16)).lineSpacing(4.5).multilineTextAlignment(.leading).fixedSize(horizontal: false, vertical: true).frame(maxWidth: 760, alignment: .leading)
                                    if isNarrow, let verb { Onward(verb) }
                                }
                                Spacer(minLength: isNarrow ? 0 : 12)
                                if !isNarrow, let verb { Onward(verb) }
                            }
                            .padding(.vertical, 5)
                        }
                        .padding(.vertical, 4)
                    }
                }
                .frame(maxWidth: 940, alignment: .leading)
            }
        }
        .foregroundStyle(Theme.ink).padding(.horizontal, Measure.edge).padding(.top, 20).padding(.bottom, 12)
        .frame(maxWidth: .infinity, alignment: .leading).background(Theme.yellow)
    }

    /// The whole item leads to what it's about, if that's still waiting.
    @ViewBuilder private func link(_ item: SummaryPage.Item, _ left: [Item], @ViewBuilder _ content: (String?) -> some View) -> some View {
        if let waiting = SummaryPage.match(item, left) {
            Button { state.show(waiting) } label: { content(verb(waiting)).contentShape(.rect) }.buttonStyle(InkRow()).help(cleanLine(waiting.title))
        } else { content(nil).textSelection(.enabled) }
    }

    private func verb(_ item: Item) -> String {
        switch item {
        case .question: "Answer"
        case .thread(let thread): thread.opsVerdict != nil ? "Review" : thread.lastFailed ? "See why" : "Open"
        }
    }

    private func section(_ section: SummaryPage.Section) -> some View {
        VStack(alignment: .leading, spacing: 12) {
            if !section.title.isEmpty { Text(message(section.title, size: 20, bold: 680, width: 92)).font(.fleet(20, 680, width: 92)).foregroundStyle(color(section.kind)).accessibilityAddTraits(.isHeader) }
            if section.items.isEmpty { if !section.text.isEmpty { Notes(text: section.text, lazy: false) } } else {
                ForEach(Array(section.items.enumerated()), id: \.offset) { _, item in
                    HStack(alignment: .top, spacing: 14) {
                        mark(item, section.kind, size: 22)
                        Text(message(item.text, size: 15)).font(.fleet(15)).lineSpacing(4.5).textSelection(.enabled).fixedSize(horizontal: false, vertical: true).frame(maxWidth: 620, alignment: .leading).padding(.top, 1)
                    }
                }
            }
        }
    }

    /// The agent it's about, in the color of what happened. Without one, a mark of that color.
    @ViewBuilder private func mark(_ item: SummaryPage.Item, _ kind: SummaryPage.Kind, size: Double) -> some View {
        if let agent = item.agent {
            Button { state.openDefinition(of: agent) } label: { Glyph(agent, size: size, color: color(kind)).contentShape(.rect) }.buttonStyle(.plain).help("Open \(agent)").accessibilityLabel("Open \(agent)")
        } else {
            Group { if kind == .needsYou { Diamond().fill(Theme.ink) } else { Rectangle().fill(color(kind)) } }
                .frame(width: kind == .needsYou ? 14 : 10, height: kind == .needsYou ? 14 : 10).frame(width: size, height: size).accessibilityHidden(true)
        }
    }

    private func color(_ kind: SummaryPage.Kind) -> Color {
        switch kind {
        case .needsYou: Theme.ink
        case .finished: Theme.done
        case .failed: Theme.failed
        case .watching: Theme.ops
        case .other: Theme.text
        }
    }

    // MARK: Before the first one

    @ViewBuilder private var setUp: some View {
        if let routine {
            VStack(alignment: .leading, spacing: 12) {
                Text("\(cleanLine(routine.name)) writes it.").font(.fleet(15))
                if let ops { Button("Open routine") { state.open(routine: routine.name, of: ops.name) }.buttonStyle(FleetButton(look: .outline)).help("When it runs and what it’s told") }
            }
        } else {
            VStack(alignment: .leading, spacing: 14) {
                Text("Each morning it goes through what the agents finished, what failed and what needs you, and leaves a short summary here. If you haven’t read it two hours later, Fleet sends it to you.")
                    .font(.fleet(15)).lineSpacing(3).fixedSize(horizontal: false, vertical: true).frame(maxWidth: 600, alignment: .leading)
                if let ops {
                    Button("Set it up…") {
                        state.routineForms[ops.name] = RoutineForm(name: "summary", template: "daily-summary", schedule: Template.routines.first { $0.id == "daily-summary" }?.schedule ?? "")
                        state.overlay = .newRoutine(ops.name)
                    }
                    .buttonStyle(FleetButton(look: .solid)).disabled(store.offline != nil).help("Add the routine that writes it. You choose the time.")
                } else { Text("It needs an agent that’s set up as Ops.").font(.fleet(14)).foregroundStyle(Theme.muted) }
            }
        }
    }
}

/// Leads to the summary, and says whether there's something new in it.
struct SummaryButton: View {
    var store: Store
    var state: WindowState

    var body: some View {
        let isUnread = store.summary?.isUnread ?? false, on = state.page == .summary
        BarButton(title: "Summary", ink: on || isUnread ? Theme.text : Theme.muted) { state.toggle(.summary) } mark: {
            Image(systemName: "sun.horizon").font(.system(size: 13, weight: .medium)).foregroundStyle(on ? Theme.text : isUnread ? Theme.ops : Theme.muted)
                .overlay(alignment: .topTrailing) { if isUnread { Circle().fill(Theme.ops).frame(width: 7, height: 7).offset(x: 4, y: -3) } }
        }
        .tip(.summary, on ? "Close the daily summary" : "What happened in the last day").accessibilityAddTraits(on ? .isSelected : []).accessibilityValue(isUnread ? "Something new" : "")
    }
}

/// Leads from the title bar to a page about every agent.
struct BarButton<Mark: View>: View {
    var title: String
    var ink: Color
    var action: () -> Void
    @ViewBuilder var mark: Mark

    var body: some View {
        Button(action: action) {
            HStack(spacing: 7) {
                mark.accessibilityHidden(true)
                Text(title).font(.fleet(13, 560)).foregroundStyle(ink)
            }
            .padding(.horizontal, 6).frame(height: 26).contentShape(.rect)
        }
        .buttonStyle(.plain).lineLimit(1).fixedSize()
    }
}
