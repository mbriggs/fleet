import FleetKit
import SwiftUI

/// Names the thread and says how it stands, above whatever it's asking.
struct ThreadHeader: View {
    var store: Store
    var state: WindowState
    var item: Item
    var now: Date
    @State private var isWide = true

    var body: some View {
        let thread = state.detail?.thread, agent = item.agent ?? "Fleet", isOps = store.snapshot.isOps(agent)
        let run = state.current()
        PageHeader(agent: agent, title: title, size: 20, isOps: isOps, open: item.agent.map { agent in { state.openDefinition(of: agent) } }, hasKey: state.lane == agent, hasActions: run?.isExecuting == true || link != nil || canClose) {
            HStack(spacing: 8) {
                Text(verbatim: agent).foregroundStyle(Theme.muted)
                standing(thread, run)
            }
            .font(.fleet(13)).lineLimit(1).padding(.top, 2)
        } actions: {
            if let run, run.isExecuting { Button("Stop…") { state.ask(true, run) }.tip(.stop, "Stop this run").disabled(store.offline != nil) }
            if isWide, let link { Link("Open pull request", destination: link).tip(.pullRequest, link.absoluteString) }
            if canClose {
                if suggested != "verified" { Button("Mark verified…") { state.resolve("verified", item) }.tip(.verify, "Close this thread as done").disabled(store.offline != nil) }
                if isWide, suggested != "dismissed" { Button("Dismiss…") { state.resolve("dismissed", item) }.tip(.dismiss, "Close this thread without finishing it").disabled(store.offline != nil) }
            }
        } corner: {
            if !isWide, link != nil || (canClose && suggested != "dismissed") {
                MoreMenu(name: title) {
                    if let link { Link("Open Pull Request", destination: link) }
                    if canClose, suggested != "dismissed" { Button("Dismiss…") { state.resolve("dismissed", item) }.tip(.dismiss).disabled(store.offline != nil) }
                }
            }
        }
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.wide } action: { isWide = $0 }
    }

    private var title: String {
        if let detail = state.detail { return cleanLine(detail.thread.title) }
        if case .thread(let thread) = item { return cleanLine(thread.title) }
        return "A question from \(item.agent ?? "Fleet")"
    }

    private var link: URL? { state.detail?.thread.prUrl.flatMap(URL.init(string:)).flatMap { $0.scheme == "https" ? $0 : nil } }

    /// The suggestion below has its own button, which the shortcut presses too.
    private var suggested: String? { if case .thread(let thread) = item { thread.suggestedClose } else { nil } }

    private var canClose: Bool {
        guard case .thread = item, state.detail != nil, store.pending[item.id] == nil, state.resolving?.item != item.id else { return false }
        return !state.selectionGone
    }

    @ViewBuilder private func standing(_ thread: ThreadSummary?, _ run: Session?) -> some View {
        if let question = state.asked() {
            WaitingMark()
            Text("Waiting for you \(age(question.createdAt, now: now))")
        } else if let thread {
            if thread.isClosed { Text(thread.disposition == "verified" ? "Verified" : "Dismissed").foregroundStyle(Theme.muted) }
            else if let run, run.isExecuting {
                Rectangle().fill(Theme.working).frame(width: 14, height: 8).accessibilityHidden(true)
                Text(progress(run, now: now)).monospacedDigit()
            } else if let run, run.failed {
                Rectangle().fill(Theme.failed).frame(width: 9, height: 9).accessibilityHidden(true)
                Text("\(run.result.prefix(1).uppercased() + run.result.dropFirst()) \(age(run.end(now: now), now: now)) ago").foregroundStyle(Theme.failed)
            } else { Text("Last changed \(age(thread.updatedAt, now: now)) ago").foregroundStyle(Theme.muted) }
        }
    }
}

struct ThreadView: View {
    var store: Store
    var state: WindowState
    var now: Date
    @State private var atEnd = true
    @State private var isWide = true
    @State private var isWidest = false
    @State private var pastStart = false
    @Environment(\.accessibilityReduceMotion) private var still

