import Foundation

/// A stretch of a line that looks one way.
public struct Phrase: Equatable, Sendable {
    public var text: String
    public var isBold = false
    public var isCode = false
    /// Where it leads, if that's somewhere the app opens.
    public var link: URL?

    public init(_ text: String, isBold: Bool = false, isCode: Bool = false, link: URL? = nil) {
        (self.text, self.isBold, self.isCode, self.link) = (text, isBold, isCode, link)
    }

    /// Bold, code and links. Agents write these, so a link always says where it goes: by its own address, or with
    /// the address after the words that stand for it.
    public static func parse(_ raw: String) -> [Phrase] {
        var out: [Phrase] = [], plain = "", isBold = false
        let text = clean(raw)
        var at = text.startIndex
        func flush() { if !plain.isEmpty { out.append(Phrase(plain, isBold: isBold)); plain = "" } }
        func rest(_ by: Int = 0) -> Substring { text[text.index(at, offsetBy: by)...] }
        while at < text.endIndex {
            let c = text[at]
            if c == "`", let end = rest(1).firstIndex(of: "`"), end > text.index(after: at) {
                flush()
                let code = String(text[text.index(after: at)..<end])
                // Only an example of a link is shortened. A command has to stay whole, since you might copy it.
                out.append(Phrase(code.contains("](http") ? short(code) : code, isBold: isBold, isCode: true))
                at = text.index(after: end)
            } else if c == "*", rest().hasPrefix("**"), isBold || closes(rest(2)) {
                flush(); isBold.toggle()
                at = text.index(at, offsetBy: 2)
            } else if c == "[", let found = rest().prefixMatch(of: /\[([^\[\]\n]+)\]\((https:\/\/[^\s()]+)\)/), let place = Place(String(found.2)) {
                flush()
                let words = String(found.1).filter { $0 != "`" && $0 != "*" }
                if let named = place.naming(words) { out.append(Phrase(named, isBold: isBold, link: place.url)) } else {
                    out.append(Phrase(words, isBold: isBold, link: place.url)); plain = " (\(place.name))"
                }
                at = found.range.upperBound
            } else if c == "h", plain.last.map({ !$0.isLetter && !$0.isNumber }) ?? true, let found = rest().prefixMatch(of: /https:\/\/[^\s<>"`|]+/) {
                var address = String(found.output)
                // What ends the sentence isn't part of the address.
                while let last = address.last, ".,;:!?'*]".contains(last) || (last == ")" && address.count { $0 == "(" } < address.count { $0 == ")" }) { address.removeLast() }
                if let place = Place(address) { flush(); out.append(Phrase(place.name, isBold: isBold, link: place.url)) } else { plain += address }
                at = text.index(at, offsetBy: address.count)
            } else if c.isHexDigit, let last = plain.lastWord, ["run", "session"].contains(last.lowercased()),
                      let found = rest().prefixMatch(of: /[0-9a-f]{8}(-[0-9a-f]{4}){0,3}(-[0-9a-f]{12})?(?![0-9A-Za-z-])/) {
                flush()
                out.append(Phrase(String(found.0.prefix(8)), isBold: isBold, link: URL(string: "fleet-run:" + found.0)))
                at = found.range.upperBound
            } else {
                plain.append(c)
                at = text.index(after: at)
            }
        }
        flush()
        return out
    }

    /// Whether there's a second pair of asterisks to end the bold.
    private static func closes(_ rest: Substring) -> Bool {
        guard let next = rest.first, !next.isWhitespace, next != "*" else { return false }
        return rest.contains("**")
    }

    private static func short(_ code: String) -> String {
        code.replacing(/https:\/\/[^\s()]+/) { found in found.output.count > 30 ? found.output.dropFirst(8).prefix(14) + "…" + found.output.suffix(8) : found.output.dropFirst(0) }
    }
}

extension String {
    /// The word a space has just ended.
    fileprivate var lastWord: Substring? { last == " " ? dropLast().split(separator: " ").last : nil }
}

/// An address that's safe to open, and a short name for it.
struct Place {
    var url: URL
    var name: String
    private var host: String

