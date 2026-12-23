import Foundation

/// What a track shows between two moments.
public struct Track: Equatable, Sendable {
    public enum Kind: Sendable { case waiting, done, active }
    public struct Clip: Equatable, Sendable {
        public var from, to: Date
        public var kind: Kind
        public var run: String?
        /// The question this waits on.
        public var question: String?
        public var failed = false
        /// It was stopped before it could finish or fail.
        public var cutShort = false
        /// Work at the same time shares the track: this is row `row` of `rows`.
        public var row = 0, rows = 1
    }

    public var clips: [Clip] = []
    public var questions: [Date] = []
    /// A check that found nothing to do.
    public struct Skip: Equatable, Sendable { public var run: String; public var at: Date }
    public var skips: [Skip] = []

    /// `routine` keeps only that routine's runs.
    public init(_ snapshot: Snapshot, agent: String, routine: String? = nil, now: Date) {
        let runs = (snapshot.runs[agent] ?? []).filter { routine == nil || $0.routineId == routine }
        var asked: [String: Date] = [:]
        for q in snapshot.questions where q.agentId == agent && (routine == nil || runs.contains { $0.id == q.sessionId }) {
            if let session = q.sessionId { asked[session] = q.createdAt }
            clips.append(Clip(from: q.createdAt, to: now, kind: .waiting, question: q.id))
            questions.append(q.createdAt)
        }
        for run in runs {
            var end = run.end(now: now)
            var kind = Kind.done
            if let at = asked[run.id] {
                end = max(at, run.start) // it stopped to wait for you
            } else if run.isExecuting {
                kind = .active
            } else if run.isParked {
                kind = .waiting
            }
            clips.append(Clip(from: run.start, to: end, kind: kind, run: run.id, failed: run.failed, cutShort: run.wasCutShort))
        }
        skips = (snapshot.skips[agent] ?? []).filter { routine == nil || $0.routineId == routine }.map { Skip(run: $0.id, at: $0.start) }
        stack()
    }

    /// Gives clips that overlap a row each, so every run can be seen and clicked.
    private mutating func stack() {
        clips.sort { $0.from < $1.from }
        var start = 0, end = Date.distantPast, free: [Date] = []
        func close(_ clips: inout [Clip], _ to: Int) { for at in start..<to { clips[at].rows = max(free.count, 1) } }
        for at in clips.indices {
            let clip = clips[at]
            if clip.from >= end { close(&clips, at); (start, free) = (at, []) }
            let row = free.firstIndex { $0 <= clip.from } ?? free.count
            if row == free.count { free.append(clip.to) } else { free[row] = max(free[row], clip.to) }
            clips[at].row = row
            end = max(end, clip.to)
        }
        close(&clips, clips.count)
    }
}

extension Track {
    /// The run at a moment, or the nearest one within `slack` seconds, since short runs are drawn longer than
    /// they were. A failure's mark is drawn `tail` seconds past the end of its run.
    public func run(at moment: Date, slack: Double, tail: Double = 0) -> String? {
        let near = clips.compactMap { clip in clip.run.map { (run: $0, away: max(clip.from.timeIntervalSince(moment), moment.timeIntervalSince(clip.to) - (clip.failed ? tail : 0), 0)) } }
        guard let least = near.map(\.away).min(), least <= slack else { return nil }
        return near.last { $0.away == least }?.run
    }
}

extension Track.Clip {
    /// Where it sits in the track: how far below the middle, and how tall.
    public var band: (offset: Double, height: Double) {
        let step = min(16, 36 / Double(rows)), height = max(rows == 1 ? 14 : step - 2, 2)
        return ((Double(row) - Double(rows - 1) / 2) * step, height)
    }
}

/// What an agent is doing now, or was doing at a moment.
public struct LaneState: Equatable, Sendable {
    public enum Tone: Sendable { case quiet, plain, waiting, active, failed }
    public var text: String
    public var tone: Tone

    public init(_ text: String, _ tone: Tone) {
        self.text = text
        self.tone = tone
    }

    public init(_ snapshot: Snapshot, agent: String, at moment: Date, run: String?) {
        if snapshot.questions.contains(where: { $0.agentId == agent && $0.createdAt <= moment }) { self.init("Waiting", .waiting); return }
        self = snapshot.runs[agent]?.first { $0.id == run }.map { LaneState(snapshot.title(of: $0), .plain) } ?? LaneState("Not running", .quiet)
    }

    public init(_ snapshot: Snapshot, agent: String, now: Date) {
        let runs = snapshot.runs[agent] ?? []
        let executing = runs.last { $0.isExecuting }
        let questions = snapshot.questions.filter { $0.agentId == agent }
        if let oldest = questions.first {
            let asking = Set(questions.compactMap(\.sessionId))
            let working = runs.contains { $0.isExecuting && !asking.contains($0.id) }
            self.init("Waiting " + age(oldest.createdAt, now: now) + (working ? ", working" : ""), .waiting)
        } else if let executing {
            self.init("Working " + age(executing.start, now: now), .active)
        } else {
            self = LaneState.resting(snapshot.agents.first { $0.name == agent }, runs.last, now: now)
        }
    }

    private static func resting(_ agent: Agent?, _ last: Session?, now: Date) -> LaneState {
        if agent?.circuitTripped == true { return LaneState("Schedule stopped", .failed) }
        guard let last else {
            if let at = agent?.lastActivityAt { return LaneState("Idle " + age(at, now: now), .quiet) }
            return LaneState("No runs yet", .quiet)
        }
        if last.isParked { return LaneState("Parked " + age(last.start, now: now), .waiting) }
        let ago = age(last.end(now: now), now: now)
        if last.failed { return LaneState(last.result.prefix(1).uppercased() + last.result.dropFirst() + " " + ago, .failed) }
        if agent?.paused == true { return LaneState("Paused", .quiet) }
        return LaneState("Idle " + ago, .quiet)
    }
}
