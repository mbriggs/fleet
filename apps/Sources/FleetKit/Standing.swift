import Foundation

/// The one thing about an agent that matters most right now, if there is one.
public enum Standing: Equatable, Sendable {
    /// The oldest question, and how many came after it.
    case asking(Question, more: Int)
    case working(Session)
    case stopped(Session?)
    case routineStopped(String)
    case failed(Session)
    case paused

    public init?(_ snapshot: Snapshot, agent name: String, now: Date) {
        let agent = snapshot.agents.first { $0.name == name }, runs = snapshot.runs[name] ?? [], questions = snapshot.questions.filter { $0.agentId == name }
        // By when they ended, since a long run can fail after a shorter one that started later went well.
        let last = runs.filter(\.isTerminal).max { $0.end(now: now) < $1.end(now: now) }
        if let first = questions.first { self = .asking(first, more: questions.count - 1) }
        else if let run = runs.last(where: \.isExecuting) { self = .working(run) }
        else if agent?.circuitTripped == true { self = .stopped(last.flatMap { $0.failed ? $0 : nil }) }
        else if let routine = agent?.routines?.first(where: \.circuitTripped) { self = .routineStopped(routine.name) }
        // After a day it's history.
        else if let last, last.failed, last.end(now: now) > now - 24 * 3600 { self = .failed(last) }
        else if agent?.paused == true { self = .paused }
        else { return nil }
    }
}
