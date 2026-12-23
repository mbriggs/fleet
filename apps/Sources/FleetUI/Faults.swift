import FleetKit
import SwiftUI

/// Says what's wrong with Fleet itself, and opens the details.
struct FaultBanner: View {
    var store: Store
    var state: WindowState

    var body: some View {
        let missed = state.missed(store)
        let words = missed.count == 1 ? ["\(missed[0].agentId.map { "A message from " + $0 } ?? "A message") didn’t reach you: \(cleanLine(missed[0].body).replacingOccurrences(of: "**", with: ""))"] : missed.isEmpty ? [] : ["\(missed.count) messages didn’t reach you"]
        Button { state.overlay = .faults } label: { Banner(text: (store.snapshot.faults.map(\.text) + words).joined(separator: ". "), leads: true) }
            .buttonStyle(.plain).tip(.faults, "What went wrong").accessibilityHint("Shows what went wrong")
    }
}

/// What went wrong, why, and where to go about it.
struct FaultPanel: View {
    var store: Store
    var state: WindowState
    @State private var problem: String?

    var body: some View {
        let faults = store.snapshot.faults, missed = state.missed(store)
        Overlay(title: faults.isEmpty ? "Messages that didn’t reach you" : "What went wrong", width: 600, close: { state.overlay = nil }) {
            VStack(alignment: .leading, spacing: 18) {
                Capped(limit: 440) {
                    ScrollView {
                        VStack(alignment: .leading, spacing: 20) {
                            ForEach(Array(faults.enumerated()), id: \.offset) { _, fault in row(fault) }
                            if !missed.isEmpty {
                                Text("Fleet couldn’t send \(missed.count == 1 ? "this" : "these") outside the app, so \(missed.count == 1 ? "it’s" : "they’re") only here.").font(.fleet(13.5)).foregroundStyle(Theme.muted)
                                ForEach(missed) { row($0) }
                            }
                            if faults.isEmpty, missed.isEmpty { Text("Everything is fine again.").font(.fleet(14)) }
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                    }
                    .scrollBounceBehavior(.basedOnSize)
                }
                if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) }
                if !missed.isEmpty { SubmitButton(state: state, verb: "Got it", ready: true) { state.dismissMissed(store); if store.snapshot.faults.isEmpty { state.overlay = nil } } }
            }
            .foregroundStyle(Theme.text).padding(20)
        }
    }

    private func row(_ fault: Fault) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(verbatim: fault.text).font(.fleet(14.5, 620)).fixedSize(horizontal: false, vertical: true)
            switch fault.kind {
            case .ops:
                Text("Nothing is looking after your agents until Ops runs again.").font(.fleet(13.5)).foregroundStyle(Theme.muted)
                Button("Open Ops") { state.overlay = nil; if state.page != .ops { state.toggleOps(store) } }.tip(.ops)
            case .telegram: Text("Fleet can’t reach Telegram. Until it can, messages and questions show only here.").font(.fleet(13.5)).foregroundStyle(Theme.muted)
            case .schedules:
                Text("Each stopped itself after failing several times in a row. Resume it once you’ve fixed the cause.").font(.fleet(13.5)).foregroundStyle(Theme.muted)
                ForEach(store.snapshot.agents) { agent in
                    if agent.circuitTripped { Button("Open \(agent.name)") { state.overlay = nil; store.select(lane: agent.name); state.openDefinition(of: agent.name, store) } }
                    ForEach((agent.routines ?? []).filter(\.circuitTripped), id: \.name) { routine in Button("Open \(routine.name), of \(agent.name)") { state.overlay = nil; state.open(routine: routine.name, of: agent.name, store) } }
                }
            }
        }
        .buttonStyle(FleetButton(look: .plain))
    }

    private func row(_ update: Update) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 8) {
                if let agent = update.agentId { Glyph(agent, size: 14, color: Theme.text); Text(verbatim: agent).font(.fleet(13.5, 640)) }
                Text([dayName(update.createdAt), clock(update.createdAt)].filter { !$0.isEmpty }.joined(separator: " ")).font(.fleet(12.5)).foregroundStyle(Theme.muted)
            }
            Notes(text: update.body, lazy: false, leads: true).fixedSize(horizontal: false, vertical: true)
            if let why = update.undelivered, !why.isEmpty { Text(verbatim: "Why: " + why).font(.fleet(13)).foregroundStyle(Theme.failed).textSelection(.enabled).fixedSize(horizontal: false, vertical: true) }
            if let run = update.sessionId, !run.isEmpty {
                Button("Open run") {
                    Task {
                        do {
                            let run = try await store.session(run)
                            state.overlay = nil
                            state.open(run, from: store)
                        } catch { problem = (error as? FleetError)?.text ?? "Couldn’t open the run." }
                    }
                }
                .buttonStyle(FleetButton(look: .plain, ink: Theme.muted))
            }
        }
    }
}