    init?(_ raw: String) {
        // Nothing before the host that could pass for it, and no letters from other alphabets that look the same.
        guard raw.allSatisfy(\.isASCII), let url = URL(string: raw), url.scheme == "https", let host = url.host()?.lowercased(), host.contains("."), !host.contains("xn--"), url.user() == nil, url.password() == nil, url.port == nil else { return nil }
        (self.url, self.host) = (url, host)
        let parts = url.path().split(separator: "/").map(String.init)
        if host == "github.com", parts.count >= 4, ["pull", "issues"].contains(parts[2]), Int(parts[3]) != nil {
            name = parts[1] + "#" + parts[3] + (url.fragment()?.contains("comment") == true ? " comment" : parts.count > 4 ? " " + parts[4] : "")
        } else if host == "github.com", parts.count == 4, parts[2] == "commit" { name = parts[1] + "@" + parts[3].prefix(7) } else {
            let bare = raw.dropFirst("https://".count), site = host.hasPrefix("www.") ? String(host.dropFirst(4)) : host
            let tail = bare.dropFirst(url.host()!.count)
            name = site + (tail == "/" ? "" : tail.count <= 34 ? String(tail) : "/…" + tail.suffix(24))
        }
    }

    /// The words, if they can say where it goes by themselves: "PR #528" becomes "PR gs#528".
    func naming(_ words: String) -> String? {
        if words == name || words.lowercased().contains(host) && !words.contains("/") { return words }
        guard host == "github.com", let hash = name.firstIndex(of: "#") else { return nil }
        let number = String(name[hash...].prefix { !$0.isWhitespace })
        guard let found = words.firstRange(of: number), found.upperBound == words.endIndex || !words[found.upperBound].isNumber else { return nil }
        let isWhole = found.lowerBound == words.startIndex || words[words.index(before: found.lowerBound)] == " "
        return isWhole ? words.replacingCharacters(in: found, with: name) : nil
    }
}

extension Block {
    /// Breaks a long unbroken paragraph where its sentences end. Not a word changes.
    public static func paragraphs(_ text: String, over limit: Int = 420, about size: Int = 260) -> [String] {
        guard text.count > limit else { return [text] }
        var out: [String] = [], part = ""
        for sentence in sentences(text) {
            if !part.isEmpty, part.count + sentence.count > size, part.count > 60 { out.append(part); part = "" }
            part += (part.isEmpty ? "" : " ") + sentence
        }
        // A few last words don't stand alone.
        if part.count < 60, let last = out.popLast() { part = last + " " + part }
        return out + [part]
    }

    public static func sentences(_ text: String) -> [String] {
        var out: [String] = [], from = text.startIndex, at = text.startIndex, isCode = false, stars = 0, depth = 0
        while at < text.endIndex {
            let c = text[at], next = text.index(after: at)
            switch c {
            case "`": isCode.toggle()
            case "*": stars += 1
            case "(", "[": depth += 1
            case ")", "]": depth = max(depth - 1, 0)
            case ".", "!", "?":
                // Outside code, bold and brackets, before something that can start a sentence.
                guard !isCode, stars % 4 == 0, depth == 0, next < text.endIndex, text[next] == " " else { break }
                let after = text[next...].drop { $0 == " " }, word = text[from..<at].split(separator: " ").last ?? ""
                guard let start = after.first, start.isUppercase || "`*[\"'“(".contains(start), !["vs", "etc", "e.g", "i.e", "approx", "No", "Mr", "Ms", "Dr", "St"].contains(word) else { break }
                out.append(String(text[from...at]))
                from = after.startIndex
                at = from
                continue
            default: break
            }
            at = next
        }
        if from < text.endIndex { out.append(String(text[from...])) }
        return out
    }
}
