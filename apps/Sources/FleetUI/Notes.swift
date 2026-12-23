import FleetKit
import SwiftUI

/// Anything longer than a line that an agent wrote or reads, set the way GitHub sets Markdown. It's in the
/// system's font, so it reads as a document and not as part of the app.
struct Notes: View {
    static let measure = 740.0
    var text: String
    /// Long files build only what's on screen. Posts are short, and a list needs their exact height.
    var lazy = true
    var ink = Theme.text
    var size = 15.0
    var links = Theme.working

    var body: some View {
        let blocks = Array(Block.parse(text).flatMap(broken).enumerated())
        Group {
            if lazy { LazyVStack(alignment: .leading, spacing: 0) { rows(blocks) } } else { VStack(alignment: .leading, spacing: 0) { rows(blocks) } }
        }
        .font(.system(size: size)).foregroundStyle(ink).textSelection(.enabled)
    }

    /// Only a wall of text gets breaks its author didn't put there.
    private func broken(_ block: Block) -> [Block] {
        if case .text(let text) = block { Block.paragraphs(text, over: 700, about: 420).map(Block.text) } else { [block] }
    }

    private func rows(_ blocks: [(offset: Int, element: Block)]) -> some View {
        ForEach(blocks, id: \.offset) { at, block in
            row(block).frame(maxWidth: Self.measure, alignment: .leading).fixedSize(horizontal: false, vertical: true).padding(.top, at == 0 ? 0 : gap(blocks[at - 1].element, block))
        }
    }

    private func gap(_ above: Block, _ below: Block) -> Double {
        switch (above, below) {
        case (_, .heading), (_, .rule), (.rule, _): size * 1.6
        case (.item, .item): size * 0.28
        default: size
        }
    }

    @ViewBuilder private func row(_ block: Block) -> some View {
        switch block {
        case .heading(let level, let text):
            let large = size * (level == 1 ? 1.7 : level == 2 ? 1.4 : level == 3 ? 1.18 : 1)
            VStack(alignment: .leading, spacing: large * 0.3) {
                ProseText(raw: text, size: large, links: links, weight: .semibold)
                if level < 3 { Theme.line.frame(height: 1) }
            }
            .accessibilityElement(children: .combine).accessibilityAddTraits(.isHeader)
        case .item(let depth, let mark, let text):
            HStack(alignment: .firstTextBaseline, spacing: size * 0.55) {
                Text(verbatim: mark).monospacedDigit().frame(minWidth: size * 1.2, alignment: .trailing)
                ProseText(raw: text, size: size, links: links)
            }
            .padding(.leading, Double(depth) * size * 1.75)
        case .code(let text, let language): CodeBlock(text: text, language: language, size: size * 0.85)
        case .chart(let chart): ChartView(chart: chart)
        case .table(let rows): TableView(rows: rows, size: size - 0.5, links: links)
        case .fields(let rows): TableView(rows: rows, size: size - 0.5, links: links, isFields: true)
        case .quote(let text):
            ProseText(raw: text, size: size, links: links).foregroundStyle(Theme.muted).padding(.leading, size + 3).overlay(alignment: .leading) { Theme.line.frame(width: 3) }
        case .rule: Theme.line.frame(height: 2)
        case .text(let text): ProseText(raw: text, size: size, links: links)
        }
    }
}

/// A paragraph. The rounded grey behind its code is drawn by a second copy of the words underneath, because a text
/// that draws itself can't be selected.
struct ProseText: View {
    var raw: String
    var size: Double
    var links: Color
    var weight = Font.Weight.regular
    var alignment = TextAlignment.leading

    var body: some View {
        let phrases = Phrase.parse(raw), words = padded(phrases)
        set(words.reduce(Text(verbatim: "")) { Text("\($0)\(Text($1.0))") })
            .background {
                if phrases.contains(where: \.isCode) {
                    set(words.reduce(Text(verbatim: "")) { all, word in word.1 ? Text("\(all)\(Text(word.0).customAttribute(ChipMark()))") : Text("\(all)\(Text(word.0))") })
                        .textRenderer(Chips(size: size)).textSelection(.disabled).allowsHitTesting(false).accessibilityHidden(true)
                }
            }
    }

