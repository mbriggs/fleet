import AppKit
import FleetKit
import FleetUI
import SwiftUI
import UserNotifications

@main
struct FleetApp: App {
    @NSApplicationDelegateAdaptor private var delegate: Delegate

    var body: some Scene {
        Window("Fleet", id: "main") {
            MainWindow(store: delegate.store, state: delegate.window)
        }
        .windowStyle(.hiddenTitleBar)
        .defaultSize(width: 1240, height: 800)
        .commands { FleetCommands(keyboard: delegate.keyboard) }

        MenuBarExtra {
            Panel(store: delegate.store, state: delegate.window, delegate: delegate)
        } label: {
            MenuLabel(store: delegate.store, delegate: delegate)
        }
        .menuBarExtraStyle(.window)
    }
}

private struct MainWindow: View {
    var store: Store
    var state: WindowState
    @Environment(\.controlActiveState) private var active

    var body: some View {
        MainView(store: store, state: state, leading: 98)
            .ignoresSafeArea(edges: .top)
            .background(CenteredButtons())
            .frame(minWidth: 900, minHeight: 560)
            .onChange(of: active, initial: true) { state.hasKeyboard = active == .key }
            // With no window open, Fleet lives only in the menu bar.
            .onDisappear { NSApp.setActivationPolicy(.accessory) }
    }
}

/// Centers the window's buttons in the masthead, which is taller than a standard title bar. AppKit puts
/// them back whenever it lays out the title bar. An empty toolbar would center them too, but it hides
/// the masthead.
private struct CenteredButtons: NSViewRepresentable {
    var height = 52.0

    final class Probe: NSView {
        var height = 0.0

        override func viewDidMoveToWindow() {
            NotificationCenter.default.removeObserver(self)
            guard let window else { return }
            for name in [NSWindow.didResizeNotification, NSWindow.didBecomeKeyNotification, NSWindow.didResignKeyNotification,
                         NSWindow.didExitFullScreenNotification, NSWindow.didChangeScreenNotification] {
                NotificationCenter.default.addObserver(self, selector: #selector(place), name: name, object: window)
            }
            place()
            Keyboard.window = window
        }

        @objc private func place() {
            guard let window, !window.styleMask.contains(.fullScreen) else { return }
            let buttons = [NSWindow.ButtonType.closeButton, .miniaturizeButton, .zoomButton].compactMap(window.standardWindowButton)
            guard buttons.count == 3, let bar = buttons[0].superview?.superview, let frame = bar.superview else { return }
            bar.frame = NSRect(x: 0, y: frame.bounds.height - height, width: frame.bounds.width, height: height)
            for (index, button) in buttons.enumerated() {
                button.setFrameOrigin(NSPoint(x: 22 + Double(index) * 23, y: (height - button.frame.height) / 2))
            }
        }
    }

    func makeNSView(context: Context) -> Probe {
        let probe = Probe()
        probe.height = height
        return probe
    }

    func updateNSView(_ view: Probe, context: Context) {}
}

private struct Panel: View {
    var store: Store
    var state: WindowState
    var delegate: Delegate
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        MenuPanel(store: store) { item in
            // An open draft is kept, and its page says so.
            if let item { state.overlay = nil; state.show(item) }
            dismiss()
            delegate.showMain()
        } quit: {
            NSApp.terminate(nil)
        }
    }
}

/// The menu bar label is always alive, so it also gives the delegate a way to open the window.
private struct MenuLabel: View {
    var store: Store
    var delegate: Delegate
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        let waiting = store.snapshot.questions.count
        HStack(spacing: 4) {
            Image(nsImage: MenuLabel.symbol)
            if waiting > 0 { Text("\(waiting)") }
        }
        .accessibilityLabel(waiting > 0 ? "Fleet, \(counted(waiting, "question", "questions"))" : "Fleet")
        .onAppear { delegate.openMain = { openWindow(id: "main") } }
    }

    private static let symbol: NSImage = {
        let unit = 2.0
        let image = NSImage(size: NSSize(width: 7 * unit, height: 7 * unit), flipped: true) { _ in
            NSColor.black.setFill()
            for (x, y) in Glyph.pixels("fleet") { NSRect(x: Double(x) * unit, y: Double(y) * unit, width: unit, height: unit).fill() }
            return true
        }
        image.isTemplate = true
        return image
    }()
}

@MainActor
final class Delegate: NSObject, NSApplicationDelegate, UNUserNotificationCenterDelegate {
    let store = Store(api: Client { try Endpoint.local() })
    private(set) lazy var window = WindowState(store: store, defaults: .standard)
    private(set) lazy var keyboard = Keyboard(store: store, state: window)
    /// Set once the menu bar item exists, which can be after a notification launched the app.
    var openMain: (() -> Void)? { didSet { if wantsMain { showMain() } } }
    private var wantsMain = false
    /// The question whose notification launched the app, until questions have loaded.
    private var wanted: String?

