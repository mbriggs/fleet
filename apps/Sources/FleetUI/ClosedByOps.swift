import FleetKit
import SwiftUI

/// The threads Ops closed since you last heard of any, or since yesterday. Fleet keeps this list, so it doesn't rest on what Ops wrote.
struct ClosedByOps: View {
    var store: Store
    var state: WindowState

    var body: some View {
        if let closed = store.closing?.recent, !closed.isEmpty {
            VStack(alignment: .leading, spacing: 4) {
                SectionTitle("Closed by Ops")
                ForEach(closed) { row($0) }
            }
        }
    }

    private func row(_ entry: OpsEntry) -> some View {
        let agent = entry.agent ?? "", problem = store.problems[Store.correcting(entry.id)]
        return HStack(alignment: .top, spacing: 12) {
            Glyph(agent, size: 16, color: Theme.agent(agent)).padding(.top, 2)
            VStack(alignment: .leading, spacing: 3) {
                Button { if let thread = entry.thread { state.follow(thread: thread) { store.report($0, Store.correcting(entry.id)) } } } label: {
                    Text(verbatim: cleanLine(entry.target)).font(.fleet(14, 600)).multilineTextAlignment(.leading).contentShape(.rect)
                }
                .buttonStyle(.plain).help("Open this thread")
                Text(message(entry.reason, size: 13.5)).font(.fleet(13.5)).lineSpacing(3)
                if let evidence = entry.evidence, !evidence.isEmpty { Text(message(evidence, size: 12.5)).font(.fleet(12.5)).lineSpacing(2).foregroundStyle(Theme.muted) }
                if let problem { NoticeRow(notice: problem) }
            }
            .fixedSize(horizontal: false, vertical: true)
            Spacer(minLength: 8)
            VStack(alignment: .trailing, spacing: 4) {
                Text([dayName(entry.at), clock(entry.at)].filter { !$0.isEmpty }.joined(separator: " ")).font(.fleet(12.5)).foregroundStyle(Theme.muted).monospacedDigit()
                if entry.canUndo { UndoClosing(store: store, entry: entry) } else { Text("Undone").font(.fleet(13)).foregroundStyle(Theme.muted) }
            }
            .fixedSize()
        }
        .foregroundStyle(Theme.text).padding(.vertical, 8)
    }
}

struct UndoClosing: View {
    var store: Store
    var entry: OpsEntry
    /// Whether the shortcut would undo this one.
    var hasKey = false

    var body: some View {
        let what = "Reopen this thread and stop Ops closing more"
        Button("Undo") { Task { _ = await store.undoClosing(entry.id) } }
            .buttonStyle(FleetButton(look: .plain, ink: Theme.text)).disabled(store.offline != nil || store.working.contains(Store.correcting(entry.id)))
            .help(hasKey ? "\(what) (\(Shortcut.undoClosing.keys))" : what)
            .accessibilityLabel("Undo closing \(cleanLine(entry.target))")
    }
}

/// After an undo, Ops closes nothing until you say so.
struct ClosingStopped: View {
    var store: Store

    var body: some View {
        if let closing = store.closing, closing.level == "off", let id = closing.stoppedBy, id > 0 {
            Band(color: Theme.field) { Rectangle().strokeBorder(Theme.ops, lineWidth: 1.6).frame(width: 10, height: 10) } words: {
                Text("Ops has stopped closing threads").font(.fleet(14, 620))
                Text("You undid #\(id). Until you allow it again, Ops only makes suggestions.").font(.fleet(12.5))
                if let problem = store.problems[Store.closingKey] { NoticeRow(notice: problem) }
            } action: {
                HStack(spacing: 8) {
                    Button("Keep it off") { Task { _ = await store.letOpsClose(false, seen: closing) } }.help("Hide this and leave closing to you")
                    Button("Allow again") { Task { _ = await store.letOpsClose(true, seen: closing) } }.help("Let Ops dismiss low-risk threads by itself")
                }
                .buttonStyle(FleetButton(look: .outline)).disabled(store.offline != nil || store.working.contains(Store.closingKey))
            }
        }
    }
}
