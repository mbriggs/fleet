import Foundation

/// Where a daemon listens, and what it lets you in with. They stay together so that one daemon's secret
/// is never sent to another.
public struct Endpoint: Codable, Equatable, Sendable {
    public enum Pass: Codable, Equatable, Sendable, CustomStringConvertible, CustomDebugStringConvertible {
        case token(String)
        /// The cookie a login link was traded for.
        case session(String)

        /// So that no log can hold the secret.
        public var description: String { "<secret>" }
        public var debugDescription: String { description }
    }

    public var url: URL
    public var pass: Pass

    public init(url: URL, pass: Pass) {
        self.url = url
        self.pass = pass
    }

    #if os(macOS)
    /// Reads this Mac's daemon settings again on every call, so a reinstall or a new token is picked up.
    public static func local(environment: [String: String] = ProcessInfo.processInfo.environment) throws -> Endpoint {
        let home = environment["FLEET_HOME"].map { URL(filePath: $0) }
            ?? URL.homeDirectory.appending(path: ".local/share/fleet")
        let token = try? String(contentsOf: home.appending(path: "web.token"), encoding: .utf8)
            .trimmingCharacters(in: .whitespacesAndNewlines)
        guard let token, !token.isEmpty else { throw FleetError.notInstalled }
        let config = (try? String(contentsOf: home.appending(path: "config.toml"), encoding: .utf8)) ?? ""
        let port = environment["FLEET_PORT"].flatMap(UInt16.init) ?? webPort(config) ?? 7420
        return Endpoint(url: URL(string: "http://127.0.0.1:\(port)")!, pass: .token(token))
    }
    #endif

    /// Finds the top-level web_port in config.toml.
    static func webPort(_ toml: String) -> UInt16? {
        for line in toml.split(whereSeparator: \.isNewline) {
            let line = line.trimmingCharacters(in: .whitespaces)
            if line.hasPrefix("[") { return nil }
            let parts = line.split(separator: "=", maxSplits: 1).map { $0.trimmingCharacters(in: .whitespaces) }
            if parts.count == 2, parts[0] == "web_port" { return UInt16(parts[1].prefix { $0.isNumber }) }
        }
        return nil
    }
}

public enum FleetError: Error, Equatable {
    case notInstalled
    case notRunning
    /// Fleet returned an error. A conflict can come after it saved an answer or reply.
    case refused(status: Int, message: String)
    /// The request may or may not have reached Fleet.
    case unclear(String)

    /// Fleet no longer accepts what this app signs in with.
    var isSignedOut: Bool { if case .refused(401, _) = self { true } else { false } }

    /// True only when Fleet can't have saved anything.
    var nothingSent: Bool {
        switch self {
        case .notInstalled, .notRunning: true
        case .refused(let status, _): status != 409
        case .unclear: false
        }
    }

    public var text: String {
        switch self {
        #if os(macOS)
        case .notInstalled: "Fleet isn't installed on this Mac."
        case .notRunning: "Fleet isn't running."
        #else
        case .notInstalled: "This phone isn't connected to Fleet."
        case .notRunning: "Your Mac can't be reached."
        #endif
        case .refused(_, let message), .unclear(let message): cleanLine(message)
        }
    }
}

/// Something Fleet sent, and the tag that says whether it has changed since.
public struct Tagged<Value: Sendable>: Sendable {
    public var value: Value
    public var tag: String?
}

/// The daemon calls the store makes, so tests can stand in for them.
public protocol FleetAPI: Sendable {
    func get<T: Decodable & Sendable>(_ path: String) async throws -> T
    /// Nil if it's still what `tag` came with.
    func get<T: Decodable & Sendable>(_ path: String, unless tag: String?) async throws -> Tagged<T>?
    @discardableResult func send(_ method: String, _ path: String, _ body: [String: JSON]) async throws -> Data
    /// Yields once when connected, then once for every change. It throws when the connection ends.
    func changes() -> AsyncThrowingStream<Void, any Error>
}

extension FleetAPI {
    @discardableResult func post(_ path: String, _ body: [String: JSON]) async throws -> Data { try await send("POST", path, body) }
}

public enum JSON: Codable, Equatable, Sendable {
    case null, bool(Bool), int(Int64), number(Double), string(String), array([JSON]), object([String: JSON])

    public init(from decoder: any Decoder) throws {
        let one = try decoder.singleValueContainer()
        if one.decodeNil() { self = .null }
        else if let found = try? one.decode(Bool.self) { self = .bool(found) }
        else if let found = try? one.decode(Int64.self) { self = .int(found) }
        else if let found = try? one.decode(Double.self) { self = .number(found) }
        else if let found = try? one.decode(String.self) { self = .string(found) }
        else if let found = try? one.decode([JSON].self) { self = .array(found) }
        else { self = .object(try one.decode([String: JSON].self)) }
    }

    public func encode(to encoder: any Encoder) throws {
        var container = encoder.singleValueContainer()
        switch self {
        case .string(let s): try container.encode(s)
        case .int(let i): try container.encode(i)
        case .null: try container.encodeNil()
        case .bool(let b): try container.encode(b)
        case .number(let n): try container.encode(n)
        case .array(let a): try container.encode(a)
        case .object(let o): try container.encode(o)
        }
    }

    public var text: String? { if case .string(let s) = self { s } else { nil } }
    public var isOn: Bool { self == .bool(true) }
    public var double: Double? {
        switch self {
        case .int(let i): Double(i)
        case .number(let n): n
        default: nil
        }
    }
    public var list: [String] { if case .array(let all) = self { all.compactMap(\.text) } else { [] } }
}

