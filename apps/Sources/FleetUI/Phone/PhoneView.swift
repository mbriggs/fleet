#if os(iOS)
import FleetKit
import SwiftUI

/// The list, and beside or over it whatever you opened. Folding only changes how much of that is in sight.
struct PhoneView: View {
    var store: Store
    @Bindable var state: WindowState
    var host: String
    var signOut: () -> Void
    @Environment(\.horizontalSizeClass) private var width
    @Environment(\.scenePhase) private var phase
    /// Text sizes are worked out as each view is drawn, so a new one means drawing them all again.
    @Environment(\.dynamicTypeSize) private var typeSize
    /// What shows when there's only room for one. It's kept while there's room for both, for when you fold it.
    @State private var column = NavigationSplitViewColumn.sidebar
    @State private var isLeaving = false

    var body: some View {
        // Nothing on screen changes faster than a minute unless Fleet says so.
        TimelineView(.periodic(from: .now, by: 20)) { context in
            NavigationSplitView(preferredCompactColumn: $column) {
                PhoneList(store: store, state: state, now: context.date, host: host, marks: width == .regular, isLeaving: $isLeaving).id(typeSize)
                    .navigationSplitViewColumnWidth(min: 260, ideal: 290, max: 340)
            } detail: {
                NavigationStack(path: path) {
                    page(state.steps[0], context.date)
                        .navigationDestination(for: WindowState.Step.self) { page($0, context.date) }
                }
            }
        }
        .alert("Disconnect this phone?", isPresented: $isLeaving) {
            Button("Disconnect", role: .destructive, action: signOut)
            Button("Cancel", role: .cancel) {}
        } message: { Text("It forgets its login. To connect again you need a new link from your Mac.") }
        .environment(\.isNarrow, width == .compact)
        .environment(\.openURL, OpenURLAction(handler: follow))
        .sheet(item: Binding { state.overlay.map(Sheet.init) } set: { if $0 == nil { state.overlay = nil } }) { _ in
            Panels(store: store, state: state).environment(\.openURL, OpenURLAction(handler: follow))
        }
        .onChange(of: isOpen, initial: true) { state.isOpen = isOpen }
        // However you went there: from the list, a form over it or a thread that has just been listed.
        .onChange(of: state.moves) { column = .detail }
        // The next thing that needs you is at the top of the list.
        .onChange(of: state.settled) { if width == .compact { column = .sidebar } }
    }

    private func page(_ step: WindowState.Step, _ now: Date) -> some View {
        PhonePage(store: store, state: state, step: step, now: now).id(typeSize)
            .toolbar {
                // Folded, the list has these, and a page only what you can do on it.
                if width == .regular {
                    PhoneBar(store: store, state: state, page: step.place.page)
                    ToolbarSpacer(.flexible, placement: .bottomBar)
                    NewThreadItem(store: store, state: state)
                }
            }
    }

    private var isOpen: Bool { phase != .background && (width == .regular || column == .detail) }

    private struct Sheet: Identifiable {
        var overlay: WindowState.Overlay
        var id: String { String(describing: overlay) }
    }

    private var path: Binding<[WindowState.Step]> {
        Binding { Array(state.steps.dropFirst()) } set: { path in
            guard path.count < state.steps.count - 1 else { return }
            state.pop(to: path.last ?? state.steps[0])
        }
    }

    private func follow(_ link: URL) -> OpenURLAction.Result {
        guard link.scheme == "fleet-run" else { return link.scheme == "https" ? .systemAction : .discarded }
        state.follow(run: String(link.absoluteString.dropFirst("fleet-run:".count))) { _ in }
        return .handled
    }
}

/// One screen of the stack.
private struct PhonePage: View {
    var store: Store
    var state: WindowState
    var step: WindowState.Step
    var now: Date
    @State private var height = 600.0
    @State private var hasKeyboard = false
    @Environment(\.isNarrow) private var isNarrow

    var body: some View {
        VStack(spacing: 0) {
            if let offline = store.offline { Offline(text: offline) }
            page.frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        }
        .background { Theme.ground.ignoresSafeArea() }
        .onGeometryChange(for: Double.self) { $0.size.height } action: { height = $0 }
        .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardWillShowNotification)) { _ in hasKeyboard = true }
        .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardWillHideNotification)) { _ in hasKeyboard = false }
        .navigationBarTitleDisplayMode(.inline)
        .toolbarBackgroundVisibility(.hidden, for: .navigationBar)
    }

    @ViewBuilder private var page: some View {
        switch step.place.page {
        case .work:
            if let run = step.place.run {
                let run = store.snapshot.runs[run.agentId]?.first { $0.id == run.id } ?? run
                VStack(spacing: 0) {
                    RunHeader(store: store, state: state, run: run, now: now)
                    RunView(store: store, state: state, run: run, now: now)
                }
                .background(alignment: .top) { Glow(store: store, state: state) }
            } else { thread }
        case .definition: DefinitionView(store: store, state: state, agent: step.place.agent ?? "", now: now, step: step.place).background(alignment: .top) { Glow(store: store, state: state) }.id(step.place.agent)
        case .memory: MemoryView(store: store, state: state, agent: step.place.agent ?? "", now: now).id(step.place.agent)
        case .ops: OpsView(store: store, state: state, thread: step.place.opsThread, now: now).id(step.place.opsThread)
        case .summary: SummaryView(store: store, state: state, now: now)
        case .spend: SpendView(store: store, state: state, now: now)
        case .monitor: PhoneMonitor(store: store, state: state, now: now)
        }
    }

    private var thread: some View {
        // With the keyboard up there's only room for what you're answering.
        let isTyping = hasKeyboard && height < 420, question: Question? = if case .question(let found) = state.shown { found } else { nil }
        return VStack(spacing: 0) {
            if let item = state.shown, question == nil || !isTyping { ThreadHeader(store: store, state: state, item: item, now: now).id(item.id) }
            if let question {
                QuestionSheet(store: store, question: question, now: now, shortcuts: false, focus: state.focus(.answer), limit: isTyping ? .infinity : max(height * 0.72, 200), stacked: isNarrow)
            }
            if question == nil || !isTyping { ThreadView(store: store, state: state, now: now) }
        }
        .background(alignment: .top) { Glow(store: store, state: state) }
    }
}

struct Offline: View {
    var text: String

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 9) {
            Rectangle().fill(Theme.failed).frame(width: 9, height: 9).accessibilityHidden(true)
            Text(verbatim: text + " This may be out of date.").font(.fleet(13, 560)).foregroundStyle(Theme.text)
            Spacer(minLength: 0)
        }
        .padding(.horizontal, Measure.edge).padding(.vertical, 9).background(Theme.failed.opacity(0.12)).accessibilityElement(children: .combine)
    }
}
#endif
