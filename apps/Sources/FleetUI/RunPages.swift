import FleetKit
import SwiftUI

/// What the agent said and did, with its tool calls folded together. Loaded only while a run is open.
struct RunTrace: View {
    var store: Store
    var state: WindowState
    var run: Session
    @Binding var trace: Trace?
    @State private var problem: String?
    @State private var open: Set<Int64> = []

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            if let trace {
                ForEach(Array(trace.artifacts.enumerated()), id: \.offset) { _, artifact in link(artifact) }
                ForEach(trace.steps) { step in row(step) }
            }
            if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) }
        }
        // The ones you opened or closed by hand follow the rest again.
        .onChange(of: state.showsSteps) { open = [] }
        .task(id: run) {
            // Agents don't announce each step, so a run that's still going is read again.
            repeat {
                do {
                    let fresh = try await store.trace(of: run.id)
                    guard !Task.isCancelled else { return }
                    if trace != fresh { trace = fresh }
                    problem = nil
                } catch {
                    guard !Task.isCancelled else { return }
                    problem = (error as? FleetError)?.text ?? "Couldn’t load what this run did."
                }
                guard run.isExecuting else { return }
                try? await Task.sleep(for: .seconds(4), tolerance: .seconds(1))
            } while !Task.isCancelled
        }
    }

    @ViewBuilder private func row(_ step: Trace.Step) -> some View {
        switch step {
        case .said(_, let by, let text, let at):
            VStack(alignment: .leading, spacing: 3) {
                HStack(spacing: 8) {
                    Text(by ?? run.agentId).font(.fleet(13.5, 640))
                    Text(clock(at)).font(.fleet(12)).foregroundStyle(Theme.muted)
                }
                Notes(text: text, lazy: false, leads: true).fixedSize(horizontal: false, vertical: true)
            }
        case .tools(let id, let tools):
            let isOpen = open.contains(id) != state.showsSteps
            VStack(alignment: .leading, spacing: 8) {
                Button { open.formSymmetricDifference([id]) } label: {
                    HStack(spacing: 8) {
                        Image(systemName: "chevron.right").font(.system(size: 9, weight: .semibold)).rotationEffect(.degrees(isOpen ? 90 : 0))
                            .accessibilityHidden(true)
                        Text(Trace.summary(tools))
                        let failed = tools.count(where: \.failed)
                        if failed > 0 { Text("\(failed) failed").foregroundStyle(Theme.failed) }
                    }
                    .font(.fleet(13)).foregroundStyle(Theme.muted).contentShape(.rect)
                }
                .buttonStyle(.plain).help("\(isOpen ? "Hide" : "Show") these steps (\(Shortcut.steps.keys) for every step)").accessibilityHint(isOpen ? "Hides each step" : "Shows each step")
                if isOpen {
                    VStack(alignment: .leading, spacing: 5) {
                        ForEach(Array(tools.enumerated()), id: \.offset) { _, tool in
                            ToolRow(store: store, run: run, tool: tool)
                        }
                    }
                    .padding(.leading, 17)
                }
            }
        case .note(_, let text, let bad):
            Text(verbatim: clean(text)).font(.system(size: 12, design: .monospaced)).lineSpacing(2).lineLimit(40)
                .foregroundStyle(bad ? Theme.failed : Theme.text).textSelection(.enabled)
        }
    }

    private func link(_ artifact: Trace.Artifact) -> some View { ArtifactLink(artifact: artifact) }
}

struct ArtifactLink: View {
    var artifact: Trace.Artifact

    var body: some View {
        let label = cleanLine(artifact.label.isEmpty ? artifact.kind : artifact.label)
        if let url = URL(string: artifact.location), url.scheme == "https" {
            Link(destination: url) { HStack(spacing: 5) { Text(label); Image(systemName: "arrow.up.right").font(.system(size: 9, weight: .semibold)).foregroundStyle(Theme.muted) } }.font(.fleet(13, 560)).foregroundStyle(Theme.text).help(url.absoluteString)
        } else {
            Text(verbatim: label + ": " + cleanLine(artifact.location)).font(.fleet(13)).textSelection(.enabled)
        }
    }
}

