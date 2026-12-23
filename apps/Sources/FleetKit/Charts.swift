import Foundation

/// A number that an agent keeps track of, oldest first.
public struct Chart: Identifiable, Equatable, Sendable {
    public struct Point: Equatable, Sendable { public var label: String; public var value: Double; public var note: String? }
    public var title: String
    public var unit: String
    public var target: Double?
    public var points: [Point]
    public var id: String { title }
}

extension Chart {
    /// Reads a ```metric block as the web dashboard does. Nil without any numbers, so its text can show instead.
    init?(header: String, lines: [String]) {
        var title: String?, unit = "", target: Double?, named = false
        for found in header.matches(of: /(\w+)=(?:"([^"]*)"|'([^']*)'|(\S+))/) {
            named = true
            let value = String(found.2 ?? found.3 ?? found.4 ?? "").trimmingCharacters(in: .whitespaces)
            switch found.1 {
            case "title", "name": if !value.isEmpty { title = value }
            case "unit": unit = value
            case "target", "goal": target = Self.number(value)
            default: break
            }
        }
        if !named, !header.isEmpty { title = header }
        let points = lines.compactMap(Self.point)
        guard !points.isEmpty else { return nil }
        self.init(title: title ?? "Metric", unit: unit, target: target, points: points)
    }

    private static func number(_ text: String) -> Double? { Double(text.trimmingCharacters(in: .whitespaces)).flatMap { $0.isFinite ? $0 : nil } }

    private static func point(_ line: String) -> Point? {
        let line = line.trimmingCharacters(in: .whitespaces)
        if line.isEmpty || line.hasPrefix("#") { return nil }
        let parts: [String]
        if line.contains(",") { parts = line.split(separator: ",", maxSplits: 2, omittingEmptySubsequences: false).map(String.init) }
        else if line.contains(":") { parts = line.split(separator: ":", maxSplits: 1, omittingEmptySubsequences: false).map(String.init) }
        else { parts = line.split(maxSplits: 2, whereSeparator: \.isWhitespace).map(String.init) }
        guard parts.count > 1, let value = number(parts[1]) else { return nil }
        let label = parts[0].trimmingCharacters(in: .whitespaces), note = parts.count > 2 ? parts[2].trimmingCharacters(in: .whitespaces) : ""
        return label.isEmpty ? nil : Point(label: label, value: value, note: note.isEmpty ? nil : note)
    }
}

public struct Hit: Decodable, Equatable, Sendable {
    public var path: String
    public var snippet: String
}

extension Store {
    /// The numbers that an agent records as it works, with the latest to change first.
    public func metrics(of agent: String) async throws -> [Chart] {
        struct Recorded: Decodable, Sendable { var name: String; var value: Double; var unit: String?; var recordedAt: Date }
        let recorded: [Recorded] = try await api.get("/api/metrics?limit=2000&per_name=40&agent=" + escape(agent)) ?? []
        return Dictionary(grouping: recorded, by: \.name).mapValues { $0.sorted { $0.recordedAt < $1.recordedAt } }
            .sorted { ($1.value.last!.recordedAt, $0.key) < ($0.value.last!.recordedAt, $1.key) }.map { name, points in
            return Chart(title: name, unit: points.last?.unit ?? "", points: points.map { .init(label: $0.recordedAt.formatted(.dateTime.day().month().hour().minute()), value: $0.value) })
        }
    }

    public func search(memory query: String) async throws -> [Hit] {
        try await api.get("/api/memory/search?limit=30&q=" + escape(query)) ?? []
    }
}