    /// Fleet has to be a regular app before it can come to the front. A plain `activate()` can leave it
    /// behind the app you were using when you clicked the menu bar.
    func showMain() {
        guard let openMain else { wantsMain = true; return }
        wantsMain = false
        NSApp.setActivationPolicy(.regular)
        openMain()
        Task { NSApp.activate(ignoringOtherApps: true) }
    }

    private func ask(_ alert: NSAlert) -> NSApplication.ModalResponse {
        NSApp.setActivationPolicy(.regular)
        NSApp.activate(ignoringOtherApps: true)
        return alert.runModal()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        store.onQuestions = { [weak self] _, new in self?.changed(new) }
        store.onIncidents = { [weak self] open, new in self?.tell(open, new) }
        store.onUpdates = { [weak self] in self?.tell($0) }
        store.start()
        keyboard.start()
        let workspace = NSWorkspace.shared.notificationCenter
        workspace.addObserver(forName: NSWorkspace.willSleepNotification, object: nil, queue: .main) { [store] _ in
            MainActor.assumeIsolated { store.cancelAll(because: "Your Mac went to sleep, so nothing was sent.") }
        }
        workspace.addObserver(forName: NSWorkspace.didWakeNotification, object: nil, queue: .main) { [store] _ in
            Task { await store.refresh() }
        }
        // Notifications need a bundle, which a bare `swift run` doesn't have.
        guard Bundle.main.bundleIdentifier != nil else { return }
        UNUserNotificationCenter.current().delegate = self
        Task { _ = try? await UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound]) }
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows: Bool) -> Bool {
        if !hasVisibleWindows { showMain() }
        return true
    }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        let unsent = store.unsent, failures = store.failures, files = store.unsavedFiles
        if let first = files.first {
            // The delay would run out behind the alert, so stop it before asking.
            store.cancelAll(because: "Fleet was closing, so nothing was sent.")
            let alert = NSAlert()
            alert.messageText = files.count == 1 ? "\(first.name) has unsaved changes" : "\(files.count) files have unsaved changes"
            alert.informativeText = ((files.count == 1 ? [] : files.map(\.name)) + unsent.map { "Not sent yet: “\(clean($0.decision.text).prefix(120))”" }).joined(separator: "\n")
            alert.addButton(withTitle: "Keep Fleet Open")
            alert.addButton(withTitle: "Quit Without Saving")
            guard ask(alert) == .alertSecondButtonReturn else {
                window.show(first)
                showMain()
                return .terminateCancel
            }
            guard store.isSending || store.failures != failures else { return .terminateNow }
            quitOnceSent(since: failures)
            return .terminateLater
        }
        guard !unsent.isEmpty else {
            guard store.isSending else { return .terminateNow }
            quitOnceSent(since: failures)
            return .terminateLater
        }
        // The delay would run out behind the alert, so stop it before asking.
        store.cancelAll(because: "Fleet was closing, so nothing was sent.")
        let alert = NSAlert()
        alert.messageText = unsent.count == 1 ? "Your last choice hasn't been sent" : "\(unsent.count) choices haven't been sent"
        alert.informativeText = unsent.map { "“\(clean($0.decision.text).prefix(120))”" }.joined(separator: "\n")
        alert.addButton(withTitle: "Keep Fleet Open")
        alert.addButton(withTitle: "Send and Quit")
        alert.addButton(withTitle: "Quit Without Sending")
        switch ask(alert) {
        case .alertSecondButtonReturn:
            store.sendNow(unsent.map(\.decision))
            quitOnceSent(since: failures)
            return .terminateLater
        case .alertThirdButtonReturn:
            // Something sent earlier can still be on its way, or have failed behind the alert.
            guard store.isSending || store.failures != failures else { return .terminateNow }
            quitOnceSent(since: failures)
            return .terminateLater
        default:
            showMain()
            return .terminateCancel
        }
    }

    /// Stays open if something failed, since quitting would hide that and lose what you typed.
    private func quitOnceSent(since failures: Int) {
        Task {
            for _ in 0..<100 where store.isSending { try? await Task.sleep(for: .milliseconds(100)) }
            var quit = store.failures == failures
            if quit, store.isSending {
                let alert = NSAlert()
                alert.messageText = "Fleet hasn't confirmed what you sent"
                alert.informativeText = "It may still arrive. If you quit now, you won't see whether it did."
                alert.addButton(withTitle: "Keep Fleet Open")
                alert.addButton(withTitle: "Quit Anyway")
                quit = ask(alert) == .alertSecondButtonReturn
            }
            if !quit { showMain() }
            NSApp.reply(toApplicationShouldTerminate: quit)
        }
    }

    // MARK: Notifications

    private func changed(_ new: [Question]) {
        if let wanted { show(question: wanted) }
        notify(new)
    }

    private func show(question id: String) {
        wanted = store.loaded ? nil : id
        if let item = store.snapshot.items.first(where: { $0.id == "question:" + id }) { window.show(item) }
    }

    private func notify(_ new: [Question]) {
        guard Bundle.main.bundleIdentifier != nil else { return }
        let center = UNUserNotificationCenter.current()
        Task {
            // Questions answered elsewhere, even while this app was closed. The list is read after the
            // wait, or a question asked meanwhile would lose its notification.
            let delivered = await center.deliveredNotifications().map(\.request.identifier)
            let ids = Set(store.snapshot.questions.map(\.id)), old = delivered.filter { !$0.hasPrefix(Delegate.incident) && !$0.hasPrefix(Delegate.update) && !ids.contains($0) }
            center.removeDeliveredNotifications(withIdentifiers: old)
        }
        // Fleet can show its own, and two for each would only teach you to ignore them.
        guard !store.alertsItself else { return }
        for question in new {
            let content = UNMutableNotificationContent()
            content.title = "\(question.agentId ?? "Fleet") asks"
            content.body = String(clean(question.body).prefix(300))
            content.sound = .default
            center.add(UNNotificationRequest(identifier: question.id, content: content, trigger: nil))
        }
    }

    private static let incident = "incident:"
    /// The incident whose notification launched the app, until everything has loaded.
    private var wantedIncident: String?
    /// The incidents with a notification that may still be showing.
    private var told: Set<String> = []

    /// Tells you about a failure once, and takes that back when it's settled.
    private func tell(_ open: [Incident], _ new: [Incident]) {
        if let id = wantedIncident { wantedIncident = nil; show(incident: id, open) }
        guard Bundle.main.bundleIdentifier != nil else { return }
        let center = UNUserNotificationCenter.current(), over = told.subtracting(open.map(\.id))
        if !over.isEmpty { center.removeDeliveredNotifications(withIdentifiers: over.map { Delegate.incident + $0 }); told.subtract(over) }
        for one in new where !(store.alertsItself && one.fleetTells) {
            let content = UNMutableNotificationContent()
            content.title = one.title
            content.body = String(clean(one.body).prefix(300))
            content.sound = .default
            told.insert(one.id)
            center.add(UNNotificationRequest(identifier: Delegate.incident + one.id, content: content, trigger: nil))
        }
    }

    private func show(incident id: String, _ open: [Incident]) {
        // One that's over by now has nothing to show.
        switch open.first(where: { $0.id == id })?.target {
        case .thread(let thread): window.show(.thread(thread))
        case .alert(let alert): window.turn(to: alert.agent); window.open(alert)
        case nil: break
        }
    }

    nonisolated private static let update = "update:"
    /// The message whose notification launched the app, until everything has loaded.
    private var wantedUpdate: [String: String]?

    /// Tells you what agents and Fleet have to say.
    private func tell(_ new: [Update]) {
        if let about = wantedUpdate { wantedUpdate = nil; show(update: about) }
        guard Bundle.main.bundleIdentifier != nil, !store.alertsItself else { return }
        for update in new {
            let content = UNMutableNotificationContent()
            content.title = update.source == "summary" ? "Your daily summary" : update.agentId ?? "Fleet"
            content.body = String(plain(update.body).prefix(300))
            // Kept with it, as it may be clicked long after Fleet stopped listing the message.
            content.userInfo = ["source": update.source, "run": update.sessionId ?? "", "agent": update.agentId ?? ""]
            content.sound = .default
            UNUserNotificationCenter.current().add(UNNotificationRequest(identifier: Delegate.update + update.id, content: content, trigger: nil))
        }
    }

    /// Opens what a message is about.
    private func show(update about: [String: String]) {
        if about["source"] == "summary" {
            window.start(at: .summary)
        } else if about["source"] == "watchdog" {
            window.start(at: .ops)
        } else if let run = about["run"], !run.isEmpty {
            window.follow(run: run) { _ in }
        } else if let agent = about["agent"], !agent.isEmpty {
            window.turn(to: agent)
        }
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification) async -> UNNotificationPresentationOptions {
        // A question, a failure or a finished run appears in what you're looking at. What an agent sends you doesn't.
        let isMessage = ["agent", "watchdog"].contains(notification.request.content.userInfo["source"] as? String)
        return await MainActor.run { NSApp.isActive && !isMessage ? [] : [.banner, .sound] }
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse) async {
        let id = response.notification.request.identifier
        let about = response.notification.request.content.userInfo as? [String: String] ?? [:]
        await MainActor.run {
            window.overlay = nil
            window.showActivity()
            if id.hasPrefix(Delegate.incident) {
                let id = String(id.dropFirst(Delegate.incident.count))
                if store.loaded { show(incident: id, store.incidentsNow) } else { wantedIncident = id }
            } else if id.hasPrefix(Delegate.update) {
                if store.loaded { show(update: about) } else { wantedUpdate = about }
            } else { show(question: id) }
            showMain()
        }
    }
}