/// One tool call. What it was given and what came back load when you open it.
private struct ToolRow: View {
    var store: Store
    var run: Session
    var tool: Trace.Tool
    @State private var open = false
    @State private var detail: ToolDetail?
    @State private var problem: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Button { open.toggle() } label: {
                HStack(alignment: .firstTextBaseline, spacing: 10) {
                    Text(verbatim: tool.name).font(.fleet(12, 560)).foregroundStyle(tool.failed ? Theme.failed : Theme.muted)
                        .lineLimit(1).frame(width: 74, alignment: .leading)
                    Text(verbatim: tool.target).font(.system(size: 12, design: .monospaced)).lineLimit(open ? nil : 3).multilineTextAlignment(.leading)
                }
                .contentShape(.rect)
            }
            .buttonStyle(.plain).accessibilityHint(open ? "Hides what came back" : "Shows what came back")
            if open {
                VStack(alignment: .leading, spacing: 10) {
                    if let detail {
                        if !detail.input.isEmpty { part("Given", detail.input) }
                        if let result = detail.result {
                            part(detail.full.map { "Came back, first \(result.count) of \($0) characters" } ?? "Came back", result.isEmpty ? "Nothing" : result)
                        } else { Text("Nothing has come back yet.").font(.fleet(12.5)).foregroundStyle(Theme.muted) }
                    } else if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) }
                }
                .padding(.leading, 84).padding(.bottom, 6)
                // The result can arrive after this opens.
                .task(id: run.isExecuting) {
                    repeat {
                        do {
                            let found = try await store.detail(of: tool, in: run.id)
                            guard !Task.isCancelled else { return }
                            (detail, problem) = (found, found == nil ? "Fleet didn’t record this call." : nil)
                        } catch { if !Task.isCancelled { problem = (error as? FleetError)?.text ?? "Couldn’t load this call." } }
                        guard run.isExecuting, detail?.result == nil else { return }
                        try? await Task.sleep(for: .seconds(4), tolerance: .seconds(1))
                    } while !Task.isCancelled
                }
            }
        }
    }

    private func part(_ title: String, _ text: String) -> some View {
        VStack(alignment: .leading, spacing: 5) {
            HStack(spacing: 12) {
                Text(title).font(.fleet(12.5)).foregroundStyle(Theme.muted)
                Button("Copy") { copyText(text) }.buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).accessibilityLabel("Copy \(title)")
            }
            Capped(limit: 260) {
                ScrollView { Text(verbatim: clean(text)).font(.system(size: 12, design: .monospaced)).lineSpacing(2).textSelection(.enabled).padding(10).frame(maxWidth: .infinity, alignment: .leading) }
            }
            .background(Theme.raised, in: .rect(cornerRadius: 4))
        }
    }
}

struct LogView: View {
    var store: Store
    var state: WindowState
    var run: Session
    @State private var log: RawLog?
    @State private var lines: [(id: Int, text: String)] = []
    @State private var problem: String?
    @State private var query = ""
    @State private var open: Set<Int> = []
    @FocusState private var focused: Bool

    var body: some View {
        let found = query.isEmpty ? lines : lines.filter { $0.text.localizedCaseInsensitiveContains(query) }
        Overlay(title: "Raw log", width: 980, close: { state.overlay = nil }) {
            HStack(spacing: 14) {
                TextField(text: $query) { Text("Find in this log").foregroundStyle(Theme.muted) }
                    .textFieldStyle(.plain).font(.fleet(14)).foregroundStyle(Theme.text).focused($focused)
                if !query.isEmpty { Text(counted(found.count, "line", "lines")).font(.fleet(12.5)).foregroundStyle(Theme.muted) }
                Button("Copy log") { copyText(log?.raw ?? "") }.disabled(log?.raw.isEmpty != false)
                Button("Copy attach command") { copyText("fleet attach " + run.id) }.help("Paste it in a terminal to join this session")
            }
            .buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).lineLimit(1).padding(.horizontal, 20).padding(.vertical, 11)
            Theme.rule.frame(height: 1)
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 5) {
                    if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) }
                    if log?.truncated == true { Text("Only the end of this log is shown.").font(.fleet(12.5)).foregroundStyle(Theme.muted) }
                    if log != nil, found.isEmpty { Text(lines.isEmpty ? "Nothing was logged." : "No line matches.").font(.fleet(13.5)).foregroundStyle(Theme.muted) }
                    ForEach(found, id: \.id) { line in
                        let long = line.text.count > 300, isOpen = open.contains(line.id)
                        HStack(alignment: .firstTextBaseline, spacing: 12) {
                            Text("\(line.id)").foregroundStyle(Theme.muted).frame(width: 40, alignment: .trailing).accessibilityHidden(true)
                            VStack(alignment: .leading, spacing: 3) {
                                Text(verbatim: long && !isOpen ? line.text.prefix(300) + "…" : line.text).textSelection(.enabled)
                                if long { Button(isOpen ? "Show less" : "Show all") { if isOpen { open.remove(line.id) } else { open.insert(line.id) } }
                                    .buttonStyle(FleetButton(look: .plain, ink: Theme.muted)) }
                            }
                        }
                        .font(.system(size: 11.5, design: .monospaced)).foregroundStyle(Theme.text)
                    }
                }
                .padding(16).frame(maxWidth: .infinity, alignment: .leading)
            }
            .defaultScrollAnchor(.bottom, for: .initialOffset).frame(maxHeight: 460)
        }
        .onAppear { focused = true }
        .task {
            do {
                let fresh = try await store.log(of: run.id)
                lines = fresh.raw.split(separator: "\n").enumerated().map { ($0.offset + 1, cleanLine(String($0.element))) }
                log = fresh
            } catch { if !Task.isCancelled { problem = (error as? FleetError)?.text ?? "Couldn’t load the log." } }
        }
    }

}
