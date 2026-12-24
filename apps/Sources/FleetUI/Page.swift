import FleetKit
import SwiftUI

/// The measures every page shares, so that what's in one lines up with what's in the next.
enum Measure {
    #if os(macOS)
    static let edge = 28.0, mark = 30.0
    /// The mark and headline on the pages about every agent.
    static let crest = 34.0, headline = 24.0
    #else
    static let edge = 20.0, mark = 32.0
    static let crest = 35.0, headline = 25.0
    #endif
    static let work = 760.0, gutter = 64.0, rail = 300.0
    /// The narrowest page with room for a rail beside the work.
    static let wide = 840.0
    /// The narrowest page with room for a third column.
    static let widest = 1400.0

    /// The work and the rail both grow with the page, so a big window isn't left half empty.
    static func work(_ isWidest: Bool) -> Double { isWidest ? 800 : work }
    static func rail(_ isWidest: Bool) -> Double { isWidest ? 340 : rail }
}

extension EnvironmentValues {
    /// True on a phone while it has room for only one page.
    @Entry var isNarrow = false
}

/// Whose page it is and what you can do there.
struct PageHeader<Under: View, Actions: View, Corner: View>: View {
    /// The agent whose mark it carries, if it's about one.
    var agent: String?
    var title: String
    var size = 20.0
    var isOps = false
    /// Leads to the agent, where the page isn't already its own.
    var open: (() -> Void)?
    /// Whether the shortcut leads to the same agent, which isn't so while another one is selected.
    var hasKey = true
    /// A phone puts the actions in a menu, which shouldn't be there when it would open empty.
    var hasActions = true
    @ViewBuilder var under: Under
    @ViewBuilder var actions: Actions
    @ViewBuilder var corner: Corner

    var body: some View {
        #if os(macOS)
        HStack(alignment: .top, spacing: 16) {
            words
            Spacer(minLength: 12)
            HStack(spacing: 8) { actions }.buttonStyle(FleetButton(look: .outline)).fixedSize().padding(.top, 6)
            HStack(spacing: 0) { corner }.padding(.top, 6)
        }
        .foregroundStyle(Theme.text).padding(.leading, Measure.edge).padding(.trailing, 16).padding(.top, 16).padding(.bottom, 14)
        #else
        // The title gets the width, and the actions go where every phone app has them.
        HStack(alignment: .top, spacing: 12) { words; Spacer(minLength: 0) }
            .foregroundStyle(Theme.text).padding(.horizontal, Measure.edge).padding(.top, 6).padding(.bottom, 12)
            .toolbar {
                if hasActions {
                    ToolbarOverflowMenu { actions; corner }
                }
            }
        #endif
    }

    @ViewBuilder private var words: some View {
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
    }
}

/// The top of a page about every agent.
struct Hero<Mark: View, Words: View, Corner: View>: View {
    var spacing = 8.0
    /// See `PageHeader`.
    var hasActions = true
    @ViewBuilder var mark: Mark
    @ViewBuilder var words: Words
    @ViewBuilder var corner: Corner

    var body: some View {
        #if os(macOS)
        HStack(alignment: .top, spacing: 20) {
            mark
            VStack(alignment: .leading, spacing: spacing) { words }
            Spacer(minLength: 12)
            HStack(spacing: 8) { corner }.fixedSize()
        }
        #else
        HStack(alignment: .top, spacing: 14) {
            mark
            VStack(alignment: .leading, spacing: spacing) { words }
            Spacer(minLength: 0)
        }
        .toolbar {
            if hasActions { ToolbarOverflowMenu { corner } }
        }
        #endif
    }
}

/// Takes Escape for a page that has nothing to close it with.
struct Escape: View {
    var isOn: Bool
    var action: () -> Void

    var body: some View {
        #if os(macOS)
        if isOn { Button("", action: action).keyboardShortcut(.cancelAction).opacity(0).focusable(false).accessibilityHidden(true) }
        #endif
    }
}