public final class Client: FleetAPI {
    private let endpoint: @Sendable () throws -> Endpoint
    private let session: URLSession

    public init(endpoint: @escaping @Sendable () throws -> Endpoint) {
        self.endpoint = endpoint
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForRequest = 30
        config.urlCache = nil
        config.httpCookieStorage = nil
        config.httpShouldSetCookies = false
        #if os(macOS)
        // It only ever talks to this Mac.
        config.connectionProxyDictionary = [:]
        #endif
        session = URLSession(configuration: config, delegate: NoRedirects(), delegateQueue: nil)
    }

    /// A session keeps itself and its connections until told otherwise.
    deinit { session.finishTasksAndInvalidate() }

    private func request(_ path: String) throws -> URLRequest {
        let endpoint = try endpoint()
        guard let url = URL(string: path, relativeTo: endpoint.url) else { throw FleetError.refused(status: 0, message: "Bad address") }
        var request = URLRequest(url: url)
        switch endpoint.pass {
        case .token(let token): request.setValue("Bearer " + token, forHTTPHeaderField: "Authorization")
        case .session(let cookie): request.setValue(SignIn.cookie + "=" + cookie, forHTTPHeaderField: "Cookie")
        }
        return request
    }

    public func get<T: Decodable & Sendable>(_ path: String) async throws -> T {
        try Client.decode(await send(request(path)).0)
    }

    public func get<T: Decodable & Sendable>(_ path: String, unless tag: String?) async throws -> Tagged<T>? {
        var request = try request(path)
        request.setValue(tag, forHTTPHeaderField: "If-None-Match")
        let (data, response) = try await send(request)
        return response.statusCode == 304 ? nil : Tagged(value: try Client.decode(data), tag: response.value(forHTTPHeaderField: "ETag"))
    }

    @discardableResult public func send(_ method: String, _ path: String, _ body: [String: JSON]) async throws -> Data {
        var request = try request(path)
        request.httpMethod = method
        request.httpBody = try JSONEncoder().encode(body)
        return try await send(request).0
    }

    private func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let data: Data, reply: URLResponse
        do {
            (data, reply) = try await session.data(for: request)
        } catch let error as URLError where error.code == .cannotConnectToHost {
            throw FleetError.notRunning
        } catch {
            throw FleetError.unclear(error.localizedDescription)
        }
        guard let response = reply as? HTTPURLResponse else { throw FleetError.unclear("Fleet's reply made no sense.") }
        let status = response.statusCode
        if status < 300 || status == 304 { return (data, response) }
        struct Failure: Decodable { var error: String }
        let message = (try? JSONDecoder().decode(Failure.self, from: data))?.error ?? "Fleet returned an error (\(status))."
        // Fleet saves an answer before it resumes the agent, so a server error can follow a saved answer.
        throw status >= 500 ? FleetError.unclear(message) : FleetError.refused(status: status, message: message)
    }

    static func decode<T: Decodable>(_ data: Data) throws -> T {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        decoder.dateDecodingStrategy = .custom { decoder in
            let raw = try decoder.singleValueContainer().decode(String.self)
            if let date = try? Date(raw, strategy: .iso8601.year().month().day().time(includingFractionalSeconds: true)) { return date }
            return try Date(raw, strategy: .iso8601)
        }
        return try decoder.decode(T.self, from: data)
    }

    public func changes() -> AsyncThrowingStream<Void, any Error> {
        AsyncThrowingStream(bufferingPolicy: .bufferingNewest(1)) { continuation in
            let work = Task {
                do {
                    var request = try request("/api/live?quiet=1")
                    request.url = request.url.flatMap { URL(string: $0.absoluteString.replacing(/^http/, with: "ws")) }
                    let socket = session.webSocketTask(with: request)
                    socket.maximumMessageSize = 32 << 20
                    defer { socket.cancel(with: .goingAway, reason: nil) }
                    try await withTaskCancellationHandler {
                        socket.resume()
                        // The daemon subscribes before it accepts, so a reload after this misses nothing.
                        do { try await socket.ping() } catch {
                            // Refused is worth telling apart from out of reach, and only the handshake says which.
                            if (socket.response as? HTTPURLResponse)?.statusCode == 401 { throw FleetError.refused(status: 401, message: "Fleet no longer accepts this login.") }
                            throw error
                        }
                        continuation.yield()
                        try await withThrowingTaskGroup(of: Void.self) { group in
                            group.addTask {
                                while true {
                                    _ = try await socket.receive()
                                    continuation.yield()
                                }
                            }
                            group.addTask {
                                while true {
                                    try await Task.sleep(for: .seconds(30), tolerance: .seconds(10))
                                    try await socket.ping()
                                }
                            }
                            defer { group.cancelAll() }
                            try await group.next()
                        }
                    } onCancel: {
                        socket.cancel(with: .goingAway, reason: nil)
                    }
                    continuation.finish()
                } catch {
                    continuation.finish(throwing: error)
                }
            }
            continuation.onTermination = { _ in work.cancel() }
        }
    }

}

/// A redirect could carry the token to another address, and the daemon never sends one.
final class NoRedirects: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest) async -> URLRequest? { nil }
}

extension URLSessionWebSocketTask {
    fileprivate func ping() async throws {
        try await withCheckedThrowingContinuation { (done: CheckedContinuation<Void, any Error>) in
            sendPing { error in
                if let error { done.resume(throwing: error) } else { done.resume() }
            }
        }
    }
}
