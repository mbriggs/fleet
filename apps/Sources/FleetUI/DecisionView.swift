import FleetKit
import SwiftUI

/// The answers to a question, or the Undo that replaces them until the answer is sent.
struct AnswerControls: View {
    var store: Store
    var question: Question
    var stacked = false
    var shortcuts = true
    var focus = Binding.constant(false)
    var onFocus: () -> Void = {}
    @State private var settled = true
    @State private var swaps = 0

    private var id: String { Item.question(question).id }

    var body: some View {
        @Bindable var store = store
        VStack(alignment: .leading, spacing: stacked ? 6 : 14) {
            if let pending = store.pending[id] {
                PendingRow(store: store, id: id, pending: pending)
            } else {
                Group {
                    if !question.options.isEmpty {
                        let list = stacked ? AnyLayout(VStackLayout(alignment: .leading, spacing: 6)) : AnyLayout(Wrap())
                        list {
                            ForEach(Array(question.options.enumerated()), id: \.offset) { index, option in answer(index, option) }
                        }
                    }
                    field($store.drafts[default: id])
                }
                .disabled(store.offline != nil || !settled || closed)
            }
            if let notice = store.notices[id] { NoticeRow(notice: notice, ink: Theme.ink) }
        }
        // Answering moves the next question into this spot, where a double click would land on it.
        .onChange(of: question.id) {
            settled = false
            swaps += 1
            let mine = swaps
            Task {
                try? await Task.sleep(for: .milliseconds(500))
                if swaps == mine { settled = true }
            }
        }
    }

    private var closed: Bool { !store.snapshot.questions.contains { $0.id == question.id } }

    @ViewBuilder private func answer(_ index: Int, _ option: String) -> some View {
        let button = Button {
            store.decide(Decision(item: .question(question), action: .answer(option)))
        } label: {
            HStack(spacing: 10) {
                Text(verbatim: clean(option)).frame(maxWidth: stacked ? .infinity : nil, alignment: .leading)
                if index < 9 { Keys("⌘\(index + 1)") }
            }
        }
        .buttonStyle(FleetButton(look: index == 0 ? .solid : .outline, ink: Theme.ink, ground: Theme.paper, stretch: stacked))
        if shortcuts, index < 9 {
            button.keyboardShortcut(KeyEquivalent(Character("\(index + 1)")), modifiers: .command).help("Send this answer (⌘\(index + 1))")
        } else {
            button
        }
    }

    private func field(_ text: Binding<String>) -> some View {
        Composer(prompt: question.options.isEmpty ? "Write your answer" : "Or write your own answer", text: text, onPaper: true, focus: focus, onFocus: onFocus) {
            let answer = text.wrappedValue.trimmingCharacters(in: .whitespacesAndNewlines)
            store.decide(Decision(item: .question(question), action: .answer(answer), typed: true))
            if store.pending[id] != nil { text.wrappedValue = "" }
        }
        .help("Write your own answer" + (shortcuts ? " (\(Shortcut.ownAnswer.keys))" : ""))
    }
}

/// Counts down to sending. After that the choice can't be taken back.
struct PendingRow: View {
    var store: Store
    var id: String
    var pending: Pending
    @Environment(\.accessibilityReduceMotion) private var still

    var body: some View {
        HStack(spacing: 14) {
            VStack(alignment: .leading, spacing: 7) {
                Text(pending.sending ? "Sending" : "Sending in a moment").font(.fleet(12.5))
                Text(verbatim: clean(pending.decision.text)).font(.fleet(15, 640)).lineLimit(3)
            }
            Spacer(minLength: 0)
            if !pending.sending {
                Button { store.undo(id) } label: {
                    HStack(spacing: 10) { Text("Undo"); Keys("⌘Z") }
                }
                .buttonStyle(FleetButton(look: .solid, ink: Theme.ink, ground: Theme.paper))
                // Also here, because the menu bar panel can be open while Fleet's own menus aren't.
                .keyboardShortcut("z").tip(.undo, "Take this back before it’s sent")
            }
        }
        .padding(.vertical, 10)
        .overlay(alignment: .bottomLeading) {
            if !pending.sending, !still {
                Countdown(end: pending.sendsAt, total: Store.undoSeconds, color: Theme.ink)
            }
        }
        .frame(maxWidth: 760)
        .foregroundStyle(Theme.ink)
        .accessibilityElement(children: .contain)
    }
}

struct NoticeRow: View {
    var notice: Notice
    var ink = Theme.text

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            if notice.bad { Rectangle().fill(ink).frame(width: 9, height: 9) }
            Text(verbatim: notice.text).font(.fleet(13, 560)).fixedSize(horizontal: false, vertical: true)
        }
        .foregroundStyle(ink)
    }
}

/// Return sends, and Shift-Return or Option-Return adds a line.
struct Composer: View {
    var prompt: String
    @Binding var text: String
    var onPaper = false
    var busy = false
    /// Set to true to move the keyboard here, even before this field shows.
    var focus = Binding.constant(false)
    var onFocus: () -> Void = {}
    var submit: () -> Void
    @FocusState private var focused: Bool
    #if os(macOS)
    private static let beside = 8.0
    #else
    // It's as tall as a finger there, which already fills the row.
    private static let beside = -4.0
    #endif

