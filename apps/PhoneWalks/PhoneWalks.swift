import XCTest

/// Goes through the iPhone app as you would, folded and open, against a throwaway Fleet. bin/phone-walks starts both.
@MainActor
final class PhoneWalks: XCTestCase {
    private let app = XCUIApplication()
    private let fleet = ProcessInfo.processInfo.environment

    override func setUp() async throws {
        XCUIDevice.shared.orientation = .portrait
        // Each walk starts with nothing waiting.
        for question in try await ask("GET", "/api/questions?pending=true") as? [[String: Any]] ?? [] {
            _ = try await ask("POST", "/api/questions/\(question["id"]!)/answer", ["answer": "Never mind"])
        }
    }

    override func tearDown() async throws { XCUIDevice.shared.hinge?.angle = 0 }

    // MARK: Walks

    func testAnAnswerReachesItsAgent() async throws {
        _ = try await ask("POST", "/api/agents/asker/run")
        try await launch()
        // It arrives by itself.
        try press("Include the migration")
        try press("Split it")
        try await until("the agent has heard it") {
            let runs = try await self.ask("GET", "/api/sessions?agent=asker&limit=1") as? [[String: Any]]
            return (runs?.first?["summary"] as? String)?.contains("Split it") == true
        }
        try check(button("Include the migration").waitForNonExistence(timeout: 5))
    }

    func testBackLeadsTheWayYouCame() async throws {
        let title = "Fix the build \(Int.random(in: 1000...9999))"
        _ = try await ask("POST", "/api/threads", ["agent_id": "broken", "title": title, "body": "Please"])
        try await launch()
        try press(title)
        try press("See why")
        try check(text("The build volume is full").waitForExistence(timeout: 5))
        try press("Back")
        try check(button("See why").waitForExistence(timeout: 5))
        try press("Back")
        try check(button(title).waitForExistence(timeout: 5))
        try check(!button("See why").exists)
    }

    func testTheMonitorMovesAndComesBack() async throws {
        _ = try await ask("POST", "/api/agents/worker/run")
        try await launch()
        try press("Monitor")
        let now = app.buttons["Now"], six = app.buttons["Show 6 hours"], day = app.buttons["Show 24 hours"]
        // Hidden, it keeps its room, so it can still be found.
        try check(day.waitForExistence(timeout: 5) && day.isSelected && !now.isEnabled)
        app.scrollViews.firstMatch.pinch(withScale: 4, velocity: 3)
        try await until("a pinch shows less time") { !day.isSelected }
        // On a row, since a wider pinch would put a finger on the controls.
        button("worker").pinch(withScale: 0.3, velocity: -2)
        try await until("a pinch shows more time") { day.isSelected }
        try check(!now.isEnabled, "zooming out left now behind")
        app.scrollViews.firstMatch.pinch(withScale: 4, velocity: 3)
        try await until("it zooms in again") { !day.isSelected }
        let span = six.isSelected ? six : app.buttons["Show 1 hour"]
        try press("worker")
        try check(span.waitForNonExistence(timeout: 5))
        try press("Back")
        try check(span.waitForExistence(timeout: 5) && span.isSelected, "Back lost how much time showed")
    }

    /// Apple puts them at the side, where your thumb is, except when it's open and upright.
    func testControlsAreWhereYourHandIs() async throws {
        try await launch()
        let monitor = app.buttons["Monitor"], spend = app.buttons["Spend"]
        func areAtTheSide() -> Bool { monitor.frame.midX > app.windows.firstMatch.frame.width * 0.8 && abs(monitor.frame.midX - spend.frame.midX) < 8 && spend.frame.midY - monitor.frame.midY > 30 }
        try check(monitor.waitForExistence(timeout: 5) && areAtTheSide(), "folded")
        XCUIDevice.shared.hinge?.angle = .pi
        // Which way is up differs between the two halves, so this goes by the shape of the screen.
        var shapes: Set<Bool> = []
        for turned in [UIDeviceOrientation.portrait, .landscapeLeft] {
            XCUIDevice.shared.orientation = turned
            try await until("the controls have moved to where they belong") {
                let screen = app.windows.firstMatch.frame, isUpright = screen.height > screen.width
                guard screen.width > 600, monitor.exists, spend.exists else { return false }
                guard isUpright ? monitor.frame.midY < screen.height * 0.2 && abs(monitor.frame.midY - spend.frame.midY) < 8 : areAtTheSide() else { return false }
                shapes.insert(isUpright)
                return true
            }
        }
        try check(shapes.count == 2, "it never turned")
    }

