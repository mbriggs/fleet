#if os(macOS)
import FleetKit
import SwiftUI

public struct MainView: View {
    var store: Store
    @Bindable var state: WindowState
    var leading: Double
    @Environment(\.accessibilityReduceMotion) private var still

    /// `leading` leaves room for the window's own buttons.
    public init(store: Store, state: WindowState, leading: Double = 18) {
        self.store = store
        self.state = state
        self.leading = leading
    }

    /// A link in what an agent wrote. Runs open here, and the rest in the browser.
    private func follow(_ link: URL) -> OpenURLAction.Result {
        guard link.scheme == "fleet-run" else { return link.scheme == "https" ? .systemAction : .discarded }
        // One that's gone from Fleet has nothing to open.
        state.follow(run: String(link.absoluteString.dropFirst("fleet-run:".count))) { _ in }
        return .handled
    }

    public var body: some View {
        // Nothing on screen changes faster than a minute unless Fleet says so.
        TimelineView(.periodic(from: .now, by: 20)) { context in
            GeometryReader { area in
                let list = state.showsList && store.loaded
                ZStack(alignment: .topLeading) {
                    VStack(spacing: 0) {
                        if store.loaded { loaded(now: context.date, height: area.size.height - 86 - Pane.gap) } else { Starting(store: store) }
                    }
                    .frame(maxWidth: .infinity, maxHeight: .infinity).padding([.trailing, .bottom], Pane.gap)
                    .safeAreaInset(edge: .top, spacing: 0) { Masthead(store: store, state: state, now: context.date, leading: list ? Pane.gap : leading) }
                    .padding(.leading, list ? Drawer.width + Pane.gap * 2 : Pane.gap)
                    if list { Drawer(store: store, state: state, now: context.date).padding(8).transition(.move(edge: .leading)) }
                }
                .animation(still ? nil : .snappy(duration: 0.22), value: list)
                .animation(still ? nil : .snappy(duration: 0.22), value: state.showsTimeline)
            }
        }
        .disabled(state.overlay != nil).accessibilityHidden(state.overlay != nil)
        .environment(\.openURL, OpenURLAction(handler: follow))
        // The window is clear, so this shows what's behind it. Regular glass, because clear glass barely blurs
        // while the window is in front, and text behind then runs into the list.
        .background { Theme.sheet.glassEffect(.regular, in: .rect).ignoresSafeArea() }
        .overlay { Panels(store: store, state: state) }
        .onAppear { state.isOpen = true }
        .onDisappear { state.isOpen = false }
    }

