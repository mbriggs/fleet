#if os(macOS)
import FleetKit
import SwiftUI

extension View {
    /// Holds a small group of controls together.
    fileprivate func grouped() -> some View { frame(height: 34).background(Theme.text.opacity(0.05), in: .capsule) }
}

struct Masthead: View {
    var store: Store
    @Bindable var state: WindowState
    var now: Date
    var leading: Double
    /// Too narrow for the words on the switch.
    var isTight: Bool

    var body: some View {
        HStack(spacing: 8) {
            if !state.showsList {
                PaneButton(symbol: "sidebar.left", label: "Show sidebar (\(Shortcut.drawer.keys))", ink: Theme.muted) { state.showsList = true }.padding(.horizontal, 4).grouped().padding(.trailing, 8)
            }
            // The other pages are about every agent, so naming the one you came from would mislead.
            if !state.page.isFleetwide, let agent = state.lane { title(agent) }
            Spacer(minLength: 0)
            if !state.showsList, !store.snapshot.questions.isEmpty { badge }
            if store.loaded { pages }
            // They keep their places on pages without them, so the switch never moves.
            HStack(spacing: 2) {
                // Agents share some notes, so this stays without one.
                PaneButton(symbol: "note.text", label: "Notes (\(Shortcut.memory.keys))", ink: state.page == .memory ? Theme.text : Theme.muted) { state.toggle(.memory) }
                    .background(state.page == .memory ? Theme.text.opacity(0.1) : .clear, in: .capsule).accessibilityAddTraits(state.page == .memory ? .isSelected : []).disabled(!store.loaded)
                PaneButton(symbol: "rectangle.topthird.inset.filled", label: (state.showsTimeline ? "Hide timeline" : "Show timeline") + " (\(Shortcut.timeline.keys))",
                           ink: state.showsTimeline ? Theme.text : Theme.muted) { state.showsTimeline.toggle() }.disabled(!state.hasTimeline).opacity(state.hasTimeline ? 1 : 0.35)
            }
            .padding(.horizontal, 5).grouped()
        }
        .padding(.leading, leading).padding(.trailing, 12).frame(height: 52)
        .background { Theme.side.ignoresSafeArea() }
        .overlay(alignment: .bottom) { if state.page != .work || !state.showsTimeline { Theme.rule.frame(height: 1) } }
    }

    /// Where you are: at the threads, with the agents and notes behind them, or on a page about every agent.
    private var pages: some View {
        let ops = store.snapshot.agents.first(where: \.isOps)?.name
        let options: [Page] = [.work] + (store.summary != nil || ops != nil || state.page == .summary ? [.summary] : []) + [.spend] + (ops != nil || state.page == .ops ? [.ops] : [])
        return Segments(options: options, picked: state.page.isFleetwide ? state.page : .work, height: 28, hasGround: false) { state.choose($0) } label: { page, on in
            let isUnread = page == .summary && store.summary?.isUnread == true
            // Ops has no track of its own on the timeline, so this is where its trouble shows.
            let trouble = page == .ops ? ops.map { LaneState(store.snapshot, agent: $0, now: now) }.flatMap { $0.tone == .waiting || $0.tone == .failed ? $0 : nil } : nil
            HStack(spacing: 7) {
                if let trouble { ToneMark(tone: trouble.tone) }
                Group {
                    switch page {
                    case .summary: Image(systemName: "sun.horizon")
                    case .spend: Image(systemName: "chart.bar")
                    case .ops: Glyph(ops ?? "ops", size: 15, color: Theme.ops)
                    default: Image(systemName: "text.bubble")
                    }
                }
                .font(.system(size: 12, weight: .medium))
                .overlay(alignment: .topTrailing) { if isUnread { Circle().fill(Theme.ops).frame(width: 6, height: 6).offset(x: 4, y: -2) } }
                if !isTight { Text(name(page)) }
            }
            .padding(.horizontal, 11).accessibilityElement(children: .ignore).accessibilityLabel(name(page)).accessibilityValue(isUnread ? "Something new" : trouble?.text ?? "")
            .tip(shortcut(page), trouble.map { "Ops: " + $0.text } ?? about(page))
        }
        .padding(.horizontal, 4).grouped()
    }