    /// The same shape both times, so the copy breaks its lines where the words do.
    private func set(_ text: Text) -> some View {
        text.font(.system(size: size, weight: weight)).lineSpacing(size * 0.3).multilineTextAlignment(alignment)
            .fixedSize(horizontal: false, vertical: true).frame(maxWidth: .infinity, alignment: alignment == .trailing ? .trailing : .leading)
    }

    /// Room for the grey on both sides of code, without adding a character that you'd copy.
    private func padded(_ phrases: [Phrase]) -> [(AttributedString, Bool)] {
        phrases.enumerated().map { at, phrase in
            var run = message([phrase], size: size, links: links, isProse: true)
            if phrase.isCode || at + 1 < phrases.count && phrases[at + 1].isCode, !run.characters.isEmpty {
                run[run.index(beforeCharacter: run.endIndex)..<run.endIndex].kern = size * 0.36
            }
            return (run, phrase.isCode)
        }
    }
}

private struct ChipMark: TextAttribute {}

private struct Chips: TextRenderer {
    var size: Double

    func draw(layout: Text.Layout, in context: inout GraphicsContext) {
        for line in layout {
            var boxes: [CGRect] = []
            for run in line where run[ChipMark.self] != nil {
                let box = run.typographicBounds.rect
                // One code can come in pieces, such as around a character from another font.
                if let last = boxes.last, box.minX - last.maxX < 1 { boxes[boxes.count - 1] = last.union(box) } else { boxes.append(box) }
            }
            for box in boxes {
                let room = CGRect(x: box.minX - size * 0.32, y: box.minY - size * 0.12, width: box.width + size * 0.32, height: box.height + size * 0.24)
                context.fill(Path(roundedRect: room, cornerRadius: size * 0.36), with: .color(Theme.chip))
            }
        }
    }
}

/// Scrolls sideways, so a command stays on its own line.
private struct CodeBlock: View {
    var text: String
    var language: String
    var size: Double
    @State private var isPointed = false
    @State private var isCopied = false

    var body: some View {
        ScrollView(.horizontal) {
            Text(colored).font(.system(size: size, design: .monospaced)).lineSpacing(size * 0.3).fixedSize().padding(16)
        }
        .scrollBounceBehavior(.basedOnSize, axes: .horizontal).scrollIndicators(.automatic)
        .frame(maxWidth: .infinity, alignment: .leading).background(Theme.tint, in: .rect(cornerRadius: 6)).clipShape(.rect(cornerRadius: 6))
        .overlay(alignment: .topTrailing) {
            Button { copyText(text); isCopied = true } label: {
                Image(systemName: isCopied ? "checkmark" : "square.on.square").font(.system(size: 12)).foregroundStyle(Theme.muted).frame(width: 28, height: 28)
                    .background(Theme.tint, in: .rect(cornerRadius: 6)).overlay { RoundedRectangle(cornerRadius: 6).strokeBorder(Theme.line) }.contentShape(.rect)
            }
            .buttonStyle(.plain).padding(7).opacity(isShown ? 1 : 0).help("Copy").accessibilityLabel("Copy code")
        }
        .onHover { isPointed = $0; if !$0 { isCopied = false } }
    }

    private var isShown: Bool {
        #if os(macOS)
        isPointed
        #else
        true
        #endif
    }

    private var colored: AttributedString {
        Token.parse(clean(text), language: language).reduce(into: AttributedString()) { out, token in
            var run = AttributedString(token.text)
            switch token.kind {
            case .plain: break
            case .keyword: run.foregroundColor = Theme.codeKeyword
            case .string: run.foregroundColor = Theme.codeString
            case .value: run.foregroundColor = Theme.codeValue
            case .call: run.foregroundColor = Theme.codeCall
            case .comment: run.foregroundColor = Theme.muted
            }
            out += run
        }
    }
}

/// A grid with every other row tinted. Numbers line up on the right.
private struct TableView: View {
    var rows: [[String]]
    var size: Double
    var links: Color
    /// The names are down the side instead of along the top.
    var isFields = false

