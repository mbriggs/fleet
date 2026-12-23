import Foundation

public struct Routine: Decodable, Identifiable, Equatable, Sendable {
    public var name: String
    public var description: String
    public var schedule: String?
    public var nextRunAt: Date?
    public var paused: Bool
    public var circuitTripped: Bool
    public var id: String { name }
}

public struct MemoryFile: Decodable, Identifiable, Equatable, Sendable {
    public var path: String
    public var scope: String
    public var bytes: Int
    public var updatedAt: Date?
    public var id: String { path }

    /// A file that may not exist yet.
    public init(_ path: String) { (self.path, scope, bytes) = (path, "", 0) }

    public static func notes(of agent: String) -> String { "agents/\(agent).md" }
    /// The agent's own notes, or the shared ones without an agent.
    public static func first(for agent: String) -> String { agent.isEmpty ? everyone : notes(of: agent) }
    static let everyone = "MEMORY.md"
}

extension Store {
    /// Every note's path, for finding one by name.
    public func notePaths() async -> [String] { ((try? await api.get("/api/memory") as [MemoryFile]?) ?? nil ?? []).map(\.path).sorted() }

    /// The agent's own notes first, then its other files, then what every agent reads, newest first.
    /// The main ones are listed even before they exist, so you can start them.
    public func memory(of agent: String) async throws -> (own: [MemoryFile], shared: [MemoryFile], others: [MemoryFile]) {
        var all: [MemoryFile] = try await api.get("/api/memory") ?? []
        let main = MemoryFile.first(for: agent)
        // Fleet names daily logs by the date in UTC.
        let today = Date.now.formatted(.iso8601.year().month().day()) + ".md"
        for path in [main, MemoryFile.everyone, today] where !all.contains(where: { $0.path == path }) { all.append(MemoryFile(path)) }
        func rank(_ file: MemoryFile, _ first: String) -> String { file.path == first ? "" : file.path }
        let own = agent.isEmpty ? [] : all.filter { $0.scope == "agent:" + agent || $0.path == main }.sorted { rank($0, main) < rank($1, main) }
        let shared = all.filter { !$0.scope.hasPrefix("agent:") && ($0.path != main || agent.isEmpty) }
            .sorted { ($0.path == MemoryFile.everyone ? "~" : $0.path) > ($1.path == MemoryFile.everyone ? "~" : $1.path) }
        // Including notes that a deleted agent left behind.
        let others = all.filter { $0.scope.hasPrefix("agent:") && $0.scope != "agent:" + agent && $0.path != main }.sorted { $0.path < $1.path }
        return (own, shared, others)
    }

    /// Empty for a file that doesn't exist yet.
    public func read(_ file: MemoryFile) async throws -> String { try await current(.memory(file.path)).content ?? "" }
}

/// Says a cron schedule in words, or returns it unchanged when it's more than a time and some days.
public func describe(schedule: String) -> String {
    let parts = schedule.split(separator: " ").map(String.init)
    guard parts.count == 5, parts[3] == "*", parts[2] == "*" || parts[4] == "*" else { return schedule }
    let days: String, names = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"]
    let on = names.enumerated().reduce(parts[4].uppercased()) { $0.replacingOccurrences(of: $1.element.uppercased(), with: "\($1.offset)") }
    switch on {
    case "*" where parts[2] == "*": days = "Every day"
    case "*":
        guard let day = Int(parts[2]), (1...31).contains(day), Int(parts[1]) != nil else { return schedule }
        days = "Day \(day) of each month"
    case "1-5": days = "Weekdays"
    case "0,6", "6,0": days = "Weekends"
    default:
        let picked = on.split(separator: ",", omittingEmptySubsequences: false).map { Int($0) }
        guard picked.allSatisfy({ $0.map((0...7).contains) == true }) else { return schedule }
        days = picked.count == 1 ? ["Sundays", "Mondays", "Tuesdays", "Wednesdays", "Thursdays", "Fridays", "Saturdays"][picked[0]! % 7] : picked.map { names[$0! % 7] }.joined(separator: ", ")
    }
    if parts[1] == "*" {
        let often: String
        if parts[0] == "*" { often = "Every minute" }
        else if parts[0].hasPrefix("*/"), let step = Int(parts[0].dropFirst(2)), step > 0, 60 % step == 0 { often = step == 1 ? "Every minute" : "Every \(step) minutes" }
        else if let minute = Int(parts[0]), (0..<60).contains(minute) { often = minute == 0 ? "Every hour" : String(format: "Every hour at :%02d", minute) }
        else { return schedule }
        return parts[4] == "*" ? often : often + ", " + (days.contains(",") ? days : days.lowercased())
    }
    if parts[1].hasPrefix("*/"), let step = Int(parts[1].dropFirst(2)), step > 1, 24 % step == 0, let minute = Int(parts[0]), (0..<60).contains(minute) {
        return "Every \(step) hours" + (minute == 0 ? "" : String(format: " at :%02d", minute)) + (parts[4] == "*" ? "" : ", " + (days.contains(",") ? days : days.lowercased()))
    }
    let hours = parts[1].split(separator: ",").map { Int($0) }
    guard let minute = Int(parts[0]), (0..<60).contains(minute), !hours.isEmpty, hours.allSatisfy({ $0.map((0..<24).contains) == true }) else { return schedule }
    return days + " at " + hours.map { String(format: "%02d:%02d", $0!, minute) }.joined(separator: ", ")
}

