import FleetKit
import SwiftUI

/// Every shortcut, so that the menus, tooltips and the list in Help can't disagree.
public enum Shortcut: String, CaseIterable, Identifiable, Sendable {
    case newThread = "New thread", search = "Search", oldest = "Oldest question", nextItem = "Next in the list", previousItem = "Previous in the list"
    case nextAgent = "Next agent", previousAgent = "Previous agent", earlierRun = "Earlier run", laterRun = "Later run"
    case answer = "Choose an answer", undo = "Undo an answer before it’s sent", ownAnswer = "Write your own answer"
    case reply = "Reply", verify = "Mark verified", dismiss = "Dismiss", pullRequest = "Open pull request"
    case ops = "Ops", threadOps = "What Ops did on this thread", correct = "Correct Ops", undoClosing = "Undo a thread Ops closed", alert = "First alert", onlyAgent = "Filter threads to this agent", closed = "Show or hide closed threads", tracks = "Show or hide routine tracks"
    case stop = "Stop the run", again = "Retry the run or start the routine", hold = "Pause or resume schedules", log = "Show the raw log", steps = "Show or hide every step"
    case newAgent = "New agent", newRoutine = "New routine", runLater = "Run once, later", delete = "Delete the routine or agent", holdRoutine = "Pause or resume the routine", limits = "Use suggested limits"
    case edit = "Edit", save = "Save", replace = "Save mine over a file that changed", useTheirs = "Drop mine for a file that changed", find = "Find in notes"
    case memory = "Open or close notes", definition = "Open or close the agent", drawer = "Show or hide the sidebar", threads = "Threads", timeline = "Show or hide the timeline"
    case summary = "Daily summary", faults = "Show what went wrong with Fleet", spend = "Spend"
    case goBack = "Back", goForward = "Forward"
    case wider = "Show more time", narrower = "Show less time", taller = "Make the timeline taller", shorter = "Make the timeline shorter", fit = "Usual timeline height", earlier = "Move the timeline earlier", later = "Move the timeline later", latest = "Follow now on the timeline", refresh = "Refresh", help = "Keyboard shortcuts"

    public var id: Self { self }

    public var key: KeyEquivalent {
        switch self {
        case .newThread: "n"
        case .search: "k"
        case .oldest: "0"
        case .edit, .correct: "e"
        case .ops: "o"
        case .threadOps: "h"
        case .alert: "0"
        case .onlyAgent: "f"
        case .closed: "c"
        case .tracks, .threads: "t"
        case .newAgent, .newRoutine: "n"
        case .delete: .delete
        case .holdRoutine: "p"
        case .limits: "g"
        case .definition, .memory, .faults: "i"
        case .save, .replace, .spend: "s"
        case .useTheirs, .undoClosing: "u"
        case .steps: "k"
        case .find: "f"
        case .nextItem: "]"
        case .previousItem: "["
        case .nextAgent, .taller: .downArrow
        case .previousAgent, .shorter: .upArrow
        case .earlierRun, .goBack: .leftArrow
        case .laterRun, .goForward: .rightArrow
        case .answer: "1"
        case .undo: "z"
        case .ownAnswer, .reply, .log: "l"
        case .verify: "v"
        case .dismiss, .summary: "d"
        case .pullRequest: "o"
        case .stop: "."
        case .again, .refresh, .runLater: "r"
        case .hold: "p"
        case .drawer, .help: "/"
        case .timeline: "t"
        case .wider: "-"
        case .narrower: "="
        case .earlier: "["
        case .later: "]"
        case .latest, .fit: "0"
        }
    }

    public var modifiers: EventModifiers {
        switch self {
        case .nextAgent, .previousAgent, .earlierRun, .laterRun, .ownAnswer, .hold, .memory, .timeline, .help, .newRoutine, .runLater, .closed, .replace, .useTheirs, .earlier, .later, .latest: [.command, .option]
        case .verify, .dismiss, .pullRequest, .again, .log, .newAgent, .holdRoutine, .limits, .threadOps, .correct, .undoClosing, .alert, .onlyAgent, .tracks, .steps, .faults, .spend: [.command, .shift]
        case .goBack, .goForward, .taller, .shorter, .fit: [.command, .control]
        default: .command
        }
    }

    public var keys: String {
        let name = switch key {
        case .downArrow: "↓"
        case .upArrow: "↑"
        case .leftArrow: "←"
        case .rightArrow: "→"
        case .delete: "⌫"
        default: String(key.character).uppercased()
        }
        return (modifiers.contains(.control) ? "⌃" : "") + (modifiers.contains(.option) ? "⌥" : "") + (modifiers.contains(.shift) ? "⇧" : "") + "⌘" + name + (self == .answer ? " to ⌘9" : "")
    }

    static let groups: [(String, [Shortcut])] = [
        ("Questions", [.answer, .undo, .ownAnswer, .oldest, .alert]),
        ("Threads", [.newThread, .reply, .verify, .dismiss, .pullRequest, .correct, .undoClosing, .threadOps]),
        ("Agents and runs", [.stop, .again, .log, .steps, .hold, .nextAgent, .previousAgent, .earlierRun, .laterRun]),
        ("Notes and agents", [.find, .edit, .save, .replace, .useTheirs, .newRoutine, .runLater, .holdRoutine, .newAgent, .limits, .delete]),
        ("View", [.search, .goBack, .goForward, .nextItem, .previousItem, .threads, .summary, .spend, .ops, .definition, .memory, .faults, .drawer, .onlyAgent, .closed, .timeline, .tracks, .wider, .narrower, .taller, .shorter, .fit, .earlier, .later, .latest, .refresh, .help]),
    ]
}

