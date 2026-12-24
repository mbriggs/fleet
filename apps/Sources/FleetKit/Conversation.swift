import Foundation
import Observation

/// The thread a window has selected, kept current while it's in sight.
@MainActor @Observable
public final class Conversation {
    public private(set) var detail: ThreadDetail?
    public private(set) var problem: String?

    @ObservationIgnored private let store: Store
    @ObservationIgnored private var item: Item?
    @ObservationIgnored private var isOpen = false
    @ObservationIgnored private var task: Task<Void, Never>?
    @ObservationIgnored private var threadOf: [String: String?] = [:]

    public init(store: Store) { self.store = store }

    public func show(_ item: Item?, isOpen: Bool) {
        let other = item?.id != self.item?.id, opened = isOpen && !self.isOpen
        (self.item, self.isOpen) = (item, isOpen)
        // At once, or the last thread would sit over this one's reply field.
        if other { (detail, problem) = (nil, nil) }
        if other || opened || !isOpen { load() }
    }

    public func load() {
        task?.cancel()
        guard isOpen, let item else { return }
        task = Task {
            do {
                let thread = try await thread(for: item)
                guard !Task.isCancelled else { return }
                guard let thread else { problem = nil; return }
                let fresh: ThreadDetail = try await store.api.get("/api/threads/" + escape(thread))
                guard !Task.isCancelled else { return }
                if detail != fresh { detail = fresh }
                problem = nil
            } catch {
                guard !Task.isCancelled else { return }
                problem = (error as? FleetError)?.text ?? "Couldn't load the conversation."
            }
        }
    }

    /// Nil for a question asked outside any thread.
    private func thread(for item: Item) async throws -> String? {
        switch item {
        case .thread(let t): return t.id
        case .question(let q):
            guard let session = q.sessionId else { return nil }
            if let known = threadOf[session] { return known }
            if let run = store.snapshot.runs[q.agentId ?? ""]?.first(where: { $0.id == session }) { return run.threadId }
            let found: SessionDetail = try await store.api.get("/api/sessions/" + escape(session))
            threadOf.updateValue(found.session.threadId, forKey: session)
            return found.session.threadId
        }
    }
}
