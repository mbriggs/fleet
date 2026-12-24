#if os(macOS)
import FleetKit
import SwiftUI

extension View {
    /// Glass for a small group of controls over the page.
    fileprivate func floating() -> some View { frame(height: 36).background(Theme.veil, in: .capsule).glassEffect(.regular, in: .capsule) }
}

struct Masthead: View {
    var store: Store
    @Bindable var state: WindowState
    var now: Date
    var leading: Double

    var body: some View {
        HStack(spacing: 8) {
            if !state.showsList {
                PaneButton(symbol: "sidebar.left", label: "Show threads (\(Shortcut.drawer.keys))", ink: Theme.muted) { state.showsList = true }.padding(.horizontal, 4).floating()
            }
            // These pages are about every agent, so naming the one you came from would mislead.
            if state.page != .ops, state.page != .summary, state.page != .spend {
                HStack(spacing: 10) {
                    if let agent = state.lane { title(agent) }
                    // Agents share some notes, so this stays without one.
                    if store.loaded {
                        PaneButton(symbol: "note.text", label: "Notes (\(Shortcut.memory.keys))", ink: state.page == .memory ? Theme.text : Theme.muted) { state.toggle(.memory) }
                            .accessibilityAddTraits(state.page == .memory ? .isSelected : [])
                    }
                }
                .padding(.leading, state.lane == nil ? 4 : 12).padding(.trailing, 6).floating()
            }
            Spacer(minLength: 0)
            if !state.showsList, !store.snapshot.questions.isEmpty { badge }
            // None of these is about the agent on the left, so they sit apart.
            if store.loaded {
                HStack(spacing: 6) {
                    if store.summary != nil || store.snapshot.agents.contains(where: \.isOps) { SummaryButton(store: store, state: state) }
                    let onSpend = state.page == .spend, ink = onSpend ? Theme.text : Theme.muted
                    BarButton(title: "Spend", ink: ink) { state.toggle(.spend) } mark: { Image(systemName: "chart.bar").font(.system(size: 12, weight: .medium)).foregroundStyle(ink) }
                        .tip(.spend, onSpend ? "Close spend" : "What runs cost").accessibilityAddTraits(onSpend ? .isSelected : [])
                    if let ops = store.snapshot.agents.first(where: \.isOps)?.name {
                        let on = state.page == .ops, now = LaneState(store.snapshot, agent: ops, now: now)
                        BarButton(title: "Ops", ink: on ? Theme.text : Theme.ops) { state.toggleOps() } mark: {
                            HStack(spacing: 7) {
                                // It has no track of its own on the timeline, so this is where its trouble shows.
                                if now.tone == .waiting || now.tone == .failed { ToneMark(tone: now.tone) }
                                Glyph(ops, size: 16, color: Theme.ops)
                            }
                        }
                        .tip(.ops, on ? "Close Ops" : now.tone == .waiting || now.tone == .failed ? "Ops: " + now.text : "What Ops decided and did").accessibilityAddTraits(on ? .isSelected : []).accessibilityValue(now.text)
                    }
                }
                .padding(.horizontal, 8).floating()
            }
            // Keeps its place on pages without a timeline, so the buttons beside it never move.
            PaneButton(symbol: "rectangle.topthird.inset.filled", label: (state.showsTimeline ? "Hide timeline" : "Show timeline") + " (\(Shortcut.timeline.keys))",
                       ink: state.showsTimeline ? Theme.text : Theme.muted) { state.showsTimeline.toggle() }.padding(.horizontal, 4).floating().shown(state.hasTimeline)
        }
        .padding(.leading, leading).padding(.trailing, 12).frame(height: 52)
    }

    private var badge: some View {
        Button { state.show(store.snapshot.items.first) } label: {
            Text(counted(store.snapshot.questions.count, "question", "questions")).font(.fleet(13, 640))
                .foregroundStyle(Theme.ink).padding(.horizontal, 10).frame(height: 26)
                // A plain background would stretch up behind the title bar.
                .background(Theme.yellow, ignoresSafeAreaEdges: [])
        }
        .buttonStyle(.plain).tip(.oldest, "Go to the oldest question").lineLimit(1).fixedSize()
    }

    /// The name opens the agent's own screen, and the arrow beside it switches agents.
    private func title(_ agent: String) -> some View {
        let now = LaneState(store.snapshot, agent: agent, now: now), on = state.page == .definition
        return HStack(spacing: 0) {
            Button { state.toggle(.definition) } label: {
                HStack(spacing: 10) {
                    Glyph(agent, size: 21, color: Theme.agent(agent, isOps: state.agent?.isOps == true))
                    Text(verbatim: agent).font(.fleet(15, 640)).foregroundStyle(Theme.text)
                    if !store.unsaved(of: agent).isEmpty { Circle().fill(Theme.now).frame(width: 7, height: 7).help("Unsaved changes").accessibilityLabel("Unsaved changes") }
                }
                .frame(height: 30).contentShape(.rect)
            }
            .buttonStyle(.plain).tip(.definition, "\(on ? "Close" : "Open") \(agent)").accessibilityAddTraits(on ? .isSelected : [])
            chooser(agent)
            condition(now).padding(.leading, 8)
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
