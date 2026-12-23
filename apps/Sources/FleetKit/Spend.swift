import Foundation

/// What runs used, by day.
public struct Spend: Decodable, Equatable, Sendable {
    public struct Row: Decodable, Equatable, Sendable {
        /// Such as "2026-12-23", in the time zone of the computer Fleet runs on.
        public var day, agentId, routineId, harness: String
        public var runs: Int
        public var inputTokens, outputTokens: Int64
        public var costUsd: Double
        /// Runs that used tokens and reported no cost, which `costUsd` leaves out.
        public var unpricedRuns: Int
    }

    public struct Run: Decodable, Equatable, Identifiable, Sendable {
        public var sessionId, agentId, routineId, title: String
        public var inputTokens, outputTokens: Int64
        public var costUsd: Double
        public var createdAt: Date
        public var id: String { sessionId }
    }

    public struct Total: Equatable, Sendable {
        public var cost = 0.0, tokens: Int64 = 0, runs = 0, unpriced = 0

        static func += (sum: inout Total, row: Row) {
            sum.cost += row.costUsd
            sum.tokens += row.inputTokens + row.outputTokens
            sum.runs += row.runs
            sum.unpriced += row.unpricedRuns
        }
    }

    public struct Share: Equatable, Identifiable, Sendable {
        public var id: String
        public var total: Total
        /// What its routines used, and under an empty name what it did without one.
        public var parts: [Share] = []
    }

    public enum Measure: String, CaseIterable, Sendable {
        case cost = "Cost", tokens = "Tokens"
        public func of(_ total: Total) -> Double { self == .cost ? total.cost : Double(total.tokens) }
    }

    public var rows: [Row]
    public var runs: [Run]

    /// The last `count` days, oldest first, with today last.
    public static func days(_ count: Int, now: Date) -> [String] {
        let calendar = Calendar.current
        return (0..<count).reversed().compactMap { calendar.date(byAdding: .day, value: -$0, to: now).map(name) }
    }

    static func name(_ date: Date) -> String {
        let parts = Calendar(identifier: .gregorian).dateComponents(in: .current, from: date)
        return String(format: "%04d-%02d-%02d", parts.year ?? 0, parts.month ?? 0, parts.day ?? 0)
    }

    public static func day(_ run: Run) -> String { name(run.createdAt) }

    public func total(_ days: [String], where keeps: (Row) -> Bool = { _ in true }) -> Total {
        let days = Set(days)
        return rows.filter { days.contains($0.day) && keeps($0) }.reduce(into: Total()) { $0 += $1 }
    }

    /// Who used the most first.
    public func shares(_ days: [String], by measure: Measure) -> [Share] {
        let days = Set(days), rows = rows.filter { days.contains($0.day) }
        func split(_ rows: [Row], _ key: (Row) -> String) -> [(String, [Row])] { Dictionary(grouping: rows, by: key).map { ($0.key, $0.value) } }
        func sorted(_ all: [Share]) -> [Share] { all.sorted { (measure.of($0.total), Double($0.total.tokens), $1.id) > (measure.of($1.total), Double($1.total.tokens), $0.id) } }
        return sorted(split(rows, \.agentId).map { agent, mine in
            Share(id: agent, total: mine.reduce(into: Total()) { $0 += $1 }, parts: sorted(split(mine, \.routineId).map { Share(id: $0, total: $1.reduce(into: Total()) { $0 += $1 }) }))
        })
    }
}

/// Such as "$0.42", with more places for less than a cent.
public func dollars(_ cost: Double) -> String { String(format: cost > 0 && cost < 0.01 ? "$%.4f" : "$%.2f", cost) }

/// Such as "940", "12K" and "62.3M".
public func short(_ tokens: Int64) -> String {
    switch tokens {
    case ..<1000: "\(tokens)"
    case ..<999_500: String(format: tokens < 9950 ? "%.1fK" : "%.0fK", Double(tokens) / 1000)
    case ..<999_500_000: String(format: tokens < 99_500_000 ? "%.1fM" : "%.0fM", Double(tokens) / 1_000_000)
    default: String(format: "%.1fB", Double(tokens) / 1_000_000_000)
    }
}

extension Store {
    public func spend(days: Int) async throws -> Spend { try await api.get("/api/spend?days=\(days)") }
}
