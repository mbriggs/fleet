import Foundation

/// An agent's or routine's settings and instructions, as Fleet reads them from its file.
public struct Definition: Decodable, Equatable, Sendable {
    /// By the name each has in the file.
    var settings: [String: JSON]
    public subscript(_ path: String) -> JSON { value(path) }
    public var instructions: String
    var instructionsRevision: String

    /// A dot reaches inside a group, such as `guardrails.max_turns`.
    func value(_ path: String) -> JSON {
        path.split(separator: ".", maxSplits: 1).reduce(JSON.object(settings)) { found, key in if case .object(let all) = found { all[String(key)] ?? .null } else { .null } }
    }
}

/// What you've changed in a definition, on top of the version it started from. Nothing is saved until you
/// say so, because a run can start between two changes that only make sense together.
public struct Draft: Equatable, Sendable {
    public internal(set) var base: Definition
    public internal(set) var path: String
    private(set) var set: [String: JSON] = [:]
    private var text: String?
    /// What the file holds instead, when its instructions changed while you were editing them.
    public internal(set) var theirs: Definition?

    init(_ base: Definition, path: String) { (self.base, self.path) = (base, path) }

    /// A null leaves the setting out, so its default applies.
    public subscript(_ path: String) -> JSON {
        get { set[path] ?? base.value(path) }
        set { set[path] = newValue == base.value(path) ? nil : newValue }
    }

    public var instructions: String {
        get { text ?? base.instructions }
        set { text = newValue == base.instructions ? nil : newValue }
    }

    /// Each variable is a change of its own, so one that's added elsewhere meanwhile stays.
    public var environment: [String: String] {
        get {
            var all = if case .object(let found) = base.value("env") { found } else { [String: JSON]() }
            for (path, value) in set where path.hasPrefix("env.") { all[String(path.dropFirst(4))] = value }
            return all.compactMapValues(\.text)
        }
        set { for name in Set(newValue.keys).union(environment.keys) where !name.isEmpty { self["env." + name] = newValue[name].map(JSON.string) ?? .null } }
    }

    public var changesEnvironment: Bool { self.set.keys.contains { $0.hasPrefix("env.") } }
    public var isChanged: Bool { !set.isEmpty || text != nil }
    public var changesInstructions: Bool { text != nil }
    public func changes(_ path: String) -> Bool { set[path] != nil }

    var body: [String: JSON] {
        var all: [String: JSON] = [:]
        for (path, value) in set {
            let keys = path.split(separator: ".", maxSplits: 1).map(String.init)
            guard keys.count == 2 else { all[path] = value; continue }
            var group = if case .object(let found)? = all[keys[0]] { found } else { [String: JSON]() }
            group[keys[1]] = value
            all[keys[0]] = .object(group)
        }
        var body: [String: JSON] = all.isEmpty ? [:] : ["set": .object(all)]
        if let text { (body["instructions"], body["expected_instructions"]) = (.string(text), .string(base.instructionsRevision)) }
        return body
    }

    /// Puts your changes on top of a newer version, leaving out those it already has.
    mutating func rebase(_ now: Definition) {
        if let text, now.instructions == text { self.text = nil }
        let clashes = text != nil && now.instructionsRevision != (theirs ?? base).instructionsRevision
        let revision = base.instructionsRevision, words = base.instructions
        base = now
        for (path, value) in set where value == now.value(path) { set[path] = nil }
        guard text != nil else { theirs = nil; return }
        if clashes || theirs != nil {
            theirs = now
            // Saving has to go on failing until you've chosen.
            (base.instructionsRevision, base.instructions) = (revision, words)
        }
    }

    /// Typing goes on during a save, so only what was sent counts as saved. Going back to how it was
    /// before the save is a change too.
    mutating func settle(_ sent: Draft, _ now: Definition) {
        var later: [String: JSON] = [:]
        for path in Set(set.keys).union(sent.set.keys) where self[path] != sent[path] && self[path] != now.value(path) { later[path] = self[path] }
        let words = instructions
        text = words == sent.instructions || words == now.instructions ? nil : words
        (set, base, theirs) = (later, now, nil)
    }