    func testFoldingKeepsYourPlace() async throws {
        let title = "Look at the disk \(Int.random(in: 1000...9999))"
        _ = try await ask("POST", "/api/threads", ["agent_id": "worker", "title": title, "body": "Please"])
        try await launch()
        try press(title)
        try check(text("The disk is half full").waitForExistence(timeout: 5))
        for angle in [Double.pi, 0] {
            XCUIDevice.shared.hinge?.angle = angle
            try await until("the screen has changed") { (self.app.windows.firstMatch.frame.width > 600) == (angle > 0) }
            // XCTest fails the walk if it's asked whether something can be tapped while it's still moving.
            var last = CGRect.null
            try await until("the thread is still there") {
                let words = self.text("The disk is half full")
                let frame = words.exists ? words.frame : .null
                defer { last = frame }
                return !frame.isEmpty && frame == last && self.app.windows.firstMatch.frame.contains(CGPoint(x: frame.midX, y: frame.midY))
            }
            try check(text("The disk is half full").isHittable, "something covers the thread")
        }
    }

    func testWhatYouTypedOutlivesTheApp() async throws {
        try await launch()
        try press("New thread")
        let field = app.textViews.firstMatch
        try check(field.waitForExistence(timeout: 5))
        field.tap()
        field.typeText("Half a thought")
        // Leaving is what saves it, since iOS can close the app at any time after that.
        XCUIApplication(bundleIdentifier: "com.apple.Preferences").launch()
        try await until("the app is out of sight") { self.app.state != .runningForeground }
        try await Task.sleep(for: .seconds(1))
        app.terminate()
        try await launch()
        try press("New thread")
        try check(field.waitForExistence(timeout: 5))
        try check(field.value as? String == "Half a thought")
    }

    func testDisconnectingAndSigningInAgain() async throws {
        try await launch()
        // Without a link of its own, or it would use that one as soon as it's disconnected.
        app.launchEnvironment["FLEET_LINK"] = nil
        app.launch()
        try press("More")
        try press("Disconnect from")
        app.alerts.buttons["Disconnect"].tap()
        let field = app.textFields["Login link"]
        try check(field.waitForExistence(timeout: 5))
        field.tap()
        field.typeText(try await link() + "\n")
        try check(app.buttons["Monitor"].waitForExistence(timeout: 10))
    }

    // MARK: Hands

    /// Ends the walk. XCTest's own way of stopping at the first failure hangs in asynchronous tests.
    private struct Stop: LocalizedError {
        var errorDescription: String?
        init(_ what: String) { errorDescription = what }
    }

    private func check(_ isTrue: Bool, _ what: String = "", line: Int = #line) throws {
        if !isTrue { throw Stop("line \(line): " + (what.isEmpty ? "that isn't so" : what)) }
    }

    /// Signs in with a new link if it isn't already.
    private func launch() async throws {
        app.launchEnvironment["FLEET_LINK"] = try await link()
        app.launch()
        try check(app.buttons["Monitor"].waitForExistence(timeout: 15), "it never got past signing in")
    }

    private func button(_ label: String) -> XCUIElement { app.buttons.matching(NSPredicate(format: "label CONTAINS %@", label)).firstMatch }
    private func text(_ words: String) -> XCUIElement { app.descendants(matching: .any).matching(NSPredicate(format: "label CONTAINS %@ OR value CONTAINS %@", words, words)).firstMatch }

    private func press(_ label: String) throws {
        let found = button(label)
        try check(found.waitForExistence(timeout: 10), "no \(label) to press")
        found.tap()
    }

    private func until(_ what: String, _ isTrue: () async throws -> Bool) async throws {
        let end = ContinuousClock.now + .seconds(15)
        while try await !isTrue() {
            guard ContinuousClock.now < end else { throw Stop("Waited too long until " + what) }
            try await Task.sleep(for: .milliseconds(200))
        }
    }

    // MARK: Fleet

    private func link() async throws -> String {
        let reply = try await ask("POST", "/api/auth/nonce") as? [String: Any]
        return "\(fleet["FLEET_URL"]!)/auth?nonce=\(try XCTUnwrap(reply?["nonce"]))"
    }

    private func ask(_ method: String, _ path: String, _ body: [String: String] = [:]) async throws -> Any? {
        let url = try XCTUnwrap(URL(string: try XCTUnwrap(fleet["FLEET_URL"], "run bin/phone-walks") + path))
        var request = URLRequest(url: url)
        request.httpMethod = method
        request.setValue("Bearer " + (fleet["FLEET_TOKEN"] ?? ""), forHTTPHeaderField: "Authorization")
        if method != "GET" {
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.httpBody = try JSONEncoder().encode(body)
        }
        let (data, reply) = try await URLSession.shared.data(for: request)
        try check((reply as? HTTPURLResponse).map { $0.statusCode < 300 } == true, "\(method) \(path)")
        return try JSONSerialization.jsonObject(with: data, options: .fragmentsAllowed)
    }
}