    var body: some View {
        if let item = state.shown {
            VStack(alignment: .leading, spacing: 0) {
                stuck(item)
                HStack(alignment: .top, spacing: Measure.gutter) {
                    VStack(alignment: .leading, spacing: 0) {
                        if !isWide, state.detail != nil { ThreadAside(store: store, state: state, now: now, isRail: false).padding(.vertical, 12); Theme.rule.opacity(0.6).frame(height: 1) }
                        conversation(item)
                        ThreadFooter(store: store, state: state, item: item).padding(.vertical, 14).padding(.trailing, 12)
                    }
                    .frame(maxWidth: Measure.work(isWidest), alignment: .leading)
                    if isWide {
                        ScrollView { ThreadAside(store: store, state: state, now: now).padding(.vertical, 22).frame(maxWidth: .infinity, alignment: .leading) }
                            .scrollBounceBehavior(.basedOnSize).scrollIndicators(.never).frame(width: Measure.rail(isWidest))
                    }
                }
                .padding(.horizontal, Measure.edge).frame(maxWidth: .infinity, alignment: .leading)
            }
            .id(item.id)
            .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.wide } action: { isWide = $0 }
            .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.widest } action: { isWidest = $0 }
        } else {
            Resting(store: store, state: state, now: now)
        }
    }

    private static let start = "start"

    /// A thread that's stuck says why before anything else, unless Ops has already looked at it.
    @ViewBuilder private func stuck(_ item: Item) -> some View {
        if case .thread = item, let question = state.asked() {
            Band(color: Theme.yellow, ink: Theme.ink) { Diamond().fill(Theme.ink).frame(width: 12, height: 12) } words: {
                Text(verbatim: cleanLine(question.body)).font(.fleet(15, 610, width: 95)).lineLimit(2)
                Text("Asked \(age(question.createdAt, now: now)) ago").font(.fleet(12.5))
            } action: {
                Button("Answer") { state.pick(question) }.buttonStyle(FleetButton(look: .solid, ink: Theme.ink, ground: Theme.paper)).help("Go to this question")
            }
        } else if case .thread(let thread) = item, !thread.isClosed, thread.opsVerdict == nil, let run = state.current(), run.failed {
            Band(color: Theme.failed.opacity(0.13)) { Rectangle().fill(Theme.failed).frame(width: 10, height: 10) } words: {
                Text("Its last run \(run.result)").font(.fleet(14, 620))
                if let error = run.error, !error.isEmpty { Text(verbatim: cleanLine(error)).font(.fleet(13)).lineLimit(2) }
            } action: {
                HStack(spacing: 8) {
                    Button("See why") { state.open(run) }
                    if run.canRetry { Button("Retry…") { state.ask(false, run) }.tip(.again, "Run it again").disabled(store.offline != nil) }
                }
                .buttonStyle(FleetButton(look: .outline))
            }
        }
    }

    @ViewBuilder private func conversation(_ item: Item) -> some View {
        // What Ops only noted is beside the conversation. What it wants from you comes first in it.
        let review: ThreadSummary? = if case .thread(let t) = item, t.opsVerdict != nil { t } else { nil }
        // Mounted once there's something to show, so it can open at the end.
        if state.detail != nil || state.detailProblem != nil || review != nil {
            let talk = state.detail?.talk ?? [], origin = state.detail?.origin
            ScrollViewReader { reader in
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 20) {
                    if let review { ReviewRow(store: store, state: state, thread: review) }
                    if !isWide, let thread = state.detail?.thread, thread.opsNote != nil { ReviewRow(store: store, state: state, thread: thread) }
                    if let problem = state.detailProblem { NoticeRow(notice: Notice(problem)) }
                    if let origin { OriginRow(store: store, state: state, origin: origin).id(Self.start) }
                    ForEach(talk) { post in PostRow(post: post, isOps: store.snapshot.isOps(post.authorId)) }
                    if case .thread = item, state.asked() == nil, let run = state.current(), run.isExecuting { WorkingRow(state: state, run: run, now: now) }
                }
                .padding(.top, 22).padding(.bottom, 6).padding(.trailing, 12).frame(maxWidth: .infinity, alignment: .leading)
            }
            // An Ops suggestion opens at its reason, so it can't be accepted unseen.
            .defaultScrollAnchor(review == nil ? .bottom : .top, for: .initialOffset)
            // New posts are followed only from the end, so what you're reading stays put.
            .defaultScrollAnchor(review == nil && atEnd ? .bottom : .top, for: .sizeChanges)
            .onScrollGeometryChange(for: Bool.self) { $0.visibleRect.maxY >= $0.contentSize.height - 30 } action: { _, end in atEnd = end }
            .onScrollGeometryChange(for: Bool.self) { $0.visibleRect.minY > 90 } action: { _, past in pastStart = past }
            .defaultScrollAnchor(.top, for: .alignment)
            .scrollBounceBehavior(.basedOnSize)
            .overlay(alignment: .top) {
                if pastStart, review == nil, let first = talk.first {
                    StartStrip(who: origin.map(\.starter) ?? (first.authorKind == "operator" ? "You" : cleanLine(first.authorId)), words: preview(origin?.prompt ?? first.body)) {
                        withAnimation(still ? nil : .snappy(duration: 0.22)) { if origin != nil { reader.scrollTo(Self.start, anchor: .top) } else { reader.scrollTo(first.id, anchor: .top) } }
                    }
                }
            }
            }
        } else {
            Color.clear
        }
    }
}

/// Where you write to a thread. It's apart from the conversation, which needn't be worked out again at every key.
private struct ThreadFooter: View {
    var store: Store
    var state: WindowState
    var item: Item