    /// After a save whose answer never came. If the file has what was sent, it went through.
    mutating func reconcile(_ sent: Draft, _ now: Definition) {
        let landed = sent.set.allSatisfy { now.value($0.key) == $0.value } && (sent.text == nil || sent.text == now.instructions)
        if landed { settle(sent, now) } else { rebase(now) }
    }

    mutating func dropInstructions() {
        if let theirs { base = theirs }
        (text, theirs) = (nil, nil)
    }

    mutating func keepInstructions() {
        if let theirs { base = theirs }
        theirs = nil
    }
}

private struct Source: Decodable, Sendable {
    var path: String
    var definition: Definition?
}

extension Store {
    /// Reads a definition, and puts any unsaved changes back on top.
    @discardableResult public func open(_ file: FleetFile) async -> Bool { await open(file, after: nil) }

    private func open(_ file: FleetFile, after sent: Draft?) async -> Bool {
        let key = Store.key(file)
        do {
            let found: Source = try await api.get(file.source)
            guard !Task.isCancelled else { return false }
            guard let now = found.definition else {
                problems[key] = Notice(text: "Fleet can’t read this definition. Fix its file, or update Fleet if it’s older than this app.", bad: true)
                return false
            }
            // A save that's still running settles this itself.
            guard sent != nil || !working.contains(key) else { return true }
            if let sent { definitions[file]?.reconcile(sent, now) } else if definitions[file]?.isChanged == true { definitions[file]?.rebase(now) } else if definitions[file]?.base != now { definitions[file] = Draft(now, path: found.path) }
            return true
        } catch {
            guard !Task.isCancelled else { return false }
            let known = error as? FleetError
            problems[key] = Notice(text: { if case .refused(404, _)? = known { "This was deleted." } else { known?.text ?? "Couldn’t open this." } }(), bad: true)
            return false
        }
    }

    /// The definitions of an agent and its routines that have unsaved changes, the agent's first.
    public func unsaved(of agent: String) -> [FleetFile] {
        definitions.filter { $0.key.belongs(to: agent) && $0.value.isChanged }.map(\.key).sorted { ($0 == .agent(agent) ? "" : $0.name) < ($1 == .agent(agent) ? "" : $1.name) }
    }

    /// Saves everything you've changed about an agent. It stops at the first one that Fleet refuses.
    public func saveDefinitions(of agent: String) async -> Bool {
        for file in unsaved(of: agent) { guard await saveDefinition(file) else { return false } }
        return true
    }

    func saveDefinition(_ file: FleetFile) async -> Bool {
        let key = Store.key(file)
        guard offline == nil, let mine = definitions[file], mine.theirs == nil, working.insert(key).inserted else { return false }
        defer { working.remove(key) }
        problems[key] = nil
        do {
            let reply: Source = try Client.decode(try await api.send("PATCH", file.address, mine.body))
            if let now = reply.definition { definitions[file]?.settle(mine, now) }
        } catch {
            failures += 1
            let known = error as? FleetError
            switch known {
            // Such as a schedule that Fleet can't read. The file wasn't touched.
            case .refused(let status, let message)? where status != 409 && status != 404 && status != 405:
                problems[key] = Notice(text: cleanLine(message), bad: true)
            case .refused(405, _)?: problems[key] = Notice(text: "This Fleet is older than the app and can’t change this. Update Fleet.", bad: true)
            case .notRunning?, .notInstalled?: problems[key] = Notice(text: known!.text + " Nothing was saved.", bad: true)
            // An error doesn't prove that nothing was saved, so this looks.
            default:
                if await open(file, after: mine), definitions[file]?.isChanged == true, definitions[file]?.theirs == nil {
                    problems[key] = Notice(text: "Fleet didn’t save this. Your changes are still here, so you can save again.", bad: true)
                }
            }
        }
        await refresh()
        return definitions[file]?.isChanged == false && problems[key] == nil
    }

