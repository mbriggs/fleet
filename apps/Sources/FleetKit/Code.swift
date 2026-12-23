import Foundation

/// A piece of code that has one color.
public struct Token: Equatable, Sendable {
    public enum Kind: Sendable { case plain, keyword, string, value, call, comment }
    public var kind: Kind
    public var text: String

    private static let words: Set<String> = [
        "and", "as", "async", "await", "break", "case", "catch", "class", "const", "continue", "def", "defer", "do", "done", "echo", "elif", "else", "end", "enum", "esac", "except", "export", "extension",
        "false", "fi", "finally", "for", "from", "func", "function", "go", "guard", "if", "import", "in", "interface", "let", "local", "match", "mod", "nil", "none", "not", "null", "or", "package", "pass",
        "private", "protocol", "public", "raise", "range", "return", "select", "static", "struct", "switch", "then", "throw", "throws", "true", "try", "type", "use", "var", "where", "while", "with", "yield",
    ]

    /// Close enough to color a short example in most languages. What it's given comes back whole and in order.
    public static func parse(_ code: String, language: String) -> [Token] {
        let language = language.lowercased()
        // Without a language it may not be code at all.
        guard !language.isEmpty, !["text", "txt", "plain", "console", "output"].contains(language), code.utf8.count < 20_000 else { return [Token(kind: .plain, text: code)] }
        let isShell = ["sh", "bash", "zsh", "shell", "fish"].contains(language), isDiff = language == "diff"
        if isDiff { return lines(code) }
        let comment = isShell || ["py", "python", "rb", "ruby", "yaml", "yml", "toml", "make", "makefile", "dockerfile", "perl", "r"].contains(language) ? "#" : language == "sql" || language == "lua" ? "--" : ["json", "md", "markdown", "html", "xml", "css"].contains(language) ? nil : "//"
        var out: [Token] = [], at = code.startIndex
        func add(_ kind: Kind, to end: String.Index) {
            let text = String(code[at..<end])
            if kind == .plain, out.last?.kind == .plain { out[out.count - 1].text += text } else { out.append(Token(kind: kind, text: text)) }
            at = end
        }
        while at < code.endIndex {
            let c = code[at], rest = code[at...], next = code.index(after: at)
            let startsWord = at == code.startIndex || code[code.index(before: at)].isWhitespace
            if let comment, rest.hasPrefix(comment), startsWord || comment == "//" && code[code.index(before: at)] != ":" {
                add(.comment, to: rest.firstIndex(where: \.isNewline) ?? code.endIndex)
            } else if c == "\"" || c == "'" || c == "`" {
                var end = next, isEscaped = false
                while end < code.endIndex, isEscaped || code[end] != c, !code[end].isNewline || c == "`" { isEscaped = code[end] == "\\" && !isEscaped; end = code.index(after: end) }
                // An apostrophe with no partner is just that.
                if end < code.endIndex, code[end] == c { add(.string, to: code.index(after: end)) } else { add(.plain, to: next) }
            } else if c == "$", next < code.endIndex, code[next].isLetter || code[next] == "_" || code[next] == "{" {
                let end = code[next] == "{" ? code[next...].firstIndex(of: "}").map(code.index(after:)) : nil
                add(.value, to: end ?? code[next...].firstIndex { !$0.isLetter && !$0.isNumber && $0 != "_" && $0 != "{" } ?? code.endIndex)
            } else if c.isLetter || c == "_" {
                let end = rest.firstIndex { !$0.isLetter && !$0.isNumber && $0 != "_" } ?? code.endIndex, word = String(rest[..<end])
                let isPart = at > code.startIndex && "-./".contains(code[code.index(before: at)]) || end < code.endIndex && isShell && "-./".contains(code[end])
                add(words.contains(language == "sql" ? word.lowercased() : word) && !isPart ? .keyword : end < code.endIndex && code[end] == "(" ? .call : .plain, to: end)
            } else if c.isNumber {
                add(.value, to: rest.firstIndex { !$0.isNumber && $0 != "." && $0 != "_" } ?? code.endIndex)
            } else { add(.plain, to: next) }
        }
        return out
    }

    private static func lines(_ diff: String) -> [Token] {
        let all = diff.components(separatedBy: "\n")
        return all.enumerated().map { at, line in
            Token(kind: line.hasPrefix("+") ? .string : line.hasPrefix("-") ? .keyword : line.hasPrefix("@@") ? .call : .plain, text: line + (at < all.count - 1 ? "\n" : ""))
        }
    }
}
