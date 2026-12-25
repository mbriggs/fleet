import Foundation

/// Trades the single-use link from `fleet open --remote` for the session it opens, as a browser would.
public enum SignIn {
    static let cookie = "fleet_session"

    struct Link: Equatable {
        /// Only the scheme, host and port, since nothing else of the link is kept.
        var origin: URL
        var nonce: String
        /// The simulator reaches its own Mac without a proxy.
        var isLocal: Bool
    }

    /// Nil unless it's a login link that would travel encrypted or not at all.
    static func read(_ text: String) -> Link? {
        guard let parts = URLComponents(string: text.trimmingCharacters(in: .whitespacesAndNewlines)), let host = parts.host, !host.isEmpty,
              parts.path == "/auth", parts.user == nil, parts.password == nil,
              let nonce = parts.queryItems?.first(where: { $0.name == "nonce" })?.value, !nonce.isEmpty else { return nil }
        #if os(macOS) || targetEnvironment(simulator)
        let isLocal = ["127.0.0.1", "localhost"].contains(host)
        #else
        let isLocal = false
        #endif
        guard parts.scheme == "https" || (isLocal && parts.scheme == "http") else { return nil }
        var origin = URLComponents()
        (origin.scheme, origin.host, origin.port) = (parts.scheme, host, parts.port)
        return origin.url.map { Link(origin: $0, nonce: nonce, isLocal: isLocal) }
    }

    /// The Fleet a login link leads to, or nil if it isn't one.
    public static func origin(of text: String) -> URL? { read(text)?.origin }

    public static func open(_ text: String) async throws -> Endpoint {
        guard let link = read(text) else { throw FleetError.refused(status: 0, message: "That isn’t a login link. Copy the whole line that Fleet prints.") }
        var request = URLRequest(url: link.origin.appending(path: "auth").appending(queryItems: [URLQueryItem(name: "nonce", value: link.nonce)]))
        // Through a proxy only a POST spends the link, and on the Mac itself only a GET does.
        request.httpMethod = link.isLocal ? "GET" : "POST"
        request.timeoutInterval = 15
        let config = URLSessionConfiguration.ephemeral
        (config.httpCookieStorage, config.urlCache) = (nil, nil)
        let session = URLSession(configuration: config, delegate: NoRedirects(), delegateQueue: nil)
        defer { session.finishTasksAndInvalidate() }
        let reply: URLResponse
        do { reply = try await session.data(for: request).1 } catch {
            throw FleetError.unclear("Couldn’t reach your Mac. Check that Tailscale is on, on both. (\(error.localizedDescription))")
        }
        return try Endpoint(url: link.origin, pass: .session(secret(in: reply as? HTTPURLResponse, from: link.origin)))
    }

    static func secret(in reply: HTTPURLResponse?, from origin: URL) throws -> String {
        guard let reply else { throw FleetError.unclear("Fleet's reply made no sense.") }
        switch reply.statusCode {
        case 303: break
        case 401: throw FleetError.refused(status: 401, message: "That link was already used, or is more than 30 seconds old. Print a new one.")
        case 403: throw FleetError.refused(status: 403, message: "Fleet doesn’t accept this address yet. Add it to allowed_hosts and restart Fleet.")
        default: throw FleetError.unclear("Fleet returned an error (\(reply.statusCode)).")
        }
        let headers = reply.allHeaderFields.reduce(into: [String: String]()) { all, one in if let key = one.key as? String, let value = one.value as? String { all[key] = value } }
        guard let found = HTTPCookie.cookies(withResponseHeaderFields: headers, for: origin).first(where: { $0.name == cookie }), !found.value.isEmpty else {
            throw FleetError.unclear("Fleet let this phone in but sent nothing to stay signed in with.")
        }
        return found.value
    }
}