    var body: some View {
        @Bindable var store = store
        let resolving = state.resolving?.item == item.id ? state.resolving?.disposition : nil
        VStack(alignment: .leading, spacing: 10) {
            if case .thread = item {
                if let pending = store.pending[item.id] {
                    PendingRow(store: store, id: item.id, pending: pending).padding(.horizontal, 14).background(Theme.yellow)
                } else if let entry = state.closedByOps {
                    HStack(spacing: 12) {
                        Text("Ops closed this thread.").font(.fleet(13.5, 600)).foregroundStyle(Theme.text)
                        UndoClosing(store: store, entry: entry, hasKey: true)
                    }
                    if let problem = store.problems[Store.correcting(entry.id)] { NoticeRow(notice: problem) }
                } else if state.selectionGone {
                    Text(state.detail?.thread.isClosed == true ? "This thread is closed. Replying opens it again." : "This thread was closed.").font(.fleet(13.5, 600)).foregroundStyle(Theme.text)
                }
                if let notice = store.notices[item.id] { NoticeRow(notice: notice) }
            }
            if let notice = store.replyNotices[item.id] { NoticeRow(notice: notice) }
            if let thread = state.detail?.thread, store.pending[item.id] == nil {
                if let resolving {
                    Composer(prompt: resolving == "verified" ? "How do you know it's done?" : "Why dismiss this?", text: $store.drafts[default: item.id], focus: state.focus(.reply)) {
                        let reason = store.drafts[default: item.id].trimmingCharacters(in: .whitespacesAndNewlines)
                        store.decide(Decision(item: item, action: .resolve(disposition: resolving, reason: reason, revision: thread.revision), typed: true))
                        if store.pending[item.id] != nil { store.drafts[item.id] = nil }
                    }
                } else if thread.pendingApprovals > 0 {
                    Text("Answer \(thread.agentId)’s question before replying here.").font(.fleet(13)).foregroundStyle(Theme.muted)
                // The question above is where to write while it waits. A reply here would leave it unanswered.
                } else if state.asked() == nil || store.replyDrafts[item.id]?.isEmpty == false {
                    Composer(prompt: "Reply to \(thread.agentId)", text: $store.replyDrafts[default: item.id], busy: store.replying.contains(item.id), focus: state.focus(.reply)) {
                        let text = store.replyDrafts[default: item.id]
                        Task { await store.reply(to: thread.id, item: item.id, text) }
                    }
                    .tip(.reply, "Reply to \(thread.agentId)")
                }
                if resolving != nil { Button("Back to replying") { state.resolving = nil }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).tip(.reply) }
            }
        }
        .disabled(store.offline != nil)
    }
}

/// What belongs to a thread besides the talking: its runs, files, and what Ops makes of it.
private struct ThreadAside: View {
    var store: Store
    var state: WindowState
    var now: Date
    var isRail = true

    var body: some View {
        if let detail = state.detail {
            let runs = (detail.sessions ?? []).sorted { $0.start > $1.start }, asking = Set(store.snapshot.questions.compactMap(\.sessionId))
            let files = (detail.artifacts ?? []).filter { $0.location != detail.thread.prUrl }
            if isRail {
                VStack(alignment: .leading, spacing: 26) {
                    if !runs.isEmpty {
                        let longest = runs.filter { !asking.contains($0.id) }.map { $0.end(now: now).timeIntervalSince($0.start) }.max() ?? 1
                        VStack(alignment: .leading, spacing: 4) {
                            SectionTitle("Runs")
                            ForEach(runs) { row($0, longest, asking.contains($0.id)) }
                        }
                    }
                    if !files.isEmpty {
                        VStack(alignment: .leading, spacing: 8) {
                            SectionTitle("Files")
                            ForEach(Array(files.enumerated()), id: \.offset) { _, file in ArtifactLink(artifact: file) }
                        }
                    }
                    if let note = detail.thread.opsNote {
                        VStack(alignment: .leading, spacing: 8) {
                            SectionTitle(note)
                            ReviewRow(store: store, state: state, thread: detail.thread, hasTitle: false)
                        }
                    }
                    HStack(spacing: 18) { links(detail.thread) }
                }
            } else {
                Wrap(spacing: 16) {
                    ForEach(runs.prefix(4)) { run in
                        Button { state.open(run) } label: {
                            HStack(spacing: 6) { RunMark(run: run, isAsking: asking.contains(run.id), isOps: isOps(run)); Text(when(run)).font(.fleet(12.5)).foregroundStyle(Theme.muted) }.contentShape(.rect)
                        }
                        .buttonStyle(.plain).help("Open this run").accessibilityLabel("Run at \(when(run)), \(run.result)")
                    }
                    if runs.count > 4 {
                        Menu("\(runs.count - 4) earlier") { ForEach(runs.dropFirst(4)) { run in Button("\(when(run)), \(run.result)") { state.open(run) } } }
                            .menuStyle(.button).buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).menuIndicator(.hidden).fixedSize().help("This thread’s earlier runs")
                    }
                    ForEach(Array(files.enumerated()), id: \.offset) { _, file in ArtifactLink(artifact: file) }
                    links(detail.thread)
                }
            }
        }
    }

    @ViewBuilder private func links(_ thread: ThreadSummary) -> some View {
        Group {
            Button("Notes") { state.visit(.memory) }.tip(.memory, "What \(thread.agentId) remembers")
            if thread.review != nil || store.snapshot.agents.contains(where: \.isOps) { Button("What Ops did") { state.toggleOps(thread: thread.id) }.tip(.threadOps) }
        }
        .buttonStyle(FleetButton(look: .plain, ink: Theme.muted))
    }

    private func isOps(_ run: Session) -> Bool { store.snapshot.isOps(run.agentId) }
    private func when(_ run: Session) -> String { (Calendar.current.isDateInToday(run.start) ? "" : run.start.formatted(.dateTime.day().month()) + ", ") + clock(run.start) }

    private func row(_ run: Session, _ longest: Double, _ isAsking: Bool) -> some View {
        Button { state.open(run) } label: {
            HStack(spacing: 12) {
                RunMark(run: run, isAsking: isAsking, isOps: isOps(run), width: 6 + 34 * min(run.end(now: now).timeIntervalSince(run.start) / max(longest, 1), 1)).frame(width: 40, alignment: .leading)
                Text(when(run))
                if !isAsking, run.result != "completed" { Text(run.result).foregroundStyle(run.failed ? Theme.failed : run.isExecuting ? Theme.working : Theme.muted) }
                Spacer(minLength: 0)
                Text(length(run, now: now)).foregroundStyle(Theme.muted)
            }
            .font(.fleet(13)).monospacedDigit().foregroundStyle(Theme.text).lineLimit(1).padding(.vertical, 5).contentShape(.rect)
        }
        .buttonStyle(RowStyle()).help("Open this run").accessibilityElement(children: .combine).accessibilityHint("Opens this run")
    }
}