/// A few choices side by side, one of them always on.
struct Segments<Option: Hashable, Label: View>: View {
    var options: [Option]
    var picked: Option
    #if os(macOS)
    var height = 24.0
    #else
    var height = 34.0
    #endif
    /// False where they already sit on something.
    var hasGround = true
    var pick: (Option) -> Void
    @ViewBuilder var label: (Option, Bool) -> Label

    var body: some View {
        HStack(spacing: 0) {
            ForEach(options, id: \.self) { option in
                let on = option == picked
                Button { pick(option) } label: {
                    label(option, on).font(.fleet(12.5, 560)).foregroundStyle(on ? Theme.text : Theme.muted).frame(minHeight: height)
                        .background(on ? Theme.text.opacity(0.1) : .clear, in: .capsule).contentShape(.rect)
                }
                .buttonStyle(.plain).accessibilityAddTraits(on ? .isSelected : [])
            }
        }
        .lineLimit(1).fixedSize().background(Theme.text.opacity(hasGround ? 0.05 : 0), in: .capsule).accessibilityElement(children: .contain)
    }
}

/// Closes a page, and takes Escape unless something on the page needs it first.
struct CloseButton: View {
    var name: String
    var escapes: Bool
    var ink = Theme.muted
    var action: () -> Void

    var body: some View {
        // A phone has its own way back.
        #if os(macOS)
        Button(action: action) {
            Image(systemName: "xmark").font(.system(size: 12, weight: .semibold)).foregroundStyle(ink).frame(width: 28, height: 32).contentShape(.rect)
        }
        .buttonStyle(.plain).keyboardShortcut(escapes ? .cancelAction : nil).help("Close (Esc)").accessibilityLabel("Close \(name)")
        #endif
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

/// Marks what the pointer is on, for something large that can be clicked on a colored band.
struct InkRow: ButtonStyle {
    @State private var pointed = false

    func makeBody(configuration: Configuration) -> some View {
        configuration.label.multilineTextAlignment(.leading).padding(8).background(Theme.text.opacity(configuration.isPressed ? 0.12 : pointed ? 0.06 : 0), in: .rect(cornerRadius: 6)).padding(-8).onHover { pointed = $0 }
    }
}

/// What a page's less common actions fold into.
struct MoreMenu<Content: View>: View {
    var name: String
    @ViewBuilder var content: Content

    var body: some View {
        #if os(iOS)
        // It's inside the page's own menu there.
        content
        #else
        Menu { content } label: {
            Image(systemName: "ellipsis").font(.system(size: 14, weight: .semibold)).foregroundStyle(Theme.muted).frame(width: 30, height: 32).contentShape(.rect)
        }
        .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).fixedSize().help("More").accessibilityLabel("More for \(name)")
        #endif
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

    @Environment(\.isNarrow) private var isNarrow

    var body: some View {
        HStack(alignment: isNarrow ? .top : .center, spacing: isNarrow ? 12 : 16) {
            if isNarrow { mark.frame(width: 16, height: 20).accessibilityHidden(true) } else { mark.frame(width: Measure.mark).accessibilityHidden(true) }
            // On a folded phone the button would leave the words too little room.
            let row = isNarrow ? AnyLayout(VStackLayout(alignment: .leading, spacing: 10)) : AnyLayout(HStackLayout(spacing: 0))
            row {
                VStack(alignment: .leading, spacing: 2) { words }
                if !isNarrow { Spacer(minLength: 28) }
                action.fixedSize()
            }
            if isNarrow { Spacer(minLength: 0) }
        }
        // Set in, with what it says still in line with the page.
        .foregroundStyle(ink).padding(.horizontal, 12).padding(.vertical, 11).frame(maxWidth: .infinity, alignment: .leading).background(color, in: .rect(cornerRadius: 10)).padding(.horizontal, Measure.edge - 12)
        .accessibilityElement(children: .contain)
    }
}
