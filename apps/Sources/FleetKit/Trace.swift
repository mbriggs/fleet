import Foundation

/// What an agent did in a run, short enough to read. Files and command output are dropped while
/// loading, so a long run stays small in memory.
public struct Trace: Equatable, Sendable {
    public struct Tool: Equatable, Sendable {
        enum Kind: Sendable { case command, read, change, search, other }
        public var name: String
        /// The command, file or search it was used on.
        public var target: String
        public var failed = false
        var kind: Kind
        var id: String
    }

    public enum Step: Identifiable, Equatable, Sendable {
        case said(Int64, by: String?, String, Date)
        case tools(Int64, [Tool])
        case note(Int64, String, bad: Bool)

        public var id: Int64 {
            switch self {
            case .said(let id, _, _, _), .tools(let id, _), .note(let id, _, _): id
            }
        }
    }

    public struct Artifact: Decodable, Equatable, Sendable {
        public var kind, label, location: String
    }

    public var steps: [Step] = []
    public var artifacts: [Artifact] = []
    /// Such as "claude", "12 min" and "$0.42".
    public var facts: [String] = []
}

struct RunRecord: Decodable, Sendable {
    struct Facts: Decodable, Sendable {
        var harness: String
        var model: String?
        var workdir: String?
        var turns: Int64?
        var costUsd: Double?
        var durationMs: Int64?
    }

    struct Event: Decodable, Sendable {
        var id: Int64
        var kind: String
        var text: String?
        var payloadJson: String?
        var createdAt: Date
    }

    var session: Facts
    var events: [Event]?
    var artifacts: [Trace.Artifact]?
}

extension Trace {
    init(_ record: RunRecord) {
        artifacts = record.artifacts ?? []
        let run = record.session
        facts = [run.model.map { run.harness + " " + $0 } ?? run.harness]
        if let ms = run.durationMs { facts.append(ms < 60_000 ? "\(max(ms / 1000, 1)) s" : counted(Int(ms / 60_000), "min", "min")) }
        if let turns = run.turns, turns > 0 { facts.append(counted(Int(turns), "turn", "turns")) }
        if let cost = run.costUsd { facts.append(String(format: cost < 0.01 ? "$%.4f" : "$%.2f", cost)) }

        let folder = (run.workdir ?? "/").hasSuffix("/") ? run.workdir ?? "/" : run.workdir! + "/"
        var tools: [Tool] = [], first: Int64 = 0
        func close() {
            if !tools.isEmpty { steps.append(.tools(first, tools)) }
            tools = []
        }
        for event in record.events ?? [] {
            let text = (event.text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            switch event.kind {
            case "tool":
                if tools.isEmpty { first = event.id }
                tools.append(Tool(event.payloadJson, named: text, in: folder))
            case "tool_result":
                struct Result: Decodable { var isError: Bool?; var toolUseId: String? }
                if let result = event.payloadJson.flatMap({ try? Client.decode(Data($0.utf8)) as Result }), result.isError == true,
                   let id = result.toolUseId { fail(id, &tools) }
            case "assistant", "user", "answer", "resume":
                guard !text.isEmpty else { continue }
                close()
                steps.append(.said(event.id, by: event.kind == "assistant" ? nil : "You", text, event.createdAt))
            // Other harnesses print their whole protocol here, which the raw log has.
            case "stdout" where run.harness == "script", "stderr" where run.harness == "script":
                guard !text.isEmpty else { continue }
                close()
                steps.append(.note(event.id, text, bad: false))
            case "pre_check", "post_check":
                guard !text.isEmpty else { continue }
                close()
                steps.append(.note(event.id, (event.kind == "pre_check" ? "Check before the run: " : "Check after the run: ") + text, bad: false))
            case "warning", "error":
                close()
                steps.append(.note(event.id, text, bad: true))
            default: continue
            }
        }
        close()
    }

    /// A result can come after the agent has said something else, so its tool may already be listed.
    private mutating func fail(_ id: String, _ open: inout [Tool]) {
        if let at = open.lastIndex(where: { $0.id == id }) { open[at].failed = true; return }
        for at in steps.indices.reversed() {
            guard case .tools(let step, var tools) = steps[at], let found = tools.lastIndex(where: { $0.id == id }) else { continue }
            tools[found].failed = true
            steps[at] = .tools(step, tools)
            return
        }
    }

    /// Such as "Ran 14 commands, changed 3 files". It leaves out how many failed.
    public static func summary(_ tools: [Tool]) -> String {
        func count(_ kind: Tool.Kind) -> Int { tools.count { $0.kind == kind } }
        func files(_ kind: Tool.Kind) -> Int { Set(tools.filter { $0.kind == kind }.map(\.target)).count }
        var parts: [String] = []
        if count(.command) > 0 { parts.append("ran " + counted(count(.command), "command", "commands")) }
        if files(.read) > 0 { parts.append("read " + counted(files(.read), "file", "files")) }
        if files(.change) > 0 { parts.append("changed " + counted(files(.change), "file", "files")) }
        if count(.search) > 0 { parts.append("searched " + (count(.search) == 1 ? "once" : "\(count(.search)) times")) }
        if count(.other) > 0 { parts.append("used " + counted(count(.other), "other tool", "other tools")) }
        let line = parts.joined(separator: ", ")
        return line.prefix(1).uppercased() + line.dropFirst()
    }
}

extension Trace.Tool {
    init(_ payload: String?, named text: String, in folder: String) {
        let all = payload.flatMap { try? JSONSerialization.jsonObject(with: Data($0.utf8)) as? [String: Any] }
        let input = all?["input"] as? [String: Any] ?? [:]
        name = cleanLine(all?["name"] as? String ?? text)
        if name.hasPrefix("mcp__") { name = name.dropFirst(5).replacingOccurrences(of: "__", with: " ") }
        id = all?["id"] as? String ?? ""
        let raw: String = if let words = input["command"] as? [String] { words.joined(separator: " ") } else {
            ["command", "file_path", "pattern", "path", "query", "url", "skill", "description", "prompt"].lazy
                .compactMap { input[$0] as? String }.first { !$0.isEmpty } ?? ""
        }
        target = String(cleanLine(raw.replacingOccurrences(of: folder, with: folder == "/" ? "/" : "")).prefix(400))
        let tool = name.lowercased()
        kind = if input["command"] != nil { .command }
            else if tool.contains("read") { .read }
            else if ["edit", "write", "patch"].contains(where: tool.contains) { .change }
            else if ["grep", "glob", "search"].contains(where: tool.contains) { .search }
            else { .other }
    }
}

/// Everything Fleet recorded about one tool call. Loaded only when you open it.
public struct ToolDetail: Equatable, Sendable {
    public var input: String
    public var result: String?
    /// How long the result was, when only its start was recorded.
    public var full: Int?