/// Stands where the next post will be, while there's a run to write it.
private struct WorkingRow: View {
    var state: WindowState
    var run: Session
    var now: Date

    var body: some View {
        Button { state.open(run) } label: {
            HStack(spacing: 12) {
                Rectangle().fill(Theme.working).frame(width: 14, height: 8).frame(width: 22)
                Text(progress(run, now: now)).font(.fleet(13.5, 560)).foregroundStyle(Theme.text).monospacedDigit()
                Text("Watch").font(.fleet(13, 520)).foregroundStyle(Theme.muted)
            }
            .contentShape(.rect)
        }
        .buttonStyle(.plain).help("Open this run")
    }
}

extension Notice {
    fileprivate init(_ text: String) { self.init(text: text, bad: true) }
}

/// How a run that hasn't ended is getting on. One that's queued isn't working yet.
@MainActor private func progress(_ run: Session, now: Date) -> String {
    ["queued", "preparing"].contains(run.status) ? run.result.prefix(1).uppercased() + run.result.dropFirst() : "Working for \(length(run, now: now))"
}

private struct ReviewRow: View {
    var store: Store
    var state: WindowState
    var thread: ThreadSummary
    var hasTitle = true

    var body: some View {
        let asks = thread.opsVerdict != nil, ops = store.snapshot.agents.first(where: \.isOps)?.name ?? "ops"
        HStack(alignment: .top, spacing: 12) {
            if asks { Glyph(ops, size: 22, color: Theme.ops) }
            words(asks)
        }
        .padding(asks ? 16 : 0).background(asks ? Theme.ops.opacity(0.11) : .clear, in: .rect(cornerRadius: 8))
    }

    private func aside(_ title: String, _ text: String) -> some View {
        VStack(alignment: .leading, spacing: 3) {
            Text(title).font(.fleet(12.5, 600)).foregroundStyle(Theme.muted)
            Notes(text: text, lazy: false, ink: Theme.muted, size: 13)
        }
    }

    private func words(_ asks: Bool) -> some View {
        VStack(alignment: .leading, spacing: 12) {
            if hasTitle { Text(thread.opsVerdict ?? thread.opsNote ?? "").font(.fleet(asks ? 15 : 13.5, 640)).padding(.bottom, -5) }
            Notes(text: thread.review?.reason ?? "", lazy: false, size: asks ? 15 : 13.5)
            if let evidence = thread.review?.evidence, !evidence.isEmpty { aside("What it’s based on", evidence) }
            if let held = thread.review?.held, !held.isEmpty { aside("Left for you", held.prefix(1).uppercased() + held.dropFirst()) }
            if let revisit = thread.review?.revisit, !revisit.isEmpty { aside("Looks again when", revisit) }
            if let review = thread.review, store.pending[Item.thread(thread).id] == nil, !state.selectionGone {
                HStack(spacing: 18) {
                    if let disposition = thread.suggestedClose {
                        let decision = Decision(item: .thread(thread), action: .accept(review: review.id, disposition: disposition))
                        Button(decision.text) { store.decide(decision) }.buttonStyle(FleetButton(look: .solid)).tip(disposition == "verified" ? .verify : .dismiss, "Close this thread, as Ops suggests")
                    }
                    Button("Correct Ops…") { state.overlay = .correct(thread) }.buttonStyle(FleetButton(look: .plain, ink: asks ? Theme.text : Theme.muted)).tip(.correct, "Tell Ops what it got wrong")
                }
                .disabled(store.offline != nil).padding(.top, 4)
            }
        }
        .foregroundStyle(Theme.text)
        .fixedSize(horizontal: false, vertical: true).frame(maxWidth: 640, alignment: .leading)
    }
}