extension View {
    public func keyboardShortcut(_ shortcut: Shortcut) -> some View { keyboardShortcut(shortcut.key, modifiers: shortcut.modifiers) }

    /// Says what a control does and the keys that do the same.
    func tip(_ shortcut: Shortcut, _ text: String? = nil) -> some View { help("\(text ?? shortcut.rawValue) (\(shortcut.keys))") }
}

struct ShortcutList: View {
    var state: WindowState

    var body: some View {
        Overlay(title: "Keyboard shortcuts", width: 720, close: { state.overlay = nil }) {
            Capped(limit: 640) {
                ScrollView {
                    HStack(alignment: .top, spacing: 36) {
                        column(Shortcut.groups.prefix(3))
                        column(Shortcut.groups.dropFirst(3))
                    }
                    .padding(20)
                }
                .scrollBounceBehavior(.basedOnSize)
            }
        }
    }

    private func column(_ groups: ArraySlice<(String, [Shortcut])>) -> some View {
        VStack(alignment: .leading, spacing: 18) {
            ForEach(groups, id: \.0) { title, shortcuts in
                VStack(alignment: .leading, spacing: 6) {
                    Text(title).font(.fleet(13, 640)).padding(.bottom, 2).accessibilityAddTraits(.isHeader)
                    ForEach(shortcuts) { shortcut in
                        HStack(spacing: 12) {
                            Text(shortcut.rawValue).font(.fleet(13.5))
                            Spacer(minLength: 0)
                            Text(shortcut.keys).font(.time(12)).foregroundStyle(Theme.muted).fixedSize()
                        }
                        .accessibilityElement(children: .combine)
                    }
                }
            }
        }
        .foregroundStyle(Theme.text).frame(maxWidth: .infinity, alignment: .topLeading)
    }
}

/// The keys that do what a button does, on the button itself.
struct Keys: View {
    var keys: String
    init(_ keys: String) { self.keys = keys }

    var body: some View {
        // A phone rarely has them.
        #if os(macOS)
        Text(keys).font(.time(11)).opacity(0.75).accessibilityHidden(true)
        #endif
    }
}

/// Whichever panel is open. What it's over turns itself off.
struct Panels: View {
    var store: Store
    var state: WindowState

    var body: some View {
        switch state.overlay {
        #if os(macOS)
        case .search: SearchView(store: store, state: state)
        #else
        case .search: EmptyView()
        #endif
        case .newThread: NewThread(store: store, state: state)
        case .shortcuts: ShortcutList(state: state)
        case .log(let run): LogView(store: store, state: state, run: run)
        case .edit(let file): EditorPanel(store: store, state: state, file: file)
        case .runLater(let agent, let routine): RunLater(store: store, state: state, agent: agent, routine: routine)
        case .newRoutine(let agent): NewRoutine(store: store, state: state, agent: agent)
        case .newAgent: NewAgent(store: store, state: state)
        case .deleteAgent(let name): DeleteAgent(store: store, state: state, name: name)
        case .alert(let alert): AlertPanel(store: store, state: state, alert: alert)
        case .faults: FaultPanel(store: store, state: state)
        case .correct(let thread): CorrectOps(store: store, state: state, thread: thread)
        case nil: EmptyView()
        }
    }
}

/// A panel over the window, which Escape or a click outside closes. A phone shows it as a sheet.
struct Overlay<Content: View>: View {
    var title: String
    var width: Double
    /// False while something inside takes Escape.
    var escapes = true
    var close: () -> Void
    @ViewBuilder var content: Content

    var body: some View {
        #if os(macOS)
        ZStack(alignment: .top) {
            Color.black.opacity(0.35).contentShape(.rect).onTapGesture(perform: close).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 0) {
                HStack {
                    Text(title).font(.fleet(16, 640, width: 95)).foregroundStyle(Theme.text).accessibilityAddTraits(.isHeader)
                    Spacer()
                    Button("Close", action: close).buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).keyboardShortcut(escapes ? .cancelAction : nil).help(escapes ? "Close (Esc)" : "Close")
                }
                .padding(.horizontal, 20).padding(.vertical, 14)
                Theme.rule.frame(height: 1)
                content
            }
            .frame(maxWidth: width)
            .background(Theme.ground, in: .rect(cornerRadius: 10)).clipShape(.rect(cornerRadius: 10))
            .shadow(color: .black.opacity(0.3), radius: 24, y: 10).padding(.top, 64).padding([.horizontal, .bottom], 24)
            .accessibilityAddTraits(.isModal)
        }
        #else
        NavigationStack {
            ScrollView { content.frame(maxWidth: .infinity, alignment: .leading) }
                .scrollBounceBehavior(.basedOnSize).scrollDismissesKeyboard(.interactively).background(Theme.ground)
                .navigationTitle(title).navigationBarTitleDisplayMode(.inline)
                .toolbar { ToolbarItem(placement: .cancellationAction) { Button("Close", systemImage: "xmark", action: close).tint(Theme.text) } }
        }
        #endif
    }
}
