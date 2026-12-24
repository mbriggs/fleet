import Foundation

/// Something that went wrong and is worth telling you about once.
public struct Incident: Identifiable, Equatable, Sendable {
    public enum Target: Equatable, Sendable { case thread(ThreadSummary), alert(Trouble) }
    /// Stays the same while the same thing keeps failing, whichever run it was.
    public var id: String
    public var title, body: String
    public var target: Target

    /// Fleet sends its own notification when a run fails or a schedule stops, but not for what Ops decides or
    /// what a run reports.
    public var fleetTells: Bool {
        switch target {
        case .thread: id.hasPrefix("failed:")
        case .alert(let alert): alert.kind == .failure || alert.kind == .schedule
        }
    }
}

/// Remembers what you've been told. A retry that fails again is still the same incident, and one that's over
/// can start again.
struct Incidents {
    private(set) var open: [Incident] = []
    private var isFirst = true

    /// What has gone wrong since the last call. What was already wrong at launch isn't news.
    mutating func update(_ snapshot: Snapshot) -> [Incident] {
        let now = Incidents.all(snapshot), ids = Set(now.map(\.id)), known = Set(open.map(\.id))
        // While it's being tried again, nothing is settled.
        let busy = open.filter { old in
            guard !ids.contains(old.id) else { return false }
            return switch old.target {
            case .thread(let thread): snapshot.threads.first { $0.id == thread.id }?.working == true
            case .alert(let alert): snapshot.runs[alert.agent]?.contains(where: \.isExecuting) == true
            }
        }
        open = now + busy
        defer { isFirst = false }
        return isFirst ? [] : now.filter { !known.contains($0.id) }
    }

    static func all(_ snapshot: Snapshot) -> [Incident] {
        var seen: Set<String> = []
        let threads = snapshot.threads.flatMap { thread -> [Incident] in
            guard !thread.isClosed else { return [] }
            var out: [Incident] = [], name = cleanLine(thread.title)
            if thread.lastFailed { out.append(Incident(id: "failed:" + thread.id, title: thread.agentId + " failed", body: name, target: .thread(thread))) }
            // Ops looks again after every run, so what it says is the same incident until it's settled.
            if let review = thread.review, let verdict = thread.opsVerdict, review.unconfirmed || review.action == "escalate" {
                out.append(Incident(id: "ops:" + thread.id, title: verdict, body: thread.agentId + ": " + name, target: .thread(thread)))
            }
            return out
        }
        let alerts = snapshot.alerts.map { alert in
            Incident(id: [alert.kind.rawValue, alert.agent, alert.routine ?? "", alert.kind == .coverage || alert.kind == .failure ? alert.key : ""].joined(separator: ":"),
                     title: alert.agent + ": " + alert.title, body: cleanLine(alert.detail), target: .alert(alert))
        }
        return (threads + alerts).filter { seen.insert($0.id).inserted }
    }
}