/// Yours are set on a tint, so you can find what you asked for in a long thread.
/// What the run that opened the thread was told to do.
private struct OriginRow: View {
    var store: Store
    var state: WindowState
    var origin: ThreadDetail.Origin
    @State private var showsAll = false

    var body: some View {
        let isLong = origin.prompt.count > 320 || origin.prompt.split(separator: "\n").count > 4
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 8) {
                Text("Started by \(origin.starter)").font(.fleet(13.5, 640))
                Text([dayName(origin.createdAt), clock(origin.createdAt)].filter { !$0.isEmpty }.joined(separator: ", ")).font(.fleet(12)).foregroundStyle(Theme.muted)
            }
            if showsAll || !isLong { Notes(text: origin.prompt, lazy: false).fixedSize(horizontal: false, vertical: true) } else {
                Text(message(cleanLine(origin.prompt), size: 15, links: nil, isProse: true)).font(.prose(15)).lineSpacing(4.5).lineLimit(3).frame(maxWidth: Notes.measure, alignment: .leading)
            }
            HStack(spacing: 16) {
                if isLong { Button(showsAll ? "Show less" : "Show the whole prompt") { showsAll.toggle() } }
                if let run = state.detail?.sessions?.first(where: { $0.id == origin.sessionId }) { Button("See that run") { state.open(run) } }
            }
            .buttonStyle(FleetButton(look: .plain, ink: Theme.muted))
        }
        .padding(12).frame(maxWidth: .infinity, alignment: .leading).background(Theme.field.opacity(0.7), in: .rect(cornerRadius: 6)).accessibilityElement(children: .contain)
    }
}

extension ThreadDetail.Origin {
    var starter: String {
        if let routineId, !routineId.isEmpty { return cleanLine(routineId) }
        return trigger == "manual" ? "a run of \(cleanLine(agentId)) you started" : "a run of \(cleanLine(agentId))"
    }
}

/// Keeps what started a long thread in sight once you've scrolled past it.
private struct StartStrip: View {
    var who: String
    var words: AttributedString
    var show: () -> Void

    var body: some View {
        Button(action: show) {
            HStack(spacing: 8) {
                Text(verbatim: who).font(.fleet(12.5, 640)).fixedSize()
                Text(words).font(.fleet(12.5)).foregroundStyle(Theme.muted)
                Spacer(minLength: 0)
                Image(systemName: "arrow.up").font(.system(size: 10, weight: .semibold)).foregroundStyle(Theme.muted)
            }
            .lineLimit(1).frame(height: 34).background(Theme.ground).overlay(alignment: .bottom) { Theme.rule.frame(height: 1) }.contentShape(.rect)
        }
        .buttonStyle(.plain).help("Go to what started this").accessibilityLabel("Go to what started this")
    }
}

private struct PostRow: View {
    var post: Post
    var isOps: Bool

    var body: some View {
        let isYours = post.authorKind == "operator"
        HStack(alignment: .top, spacing: 12) {
            if !isYours { Group { if post.authorKind == "system" { Color.clear } else { Glyph(post.authorId, size: 22, color: Theme.agent(post.authorId, isOps: isOps)) } }.frame(width: 22, height: 22) }
            VStack(alignment: .leading, spacing: 5) {
                HStack(alignment: .firstTextBaseline, spacing: 8) {
                    Text(author).font(.fleet(13.5, 640)).foregroundStyle(post.authorKind == "agent" ? Theme.agent(post.authorId, isOps: isOps) : Theme.text)
                    Text((post.kind == "question" ? "asked you, " : post.kind == "answer" ? "answered, " : "") + when).font(.fleet(12)).foregroundStyle(Theme.muted)
                }
                if post.kind == "system" {
                    Notes(text: post.body, lazy: false, ink: Theme.muted, size: 13.5)
                } else { Notes(text: post.body, lazy: false) }
            }
        }
        .padding(isYours ? 12 : 0).frame(maxWidth: isYours ? .infinity : nil, alignment: .leading).background(isYours ? Theme.field.opacity(0.7) : .clear, in: .rect(cornerRadius: 6))
        .accessibilityElement(children: .contain)
    }

    private var author: String {
        switch post.authorKind {
        case "operator": "You"
        case "system": "Fleet"
        default: cleanLine(post.authorId)
        }
    }

    private var when: String {
        let day = Calendar.current.isDateInToday(post.createdAt) ? "" : post.createdAt.formatted(.dateTime.weekday().day().month()) + ", "
        return day + clock(post.createdAt)
    }
}

