import CoreText
import FleetKit
import SwiftUI

/// DESIGN.md's palette. Dark mode keeps its surfaces neutral and puts the color in the runs, questions
/// and failures.
public enum Theme {
    public static let ink = Color(hex: 0x181915)
    public static let paper = Color(hex: 0xF6F5EF)
    public static let yellow = Color(hex: 0xFFD52A)
    public static let now = Color(light: 0xE8702A, dark: 0xFF8A3D)

    // One surface. The sidebar and the controls on top are glass over it, and that's what parts them.
    public static let ground = Color(light: 0xFFFFFF, dark: 0x1E1F1B)
    // The ground, thinned over glass. Night needs more of it, because a bright desktop glares through near-black.
    // Day can't go much lower, or small grey text turns muddy over a dark window.
    public static let sheet = Color(light: 0xFFFFFF, dark: 0x1E1F1B, opacity: (0, 0.6))
    public static let veil = Color(light: 0xFFFFFF, dark: 0x1E1F1B, opacity: (0.6, 0.8))
    public static let raised = Color(light: 0xFFFFFF, dark: 0x292A24)
    public static let selected = Color(light: 0xF1F0EC, dark: 0x2B2C27)
    public static let field = Color(light: 0xF3F2EE, dark: 0x282923)
    public static let text = Color(light: 0x181915, dark: 0xF6F5EF)
    public static let muted = Color(light: 0x5A5B53, dark: 0xB3B2A8)
    public static let rule = Color(light: 0xE7E6E1, dark: 0x33342E)
    /// The one thing to do next, and the field you're in. Blue by day, and the text's own color at night.
    public static let accent = Color(light: 0x1B5CE0, dark: 0xF6F5EF)

    // Around what agents write, in greys a touch lighter than the rest.
    public static let line = Color(light: 0xE4E3DE, dark: 0x36372F)
    public static let tint = Color(light: 0xF8F7F4, dark: 0x272822)
    public static let chip = Color(light: 0xEFEEE9, dark: 0x34352E)
    public static let codeKeyword = Color(light: 0xCF222E, dark: 0xFF7B72)
    public static let codeString = Color(light: 0x0A3069, dark: 0xA5D6FF)
    public static let codeValue = Color(light: 0x0550AE, dark: 0x79C0FF)
    public static let codeCall = Color(light: 0x8250DF, dark: 0xD2A8FF)

    /// A run that finished.
    public static let done = Color(light: 0x6A5CC2, dark: 0x7C93F5)
    /// What you've changed and not saved. The same orange as now, in a shade that can be read.
    public static let nowText = Color(light: 0xA8450F, dark: 0xFF8A3D)
    /// Goes straight to main, which is worth a second look.
    public static let care = Color(light: 0x845200, dark: 0xF0B45A)
    /// Ops, which looks after the other agents.
    public static let ops = Color(light: 0x14785A, dark: 0x5FD3A6)
    /// The time a run spent waiting for you.
    public static let waiting = Color(light: 0xF8ECB4, dark: 0x5E4D12)
    public static let waitingEdge = Color(light: 0x181915, dark: 0xFFD52A)
    public static let working = Color(light: 0x154DDA, dark: 0x7FD8FF)
    public static let failed = Color(light: 0xBF3018, dark: 0xFF8A75)

    // The top of the daily summary, in Ops's own green. It's deep in both appearances, so what's on it isn't.
    public static let hero = Color(light: 0x0F5C45, dark: 0x103A2D)
    public static let heroMuted = Color(hex: 0xB9D6CA)
    public static let heroRule = Color(hex: 0xF6F5EF).opacity(0.28)
    public static let heroNow = Color(hex: 0xFF9A52)
    public static let heroFailed = Color(hex: 0xFFAB9B)
    public static let heroWorking = Color(hex: 0x8FDCFF)

    // The top of what runs cost, made the same way in the violet of finished runs.
    public static let spend = Color(light: 0x453A8C, dark: 0x2A2750)
    public static let spendMuted = Color(hex: 0xCBC6EA)
    public static let spendBar = Color(hex: 0xB4A9F2)

    /// Ops on the colored tops of those pages.
    public static let barOps = Color(hex: 0x5FD3A6)

    /// Each agent keeps one color, so you know whose something is before you've read the name. None of them is
    /// a color that says how a run went.
    public static func agent(_ name: String, isOps: Bool = false) -> Color { isOps ? ops : inks[Int(Glyph.hash(name) >> 16) % inks.count] }

    private static let inks = [
        Color(light: 0x1F7DB8, dark: 0x86BEEA), Color(light: 0x00858A, dark: 0x5CCBD8), Color(light: 0xC0319A, dark: 0xEE8FD0),
        Color(light: 0x6B7D0E, dark: 0xC3CC62), Color(light: 0xA85F1A, dark: 0xDDA876), Color(light: 0x9A3BC2, dark: 0xD69BEF),
    ]
}

extension Color {
    init(hex: UInt32) {
        self.init(.sRGB, red: Double(hex >> 16 & 255) / 255, green: Double(hex >> 8 & 255) / 255, blue: Double(hex & 255) / 255)
    }

