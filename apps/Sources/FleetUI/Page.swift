import FleetKit
import SwiftUI

/// The measures every page shares, so that what's in one lines up with what's in the next.
enum Measure {
    static let edge = 28.0, mark = 42.0, work = 760.0, gutter = 64.0, rail = 300.0
    /// The narrowest page with room for a rail beside the work.
    static let wide = 840.0
    /// The narrowest page with room for a third column.
    static let widest = 1400.0

    /// The work and the rail both grow with the page, so a big window isn't left half empty.
    static func work(_ isWidest: Bool) -> Double { isWidest ? 800 : work }
    static func rail(_ isWidest: Bool) -> Double { isWidest ? 340 : rail }
}

/// Whose page it is and what you can do there.
struct PageHeader<Under: View, Actions: View, Corner: View>: View {
    /// The agent whose mark it carries, if it's about one.
    var agent: String?
    var title: String
    var size = 22.0
    var isOps = false
    /// Leads to the agent, where the page isn't already its own.
    var open: (() -> Void)?
    /// Whether the shortcut leads to the same agent, which isn't so while another one is selected.
    var hasKey = true
    @ViewBuilder var under: Under
    @ViewBuilder var actions: Actions
    @ViewBuilder var corner: Corner

    var body: some View {
        HStack(alignment: .top, spacing: 16) {
            if let agent {
                let glyph = Glyph(agent, size: Measure.mark, color: Theme.agent(agent, isOps: isOps))
                Group {
                    if let open { Button(action: open) { glyph.contentShape(.rect) }.buttonStyle(.plain).help("Open \(agent)" + (hasKey ? " (\(Shortcut.definition.keys))" : "")).accessibilityLabel("Open \(agent)") } else { glyph }
                }
                .padding(.top, 4)
            }
            VStack(alignment: .leading, spacing: 1) {
                Text(verbatim: title).font(.fleet(size, 660, width: 94)).lineLimit(2).fixedSize(horizontal: false, vertical: true).accessibilityAddTraits(.isHeader)
                under
            }
            Spacer(minLength: 12)
            HStack(spacing: 8) { actions }.buttonStyle(FleetButton(look: .outline)).fixedSize().padding(.top, 6)
            HStack(spacing: 0) { corner }.padding(.top, 6)
        }
        .foregroundStyle(Theme.text).padding(.leading, Measure.edge).padding(.trailing, 16).padding(.top, 16).padding(.bottom, 14)
        .background(isOps ? Theme.ops.opacity(0.13) : .clear)
        .overlay(alignment: .bottom) { Theme.rule.opacity(0.6).frame(height: 1) }
    }
}

/// Closes a page, and takes Escape unless something on the page needs it first.
struct CloseButton: View {
    var name: String
    var escapes: Bool
    var ink = Theme.muted
    var action: () -> Void

    var body: some View {
        Button(action: action) {
            Image(systemName: "xmark").font(.system(size: 12, weight: .semibold)).foregroundStyle(ink).frame(width: 28, height: 32).contentShape(.rect)
        }
        .buttonStyle(.plain).keyboardShortcut(escapes ? .cancelAction : nil).help("Close (Esc)").accessibilityLabel("Close \(name)")
    }
}

/// Where clicking leads, in a word.
struct Onward: View {
    var verb: String
    init(_ verb: String) { self.verb = verb }

    var body: some View {
        HStack(spacing: 5) { Text(verb).font(.fleet(14, 620)); Image(systemName: "arrow.right").font(.system(size: 11, weight: .semibold)).accessibilityHidden(true) }.fixedSize()
    }
}

/// Darkens whatever it's on a little, for something large that can be clicked on a colored band.
struct InkRow: ButtonStyle {
    @State private var pointed = false

    func makeBody(configuration: Configuration) -> some View {
        configuration.label.multilineTextAlignment(.leading).padding(8).background(Theme.ink.opacity(configuration.isPressed ? 0.12 : pointed ? 0.06 : 0), in: .rect(cornerRadius: 6)).padding(-8).onHover { pointed = $0 }
    }
}

/// What a page's less common actions fold into.
struct MoreMenu<Content: View>: View {
    var name: String
    @ViewBuilder var content: Content

    var body: some View {
        Menu { content } label: {
            Image(systemName: "ellipsis").font(.system(size: 14, weight: .semibold)).foregroundStyle(Theme.muted).frame(width: 30, height: 32).contentShape(.rect)
        }
        .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).fixedSize().help("More").accessibilityLabel("More for \(name)")
    }
}

/// The one thing on a page that matters most now, across its whole width. Its color says which kind it is
/// before you've read it, and its button deals with it.
struct Band<Mark: View, Words: View, Action: View>: View {
    var color: Color
    var ink = Theme.text
    @ViewBuilder var mark: Mark
    @ViewBuilder var words: Words
    @ViewBuilder var action: Action

    var body: some View {
        HStack(spacing: 16) {
            mark.frame(width: Measure.mark).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) { words }
            Spacer(minLength: 12)
            action.fixedSize()
        }
        .foregroundStyle(ink).padding(.horizontal, Measure.edge).padding(.vertical, 11).frame(maxWidth: .infinity, alignment: .leading).background(color)
        .accessibilityElement(children: .contain)
    }
}
