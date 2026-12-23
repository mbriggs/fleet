import AppKit
import FleetKit
import FleetUI
import SwiftUI

/// What each shortcut does and when it's available, for both the keys and the menus.
@MainActor
final class Keyboard {
    let store: Store
    let state: WindowState
    static weak var window: NSWindow? { didSet { if window !== oldValue { watchFocus() } } }
    private static var focus: NSKeyValueObservation?

    /// With keyboard navigation on, AppKit gives a button the focus whenever a field or panel that had it goes
    /// away. The ring looks like a selection, and Space would press the button. So only Tab may focus one.
    private static func watchFocus() {
        focus = window?.observe(\.firstResponder, options: .initial) { _, _ in
            let byTab = MainActor.assumeIsolated {
                guard let event = NSApp.currentEvent, event.type == .keyDown || event.type == .keyUp else { return false }
                return event.keyCode == 48
            }
            // Once whatever is moving the focus has finished.
            if !byTab { Task { @MainActor in
                guard let window, let held = window.firstResponder, String(describing: type(of: held)).contains("KeyViewProxy"), !NSWorkspace.shared.isVoiceOverEnabled else { return }
                window.makeFirstResponder(nil)
            } }
        }
    }

    init(store: Store, state: WindowState) {
        self.store = store
        self.state = state
    }

    /// Menus update a moment late, so a key pressed right after a change would find its item still
    /// disabled. This reads the current state instead, before the menus see the key.
    func start() {
        NSEvent.addLocalMonitorForEvents(matching: .keyDown) { event in
            // AppKit calls this on the main thread, though it isn't declared to.
            nonisolated(unsafe) let pressed = event
            return MainActor.assumeIsolated { self.handles(pressed) } ? nil : event
        }
        // A mouse's side buttons, or a swipe where one is set to change pages.
        NSEvent.addLocalMonitorForEvents(matching: [.otherMouseDown, .swipe]) { event in
            nonisolated(unsafe) let pressed = event
            return MainActor.assumeIsolated { self.turns(pressed) } ? nil : event
        }
    }

    private func turns(_ event: NSEvent) -> Bool {
        guard let window = Keyboard.window, event.window === window, window.attachedSheet == nil, NSApp.modalWindow == nil else { return false }
        let isBack = event.type == .swipe ? event.deltaX > 0 : event.buttonNumber == 3
        guard isBack || (event.type == .swipe ? event.deltaX < 0 : event.buttonNumber == 4) else { return false }
        // A panel closes first, as Escape would.
        if state.overlay != nil { if isBack { state.closePanel(store) } } else { run(isBack ? .goBack : .goForward) }
        return true
    }

    /// The text whose find bar is open and has the keyboard, or whose text does.
    private static func finder(around text: NSView) -> NSScrollView? {
        sequence(first: text, next: \.superview).lazy.compactMap { $0 as? NSScrollView }.first { $0.isFindBarVisible }
    }

