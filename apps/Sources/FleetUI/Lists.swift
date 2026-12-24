import FleetKit
import SwiftUI

struct Banner: View {
    var text: String
    var leads = false

    var body: some View {
        HStack(spacing: 9) {
            Rectangle().fill(Theme.failed).frame(width: 9, height: 9)
            Text(verbatim: text).font(.fleet(13, 560)).foregroundStyle(Theme.text).lineLimit(1)
            if leads { Image(systemName: "chevron.right").font(.system(size: 9, weight: .semibold)).foregroundStyle(Theme.muted) }
            Spacer(minLength: 0)
        }
        .padding(.horizontal, 12).padding(.vertical, 8).contentShape(.rect)
        // A plain background would stretch up behind the title bar.
        .background(Theme.failed.opacity(0.12), in: .rect(cornerRadius: 10)).padding(.horizontal, Measure.edge - 12).padding(.bottom, 4)
    }
}

/// A question is solid, a thread that needs you is outlined, and a failure is a square.
struct Mark: View {
    var item: Item

    var body: some View {
        Group {
            switch item {
            case .question:
                Diamond().fill(Theme.yellow).overlay { Diamond().stroke(Theme.text, lineWidth: 1.2) }.frame(width: 13, height: 13)
            case .thread(let t) where t.isClosed:
                Image(systemName: t.disposition == "verified" ? "checkmark" : "minus").font(.system(size: 9, weight: .bold)).foregroundStyle(Theme.muted)
            case .thread(let t) where t.lastFailed:
                Rectangle().fill(Theme.failed).frame(width: 10, height: 10)
            case .thread(let t) where t.needsAttention:
                Diamond().stroke(Theme.text, lineWidth: 1.2).frame(width: 13, height: 13)
            case .thread(let t) where t.working && t.needsYou:
                Diamond().fill(Theme.yellow).overlay { Diamond().stroke(Theme.text, lineWidth: 1.2) }.frame(width: 11, height: 11)
            case .thread(let t) where t.working:
                Rectangle().fill(Theme.working).frame(width: 12, height: 6)
            case .thread:
                Circle().stroke(Theme.muted, lineWidth: 1.2).frame(width: 8, height: 8)
            }
        }
        .frame(width: 16, height: 16).accessibilityHidden(true)
    }
}

extension Item {
    /// Open, with nothing running, failed or waiting.
    fileprivate var isQuiet: Bool { if case .thread(let t) = self { !t.isClosed && !t.lastFailed && !t.needsAttention && !t.working } else { false } }
}

struct ItemRow: View {
    var item: Item
    var now: Date
    var selected = false
    var isOps = false

    var body: some View {
        HStack(alignment: .top, spacing: 9) {
            Group { if let agent = item.agent { Glyph(agent, size: 16, color: Theme.agent(agent, isOps: isOps)) } else { Mark(item: item) } }.frame(width: 16, height: 16).padding(.top, 1).accessibilityHidden(true)
            // The age shares the second line, so the title gets the full width.
            VStack(alignment: .leading, spacing: 3) {
                Text(verbatim: item.title).font(.fleet(13.5, item.needsYou ? 580 : 440)).foregroundStyle(Theme.text).lineLimit(2)
                HStack(spacing: 8) {
                    HStack(spacing: 5) {
                        // Only where there's something to say. An open thread at rest needs no mark.
                        if !item.isQuiet, item.agent != nil { Mark(item: item).scaleEffect(0.8).frame(width: 13, height: 13) }
                        Text(verbatim: detail).lineLimit(1)
                    }
                    Spacer(minLength: 0)
                    Text(age(item.at, now: now)).lineLimit(1).fixedSize()
                }
                .font(.fleet(12)).foregroundStyle(Theme.muted)
            }
        }
        .multilineTextAlignment(.leading)
        .padding(.vertical, 9).padding(.horizontal, 10)
        .background(selected ? Theme.text.opacity(0.08) : .clear)
        .contentShape(.rect)
        .accessibilityElement(children: .combine)
        .accessibilityAddTraits(selected ? .isSelected : [])
    }

    private var detail: String {
        let agent = item.agent ?? "Fleet"
        switch item {
        case .question: return agent + ", question"
        case .thread(let t):
            if let verdict = t.opsVerdict { return agent + ", " + verdict }
            if t.isClosed { return agent + ", " + t.disposition }
            if t.lastFailed { return agent + ", failed" }
            if t.disposition != "open" { return agent + ", " + t.disposition }
            return !t.working ? agent : agent + (t.needsYou ? ", waiting for you" : ", working")
        }
    }
}

public struct ThreadFilter: Equatable {
    enum Kind: String, CaseIterable { case any = "Any thread", working = "Working", delivered = "Delivered", reviewed = "Reviewed by Ops" }
    var kind = Kind.any
    public internal(set) var agent: String?
    var isOn: Bool { kind != .any || agent != nil }
    var name: String { [kind == .any ? nil : kind.rawValue, agent].compactMap { $0 }.joined(separator: ", ") }

    func keeps(_ item: Item) -> Bool {
        guard case .thread(let t) = item, agent == nil || t.agentId == agent else { return false }
        return switch kind {
        case .any: true
        case .working: t.working
        case .delivered: t.disposition == "delivered"
        case .reviewed: t.review != nil
        }
    }
}