    var body: some View {
        let count = rows.map(\.count).max() ?? 0, right = (0..<count).map(isNumbers)
        Columns(count: count) {
            ForEach(0..<rows.count * count, id: \.self) { at in
                let row = at / count, column = at % count, isName = isFields ? column == 0 : row == 0
                ProseText(raw: column < rows[row].count ? rows[row][column] : "", size: size, links: links, weight: isName ? .semibold : .regular, alignment: right[column] ? .trailing : .leading)
                    .monospacedDigit().padding(.horizontal, 13).padding(.vertical, 7).frame(maxHeight: .infinity)
                    .background(row % 2 == (isFields ? 1 : 0) && row > 0 ? Theme.tint : .clear).overlay { Rectangle().strokeBorder(Theme.line) }
            }
        }
    }

    private func isNumbers(_ column: Int) -> Bool {
        let cells = rows.dropFirst().compactMap { column < $0.count ? $0[column] : nil }.filter { !$0.isEmpty }
        return !isFields && !cells.isEmpty && cells.allSatisfy { $0.count < 14 && $0.contains(where: \.isNumber) && $0.allSatisfy { !$0.isLetter || "msMGKBhk".contains($0) } && !$0.contains("#") }
    }
}

/// Columns as wide as what they hold. When that's too much, the widest ones give way first.
private struct Columns: Layout {
    var count: Int

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let sizes = measure(subviews, proposal.width ?? .infinity)
        return CGSize(width: sizes.widths.reduce(0, +), height: sizes.heights.reduce(0, +))
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        let sizes = measure(subviews, proposal.width ?? bounds.width)
        var y = bounds.minY
        for (row, height) in sizes.heights.enumerated() {
            var x = bounds.minX
            for (column, width) in sizes.widths.enumerated() where row * count + column < subviews.count {
                // One more each way, so neighbors share a line.
                subviews[row * count + column].place(at: CGPoint(x: x, y: y), proposal: ProposedViewSize(width: width + (column < count - 1 ? 1 : 0), height: height + (row < sizes.heights.count - 1 ? 1 : 0)))
                x += width
            }
            y += height
        }
    }

    private func measure(_ subviews: Subviews, _ room: Double) -> (widths: [Double], heights: [Double]) {
        guard count > 0 else { return ([], []) }
        var widths: [Double] = (0..<count).map { column in
            let all = stride(from: column, to: subviews.count, by: count).map { Double(subviews[$0].sizeThatFits(.unspecified).width.rounded(.up)) }
            return all.max() ?? 0
        }
        if widths.reduce(0, +) > room {
            var left = room, open = count, limit = room
            for width in widths.sorted() { limit = left / Double(open); if width > limit { break }; left -= width; open -= 1 }
            widths = widths.map { min($0, limit) }
        }
        let heights: [Double] = stride(from: 0, to: subviews.count, by: count).map { row in
            let all = (0..<count).map { Double(subviews[row + $0].sizeThatFits(ProposedViewSize(width: widths[$0], height: nil)).height) }
            return all.max() ?? 0
        }
        return (widths, heights)
    }
}

/// A document in a frame, with its name on top and what you can do with it beside that.
struct FileFrame<Actions: View, Content: View>: View {
    var name: String
    @ViewBuilder var actions: Actions
    @ViewBuilder var content: Content

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            top
            content.padding(.horizontal, 28).padding(.vertical, 26).frame(maxWidth: .infinity, alignment: .leading)
        }
        .frame(maxWidth: Notes.measure + 56, alignment: .leading)
        .clipShape(.rect(cornerRadius: 6)).overlay { RoundedRectangle(cornerRadius: 6).strokeBorder(Theme.line).allowsHitTesting(false) }
    }

    private var top: some View {
        HStack(spacing: 8) {
            Image(systemName: "doc.text").font(.system(size: 12)).foregroundStyle(Theme.muted).accessibilityHidden(true)
            Text(verbatim: cleanLine(name)).font(.system(size: 12.5, weight: .semibold, design: .monospaced)).foregroundStyle(Theme.working).lineLimit(1).truncationMode(.middle).textSelection(.enabled)
            Spacer(minLength: 12)
            actions
        }
        .padding(.horizontal, 16).frame(height: 42).background(Theme.tint)
        .overlay(alignment: .bottom) { Theme.line.frame(height: 1) }
    }
}