    private func handles(_ event: NSEvent) -> Bool {
        guard let window = Keyboard.window, event.window === window, window.attachedSheet == nil, NSApp.modalWindow == nil else { return false }
        if ["\r", "\u{3}"].contains(event.charactersIgnoringModifiers), event.modifierFlags.intersection([.command, .option, .shift, .control]) == .command,
           let submit = state.submit {
            if !event.isARepeat { submit() }
            return true
        }
        let typing = window.firstResponder as? NSTextView
        if event.keyCode == 53, state.page == .definition, state.overlay == nil, let typing, let found = Keyboard.finder(around: typing) {
            // The first Escape only closes the find bar.
            found.isFindBarVisible = false
            window.makeFirstResponder(found.documentView)
            return true
        }
        if event.keyCode == 53, event.modifierFlags.intersection([.command, .option, .shift, .control]).isEmpty, typing?.hasMarkedText() != true, state.stopTyping(inText: typing != nil) { return true }
        guard let shortcut = shortcut(for: event) else { return false }
        // In text, this deletes back to the start of the line. The menu would take the key if it were passed on.
        if shortcut == .delete, let text = window.firstResponder as? NSText {
            text.doCommand(by: #selector(NSResponder.deleteToBeginningOfLine(_:)))
            return true
        }
        if can(shortcut), !event.isARepeat || Keyboard.repeats.contains(shortcut) { run(shortcut) }
        return true
    }

    private static let repeats: Set<Shortcut> = [.nextItem, .previousItem, .nextAgent, .previousAgent, .earlierRun, .laterRun, .earlier, .later, .taller, .shorter]

    private func shortcut(for event: NSEvent) -> Shortcut? {
        let held = event.modifierFlags.intersection([.command, .option, .shift, .control])
        guard held.contains(.command), let pressed = event.charactersIgnoringModifiers?.lowercased().first else { return nil }
        // The Delete key sends one character and SwiftUI names it by another.
        let typed = pressed == "\u{7f}" ? KeyEquivalent.delete.character : pressed
        return Shortcut.allCases.first {
            // Views answer questions, and Undo also belongs to text fields.
            $0 != .answer && $0 != .undo && $0.key.character == typed && $0.flags == held
        }
    }

    private var thread: ThreadSummary? { store.detail?.thread }
    private var online: Bool { store.offline == nil }

    /// The thread on screen, while it can still be closed.
    private var closable: Item? { if case .thread? = store.shown, state.page == .work, state.openRun == nil, thread != nil, !store.selectionGone, online { store.shown } else { nil } }

    private var pullRequest: URL? {
        // Only what's on screen, so an open run without one doesn't lead to another thread's.
        let link = (state.openRun.map(\.prUrl) ?? (state.page == .work ? thread?.prUrl : nil)).flatMap(URL.init(string:))
        return link?.scheme == "https" ? link : nil
    }

    /// The open routine, if it's on screen and still exists.
    private var routine: Routine? { state.page == .definition ? store.agent?.routines?.first { $0.name == state.routine } : nil }

    func can(_ shortcut: Shortcut) -> Bool {
        if [.help, .undo].contains(shortcut) { return true }
        if shortcut == .newAgent { return store.loaded && online && state.overlay == nil }
        // The editor says when closing it would lose something, so nothing opens over it.
        if [.newThread, .search].contains(shortcut) { return store.loaded && !state.isEditing }
        if [.replace, .useTheirs].contains(shortcut) {
            guard let file = state.clash(store), online, !store.working.contains(Store.key(file)) else { return false }
            return shortcut == .replace || store.edits[file].map { $0.theirs?.content != nil } ?? true
        }
        if shortcut == .find, state.isEditing { return true }
        if shortcut == .save { return online && state.canSave(store) }
        guard state.overlay == nil else { return false }
        // These act on an agent or run that the Ops page doesn't show.
        if [.ops, .summary, .spend].contains(state.page), [.hold, .nextAgent, .previousAgent, .earlierRun, .laterRun].contains(shortcut) { return false }
        let run = state.current(store), agent = store.agent
        return switch shortcut {
        case .oldest: !store.snapshot.questions.isEmpty
        case .wider: state.hasTimeline && state.showsTimeline && state.span != Span.allCases.last
        case .narrower: state.hasTimeline && state.showsTimeline && state.span != Span.allCases.first
        case .earlier: state.hasTimeline && state.showsTimeline
        case .taller, .shorter, .fit: state.page == .work && state.showsTimeline
        case .later, .latest: state.hasTimeline && state.showsTimeline && state.isPast
        case .reply: thread?.pendingApprovals == 0 && (state.asked(store) == nil || store.replyDrafts[store.selected ?? ""]?.isEmpty == false)
        case .ownAnswer: if case .question? = store.shown { true } else { false }
        case .verify, .dismiss: closable != nil
        case .pullRequest: pullRequest != nil
        case .stop: online && run?.isExecuting == true
        case .again:
            online && (routine != nil || (state.page == .definition ? agent?.startsAlone == true : run?.canRetry == true))
        case .newRoutine, .runLater: online && agent != nil
        case .correct: online && state.page == .work && state.openRun == nil && closable != nil && (thread?.opsVerdict ?? thread?.opsNote) != nil && store.pending[store.selected ?? ""] == nil
        case .alert: !store.snapshot.alerts.isEmpty
        case .onlyAgent: store.lane != nil
        case .tracks: state.page == .work && state.showsTimeline
        case .timeline: state.hasTimeline
        case .holdRoutine: online && routine != nil
        case .delete: online && (routine != nil || (state.page == .definition && agent?.isOps == false))
        case .limits: online && state.page == .definition && state.suggested != nil
        case .hold: online && agent != nil
        case .log: online && run != nil
        case .steps: state.openRun != nil
        case .edit: online && state.editable(store) != nil
        case .find, .memory: store.loaded
        case .ops: state.page == .ops || (store.loaded && online)
        case .summary, .spend: store.loaded
        case .faults: online && state.hasFaults(store)
        case .threadOps: state.page == .ops ? state.opsThread != nil : online && state.page == .work && state.openRun == nil && thread != nil && (thread?.review != nil || store.snapshot.agents.contains(where: \.isOps))
        case .definition: store.lane != nil
        case .goBack: state.canGoBack
        case .goForward: state.canGoForward
        default: true
        }
    }

    func run(_ shortcut: Shortcut) {
        switch shortcut {
        case .newThread: state.overlay = .newThread
        case .search: state.overlay = .search
        case .help: state.overlay = .shortcuts
        case .oldest:
            state.showActivity()
            store.select(store.snapshot.questions.first.map { .question($0) })
        case .nextItem: state.move(1, store)
        case .previousItem: state.move(-1, store)
        case .nextAgent, .previousAgent:
            state.leave()
            store.moveLane(shortcut == .nextAgent ? 1 : -1)
        case .earlierRun: state.step(-1, store)
        case .laterRun: state.step(1, store)
        case .undo:
            // An answer waiting to be sent comes before typing.
            // An answer isn't in sight behind the editor, though.
            if store.unsent.isEmpty || state.isEditing || (state.page != .work && Keyboard.window?.firstResponder is NSText) { NSApp.sendAction(Selector(("undo:")), to: nil, from: nil) } else { store.undoLatest() }
        case .answer: break
        case .ownAnswer:
            state.showActivity()
            state.focusing = .answer
        case .reply:
            state.showActivity()
            state.resolving = nil
            state.focusing = .reply
        case .verify, .dismiss:
            if shortcut == .dismiss, let thread, thread.canAcceptDismissal, let review = thread.review, let closable, store.pending[closable.id] == nil {
                // The one button on screen, which can be undone like any answer.
                store.decide(Decision(item: closable, action: .acceptDismissal(review: review.id)))
            } else if let closable { state.resolve(shortcut == .verify ? "verified" : "dismissed", closable) }
        case .pullRequest: if let pullRequest { NSWorkspace.shared.open(pullRequest) }
        case .stop: if let run = state.current(store) { state.ask(true, run) }
        case .again:
            if let agent = store.agent, let routine {
                state.confirming = .routine(routine.name, agent: agent.name)
            } else if state.page == .definition {
                if let agent = store.agent { state.confirming = .session(agent.name) }
            } else if let run = state.current(store) { state.ask(false, run) }
        case .hold: if let agent = store.agent { Task { await store.hold(!agent.isHeld, of: agent.name) } }
        case .log: if let run = state.current(store) { state.overlay = .log(run) }
        case .newAgent: state.overlay = .newAgent
        case .ops: state.toggleOps(store)
        case .summary: state.toggle(.summary, store)
        case .spend: state.toggle(.spend, store)
        case .faults: state.overlay = .faults
        case .threadOps: state.toggleOps(thread: state.page == .ops ? state.opsThread : thread?.id, store)
        case .correct: if let thread { state.overlay = .correct(thread) }
        case .alert: if let alert = store.snapshot.alerts.first { state.open(alert, store) }
        case .onlyAgent: state.toggleFilter(store)
        case .closed: state.showsList = true; state.showsClosed.toggle()
        case .tracks: state.showsRoutineTracks.toggle()
        case .newRoutine: if let agent = store.agent { state.overlay = .newRoutine(agent.name) }
        case .runLater: if let agent = store.agent { state.overlay = .runLater(agent.name, routine?.name) }
        case .holdRoutine: if let routine, let agent = store.lane { Task { await store.hold(!(routine.paused || routine.circuitTripped), routine.name, of: agent) } }
        case .delete:
            if let routine, let agent = store.lane { state.confirming = .deleteRoutine(routine.name, agent: agent) }
            else if let agent = store.agent { state.overlay = .deleteAgent(agent.name) }
        case .limits: if let agent = store.lane { state.suggested.map { store.fill($0, agent) } }
        case .definition: state.toggle(.definition, store)
        case .edit: if let file = state.editable(store) { state.edit(file, store) }
        case .save: state.save(store)
        case .replace: state.replaceTheirs(store)
        case .useTheirs: state.useTheirs(store)
        case .goBack: state.goBack(store)
        case .goForward: state.goForward(store)
        case .steps: state.showsSteps.toggle()
        case .find where state.isEditing || (state.page == .definition && (Keyboard.window?.firstResponder as? NSTextView)?.isFieldEditor == false):
            let item = NSMenuItem()
            item.tag = NSTextFinder.Action.showFindInterface.rawValue
            NSApp.sendAction(#selector(NSTextView.performTextFinderAction(_:)), to: Keyboard.window?.firstResponder, from: item)
        case .find:
            state.visit(.memory, store)
            state.focusing = .find
        case .memory: state.toggle(.memory, store)
        case .drawer: state.showsList.toggle()
        case .timeline: state.showsTimeline.toggle()
        case .taller: state.resize(1)
        case .shorter: state.resize(-1)
        case .fit: withAnimation(NSWorkspace.shared.accessibilityDisplayShouldReduceMotion ? nil : .snappy(duration: 0.22)) { state.fit() }
        case .wider: state.zoom(1)
        case .narrower: state.zoom(-1)
        case .earlier: state.pan(by: -state.span.seconds / 2, store)
        case .later: state.pan(by: state.span.seconds / 2, store)
        case .latest: state.followNow()
        case .refresh: Task { await store.refresh() }
        }
    }
}

extension Shortcut {
    fileprivate var flags: NSEvent.ModifierFlags {
        var flags: NSEvent.ModifierFlags = []
        if modifiers.contains(.command) { flags.insert(.command) }
        if modifiers.contains(.option) { flags.insert(.option) }
        if modifiers.contains(.shift) { flags.insert(.shift) }
        if modifiers.contains(.control) { flags.insert(.control) }
        return flags
    }
}

struct FleetCommands: Commands {
    var keyboard: Keyboard

    var body: some Commands {
        CommandGroup(replacing: .appInfo) {
            Button("About Fleet") {
                let daemon = keyboard.store.version.map { "Connected to Fleet \(cleanLine($0))" } ?? "Not connected to Fleet"
                NSApp.orderFrontStandardAboutPanel(options: [.credits: NSAttributedString(string: daemon, attributes: [.font: NSFont.systemFont(ofSize: 11), .foregroundColor: NSColor.secondaryLabelColor])])
            }
        }
        CommandGroup(replacing: .newItem) { MenuItems(keyboard, [[.newThread, .newRoutine, .newAgent], [.runLater]]) }
        CommandGroup(replacing: .saveItem) { MenuItems(keyboard, [[.edit, .save], [.replace, .useTheirs]]) }
        CommandGroup(replacing: .undoRedo) {
            MenuItems(keyboard, [[.undo]])
            Button("Redo") { NSApp.sendAction(Selector(("redo:")), to: nil, from: nil) }.keyboardShortcut("z", modifiers: [.command, .shift])
        }
        CommandGroup(replacing: .sidebar) {
            MenuItems(keyboard, [[.definition, .memory, .ops, .summary, .spend, .faults], [.drawer, .closed, .onlyAgent], [.timeline, .tracks, .wider, .narrower], [.taller, .shorter, .fit], [.earlier, .later, .latest], [.refresh], []])
        }
        CommandMenu("Go") { MenuItems(keyboard, [[.goBack, .goForward], [.search, .find], [.oldest, .alert, .nextItem, .previousItem], [.nextAgent, .previousAgent], [.earlierRun, .laterRun]]) }
        CommandMenu("Thread") { MenuItems(keyboard, [[.reply, .ownAnswer], [.verify, .dismiss], [.pullRequest], [.correct, .threadOps]]) }
        CommandMenu("Agent") { MenuItems(keyboard, [[.stop, .again], [.log, .steps], [.hold, .holdRoutine], [.limits], [.delete]]) }
        CommandGroup(replacing: .help) { MenuItems(keyboard, [[.help]]) }
    }
}

/// A view, because only views keep their items' titles and enabled states current.
private struct MenuItems: View {
    var keyboard: Keyboard
    var groups: [[Shortcut]]

    init(_ keyboard: Keyboard, _ groups: [[Shortcut]]) {
        self.keyboard = keyboard
        self.groups = groups
    }

    var body: some View {
        ForEach(Array(groups.enumerated()), id: \.offset) { index, group in
            if index > 0 { Divider() }
            ForEach(group) { shortcut in
                Button(title(shortcut)) { if keyboard.can(shortcut) { keyboard.run(shortcut) } }
                    .keyboardShortcut(shortcut).disabled(!keyboard.can(shortcut))
            }
        }
    }

    private func title(_ shortcut: Shortcut) -> String {
        let state = keyboard.state
        return switch shortcut {
        case .undo: "Undo"
        case .oldest: "Oldest Question"
        case .nextItem: "Next in List"
        case .previousItem: "Previous in List"
        case .ownAnswer: "Write Your Own Answer"
        case .verify: "Mark Verified…"
        case .dismiss: "Dismiss…"
        case .stop: "Stop Run…"
        case .newRoutine: "New Routine…"
        case .runLater: "Run Once Later…"
        case .ops: state.page == .ops && state.opsThread == nil ? "Close Ops" : "Ops"
        case .spend: state.page == .spend ? "Close Spend" : "Spend"
        case .summary: state.page == .summary ? "Close Daily Summary" : "Daily Summary"
        case .threadOps: state.page == .ops && state.opsThread != nil ? "Close Ops on This Thread" : "What Ops Did on This Thread"
        case .correct: "Correct Ops…"
        case .alert: "First Alert"
        case .onlyAgent: state.threadFilter.agent == nil ? "Filter Threads to This Agent" : "Every Agent’s Threads"
        case .closed: state.showsClosed ? "Hide Closed Threads" : "Show Closed Threads"
        case .tracks: state.showsRoutineTracks ? "Hide Routine Tracks" : "Show Routine Tracks"
        case .newAgent: "New Agent…"
        case .holdRoutine: "Pause or Resume Routine"
        case .limits: "Use Suggested Limits"
        case .delete: state.page == .definition && state.routine == nil ? "Delete Agent…" : "Delete Routine…"
        case .again: state.page == .definition && state.routine == nil ? "Run Agent Now…" : state.page == .definition ? "Run Routine Now…" : "Retry Run…"
        case .log: "Show Raw Log"
        case .edit: state.page == .definition ? "Edit Instructions" : "Edit"
        case .steps: state.showsSteps ? "Hide Every Step" : "Show Every Step"
        case .replace: "Save Mine Over the Changed File"
        case .useTheirs: "Drop Mine and Use the Changed File"
        case .find: "Find in Notes"
        case .definition: state.page == .definition ? "Close Agent" : "Open Agent"
        case .memory: state.page == .memory ? "Close Notes" : "Show Notes"
        case .hold: keyboard.store.agent?.isHeld == true ? "Resume Schedules" : "Pause Schedules"
        case .drawer: state.showsList ? "Hide Threads" : "Show Threads"
        case .timeline: state.showsTimeline ? "Hide Timeline" : "Show Timeline"
        default: shortcut.rawValue.capitalized
        }
    }
}