    init?(_ record: RunRecord, _ id: String) {
        struct Result: Decodable { var toolUseId: String?; var text: String?; var chars: Int? }
        let payloads = (record.events ?? []).filter { $0.kind == "tool" || $0.kind == "tool_result" }
        guard let call = payloads.lazy.filter({ $0.kind == "tool" }).compactMap({ $0.payloadJson.flatMap { try? JSONSerialization.jsonObject(with: Data($0.utf8)) as? [String: Any] } })
            .first(where: { $0["id"] as? String == id }) else { return nil }
        let given = call["input"].flatMap { try? JSONSerialization.data(withJSONObject: $0, options: [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes, .fragmentsAllowed]) }
        input = given.map { String(decoding: $0, as: UTF8.self) } ?? ""
        for event in payloads where event.kind == "tool_result" {
            guard let found = event.payloadJson.flatMap({ try? Client.decode(Data($0.utf8)) as Result }), found.toolUseId == id else { continue }
            let text = found.text ?? event.text ?? ""
            (result, full) = (text, (found.chars ?? 0) > text.count ? found.chars : nil)
        }
    }
}

public struct RawLog: Decodable, Equatable, Sendable {
    public var raw: String
    public var logPath: String?
    public var truncated: Bool
}

extension Store {
    public func trace(of run: String) async throws -> Trace {
        let record: RunRecord = try await api.get("/api/sessions/" + escape(run))
        return await Task.detached { Trace(record) }.value
    }

    public func detail(of tool: Trace.Tool, in run: String) async throws -> ToolDetail? {
        let record: RunRecord = try await api.get("/api/sessions/" + escape(run))
        return await Task.detached { ToolDetail(record, tool.id) }.value
    }

    public func log(of run: String) async throws -> RawLog { try await api.get("/api/sessions/\(escape(run))/raw") }
}