    private func name(_ page: Page) -> String { page == .summary ? "Summary" : page == .spend ? "Spend" : page == .ops ? "Ops" : "Threads" }
    private func shortcut(_ page: Page) -> Shortcut { page == .summary ? .summary : page == .spend ? .spend : page == .ops ? .ops : .threads }
    private func about(_ page: Page) -> String { page == .summary ? "What happened in the last day" : page == .spend ? "What runs cost" : page == .ops ? "What Ops decided and did" : "The thread you were on" }

    private var badge: some View {
        Button { state.show(store.snapshot.items.first) } label: {
            Text(counted(store.snapshot.questions.count, "question", "questions")).font(.fleet(13, 640))
                .foregroundStyle(Theme.ink).padding(.horizontal, 10).frame(height: 26)
                .background(Theme.yellow, in: .capsule)
        }
        .buttonStyle(.plain).tip(.oldest, "Go to the oldest question").lineLimit(1).fixedSize()
    }

    /// The name opens the agent's own screen, and the arrow beside it switches agents.
    private func title(_ agent: String) -> some View {
        let now = LaneState(store.snapshot, agent: agent, now: now), on = state.page == .definition
        return HStack(spacing: 0) {
            Button { state.toggle(.definition) } label: {
                HStack(spacing: 10) {
                    Glyph(agent, size: 18, color: Theme.agent(agent, isOps: state.agent?.isOps == true))
                    Text(verbatim: agent).font(.fleet(15, 640)).foregroundStyle(Theme.text)
                    if !store.unsaved(of: agent).isEmpty { Circle().fill(Theme.now).frame(width: 7, height: 7).help("Unsaved changes").accessibilityLabel("Unsaved changes") }
                }
                .frame(height: 30).contentShape(.rect)
            }
            .buttonStyle(.plain).tip(.definition, "\(on ? "Close" : "Open") \(agent)").accessibilityAddTraits(on ? .isSelected : [])
            chooser(agent)
            if !isTight { condition(now).padding(.leading, 8) }
        }
        .lineLimit(1).fixedSize()
    }

    private func chooser(_ agent: String) -> some View {
        Menu {
            ForEach(store.snapshot.lanes, id: \.self) { name in
                Toggle(name, isOn: Binding { name == agent } set: { _ in state.turn(to: name) })
            }
            if let found = state.agent {
                Divider()
                Button("New Routine…") { state.overlay = .newRoutine(agent) }.tip(.newRoutine)
                Button(found.isHeld ? "Resume Schedules" : "Pause Schedules") { Task { await store.hold(!found.isHeld, of: agent) } }.tip(.hold)
                Divider()
                Button("Ops…") { state.toggleOps() }.tip(.ops)
                Button("New Agent…") { state.overlay = .newAgent }.tip(.newAgent)
            }
        } label: {
            Image(systemName: "chevron.down").font(.system(size: 9, weight: .bold)).foregroundStyle(Theme.muted).frame(width: 26, height: 30).contentShape(.rect)
        }
        .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).fixedSize()
        .help("Switch agent (\(Shortcut.previousAgent.keys) and \(Shortcut.nextAgent.keys))").accessibilityLabel("Switch agent")
    }

    /// Quieter than the name. The mark carries the urgency, so the words don't have to.
    private func condition(_ now: LaneState) -> some View {
        HStack(spacing: 7) {
            ToneMark(tone: now.tone)
            Text(now.text).font(.fleet(12, 420)).foregroundStyle(Theme.muted)
        }
    }
}

private struct ToneMark: View {
    var tone: LaneState.Tone

    @ViewBuilder var body: some View {
        switch tone {
        case .waiting: Diamond().fill(Theme.yellow).overlay { Diamond().stroke(Theme.text, lineWidth: 1) }.frame(width: 9, height: 9)
        case .active: Rectangle().fill(Theme.working).frame(width: 9, height: 5)
        case .failed: Rectangle().fill(Theme.failed).frame(width: 7, height: 7)
        case .quiet, .plain: EmptyView()
        }
    }
}

struct PaneButton: View {
    var symbol, label: String
    var ink: Color
    var action: () -> Void

    var body: some View {
        Button(action: action) {
            Image(systemName: symbol).font(.system(size: 14)).foregroundStyle(ink).frame(width: 28, height: 26).contentShape(.rect)
        }
        .buttonStyle(.plain).help(label).accessibilityLabel(label)
    }
}
#endif
