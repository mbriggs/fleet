import FleetKit
import SwiftUI

/// Starts an agent on something new. It says who will do it, where and how before you start it.
struct NewThread: View {
    var store: Store
    @Bindable var state: WindowState
    @FocusState private var focused: Bool
    #if os(macOS)
    private static let inset = 9.0, tall = 150.0
    #else
    // It has an inset of its own there, and the button below has to stay clear of the keyboard.
    private static let inset = 1.0, tall = 100.0
    #endif

    private var agent: Agent? { store.snapshot.agents.first { $0.name == state.newAgent } ?? store.snapshot.agents.first { $0.name == state.lane } ?? store.snapshot.agents.first }

    var body: some View {
        @Bindable var store = store
        let busy = store.working.contains(Store.newThread)
        let text = store.drafts[default: Store.newThread]
        let chats = agent.map { $0.repoPath == nil && state.ongoing } ?? false
        Overlay(title: chats ? "Message \(agent?.name ?? "")" : "New thread", width: 620, close: { state.overlay = nil }) {
            if let agent {
                VStack(alignment: .leading, spacing: 14) {
                    HStack(spacing: 14) {
                        Menu {
                            ForEach(store.snapshot.agents) { other in
                                Toggle(other.name, isOn: Binding { other.name == agent.name } set: { _ in state.newAgent = other.name })
                            }
                        } label: {
                            HStack(spacing: 9) {
                                Glyph(agent.name, size: 21, color: Theme.agent(agent.name))
                                Text(verbatim: agent.name).font(.fleet(15, 660)).foregroundStyle(Theme.text)
                                Image(systemName: "chevron.down").font(.system(size: 9, weight: .semibold)).foregroundStyle(Theme.muted)
                            }
                            .contentShape(.rect)
                        }
                        .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).fixedSize().accessibilityLabel("Agent, \(agent.name)")
                        Spacer()
                        if agent.repoPath == nil { Choices(all: [false, true], picked: $state.ongoing) { $0 ? "Ongoing chat" : "New thread" } }
                    }
                    TextEditor(text: $store.drafts[default: Store.newThread])
                        .font(.fleet(14)).foregroundStyle(Theme.text).scrollContentBackground(.hidden).focused($focused)
                        .padding(.horizontal, 7).padding(.vertical, Self.inset).frame(height: Self.tall)
                        .overlay(alignment: .topLeading) {
                            if text.isEmpty {
                                Text("What should \(agent.name) do?").font(.fleet(14)).foregroundStyle(Theme.muted).padding(.leading, 12).padding(.top, 9)
                                    .allowsHitTesting(false).accessibilityHidden(true)
                            }
                        }
                        .background(Theme.raised, in: .rect(cornerRadius: 4))
                        .overlay { RoundedRectangle(cornerRadius: 4).strokeBorder(focused ? Theme.text : Theme.rule, lineWidth: focused ? 1.6 : 1) }
                        .accessibilityLabel("What should \(agent.name) do?")
                    if !chats { Field("Title, if you want one", text: $state.newTitle) }
                    if let notice = store.problems[Store.newThread] { NoticeRow(notice: notice) }
                    HStack(alignment: .firstTextBaseline, spacing: 14) {
                        Text(verbatim: plan(agent)).font(.fleet(12.5)).foregroundStyle(Theme.muted).fixedSize(horizontal: false, vertical: true)
                        Spacer(minLength: 0)
                        SubmitButton(state: state, verb: chats ? (busy ? "Sending" : "Send") : busy ? "Starting" : "Start \(agent.name)", ready: !busy && store.offline == nil && !text.allSatisfy(\.isWhitespace), action: start)
                    }
                }
                .padding(20)
            } else {
                VStack(alignment: .leading, spacing: 14) {
                    Text("There are no agents yet.").font(.fleet(14)).foregroundStyle(Theme.muted)
                    Button("New agent") { state.overlay = .newAgent }.buttonStyle(FleetButton(look: .solid)).tip(.newAgent)
                }
                .padding(20)
            }
        }
        .onAppear {
            focused = true
            state.composition += 1
            // An unfinished draft keeps the agent it was written for.
            if text.allSatisfy(\.isWhitespace) { state.newAgent = nil }
        }
    }

    private func plan(_ agent: Agent) -> String {
        guard let repo = agent.repoPath else { return state.ongoing ? "Adds to your ongoing chat with \(cleanLine(agent.name))." : "\(cleanLine(agent.name)) has no repository." }
        let place = "in " + cleanLine((repo as NSString).abbreviatingWithTildeInPath)
        switch agent.handoffDefault {
        case .ask: return "Answers \(place) without changing anything."
        case .design: return "Agrees a plan with you before working \(place)."
        case .send, nil: break
        }
        let end = switch agent.delivery {
        case "pr": ", then opens a pull request"
        case "main": ", then merges to main"
        case "report": ", then reports back"
        default: ""
        }
        return "Works \(place)\(end)."
    }

    private func start() { if let agent { Task { await state.start(agent) } } }
}

extension WindowState {
    /// Starts a thread from the New thread form and opens it, unless you've gone elsewhere or begun another by then.
    func start(_ agent: Agent) async {
        let text = store.drafts[default: Store.newThread]
        guard !text.allSatisfy(\.isWhitespace) else { return }
        let mine = composition, from = turns
        let title = newTitle.trimmingCharacters(in: .whitespacesAndNewlines), ongoing = agent.repoPath == nil && ongoing
        guard let start = await store.startThread(agent.name, text.trimmingCharacters(in: .whitespacesAndNewlines), title: title, ongoing: ongoing) else { return }
        guard composition == mine, store.drafts[Store.newThread] == nil else { return }
        newAgent = nil
        newTitle = ""
        if overlay == .newThread { overlay = nil }
        guard turns == from else { return }
        if let thread = start.thread { show(started: thread) } else { showActivity() }
    }
}

/// Something that costs money or can't be undone, waiting for a second click or Return.
public enum Confirming: Hashable, Sendable {
    case stop(String), retry(String), routine(String, agent: String), discard(FleetFile), deleteRoutine(String, agent: String), session(String)
}

struct ConfirmRow: View {
    var question, detail, verb: String
    var state: WindowState
    var action: () async -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 9) {
            Text(question).font(.fleet(14, 620)).foregroundStyle(Theme.text)
            Text(detail).font(.fleet(13)).foregroundStyle(Theme.muted)
            HStack(spacing: 8) {
                Button(verb) { state.confirming = nil; Task { await action() } }.buttonStyle(FleetButton(look: .solid)).keyboardShortcut(.defaultAction).help("\(verb) (↩)")
                Button("Cancel") { state.confirming = nil }.buttonStyle(FleetButton(look: .outline)).keyboardShortcut(.cancelAction).help("Cancel (Esc)")
            }
        }
        .padding(14).overlay { Rectangle().strokeBorder(Theme.text, lineWidth: 1.2) }.id(state.confirming)
        // Return has to mean one thing, so a text field gives up the keyboard first.
        .onAppear {
            #if os(macOS)
            NSApp.keyWindow?.makeFirstResponder(nil)
            #endif
        }
    }
}