/// Notes split into the few kinds of Markdown block that agents write.
public enum Block: Equatable, Sendable {
    case heading(Int, String)
    case item(depth: Int, mark: String, String)
    case code(String, language: String = "")
    case chart(Chart)
    case text(String)
    case quote(String)
    case table([[String]])
    /// What a file says about itself before it starts.
    case fields([[String]])
    case rule

    public static func parse(_ raw: String) -> [Block] {
        var out: [Block] = [], paragraph: [String] = [], code: [String]?, metric: String?, language = "", isApart = true
        func flush() {
            if !paragraph.isEmpty { out.append(.text(paragraph.joined(separator: " "))) }
            paragraph = []
        }
        var lines = raw.replacingOccurrences(of: "\r\n", with: "\n").components(separatedBy: "\n")
        if lines[0] == "---", let end = lines.dropFirst().firstIndex(of: "---") {
            let found = lines[1..<end].map { $0.split(separator: ":", maxSplits: 1).map { $0.trimmingCharacters(in: .whitespaces) } }
            // Anything more than names and values stays as written.
            if !found.isEmpty, zip(found, lines[1..<end]).allSatisfy({ $0.count == 2 && $1.first?.isWhitespace == false }) { out.append(.fields(found)); lines.removeSubrange(0...end) }
        }
        for line in lines {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if trimmed.hasPrefix("```") {
                if let lines = code {
                    out.append(metric.flatMap { Chart(header: $0, lines: lines) }.map(Block.chart) ?? .code(lines.joined(separator: "\n"), language: metric == nil ? language : ""))
                    code = nil
                } else { flush(); code = []; language = String(trimmed.drop { $0 == "`" }.prefix { $0.isLetter || $0.isNumber || $0 == "+" }); metric = trimmed.firstMatch(of: /^```metric(?:\s+(.*))?$/).map { String($0.1 ?? "") } }
                continue
            }
            if code != nil { code?.append(line); continue }
            if trimmed.isEmpty { flush(); isApart = true; continue }
            defer { isApart = false }
            if trimmed.count > 2, trimmed.hasPrefix("|") {
                flush()
                let cells = Block.cells(trimmed)
                // The line under the names says only how the columns line up.
                let isGuide = cells.allSatisfy { !$0.isEmpty && $0.allSatisfy { "-: ".contains($0) } }
                if !isApart, case .table(let rows)? = out.last { if !isGuide { out[out.count - 1] = .table(rows + [cells]) } } else { out.append(.table([cells])) }
                continue
            }
            if trimmed.count > 2, Set(trimmed).count == 1, "-*_".contains(trimmed.first!) { flush(); out.append(.rule); continue }
            if trimmed.hasPrefix(">") {
                flush()
                let words = trimmed.drop { $0 == ">" || $0 == " " }
                if !isApart, case .quote(let text)? = out.last { out[out.count - 1] = .quote(text + " " + words) } else { out.append(.quote(String(words))) }
                continue
            }
            if let found = trimmed.firstMatch(of: /^(#{1,6})\s+(.+)$/) {
                flush()
                out.append(.heading(found.1.count, String(found.2)))
            } else if let found = trimmed.firstMatch(of: /^([-*+]|\d+[.)])\s+(.+)$/) {
                flush()
                let depth = line.prefix { $0 == " " || $0 == "\t" }.reduce(0) { $0 + ($1 == "\t" ? 4 : 1) } / 2
                out.append(.item(depth: min(depth, 4), mark: found.1.first!.isNumber ? String(found.1) : "•", String(found.2)))
            } else if paragraph.isEmpty, line.first == " ", case .item(let depth, let mark, let text)? = out.last {
                out[out.count - 1] = .item(depth: depth, mark: mark, text + " " + trimmed)
            } else {
                paragraph.append(trimmed)
            }
        }
        flush()
        if let code { out.append(.code(code.joined(separator: "\n"), language: language)) }
        return out
    }

    /// A bar inside code or after a backslash belongs to the cell.
    private static func cells(_ line: String) -> [String] {
        var out = [""], isCode = false, isEscaped = false
        for c in line.dropFirst() {
            if c == "`" { isCode.toggle() }
            if c == "|", !isCode, !isEscaped { out.append("") } else if c == "|", isEscaped { out[out.count - 1].removeLast(); out[out.count - 1].append(c) } else { out[out.count - 1].append(c) }
            isEscaped = c == "\\"
        }
        if out.count > 1, out.last!.allSatisfy(\.isWhitespace) { out.removeLast() }
        return out.map { $0.trimmingCharacters(in: .whitespaces) }
    }
}
