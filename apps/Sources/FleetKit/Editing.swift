import Foundation

/// Something Fleet keeps in a file and you can edit. Notes are edited as text, and the rest as a `Draft`.
public enum FleetFile: Hashable, Sendable {
    case memory(String)
    case agent(String)
    case routine(String, agent: String)

    var source: String {
        switch self {
        case .memory(let path): "/api/memory/file?path=" + escape(path)
        case .agent, .routine: address + "/source"
        }
    }

    /// Where a change to it goes.
    var address: String {
        switch self {
        case .memory: "/api/memory/file"
        case .agent(let name): "/api/agents/" + escape(name)
        case .routine(let name, let agent): "/api/agents/\(escape(agent))/routines/\(escape(name))"
        }
    }

    public var name: String {
        switch self {
        case .memory(let path): path
        case .agent(let name): name
        case .routine(let name, let agent): "\(agent), \(name)"
        }
    }

    public func belongs(to name: String) -> Bool {
        switch self {
        case .memory: false
        case .agent(let agent), .routine(_, let agent): agent == name
        }
    }
}

/// What a file holds, or nil once it has been deleted.
public struct Version: Equatable, Sendable {
    public var content: String?
    /// Empty when there is no file.
    var revision: String
}

/// Your unsaved version of a file, and the version it started from.
public struct Edit: Equatable, Sendable {
    /// So a save that's still running can't touch a later draft of the same file.
    let id = UUID()
    public var text: String
    var base: Version
    /// What the file holds instead, when it changed after you opened it.
    public internal(set) var theirs: Version?

    public var isChanged: Bool { text != base.content ?? "" }

    /// What the file holds now, with the lines that weren't there when you opened it.
    public var theirLines: [(text: String, new: Bool)] {
        let now = (theirs?.content ?? "").components(separatedBy: "\n"), before = (base.content ?? "").components(separatedBy: "\n")
        let new = Set(now.difference(from: before).insertions.map { if case .insert(let at, _, _) = $0 { at } else { 0 } })
        return now.enumerated().map { ($0.element, new.contains($0.offset)) }
    }
}

extension Store {
    public static func key(_ file: FleetFile) -> String { "file:\(file)" }

    /// The files with changes that would be lost.
    public var unsavedFiles: [FleetFile] { (edits.filter(\.value.isChanged).map(\.key) + definitions.filter(\.value.isChanged).map(\.key)).sorted { $0.name < $1.name } }

    func current(_ file: FleetFile) async throws -> Version {
        struct Source: Decodable, Sendable { var content, revision: String }
        do {
            let found: Source = try await api.get(file.source)
            return Version(content: found.content, revision: found.revision)
        } catch FleetError.refused(404, _) {
            return Version(content: nil, revision: "")
        }
    }

    /// Opens a note for editing, or goes back to a draft of it.
    public func edit(_ file: FleetFile) async -> Bool {
        if edits[file] != nil { return true }
        problems[Store.key(file)] = nil
        do {
            let now = try await current(file)
            if edits[file] == nil { edits[file] = Edit(text: now.content ?? "", base: now) }
            return true
        } catch {
            problems[Store.key(file)] = Notice(text: (error as? FleetError)?.text ?? "Couldn't open this.", bad: true)
            return false
        }
    }

    public func discard(_ file: FleetFile) {
        edits[file] = nil
        if let draft = definitions[file] { definitions[file] = Draft(draft.theirs ?? draft.base, path: draft.path) }
        problems[Store.key(file)] = nil
    }

    /// Drops your version for what the file holds now.
    public func useTheirs(_ file: FleetFile) {
        guard let theirs = edits[file]?.theirs else { return }
        guard let content = theirs.content else { discard(file); return }
        edits[file] = Edit(text: content, base: theirs)
        problems[Store.key(file)] = nil
    }

    /// Saves your version over the one you were shown. If the file has changed yet again, that's another conflict.
    public func replaceTheirs(_ file: FleetFile) async -> Bool {
        guard let theirs = edits[file]?.theirs else { return false }
        edits[file]?.base = theirs
        edits[file]?.theirs = nil
        return await save(file)
    }

    /// Saves only over the version the draft started from. True once everything typed is saved.
    public func save(_ file: FleetFile) async -> Bool {
        let key = Store.key(file)
        guard offline == nil, let mine = edits[file], mine.theirs == nil, working.insert(key).inserted else { return false }
        defer { working.remove(key) }
        problems[key] = nil
        struct Saved: Decodable { var revision: String }
        var body = ["content": JSON.string(mine.text), "expected_revision": .string(mine.base.revision)]
        if case .memory(let name) = file { body["path"] = .string(name) }
        do {
            let reply: Saved = try Client.decode(try await api.send("PUT", file.address, body))
            settle(file, mine, Version(content: mine.text, revision: reply.revision))
        } catch {
            await examine(file, mine, error)
        }
        await refresh()
        // Read last, because you can type until the very end.
        return edits[file]?.id == mine.id && edits[file]?.isChanged == false && edits[file]?.theirs == nil && problems[key] == nil
    }

    /// Typing goes on during a save, so only the text that was sent counts as saved.
    private func settle(_ file: FleetFile, _ mine: Edit, _ saved: Version) {
        guard edits[file]?.id == mine.id else { return }
        edits[file]?.base = saved
        edits[file]?.theirs = nil
    }

    /// An error doesn't prove that nothing was saved, so this looks at the file. It never saves again by itself.
    private func examine(_ file: FleetFile, _ mine: Edit, _ error: any Error) async {
        failures += 1
        let known = error as? FleetError
        func fail(_ text: String) { problems[Store.key(file)] = Notice(text: text, bad: true) }
        // Such as a setting that Fleet can't read. The file wasn't touched.
        if case .refused(let status, let message)? = known, status != 409, status != 404 { fail(cleanLine(message)); return }
        if known == .notRunning || known == .notInstalled { fail(known!.text + " Nothing was saved."); return }
        guard let now = try? await current(file) else {
            fail("Couldn't check whether this was saved. Your text is still here, so you can save again.")
            return
        }
        if now.content == mine.text { settle(file, mine, now) }
        else if now.revision == mine.base.revision { fail("Fleet didn't save this. Your text is still here, so you can save again.") }
        else if edits[file]?.id == mine.id { edits[file]?.theirs = now }
    }
}