    init(light: UInt32, dark: UInt32, opacity: (light: Double, dark: Double) = (1, 1)) {
        #if os(macOS)
        self.init(nsColor: NSColor(name: nil) { appearance in
            let isDark = appearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua
            return NSColor(Color(hex: isDark ? dark : light).opacity(isDark ? opacity.dark : opacity.light))
        })
        #else
        self.init(uiColor: UIColor { UIColor(Color(hex: $0.userInterfaceStyle == .dark ? dark : light).opacity($0.userInterfaceStyle == .dark ? opacity.dark : opacity.light)) })
        #endif
    }
}

@MainActor
enum Archivo {
    private static let base: CTFontDescriptor? = {
        guard let url = Bundle.fleetUI.url(forResource: "archivo", withExtension: "woff2"),
              let found = CTFontManagerCreateFontDescriptorsFromURL(url as CFURL) as? [CTFontDescriptor] else { return nil }
        return found.first
    }()
    private struct Key: Hashable { var size, weight, width: Double }
    private static var made: [Key: Font] = [:]

    static func font(_ size: Double, weight: Double, width: Double) -> Font {
        let size = TypeSize.of(size)
        let key = Key(size: size, weight: weight, width: width)
        if let font = made[key] { return font }
        guard let base else { return .system(size: size, weight: weight >= 600 ? .semibold : .regular) }
        let axes: [UInt32: Double] = [0x7767_6874: weight, 0x7764_7468: width] // wght, wdth
        let described = CTFontDescriptorCreateCopyWithAttributes(base, [kCTFontVariationAttribute: axes] as CFDictionary)
        let font = Font(CTFontCreateWithFontDescriptor(described, size, nil))
        made[key] = font
        return font
    }
}

extension Bundle {
    /// SwiftPM's own accessor stops the app when the bundle isn't beside the executable, where a Mac
    /// app can't keep it.
    static let fleetUI: Bundle = {
        let packaged = Bundle.main.resourceURL?.appending(path: "Fleet_FleetUI.bundle")
        return packaged.flatMap(Bundle.init(url:)) ?? .module
    }()
}

/// Sizes are the Mac's. A phone is read from closer but touched, and follows the size you chose for all its apps.
enum TypeSize {
    @MainActor static func of(_ size: Double) -> Double {
        #if os(macOS)
        size
        #else
        UIFontMetrics.default.scaledValue(for: size * 1.15)
        #endif
    }
}

extension Font {
    @MainActor static func fleet(_ size: Double, _ weight: Double = 400, width: Double = 100) -> Font {
        Archivo.font(size, weight: weight, width: width)
    }

    @MainActor static func time(_ size: Double) -> Font { code(size) }
    @MainActor static func code(_ size: Double, weight: Weight = .regular) -> Font { .system(size: TypeSize.of(size), weight: weight, design: .monospaced) }
    @MainActor static func prose(_ size: Double, weight: Weight = .regular) -> Font { .system(size: TypeSize.of(size), weight: weight) }
}

/// The agent's name as mirrored pixels, the same as agentGlyph in the web dashboard.
public struct Glyph: View {
    var name: String
    var size: Double
    var color: Color

    public init(_ name: String, size: Double, color: Color = Theme.text) {
        self.name = name
        self.size = size
        self.color = color
    }

    public var body: some View {
        // A Canvas would take a graphics buffer of several megabytes each time one appears.
        Pixels(name: name).fill(color, style: FillStyle(antialiased: false))
        .frame(width: size, height: size)
        .accessibilityHidden(true)
    }

    nonisolated static func hash(_ name: String) -> UInt32 { name.unicodeScalars.reduce(2_166_136_261) { ($0 ^ $1.value) &* 16_777_619 } }

    public nonisolated static func pixels(_ name: String) -> [(Int, Int)] {
        let hash = hash(name)
        return (0..<7).flatMap { y in
            (0..<7).filter { x in hash >> UInt32(y * 4 + min(x, 6 - x)) & 1 == 1 }.map { ($0, y) }
        }
    }
}

private struct Pixels: Shape {
    var name: String

    func path(in r: CGRect) -> Path {
        let unit = r.width / 7
        return Path { p in
            for (x, y) in Glyph.pixels(name) { p.addRect(CGRect(x: Double(x) * unit, y: Double(y) * unit, width: unit, height: unit)) }
        }
    }
}

/// Fits what it holds, up to a limit, where a scroll view inside starts to scroll.
struct Capped: Layout {
    var limit: Double

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let size = subviews[0].sizeThatFits(ProposedViewSize(width: proposal.width, height: nil))
        return CGSize(width: proposal.width ?? size.width, height: min(size.height, limit))
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        subviews[0].place(at: bounds.origin, proposal: ProposedViewSize(bounds.size))
    }
}

struct Diamond: Shape {
    func path(in r: CGRect) -> Path {
        Path { p in
            p.move(to: CGPoint(x: r.midX, y: r.minY))
            p.addLine(to: CGPoint(x: r.maxX, y: r.midY))
            p.addLine(to: CGPoint(x: r.midX, y: r.maxY))
            p.addLine(to: CGPoint(x: r.minX, y: r.midY))
            p.closeSubpath()
        }
    }
}

