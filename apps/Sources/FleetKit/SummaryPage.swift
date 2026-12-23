import Foundation

/// The daily summary, taken apart so that each part can look like what it is. Ops writes ordinary Markdown,
/// so anything unexpected stays as it wrote it.
public struct SummaryPage: Equatable, Sendable {
    public enum Kind: Sendable { case needsYou, finished, failed, watching, other }

    public struct Item: Equatable, Sendable {
        public var text: String
        /// The agent it's about, if the text opens with its name.
        public var agent: String?
    }

    public struct Section: Equatable, Sendable, Identifiable {
        public var id: Int
        public var kind: Kind
        public var title: String
        /// Empty when it holds more than a list or sentences. It's all in `text` too.
        public var items: [Item]
        public var text: String
    }

    /// The sentence that says how the day went.
    public var headline = ""
    public var rest = ""
    public var sections: [Section] = []

    public init(_ raw: String, agents: [String]) {
        var parts: [(level: Int, title: String, lines: [String])] = [(0, "", [])], isCode = false
        for line in raw.replacingOccurrences(of: "\r\n", with: "\n").components(separatedBy: "\n") {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if trimmed.hasPrefix("```") { isCode.toggle() }
            if !isCode, let found = trimmed.firstMatch(of: /^(#{1,6})\s+(.+)$/) { parts.append((found.1.count, String(found.2), [])) } else { parts[parts.count - 1].lines.append(line) }
        }
        let isBlank = { (line: String) in line.allSatisfy(\.isWhitespace) }
        if parts[0].lines.allSatisfy(isBlank), parts.count > 1, parts[1].level == 1 {
            // It opens with a title of its own. "Daily summary" says nothing about the day.
            parts.removeFirst()
            if !parts[0].title.lowercased().contains("summary") { headline = parts[0].title }
            parts[0].title = ""
        }
        if headline.isEmpty {
            let lines = parts[0].lines.drop(while: isBlank)
            let lead = lines.prefix { !isBlank($0) && $0.firstMatch(of: /^\s*(```|([-*+]|\d+[.)])\s)/) == nil }
            parts[0].lines = Array(lines.dropFirst(lead.count))
            let words = lead.map { $0.trimmingCharacters(in: .whitespaces) }.joined(separator: " ")
            // One long paragraph opens with its first sentence.
            if words.count <= 160 { headline = words } else if let end = words.firstRange(of: /[.!?]\s+/), words.distance(from: words.startIndex, to: end.lowerBound) <= 160 {
                (headline, rest) = (String(words[...end.lowerBound]), String(words[end.upperBound...]))
            } else { rest = words }
        }
        for part in parts {
            let text = part.lines.joined(separator: "\n").trimmingCharacters(in: .newlines)
            guard !text.isEmpty || !part.title.isEmpty else { continue }
            sections.append(Section(id: sections.count, kind: SummaryPage.kind(of: part.title), title: part.title, items: SummaryPage.items(text, agents), text: text))
        }
    }

    /// Empty if there's anything but a list or plain sentences.
    private static func items(_ text: String, _ agents: [String]) -> [Item] {
        var out: [Item] = []
        for block in Block.parse(text) {
            switch block {
            case .item(let depth, _, let text) where depth > 0 && !out.isEmpty: out[out.count - 1].text += "\n• " + text
            case .item(_, _, let text), .text(let text): out.append(Item(text: text, agent: agent(of: text, agents)))
            default: return []
            }
        }
        return out
    }

    /// What an item is about, out of what's waiting. Nil unless one of them clearly shares its words, because
    /// the summary can be older than what's waiting now.
    public static func match(_ item: Item, _ waiting: [FleetKit.Item]) -> FleetKit.Item? {
        let words = { (text: String) in Set(text.lowercased().split { !$0.isLetter && !$0.isNumber }.filter { $0.count > 3 }) }
        let mine = words(item.text)
        let scored = waiting.filter { item.agent == nil || $0.agent == item.agent }.map { ($0, words($0.title).intersection(mine).count) }.sorted { $0.1 > $1.1 }
        guard let best = scored.first, best.1 >= 2, scored.count == 1 || scored[1].1 < best.1 else { return nil }
        return best.0
    }

    private static func agent(of text: String, _ agents: [String]) -> String? {
        let start = text.trimmingPrefix(/[*`]+/)
        return agents.filter { start.lowercased().hasPrefix($0.lowercased()) }.max { $0.count < $1.count }.flatMap { name in
            // "website" isn't the agent "web".
            let next = start.dropFirst(name.count).first
            return next.map { $0.isLetter || $0.isNumber || $0 == "-" || $0 == "_" } == true ? nil : name
        }
    }

    private static func kind(of title: String) -> Kind {
        let title = title.lowercased(), has = { (words: [String]) in words.contains { title.contains($0) } }
        if has(["need", "waiting for you", "your call"]) { return .needsYou }
        if has(["fail", "recover", "broke"]) { return .failed }
        if has(["finish", "done", "shipped", "deliver"]) { return .finished }
        if has(["eye on", "watch", "i did", "did myself", "actions", "ops"]) { return .watching }
        return .other
    }
}