    var body: some View {
        HStack(alignment: .bottom, spacing: 8) {
            TextField(text: $text, axis: .vertical) {
                Text(prompt).foregroundStyle(onPaper ? Color(hex: 0x5A5B53) : Theme.muted)
            }
            .textFieldStyle(.plain)
            .font(.fleet(14))
            .foregroundStyle(onPaper ? Theme.ink : Theme.text)
            .lineLimit(1...8)
            .focused($focused)
            .onKeyPress(.return, phases: .down) { press in
                guard press.modifiers.isDisjoint(with: [.shift, .option]) else { return .ignored }
                send()
                return .handled
            }
            .onKeyPress(.escape) { focused = false; return .handled }
            .padding(.vertical, 8)
            if !blank {
                Button("Send", action: send)
                    .buttonStyle(FleetButton(look: .plain, ink: onPaper ? Theme.ink : Theme.text))
                    .disabled(busy).padding(.vertical, Self.beside).help("Send (↩)")
            }
        }
        .padding(.horizontal, 12)
        .background(onPaper ? .white : Theme.raised, in: .rect(cornerRadius: 4))
        .overlay {
            RoundedRectangle(cornerRadius: 4)
                .strokeBorder(focused ? (onPaper ? Theme.ink : Theme.accent) : (onPaper ? Color(hex: 0xC9C8BE) : Theme.rule), lineWidth: focused ? 1.6 : 1)
        }
        .frame(maxWidth: 760)
        .onChange(of: focus.wrappedValue, initial: true) { _, wanted in
            guard wanted else { return }
            focused = true
            focus.wrappedValue = false
        }
        .onChange(of: focused) { if focused { onFocus() } }
    }

    private var blank: Bool { text.allSatisfy(\.isWhitespace) }
    private func send() { if !blank, !busy { submit() } }
}

extension Dictionary where Key == String, Value == String {
    /// Reads a missing draft as empty, and drops one that was cleared.
    subscript(default key: String) -> String {
        get { self[key] ?? "" }
        set { self[key] = newValue.isEmpty ? nil : newValue }
    }
}

struct QuestionText: View {
    var question: Question
    var size: Double

    var body: some View {
        // As it was written, since you may be approving a command in it. A long one only gets room between sentences.
        let isLong = question.body.count > 260
        Text(verbatim: clean(question.body).components(separatedBy: "\n").flatMap { Block.paragraphs($0).joined(separator: "\n\n").components(separatedBy: "\n") }.joined(separator: "\n"))
            .font(isLong ? .fleet(min(size, 15.5), 500) : .fleet(size, 610, width: 92)).lineSpacing(isLong ? 5 : size / 7)
            .textSelection(.enabled)
            .frame(maxWidth: .infinity, alignment: .leading)
            .fixedSize(horizontal: false, vertical: true)
    }
}

/// A question, on the yellow that means something waits for you.
struct QuestionSheet: View {
    var store: Store
    var question: Question
    var now: Date
    var shortcuts = true
    var focus = Binding.constant(false)
    var onFocus: () -> Void = {}
    var limit = Double.infinity
    /// One answer to a line, as wide as the sheet.
    var stacked = false

    var body: some View {
        Capped(limit: limit) { ScrollView { sheet }.scrollBounceBehavior(.basedOnSize).scrollIndicators(.visible) }
            #if os(macOS)
            .background(Theme.yellow, in: .rect(cornerRadius: 10)).clipShape(.rect(cornerRadius: 10))
            // Set in, with what it says still in line with the page.
            .padding(.horizontal, Measure.edge - 12).padding(.bottom, 4)
            #else
            .background(Theme.yellow)
            #endif
            .environment(\.colorScheme, .light)
    }

    private var sheet: some View {
        HStack(alignment: .top, spacing: 16) {
            #if os(macOS)
            Diamond().fill(Theme.ink).frame(width: 14, height: 14).frame(width: Measure.mark, height: 25).accessibilityHidden(true)
            #endif
            VStack(alignment: .leading, spacing: 14) {
                VStack(alignment: .leading, spacing: 5) {
                    QuestionText(question: question, size: 19).frame(maxWidth: 760, alignment: .leading)
                    Text("Asked \(age(question.createdAt, now: now)) ago" + place).font(.fleet(12.5))
                }
                if !store.snapshot.questions.contains(where: { $0.id == question.id }) {
                    Text("This was answered or closed somewhere else.").font(.fleet(14, 600))
                    if let notice = store.notices[Item.question(question).id] { NoticeRow(notice: notice, ink: Theme.ink) }
                } else {
                    AnswerControls(store: store, question: question, stacked: stacked, shortcuts: shortcuts, focus: focus, onFocus: onFocus)
                }
            }
            Spacer(minLength: 0)
        }
        .foregroundStyle(Theme.ink)
        #if os(macOS)
        .padding(.vertical, 18).padding(.horizontal, 12)
        #else
        .padding(.vertical, 18).padding(.horizontal, Measure.edge)
        #endif
    }

    private var place: String {
        let all = store.snapshot.questions
        guard all.count > 1, let at = all.firstIndex(where: { $0.id == question.id }) else { return "" }
        return ", \(at + 1) of \(all.count) questions"
    }
}