    /// Puts everything about an agent back to what's saved.
    public func discardDefinitions(of agent: String) {
        for file in unsaved(of: agent) { discard(file) }
    }

    /// For what was deleted.
    public func forget(_ file: FleetFile) { (definitions[file], problems[Store.key(file)]) = (nil, nil) }
    public func forget(_ agent: String) { for file in definitions.keys where file.belongs(to: agent) { forget(file) } }

    /// Settles a clash over instructions, either way. Neither saves by itself.
    public func resolve(_ file: FleetFile, keepingMine: Bool) {
        if keepingMine { definitions[file]?.keepInstructions() } else { definitions[file]?.dropInstructions() }
        problems[Store.key(file)] = nil
    }

    /// Fills in the limits that Fleet worked out from past runs. They're saved with everything else.
    public func fill(_ limits: Limits, _ agent: String) {
        definitions[.agent(agent)]?["guardrails.timeout_secs"] = .int(Int64(limits.timeoutSecs))
        // It can have nothing to say about these, which isn't a reason to lift your own.
        if let turns = limits.maxTurns { definitions[.agent(agent)]?["guardrails.max_turns"] = .int(Int64(turns)) }
        if let cost = limits.maxBudgetUsd { definitions[.agent(agent)]?["guardrails.max_budget_usd"] = .number(cost) }
    }
}

/// When a routine runs, in the few shapes most schedules take. Anything else stays as cron.
public enum Repeat: Equatable, Sendable {
    public enum Days: String, CaseIterable, Sendable { case every = "*", weekdays = "1-5", weekends = "0,6", monday = "1", tuesday = "2", wednesday = "3", thursday = "4", friday = "5", saturday = "6", sunday = "0" }
    case never
    case minutes(Int)
    case hourly(minute: Int)
    case at(Days, hour: Int, minute: Int)
    case custom(String)

    public init(_ cron: String?) {
        let cron = (cron ?? "").trimmingCharacters(in: .whitespaces), parts = cron.split(separator: " ").map(String.init)
        guard !cron.isEmpty else { self = .never; return }
        self = .custom(cron)
        guard parts.count == 5, parts[2] == "*", parts[3] == "*" else { return }
        let days = Days(rawValue: ["6,0": "0,6", "7": "0"][parts[4]] ?? parts[4])
        if parts[1] == "*", days == .every {
            if parts[0].hasPrefix("*/"), let step = Int(parts[0].dropFirst(2)), Repeat.steps.contains(step) { self = .minutes(step) }
            else if let minute = Int(parts[0]), (0..<60).contains(minute) { self = .hourly(minute: minute) }
        } else if let days, let hour = Int(parts[1]), (0..<24).contains(hour), let minute = Int(parts[0]), (0..<60).contains(minute) {
            self = .at(days, hour: hour, minute: minute)
        }
    }

    public static let steps = [5, 10, 15, 20, 30]

    /// Nil when it never runs by itself.
    public var cron: String? {
        switch self {
        case .never: nil
        case .minutes(let step): "*/\(step) * * * *"
        case .hourly(let minute): "\(minute) * * * *"
        case .at(let days, let hour, let minute): "\(minute) \(hour) * * \(days.rawValue)"
        case .custom(let cron): cron
        }
    }
}

/// Reads a time such as 9:30, 0930 or 9.
public func hourAndMinute(_ text: String) -> (hour: Int, minute: Int)? {
    let digits = text.split(whereSeparator: { ":. ".contains($0) }).map(String.init)
    let parts: [String] = digits.count == 1 && digits[0].count > 2 ? [String(digits[0].dropLast(2)), String(digits[0].suffix(2))] : digits
    guard (1...2).contains(parts.count), let hour = Int(parts[0]), (0..<24).contains(hour), let minute = parts.count == 2 ? Int(parts[1]) : 0, (0..<60).contains(minute) else { return nil }
    return (hour, minute)
}