/// An agent with nothing open shows its latest runs.
private struct Resting: View {
    var store: Store
    var state: WindowState
    var now: Date

    var body: some View {
        let runs = (state.lane.flatMap { store.snapshot.runs[$0] } ?? []).suffix(12).reversed(), isOps = state.agent?.isOps == true
        VStack(alignment: .leading, spacing: 0) {
            PageHeader(agent: state.lane, title: state.lane.map { "\($0) has nothing open" } ?? "Nothing is waiting for you", size: 20, isOps: isOps, open: state.lane.map { agent in { state.openDefinition(of: agent) } }, hasActions: false) {
                if let lane = state.lane { Text(LaneState(store.snapshot, agent: lane, now: now).text).font(.fleet(13)).foregroundStyle(Theme.muted).padding(.top, 2) }
            } actions: { EmptyView() } corner: { EmptyView() }
            if let summary = store.summary, summary.seenAt == nil {
                Band(color: Theme.ops.opacity(0.13)) { Image(systemName: "sun.horizon").font(.system(size: 17, weight: .medium)).foregroundStyle(Theme.ops) } words: {
                    Text("Ops wrote your daily summary").font(.fleet(14, 620))
                    Text(preview(summary.body)).font(.fleet(12.5)).lineLimit(1)
                } action: { Button("Read it") { state.visit(.summary) }.buttonStyle(FleetButton(look: .outline)).tip(.summary, "Read the daily summary") }
            }
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 4) {
                    if !runs.isEmpty { SectionTitle("Latest runs") }
                    ForEach(Array(runs)) { run in
                        Button { state.open(run) } label: { HStack(spacing: 12) {
                            RunMark(run: run, isAsking: false, isOps: isOps)
                            Text(verbatim: store.snapshot.title(of: run)).lineLimit(1)
                            if run.result != "completed" { Text(run.result).foregroundStyle(run.failed ? Theme.failed : Theme.muted) }
                            Spacer(minLength: 0)
                            Text(clock(run.start)).foregroundStyle(Theme.muted)
                        }.font(.fleet(13.5)).monospacedDigit().padding(.vertical, 5).contentShape(.rect) }.buttonStyle(RowStyle()).help("Open this run")
                    }
                }
                .padding(.horizontal, Measure.edge).padding(.vertical, 22).frame(maxWidth: Measure.work + Measure.edge * 2, alignment: .leading).frame(maxWidth: .infinity, alignment: .leading)
            }
        }
        .foregroundStyle(Theme.text)
    }
}

/// Names the open run and says how it went.
struct RunHeader: View {
    var store: Store
    var state: WindowState
    var run: Session
    var now: Date
    @State private var isWide = true

    var body: some View {
        let key = "run:" + run.id, question = store.snapshot.questions.first { $0.sessionId == run.id }, isOps = store.snapshot.isOps(run.agentId)
        PageHeader(agent: run.agentId, title: store.snapshot.title(of: run), size: 20, isOps: isOps, open: { state.openDefinition(of: run.agentId) }, hasKey: state.lane == run.agentId,
                   hasActions: run.isExecuting || run.canRetry || routine != nil || run.threadId?.isEmpty == false || question.map { state.selected != Item.question($0).id } == true) {
            HStack(spacing: 8) {
                Text(verbatim: run.agentId).foregroundStyle(Theme.muted)
                RunMark(run: run, isAsking: question != nil, isOps: isOps)
                Text(question.map { "Waiting for you \(age($0.createdAt, now: now))" } ?? (run.isExecuting ? progress(run, now: now) : run.result.prefix(1).uppercased() + run.result.dropFirst() + (run.isTerminal ? " \(age(run.end(now: now), now: now)) ago" : ""))).foregroundStyle(run.failed ? Theme.failed : Theme.text)
                if isWide { Text(verbatim: times).foregroundStyle(Theme.muted) }
            }
            .font(.fleet(13)).monospacedDigit().lineLimit(1).padding(.top, 2)
            if !isWide { Text(verbatim: times).font(.fleet(13)).monospacedDigit().foregroundStyle(Theme.muted).lineLimit(1) }
        } actions: {
            Group {
                // Unless it's right below.
                if let question, state.selected != Item.question(question).id { Button("Answer") { state.pick(question) }.buttonStyle(FleetButton(look: .solid)).help("Go to its question") }
                if run.isExecuting { Button("Stop…") { state.confirming = .stop(run.id) }.tip(.stop, "Stop this run") }
                if run.canRetry { Button("Retry…") { state.confirming = .retry(run.id) }.tip(.again, "Run it again") }
                if isWide, let id = run.threadId, !id.isEmpty { Button("Open thread") { open(id, key) }.help("Open the thread this run belongs to") }
                if isWide, let routine { Button("Open routine") { state.open(routine: routine, of: run.agentId) }.help("Its schedule, instructions and settings") }
            }
            .disabled(store.offline != nil || store.working.contains(key))
        } corner: {
            if !isWide, routine != nil || run.threadId?.isEmpty == false {
                MoreMenu(name: "this run") {
                    if let id = run.threadId, !id.isEmpty { Button("Open Thread") { open(id, key) } }
                    if let routine { Button("Open Routine") { state.open(routine: routine, of: run.agentId) } }
                }
                .disabled(store.offline != nil)
            }
            CloseButton(name: "run", escapes: state.confirming == nil) { state.back() }
        }
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.wide } action: { isWide = $0 }
    }

    private var routine: String? { run.routineId.flatMap { $0.isEmpty ? nil : $0 } }

    /// When it ran and for how long.
    private var times: String {
        let start = [dayName(run.start), clock(run.start)].filter { !$0.isEmpty }.joined(separator: " ")
        return !run.isTerminal ? "since \(start)" : "\(start) to \(clock(run.end(now: now))), \(length(run, now: now))"
    }

    private func open(_ id: String, _ key: String) { state.follow(thread: id) { store.report($0, key) } }
}

