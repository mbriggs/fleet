#if os(macOS)
import FleetKit
import SwiftUI

/// Everything open, down the full height of the window.
struct Drawer: View {
    static let width = 280.0
    var store: Store
    var state: WindowState
    var now: Date
    @State private var hovered: String?

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: 4) {
                Spacer()
                PaneButton(symbol: "square.and.pencil", label: "New thread (\(Shortcut.newThread.keys))", ink: Theme.text) { state.overlay = .newThread }
                PaneButton(symbol: "sidebar.left", label: "Hide sidebar (\(Shortcut.drawer.keys))", ink: Theme.muted) { state.showsList = false }
            }
            .padding(.trailing, 8).frame(height: 52)
            Button { state.overlay = .search } label: {
                HStack(spacing: 8) {
                    Image(systemName: "magnifyingglass").font(.system(size: 11))
                    Text("Search").font(.fleet(13))
                    Spacer(minLength: 0)
                    Text("⌘K").font(.time(11)).accessibilityHidden(true)
                }
                .foregroundStyle(Theme.muted).padding(.horizontal, 10).frame(height: 30)
                .background(Theme.text.opacity(0.06), in: .rect(cornerRadius: 6)).contentShape(.rect)
            }
            .buttonStyle(.plain).tip(.search).padding(.horizontal, 12)
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 1) {
                    let urgent = store.snapshot.items.filter(\.needsYou), others = store.snapshot.items.filter { !$0.needsYou }
                    let rest = others.filter(state.threadFilter.keeps)
                    heading("Needs you").padding(.top, 18)
                    if urgent.isEmpty { Text("Nothing is waiting for you.").font(.fleet(13)).foregroundStyle(Theme.muted).padding(.horizontal, 10) }
                    ForEach(urgent) { row($0) }
                    if !store.snapshot.alerts.isEmpty {
                        heading("Alerts").padding(.top, 22)
                        ForEach(store.snapshot.alerts) { alert($0) }
                    }
                    if !others.isEmpty || state.showsClosed || state.threadFilter.isOn {
                        HStack(alignment: .firstTextBaseline) { heading("Open threads"); Spacer(minLength: 0); filter }.padding(.top, 22)
                        ForEach(rest) { row($0) }
                        if rest.isEmpty { quiet(others.isEmpty ? "None." : "None match.") }
                    }
                    closed
                }
                .padding(.horizontal, 8).padding(.bottom, 14)
            }
            .scrollBounceBehavior(.basedOnSize)
        }
        .frame(width: Self.width)
        .overlay(alignment: .trailing) { Theme.text.opacity(0.1).frame(width: 1).ignoresSafeArea() }
    }

    private func quiet(_ text: String) -> some View { Text(text).font(.fleet(13)).foregroundStyle(Theme.muted).padding(.horizontal, 10) }

    private var filter: some View {
        @Bindable var state = state
        return Menu {
            Picker("Show", selection: $state.threadFilter.kind) { ForEach(ThreadFilter.Kind.allCases, id: \.self) { Text($0.rawValue).tag($0) } }.pickerStyle(.inline)
            Picker("Agent", selection: $state.threadFilter.agent) {
                Text("Every agent").tag(String?.none)
                ForEach(store.snapshot.lanes, id: \.self) { Text($0).tag(Optional($0)) }
            }
            .pickerStyle(.inline)
        } label: {
            HStack(spacing: 5) {
                if state.threadFilter.isOn { Text(state.threadFilter.name).font(.fleet(12)).lineLimit(1) }
                Image(systemName: "line.3.horizontal.decrease").font(.system(size: 11, weight: .medium))
            }
            .foregroundStyle(state.threadFilter.isOn ? Theme.text : Theme.muted).padding(.trailing, 10).contentShape(.rect)
        }
        .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).fixedSize()
        .help("Filter threads (\(Shortcut.onlyAgent.keys) for this agent’s)").accessibilityLabel("Filter threads, \(state.threadFilter.isOn ? state.threadFilter.name : "showing all")")
    }

    @ViewBuilder private var closed: some View {
        Button { state.showsClosed.toggle() } label: {
            HStack(spacing: 6) {
                Text("Closed threads").font(.fleet(12, 600))
                Image(systemName: "chevron.right").font(.system(size: 8, weight: .bold)).rotationEffect(.degrees(state.showsClosed ? 90 : 0)).accessibilityHidden(true)
            }
            .foregroundStyle(state.showsClosed ? Theme.text : Theme.muted).padding(.horizontal, 10).padding(.vertical, 5).contentShape(.rect)
        }
        .buttonStyle(.plain).padding(.top, 18).tip(.closed, state.showsClosed ? "Hide closed threads" : "Show closed threads").accessibilityAddTraits(.isHeader).accessibilityValue(state.showsClosed ? "Shown" : "Hidden")
        if state.showsClosed {
            let past = (store.past ?? []).map(Item.thread).filter(state.threadFilter.keeps)
            Group {
                ForEach(past) { row($0) }
                if let problem = store.pastProblem { quiet(problem) } else if store.past == nil { quiet("Loading.") } else if past.isEmpty { quiet(state.threadFilter.isOn ? "None match." : "None.") }
                if store.pastIsPartial { quiet("Older threads aren’t listed.").padding(.top, 6) }
            }
            .task(id: store.snapshot.threads) { await store.loadPast() }
        }
    }

    private func isOps(_ agent: String?) -> Bool { store.snapshot.isOps(agent) }

    private func alert(_ alert: Trouble) -> some View {
        Button { state.open(alert) } label: {
            HStack(alignment: .top, spacing: 9) {
                Glyph(alert.agent, size: 16, color: Theme.agent(alert.agent, isOps: isOps(alert.agent))).padding(.top, 1).accessibilityHidden(true)
                VStack(alignment: .leading, spacing: 3) {
                    Text(verbatim: alert.title).font(.fleet(13.5, 500)).foregroundStyle(Theme.text).lineLimit(2)
                    HStack(spacing: 8) {
                        HStack(spacing: 6) { Rectangle().stroke(Theme.failed, lineWidth: 1.5).frame(width: 8, height: 8).accessibilityHidden(true); Text(verbatim: alert.agent).lineLimit(1) }
                        Spacer(minLength: 0)
                        if let at = alert.at { Text(age(at, now: now)).fixedSize() }
                    }
                    .font(.fleet(12)).foregroundStyle(Theme.muted)
                }
            }
            .multilineTextAlignment(.leading).padding(.vertical, 9).padding(.horizontal, 10).contentShape(.rect)
        }
        .buttonStyle(.plain).background(hovered == alert.id ? Theme.text.opacity(0.04) : .clear).clipShape(.rect(cornerRadius: 6))
        .help("Open this alert" + (store.snapshot.alerts.first?.id == alert.id ? " (\(Shortcut.alert.keys))" : ""))
        .onHover { if $0 { hovered = alert.id } else if hovered == alert.id { hovered = nil } }
    }

    private func heading(_ title: String) -> some View {
        Text(title).font(.fleet(12, 600)).foregroundStyle(Theme.muted).padding(.horizontal, 10).padding(.bottom, 4)
            .accessibilityAddTraits(.isHeader)
    }

    private func row(_ item: Item) -> some View {
        Button { state.show(item) } label: { ItemRow(item: item, now: now, selected: state.selected == item.id && !state.page.isFleetwide, isOps: isOps(item.agent)) }
            // A row that moves between sections would otherwise keep showing what it said in the first.
            .buttonStyle(.plain).id((item.needsYou ? "needs:" : "rest:") + item.id)
            .background(hovered == item.id ? Theme.text.opacity(0.04) : .clear)
            .clipShape(.rect(cornerRadius: 6))
            .onHover { if $0 { hovered = item.id } else if hovered == item.id { hovered = nil } }
    }
}
#endif
