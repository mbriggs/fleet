import FleetKit
import SwiftUI

/// Says what's wrong with Fleet itself, and opens the details.
struct FaultBanner: View {
    var store: Store
    var state: WindowState

    var body: some View {
        Button { state.overlay = .faults } label: { Banner(text: store.snapshot.faults.map(\.text).joined(separator: ". ")) }
            .buttonStyle(.plain).tip(.faults, "What went wrong").accessibilityHint("Shows what went wrong")
    }
}

/// What went wrong, why, and where to go about it.
struct FaultPanel: View {
    var store: Store
    var state: WindowState

    var body: some View {
        let faults = store.snapshot.faults
        Overlay(title: "What went wrong", width: 600, close: { state.overlay = nil }) {
            Capped(limit: 440) {
                ScrollView {
                    VStack(alignment: .leading, spacing: 20) {
                        ForEach(Array(faults.enumerated()), id: \.offset) { _, fault in row(fault) }
                        if faults.isEmpty { Text("Everything is fine again.").font(.fleet(14)) }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                }
                .scrollBounceBehavior(.basedOnSize)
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
                Button("Open Ops") {
                    state.overlay = nil
                    #if os(macOS)
                    if state.page != .ops { state.toggleOps() }
                    #else
                    // It can be open behind the list.
                    state.start(at: .ops)
                    #endif
                }
                .tip(.ops)
            case .schedules:
                Text("Each stopped itself after failing several times in a row. Resume it once you’ve fixed the cause.").font(.fleet(13.5)).foregroundStyle(Theme.muted)
                ForEach(store.snapshot.agents) { agent in
                    if agent.circuitTripped { Button("Open \(agent.name)") { state.overlay = nil; state.openDefinition(of: agent.name) } }
                    ForEach((agent.routines ?? []).filter(\.circuitTripped), id: \.name) { routine in Button("Open \(routine.name), of \(agent.name)") { state.overlay = nil; state.open(routine: routine.name, of: agent.name) } }
                }
            }
        }
        .buttonStyle(FleetButton(look: .plain))
    }
}
