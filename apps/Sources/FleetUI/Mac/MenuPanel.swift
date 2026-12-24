#if os(macOS)
import FleetKit
import SwiftUI

/// The menu bar's short form: the oldest question, what else needs you, and a way into the window.
public struct MenuPanel: View {
    var store: Store
    var open: (Item?) -> Void
    var quit: () -> Void

    public init(store: Store, open: @escaping (Item?) -> Void, quit: @escaping () -> Void) {
        self.store = store
        self.open = open
        self.quit = quit
    }

    public var body: some View {
        TimelineView(.periodic(from: .now, by: 20)) { context in
            VStack(alignment: .leading, spacing: 0) {
                let others = store.snapshot.items.filter(\.needsYou).dropFirst(store.snapshot.questions.isEmpty ? 0 : 1)
                // Only this part scrolls, so Quit and Open Fleet stay on the screen.
                Capped(limit: 560) {
                    ScrollView {
                        VStack(alignment: .leading, spacing: 0) {
                            if let offline = store.offline {
                                NoticeRow(notice: Notice(text: offline, bad: true)).padding(16)
                            }
                            if let question = store.snapshot.questions.first { sheet(question, now: context.date) }
                            VStack(alignment: .leading, spacing: 0) {
                                ForEach(others.prefix(4)) { item in
                                    Button { open(item) } label: { ItemRow(item: item, now: context.date) }.buttonStyle(.plain)
                                        .overlay(alignment: .bottom) { Theme.rule.frame(height: 1).padding(.horizontal, 10) }
                                }
                                if others.isEmpty, store.snapshot.questions.isEmpty, store.loaded {
                                    Text("Nothing is waiting for you").font(.fleet(15, 620)).foregroundStyle(Theme.text).padding(10)
                                }
                            }
                            .padding(.horizontal, 6).padding(.top, 4)
                        }
                    }
                    .scrollBounceBehavior(.basedOnSize).scrollIndicators(.visible)
                }
                footer(more: max(others.count - 4, 0)).padding(.horizontal, 6).padding(.bottom, 4)
            }
        }
        .frame(width: 372).background(Theme.ground)
    }

    private func sheet(_ question: Question, now: Date) -> some View {
        VStack(alignment: .leading, spacing: 12) {
            HStack(spacing: 10) {
                Glyph(question.agentId ?? "fleet", size: 28, color: Theme.ink)
                VStack(alignment: .leading, spacing: 1) {
                    Text(question.agentId ?? "Fleet").font(.fleet(14, 660))
                    Text("Asked \(age(question.createdAt, now: now)) ago").font(.fleet(12))
                }
                Spacer()
                Button("Read more") { open(.question(question)) }.buttonStyle(FleetButton(look: .plain, ink: Theme.ink))
            }
            QuestionText(question: question, size: 15.5)
            AnswerControls(store: store, question: question, stacked: true)
        }
        .foregroundStyle(Theme.ink).padding(16).background(Theme.yellow).environment(\.colorScheme, .light)
    }

    private func footer(more: Int) -> some View {
        HStack(spacing: 14) {
            Text(more > 0 ? "\(more) more" : "\(store.snapshot.working) working").font(.fleet(12.5)).foregroundStyle(Theme.muted)
            Spacer()
            Button("Quit", action: quit).buttonStyle(FleetButton(look: .plain, ink: Theme.muted))
            Button("Open Fleet") { open(nil) }.buttonStyle(FleetButton(look: .plain))
        }
        .padding(.horizontal, 10).padding(.vertical, 11)
    }
}
#endif
