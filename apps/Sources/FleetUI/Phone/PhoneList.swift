#if os(iOS)
import FleetKit
import SwiftUI

/// Everything open, what needs you first, and then the agents.
struct PhoneList: View {
    var store: Store
    @Bindable var state: WindowState
    var now: Date
    var host: String
    /// Whether what's open shows beside the list, and is marked in it.
    var marks: Bool
    @Binding var isLeaving: Bool

    var body: some View {
        let isSearching = !state.query.allSatisfy(\.isWhitespace)
        VStack(spacing: 0) {
            if let offline = store.offline, store.loaded { Offline(text: offline) }
            List {
                Group { if isSearching { results } else if store.loaded { everything } }
                    .listRowSeparator(.hidden).listRowBackground(Color.clear).listRowInsets(EdgeInsets(top: 0, leading: 10, bottom: 0, trailing: 10))
            }
            .listStyle(.plain).scrollContentBackground(.hidden).environment(\.defaultMinListRowHeight, 0)
            .overlay { if !store.loaded { starting } }
            .refreshable { await store.refresh() }
        }
        .background { Theme.ground.ignoresSafeArea() }
        .navigationTitle("Threads")
        .searchable(text: $state.query, prompt: "Search")
        .task(id: isSearching) { if isSearching { await store.loadPast() } }
        .toolbar {
            if marks {
                // These are about the list, so they stay with it when the rest moves to the page's side.
                PhoneMenu(store: store, state: state, host: host, isLeaving: $isLeaving)
                DefaultToolbarItem(kind: .search, placement: .bottomBar)
            } else {
                PhoneBar(store: store, state: state)
                PhoneMenu(store: store, state: state, host: host, isLeaving: $isLeaving)
                DefaultToolbarItem(kind: .search, placement: .bottomBar)
                ToolbarSpacer(.fixed, placement: .bottomBar)
                NewThreadItem(store: store, state: state)
            }
        }
    }

    @ViewBuilder private var starting: some View {
        if let offline = store.offline {
            ContentUnavailableView { Text(verbatim: offline).font(.fleet(19, 610, width: 92)) } description: {
                Text("Check that Tailscale is on and your Mac is awake. This connects by itself.").font(.fleet(14))
            }
        } else { ProgressView() }
    }

    // MARK: Lists

    @ViewBuilder private var everything: some View {
        let urgent = store.snapshot.items.filter(\.needsYou), others = store.snapshot.items.filter { !$0.needsYou }
        if state.hasFaults() {
            Button { state.overlay = .faults } label: {
                HStack(spacing: 8) {
                    Rectangle().fill(Theme.failed).frame(width: 9, height: 9).frame(width: 16)
                    Text("Fleet needs a look").font(.fleet(13.5, 580)).foregroundStyle(Theme.text)
                    Spacer(minLength: 0)
                }
                .padding(.horizontal, 10).frame(minHeight: 44).contentShape(.rect)
            }
            .buttonStyle(PhoneRow())
        }
        heading("Needs you").padding(.top, 4)
        if urgent.isEmpty { quiet("Nothing is waiting for you.") }
        ForEach(urgent) { row($0, "needs:") }
        if !store.snapshot.alerts.isEmpty {
            heading("Alerts")
            ForEach(store.snapshot.alerts) { alert($0) }
        }
        if !others.isEmpty {
            heading("Open threads")
            ForEach(others) { row($0, "rest:") }
        }
        if !store.snapshot.agents.isEmpty {
            heading("Agents")
            ForEach(store.snapshot.agents) { agent($0) }
        }
    }

    @ViewBuilder private var results: some View {
        let found = store.snapshot.matches(state.query, past: store.past ?? [])
        if found.isEmpty { quiet(store.past == nil && store.pastProblem == nil ? "Searching closed threads." : "No matches.").padding(.top, 12) }
        ForEach(found) { row($0, "found:") }
    }

    private func isOps(_ agent: String?) -> Bool { store.snapshot.isOps(agent) }

    private func row(_ item: Item, _ section: String) -> some View {
        Button { state.show(item) } label: {
            ItemRow(item: item, now: now, selected: marks && state.selected == item.id && !state.page.isFleetwide, isOps: isOps(item.agent)).clipShape(.rect(cornerRadius: 10))
        }
        .buttonStyle(PhoneRow()).id(section + item.id)
    }