/// Fills or tints a control without the system's button chrome.
struct FleetButton: ButtonStyle {
    enum Look { case solid, outline, plain }
    var look: Look
    var ink = Theme.text
    var ground = Theme.ground
    var stretch = false
    @Environment(\.isEnabled) private var enabled

    func makeBody(configuration: Configuration) -> some View {
        let ink = look == .solid && ink == Theme.text ? Theme.accent : ink
        #if os(macOS)
        let tall = 0.0
        #else
        let tall = 44.0
        #endif
        return configuration.label
            .font(look == .plain ? .fleet(13, 520) : .fleet(14, 600))
            .multilineTextAlignment(.leading)
            .foregroundStyle(look == .solid ? ground : ink)
            .padding(.horizontal, look == .plain ? 0 : 14)
            .padding(.vertical, look == .plain ? 0 : 8)
            .frame(maxWidth: stretch ? .infinity : nil, minHeight: tall, alignment: .leading)
            .background(look == .solid ? ink : ink.opacity(look == .plain ? 0 : configuration.isPressed ? 0.16 : 0.08), in: .rect(cornerRadius: 7))
            .opacity(!enabled ? 0.45 : configuration.isPressed ? 0.8 : 1)
            .contentShape(.rect)
    }
}

/// Puts views side by side and wraps them onto new lines.
struct Wrap: Layout {
    var spacing = 8.0

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let placed = place(subviews, width: proposal.width ?? .infinity)
        return CGSize(width: placed.map(\.maxX).max() ?? 0, height: placed.map(\.maxY).max() ?? 0)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        for (view, frame) in zip(subviews, place(subviews, width: bounds.width)) {
            view.place(at: CGPoint(x: bounds.minX + frame.minX, y: bounds.minY + frame.minY), proposal: ProposedViewSize(frame.size))
        }
    }

    private func place(_ subviews: Subviews, width: Double) -> [CGRect] {
        var x = 0.0, y = 0.0, row = 0.0
        return subviews.map { view in
            var size = view.sizeThatFits(.unspecified)
            if size.width > width { size = view.sizeThatFits(ProposedViewSize(width: width, height: nil)) }
            if x > 0, x + size.width > width { (x, y, row) = (0, y + row + spacing, 0) }
            defer { x += size.width + spacing; row = max(row, size.height) }
            return CGRect(origin: CGPoint(x: x, y: y), size: size)
        }.centered()
    }
}

extension [CGRect] {
    /// Lines up what's in each row by its middle.
    fileprivate func centered() -> [CGRect] {
        let tall = Dictionary(map { ($0.minY, $0.height) }, uniquingKeysWith: Swift.max)
        return map { $0.offsetBy(dx: 0, dy: (tall[$0.minY]! - $0.height) / 2) }
    }
}

/// The 24-hour clock everywhere, like the dashboard and terminal, so the axis stays unambiguous.
func clock(_ date: Date) -> String {
    let parts = Calendar.current.dateComponents([.hour, .minute], from: date)
    return String(format: "%02d:%02d", parts.hour ?? 0, parts.minute ?? 0)
}

/// What an agent wrote on one line: bold, code and links. Without a color for links they're plain words, as in a
/// button, which already leads somewhere.
@MainActor func message(_ raw: String, size: Double = 14, bold weight: Double = 680, width: Double = 100, links: Color? = Theme.working, isProse: Bool = false) -> AttributedString {
    message(Phrase.parse(raw), size: size, bold: weight, width: width, links: links, isProse: isProse)
}

@MainActor func message(_ phrases: [Phrase], size: Double, bold weight: Double = 680, width: Double = 100, links: Color?, isProse: Bool) -> AttributedString {
    phrases.reduce(into: AttributedString()) { out, phrase in
        var run = AttributedString(phrase.text)
        if phrase.isCode {
            run.font = .code(isProse ? size * 0.85 : size - 1.5, weight: phrase.isBold ? .semibold : .regular)
            if !isProse { run.backgroundColor = Theme.muted.opacity(0.13) }
        } else if phrase.isBold {
            // Archivo is variable, so the system can't find its bold by itself.
            run.font = isProse ? .prose(size, weight: .semibold) : .fleet(size, weight, width: width)
        }
        if let links, let link = phrase.link {
            run.link = link
            run.foregroundColor = links
            if isProse || links != Theme.working { run.underlineStyle = .single }
        }
        out += run
    }
}

/// What a longer message opens with, without the mark that makes it a heading or a list.
@MainActor func preview(_ raw: String, size: Double = 14) -> AttributedString {
    let first = raw.split(whereSeparator: \.isNewline).lazy.map { $0.trimmingCharacters(in: .whitespaces) }.first { $0.contains(where: \.isLetter) && !$0.hasPrefix("```") } ?? ""
    let words = String(first.trimmingPrefix(/(#{1,6}|[-*>]|\d+[.)])\s+/))
    return message(Block.paragraphs(words, over: 200, about: 40)[0], size: size, bold: 560, links: nil)
}