struct RunView: View {
    var store: Store
    var state: WindowState
    var run: Session
    var now: Date
    @State private var trace: Trace?
    @State private var posts: [Post] = []
    @State private var isWide = true
    @State private var isWidest = false

    var body: some View {
        let hasSteps = trace?.steps.isEmpty == false || trace?.artifacts.isEmpty == false, splits = isWidest && hasSteps
        HStack(alignment: .top, spacing: isWidest ? 56 : Measure.gutter) {
            ScrollView {
                HStack(alignment: .top, spacing: 56) {
                    VStack(alignment: .leading, spacing: 26) {
                        VStack(alignment: .leading, spacing: 14) { questions; outcome; facts }
                        conversation(hasSteps)
                        if !splits { steps(hasSteps) }
                        if !isWide { siblings }
                    }
                    .frame(maxWidth: splits ? 520 : Measure.work, alignment: .leading)
                    if splits { steps(hasSteps).frame(maxWidth: Measure.work, alignment: .leading) }
                }
                .foregroundStyle(Theme.text).padding(.vertical, 22).padding(.trailing, 12).padding(.leading, 8).frame(maxWidth: .infinity, alignment: .leading)
            }
            // The open run's highlight reaches a little past the text.
            .frame(maxWidth: splits ? .infinity : Measure.work + 20).padding(.leading, -8)
            if isWide {
                ScrollView { siblings.padding(.vertical, 22).padding(.horizontal, 8) }.scrollIndicators(.never)
                    .frame(minWidth: Measure.rail + 16, maxWidth: isWidest ? (splits ? 420 : 620) : Measure.rail + 16).padding(.horizontal, -8)
            }
        }
        .padding(.horizontal, Measure.edge).frame(maxWidth: .infinity, alignment: .leading)
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.wide } action: { isWide = $0 }
        .onGeometryChange(for: Bool.self) { $0.size.width >= Measure.widest } action: { isWidest = $0 }
        // The page is still worth reading without it.
        .task(id: run) { if let fresh = try? await store.posts(before: run), !Task.isCancelled, posts != fresh { posts = fresh } }
        .onDisappear { store.clearProblem("run:" + run.id) }
    }

    /// What came of it.
    @ViewBuilder private var outcome: some View {
        if let trouble = run.trouble {
            VStack(alignment: .leading, spacing: 6) {
                Notes(text: trouble, lazy: false, size: 16)
                if run.canRetry { Text("Retry picks up from where it stopped.").font(.fleet(13.5)).foregroundStyle(Theme.muted) }
            }
            .fixedSize(horizontal: false, vertical: true).padding(.vertical, 14).padding(.horizontal, 16).frame(maxWidth: .infinity, alignment: .leading)
            .background(run.wasCutShort ? Theme.field : Theme.failed.opacity(0.13), in: .rect(cornerRadius: 6))
        }
        if let summary = run.summary, !summary.isEmpty { Notes(text: summary, lazy: false, size: 16) }
        // The agent's own verdict, unless the summary already says it.
        if let detail = run.outcomeDetail, !detail.isEmpty, detail != run.summary {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                RunMark(run: run, isAsking: false, isOps: false)
                Text(verbatim: run.result.prefix(1).uppercased() + run.result.dropFirst() + ". " + cleanLine(detail)).textSelection(.enabled).fixedSize(horizontal: false, vertical: true)
            }
            .font(.fleet(14)).frame(maxWidth: 660, alignment: .leading)
        }
    }

    private var facts: some View {
        HStack(spacing: 18) {
            // What it ran on, its turns and its cost. The header has the times.
            let facts = trace?.facts ?? [], source = run.source.lowercased() == store.snapshot.title(of: run).lowercased() ? [] : [run.source]
            Text(verbatim: (source + facts.prefix(1) + facts.dropFirst().filter { $0.hasPrefix("$") || $0.contains("turn") }).joined(separator: ", ")).font(.fleet(13)).foregroundStyle(Theme.muted).textSelection(.enabled)
            links
        }
    }

    /// The steps already hold what the agent said, when there are any.
    @ViewBuilder private func conversation(_ hasSteps: Bool) -> some View {
        let shown = posts.filter { !hasSteps || $0.authorId != run.agentId }
        if trace != nil, !shown.isEmpty {
            VStack(alignment: .leading, spacing: 12) {
                SectionTitle(shown[0].authorId == run.agentId ? "What it said" : "What it was asked")
                ForEach(shown) { post in PostRow(post: post, isOps: store.snapshot.isOps(post.authorId)) }
            }
        }
    }

    private func steps(_ hasSteps: Bool) -> some View {
        VStack(alignment: .leading, spacing: 14) {
            if hasSteps { SectionTitle("What it did") } else if trace != nil, run.isTerminal, !run.isQuiet { Text("No steps were recorded.").font(.fleet(13.5)).foregroundStyle(Theme.muted) }
            RunTrace(store: store, state: state, run: run, trace: $trace)
        }
    }

    /// The runs around this one of the same routine, thread or agent, so you can tell whether it went as usual.
    @ViewBuilder private var siblings: some View {
        let asking = Set(store.snapshot.questions.compactMap(\.sessionId)), isOps = store.snapshot.isOps(run.agentId)
        let (title, runs) = alike, routine = run.routineId.flatMap { $0.isEmpty ? nil : $0 }
        if runs.count > 1 || routine != nil {
            let at = runs.firstIndex { $0.id == run.id } ?? 0, from = max(min(at - 5, runs.count - 12), 0)
            VStack(alignment: .leading, spacing: 2) {
                SectionTitle(title).padding(.bottom, 4)
                ForEach(runs[from..<min(from + 12, runs.count)]) { other in
                    let isAsking = asking.contains(other.id), isOpen = other.id == run.id
                    Button { state.open(other) } label: {
                        HStack(spacing: 10) {
                            RunMark(run: other, isAsking: isAsking, isOps: isOps)
                            Text([dayName(other.start), clock(other.start)].filter { !$0.isEmpty }.joined(separator: " ")).fixedSize()
                            Text(verbatim: isAsking ? "Waiting for you" : other.said).foregroundStyle(other.failed ? Theme.failed : isOpen ? Theme.text : Theme.muted).lineLimit(1)
                            Spacer(minLength: 0)
                            Text(length(other, now: now)).foregroundStyle(Theme.muted).fixedSize()
                        }
                        .font(.fleet(13, isOpen ? 600 : 400)).monospacedDigit().padding(.vertical, 6).contentShape(.rect)
                    }
                    .buttonStyle(RowStyle()).background { RoundedRectangle(cornerRadius: 4).fill(isOpen ? Theme.selected : .clear).padding(.horizontal, -8) }.help(other.said)
                    .accessibilityAddTraits(isOpen ? .isSelected : [])
                }
                if let routine { SkippedChecks(store: store, state: state, agent: run.agentId, routine: routine, now: now).padding(.top, 6) }
            }
        }
    }

    /// Newest first.
    private var alike: (String, [Session]) {
        var runs = store.snapshot.runs[run.agentId] ?? []
        if !runs.contains(where: { $0.id == run.id }) { runs.append(run) }
        // The thread's own list goes back further.
        if let detail = state.detail, detail.thread.id == run.threadId { runs += (detail.sessions ?? []).filter { old in !runs.contains { $0.id == old.id } } }
        runs.sort { $0.start > $1.start }
        if let routine = run.routineId, !routine.isEmpty { return ("Runs of this routine", runs.filter { $0.routineId == routine }) }
        if let thread = run.threadId, !thread.isEmpty { 
            let same = runs.filter { $0.threadId == thread }
            // On its own it has nothing to be compared with, so the agent's other work is.
            return same.count > 1 ? ("Runs in this thread", same) : ("Recent runs by \(run.agentId)", runs)
        }
        return ("Other work by \(run.agentId)", runs.filter { $0.routineId?.isEmpty != false && $0.threadId?.isEmpty != false })
    }

    @ViewBuilder private var links: some View {
        Button("Raw log") { state.overlay = .log(run) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).tip(.log)
        if let link = run.prUrl.flatMap(URL.init(string:)), link.scheme == "https" {
            Link("Open pull request", destination: link).buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).tip(.pullRequest, link.absoluteString)
        }
    }

    @ViewBuilder private var questions: some View {
        if let notice = store.problems["run:" + run.id] { NoticeRow(notice: notice) }
        if state.confirming == .stop(run.id), run.isExecuting {
            ConfirmRow(question: "Stop this run?", detail: "\(run.agentId) stops where it is. You can’t undo that.", verb: "Stop run", state: state) { await store.stop(run) }
        } else if state.confirming == .retry(run.id), run.canRetry {
            ConfirmRow(question: "Retry this run?", detail: "\(run.agentId) picks up from where it stopped. Anything it already did stays done.", verb: "Retry run", state: state) { await store.retry(run) }
        }
    }
}