    private func alert(_ alert: Trouble) -> some View {
        Button {
            state.open(alert)
        } label: {
            HStack(alignment: .top, spacing: 8) {
                Glyph(alert.agent, size: 16, color: Theme.agent(alert.agent, isOps: isOps(alert.agent))).padding(.top, 1).accessibilityHidden(true)
                VStack(alignment: .leading, spacing: 3) {
                    Text(verbatim: alert.title).font(.fleet(13.5, 500)).foregroundStyle(Theme.text).lineLimit(2)
                    HStack(spacing: 5) {
                        Rectangle().stroke(Theme.failed, lineWidth: 1.5).frame(width: 8, height: 8).accessibilityHidden(true)
                        Text(verbatim: alert.agent).lineLimit(1)
                        Spacer(minLength: 0)
                        if let at = alert.at { Text(age(at, now: now)).fixedSize() }
                    }
                    .font(.fleet(12)).foregroundStyle(Theme.muted)
                }
            }
            .multilineTextAlignment(.leading).padding(.vertical, 9).padding(.horizontal, 10).contentShape(.rect)
        }
        .buttonStyle(PhoneRow())
    }

    private func agent(_ agent: Agent) -> some View {
        let state = LaneState(store.snapshot, agent: agent.name, now: now)
        return Button { self.state.start(at: .definition, of: agent.name) } label: {
            HStack(spacing: 10) {
                Glyph(agent.name, size: 18, color: Theme.agent(agent.name, isOps: agent.isOps))
                Text(verbatim: agent.name).font(.fleet(13.5, 500)).foregroundStyle(Theme.text)
                Spacer(minLength: 8)
                Text(state.text).font(.fleet(12)).foregroundStyle(state.tone == .failed ? Theme.failed : Theme.muted)
            }
            .lineLimit(1).padding(.horizontal, 10).frame(minHeight: 44).contentShape(.rect)
        }
        .buttonStyle(PhoneRow())
    }

    private func heading(_ title: String) -> some View {
        Text(title).font(.fleet(13, 640)).foregroundStyle(Theme.text).padding(.horizontal, 10).padding(.top, 20).padding(.bottom, 4).accessibilityAddTraits(.isHeader)
    }

    private func quiet(_ text: String) -> some View { Text(text).font(.fleet(13)).foregroundStyle(Theme.muted).padding(.horizontal, 10).padding(.vertical, 6) }
}

/// Where you can go from anywhere. It's on the right, or along the top while the phone is open and upright, because iOS puts it there for whichever page has it.
struct PhoneBar: ToolbarContent {
    var store: Store
    var state: WindowState
    /// The page it's on, where that shows beside the list.
    var page: Page?

    var body: some ToolbarContent {
        ToolbarItemGroup(placement: .topBarTrailing) {
            if store.loaded {
                let isUnread = store.summary?.isUnread == true
                place("Summary", "sun.horizon", .summary, isUnread ? Theme.ops : Theme.text).accessibilityValue(isUnread ? "Something new" : "")
                place("Monitor", "waveform.path.ecg.rectangle", .monitor, Theme.text)
                if store.snapshot.agents.contains(where: \.isOps) { place("Ops", "eye", .ops, Theme.ops) }
                place("Spend", "chart.bar", .spend, Theme.text)
            }
        }
    }

    private func place(_ name: String, _ symbol: String, _ page: Page, _ tint: Color) -> some View {
        let isHere = self.page == page
        return Button { state.start(at: page) } label: { Label(name, systemImage: symbol).symbolVariant(isHere ? .fill : .none) }.tint(tint).accessibilityAddTraits(isHere ? .isSelected : [])
    }
}

/// What you seldom need. iOS shows only one of these for each pane, so it can't share one with a page's own.
struct PhoneMenu: ToolbarContent {
    var store: Store
    var state: WindowState
    var host: String
    @Binding var isLeaving: Bool

    var body: some ToolbarContent {
        ToolbarOverflowMenu {
            if store.loaded { Button("New Agent…", systemImage: "plus") { state.overlay = .newAgent }.disabled(store.offline != nil) }
            Button("Disconnect from \(host)…", systemImage: "iphone.slash", role: .destructive) { isLeaving = true }
        }
    }
}

struct NewThreadItem: ToolbarContent {
    var store: Store
    var state: WindowState

    var body: some ToolbarContent {
        ToolbarItem(placement: .bottomBar) {
            Button { state.overlay = .newThread } label: { Label("New thread", systemImage: "square.and.pencil") }.tint(Theme.text).disabled(!store.loaded)
        }
        .visibilityPriority(.high)
    }
}

private struct PhoneRow: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label.background(Theme.text.opacity(configuration.isPressed ? 0.07 : 0), in: .rect(cornerRadius: 10))
    }
}
#endif
