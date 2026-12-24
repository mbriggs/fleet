#if os(macOS)
import FleetKit
import SwiftUI

struct SearchView: View {
    var store: Store
    @Bindable var state: WindowState
    @State private var cursor = 0
    @State private var notes: [String] = []

    /// Agents, routines and notes come up only by name, so typing stays quick.
    private enum Found: Identifiable {
        case item(Item), agent(String), routine(String, String), note(String), inside(String)
        var id: String {
            switch self {
            case .item(let item): item.id
            case .agent(let name): "agent:" + name
            case .routine(let name, let agent): "routine:" + agent + ":" + name
            case .note(let path): "note:" + path
            case .inside: "inside"
            }
        }
    }

    private var found: [Found] {
        let items = store.snapshot.matches(state.query, past: store.past ?? []).map(Found.item)
        let words = state.query.lowercased().split(whereSeparator: \.isWhitespace)
        guard !words.isEmpty else { return items }
        func fits(_ name: String) -> Bool { let name = name.lowercased(); return words.allSatisfy { name.contains($0) } }
        let agents = store.snapshot.lanes.filter(fits).map(Found.agent)
        let routines = store.snapshot.agents.flatMap { agent in (agent.routines ?? []).filter { fits($0.name) }.map { Found.routine($0.name, agent.name) } }
        return agents + routines + items + notes.filter(fits).prefix(8).map(Found.note) + [.inside(state.query)]
    }
    @FocusState private var focused: Bool

    var body: some View {
        let found = found
        ZStack(alignment: .top) {
            Color.black.opacity(0.35).contentShape(.rect).onTapGesture(perform: close).accessibilityHidden(true)
            VStack(spacing: 0) {
                HStack(spacing: 12) {
                    TextField(text: $state.query) { Text("Threads, agents, routines and notes").foregroundStyle(Theme.muted) }
                        .textFieldStyle(.plain).font(.fleet(18)).foregroundStyle(Theme.text).focused($focused)
                        .onKeyPress(.downArrow) { cursor = min(cursor + 1, max(found.count - 1, 0)); return .handled }
                        .onKeyPress(.upArrow) { cursor = max(cursor - 1, 0); return .handled }
                        .onKeyPress(.escape) { close(); return .handled }
                        .onSubmit { if found.indices.contains(cursor) { open(found[cursor]) } }
                    Button("Close", action: close).buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).keyboardShortcut(.cancelAction).help("Close (Esc)")
                }
                .padding(16)
                Theme.rule.frame(height: 1)
                ScrollViewReader { scroll in
                    Capped(limit: 380) {
                        ScrollView {
                            LazyVStack(spacing: 0) {
                                ForEach(Array(found.enumerated()), id: \.element.id) { index, one in
                                    Button { open(one) } label: { row(one, on: index == cursor) }.buttonStyle(.plain)
                                }
                                if found.isEmpty {
                                    Text("Nothing is open.").font(.fleet(13.5)).foregroundStyle(Theme.muted).padding(20)
                                }
                            }
                            .padding(6)
                        }
                    }
                    .onChange(of: cursor) { if found.indices.contains(cursor) { scroll.scrollTo(found[cursor].id) } }
                }
            }
            .frame(maxWidth: 560)
            .background(Theme.ground, in: .rect(cornerRadius: 10)).clipShape(.rect(cornerRadius: 10))
            .shadow(color: .black.opacity(0.3), radius: 24, y: 10).padding(.top, 72)
            .accessibilityAddTraits(.isModal)
        }
        .onAppear { focused = true }
        .task { await store.loadPast() }
        .task { notes = await store.notePaths() }
        .onChange(of: state.query) { cursor = 0 }
    }

    @ViewBuilder private func row(_ found: Found, on: Bool) -> some View {
        switch found {
        case .item(let item): ItemRow(item: item, now: .now, selected: on)
        case .agent(let name): place(name, "Agent", on)
        case .routine(let name, let agent): place(name, agent + ", routine", on)
        case .note(let path): place(path, "Notes", on)
        case .inside(let words): place("Search inside notes for “\(words)”", nil, on)
        }
    }

    private func place(_ name: String, _ kind: String?, _ on: Bool) -> some View {
        VStack(alignment: .leading, spacing: 3) {
            Text(verbatim: cleanLine(name)).font(.fleet(13.5, 440)).foregroundStyle(Theme.text).lineLimit(1).truncationMode(.middle)
            if let kind { Text(verbatim: cleanLine(kind)).font(.fleet(12)).foregroundStyle(Theme.muted).lineLimit(1) }
        }
        .padding(.leading, 34).padding(.trailing, 10).padding(.vertical, 9).frame(maxWidth: .infinity, alignment: .leading)
        .background(on ? Theme.selected : .clear).contentShape(.rect).accessibilityElement(children: .combine).accessibilityAddTraits(on ? .isSelected : [])
    }

    private func open(_ found: Found) {
        let words = state.query
        close()
        switch found {
        case .item(let item):
            state.show(item)
        case .agent(let name):
            state.openDefinition(of: name)
        case .routine(let name, let agent): state.open(routine: name, of: agent)
        case .note(let path): state.open(note: path)
        case .inside:
            state.visit(.memory)
            state.memoryQuery = words
        }
    }

    private func close() {
        state.overlay = nil
        state.query = ""
    }
}
#endif