    @ViewBuilder private func loaded(now: Date, height: Double) -> some View {
        // In a small window the tracks and the question scroll, so the conversation keeps some room.
        let asking = if case .question(let question)? = state.shown { state.opened == nil || state.opened?.id == question.sessionId } else { false }
        let reviewing = if case .thread(let thread)? = state.shown, state.opened == nil { thread.opsVerdict != nil } else { false }
        let banners = (store.offline != nil || state.hasFaults() ? 1 : 0) + (state.lane.map { store.problems[Store.key(nil, of: $0)] != nil } == true ? 1 : 0)
        let split = Split(content: ScoreRow.all(store, state).map(\.height).reduce(0, +), area: height - SplitHandle.thick - Double(banners) * (34 + Pane.gap), roomy: asking ? 530 : reviewing ? 420 : 310, tight: asking ? 420 : 240)
        let _ = state.split = split
        if let offline = store.offline {
            Banner(text: offline + " Reconnecting. What you see may be out of date.")
        } else if state.hasFaults() {
            FaultBanner(store: store, state: state)
        }
        if let agent = state.lane, let notice = store.problems[Store.key(nil, of: agent)] { Banner(text: agent + ": " + notice.text) }
        // What a document covers stays as it was, down to where you'd scrolled. Turned off, it can't take a key or a click.
        ZStack(alignment: .topLeading) {
            VStack(spacing: 0) { work(now: now, split: split) }.shown(state.page == .work)
            if let agent = state.lane, state.keeps(.definition) {
                DefinitionView(store: store, state: state, agent: agent, now: now).background(alignment: .top) { Glow(store: store, state: state) }.pane().id("definition:" + agent).shown(state.page == .definition)
            }
            if state.keeps(.ops) {
                OpsView(store: store, state: state, thread: state.opsThread, now: now).pane().id(state.opsThread).shown(state.page == .ops)
            }
            if state.keeps(.spend) { SpendView(store: store, state: state, now: now).pane().shown(state.page == .spend) }
            if state.keeps(.summary) { SummaryView(store: store, state: state, now: now).pane().shown(state.page == .summary) }
            if state.keeps(.memory) {
                Document(title: "Notes", state: state, store: store) { MemoryView(store: store, state: state, agent: state.lane ?? "", now: now) }.background(alignment: .top) { Glow(store: store, state: state) }.pane().id("memory:" + (state.lane ?? "")).shown(state.page == .memory)
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
    }

    @ViewBuilder private func work(now: Date, split: Split) -> some View {
        if state.showsTimeline { ScoreView(store: store, state: state, now: now, split: split).pane(); SplitHandle(state: state) }
        VStack(spacing: 0) { conversation(now: now, split: split) }.background(alignment: .top) { Glow(store: store, state: state) }.pane()
    }

    @ViewBuilder private func conversation(now: Date, split: Split) -> some View {
        if let run = state.opened {
            // As last loaded, so one that's still going stays current.
            RunHeader(store: store, state: state, run: current(run), now: now)
        } else if let item = state.shown { ThreadHeader(store: store, state: state, item: item, now: now).id(item.id) }
        // Not over a run it has nothing to do with.
        if case .question(let question) = state.shown, state.opened == nil || state.opened?.id == question.sessionId { WithTrackHeight(state: state, split: split) { tracks in QuestionSheet(store: store, question: question, now: now, shortcuts: state.hasKeyboard && state.page == .work, focus: state.focus(.answer), onFocus: { state.confirming = nil }, limit: max(split.area - tracks - 240, 160)) } }
        ZStack(alignment: .topLeading) {
            ThreadView(store: store, state: state, now: now).shown(state.opened == nil)
            if let run = state.opened { RunView(store: store, state: state, run: current(run), now: now).id(run.id) }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
    }

    private func current(_ run: Session) -> Session { store.snapshot.runs[run.agentId]?.first { $0.id == run.id } ?? run }
}

extension View {
    /// Keeps a covered view's place without letting it be seen, clicked, typed in or read aloud.
    func shown(_ on: Bool) -> some View { opacity(on ? 1 : 0).disabled(!on).allowsHitTesting(on).accessibilityHidden(!on) }
}

/// Something to read or edit, over the work it's about.
private struct Document<Content: View>: View {
    var title: String
    var state: WindowState
    var store: Store
    @ViewBuilder var content: Content

    var body: some View {
        VStack(spacing: 0) {
            HStack {
                Text(title).font(.fleet(13, 640)).foregroundStyle(Theme.text).accessibilityAddTraits(.isHeader)
                Spacer(minLength: 0)
                Button { state.back() } label: {
                    Image(systemName: "xmark").font(.system(size: 12, weight: .semibold)).foregroundStyle(Theme.muted).frame(width: 28, height: 28).contentShape(.rect)
                }
                .buttonStyle(.plain).keyboardShortcut(state.confirming == nil && state.correcting == nil ? .cancelAction : nil).help("Close (Esc)").accessibilityLabel("Close \(title)")
            }
            .padding(.leading, 28).padding(.trailing, 16).frame(height: 38)
            .overlay(alignment: .bottom) { Theme.rule.opacity(0.6).frame(height: 1) }
            content.frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        }
    }
}

private struct Starting: View {
    var store: Store

    var body: some View {
        VStack(spacing: 10) {
            if let offline = store.offline {
                Text(verbatim: store.notRunning ? offline : "Fleet returned an error").font(.fleet(21, 610, width: 92))
                Text(store.notRunning ? "To start it, run `fleet restart` in a terminal. This window connects by itself."
                    : "\(offline) Trying again.")
                    .font(.fleet(14)).foregroundStyle(Theme.muted).multilineTextAlignment(.center)
            }
        }
        .foregroundStyle(Theme.text).frame(maxWidth: 440, maxHeight: .infinity).frame(maxWidth: .infinity)
    }
}
#endif
