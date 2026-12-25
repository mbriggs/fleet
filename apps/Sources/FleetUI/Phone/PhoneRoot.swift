#if os(iOS)
import AVFoundation
import FleetKit
import Security
import SwiftUI
import Synchronization

/// The whole iPhone app: signing in, and what you see once you have.
public struct PhoneRoot: View {
    @State private var link: Connection?
    @State private var cannotForget = false
    @Environment(\.scenePhase) private var phase

    public init() {}

    public var body: some View {
        Group {
            if let link, !link.store.signedOut {
                PhoneView(store: link.store, state: link.state, host: link.origin.host() ?? "Fleet") { leave() }.id(ObjectIdentifier(link))
            } else {
                SignInView(known: link?.origin, enter: enter)
            }
        }
        .tint(Theme.accent)
        .alert("This phone couldn’t forget its login, so it’s still connected.", isPresented: $cannotForget) {}
        .onChange(of: phase, initial: true) {
            switch phase {
            case .active:
                // Not before now, because a locked phone can't read it.
                if link == nil { link = Saved.read().map { Connection($0) } }
                link?.resume()
            case .background: link?.pause()
            default: break
            }
        }
    }

    private func enter(_ endpoint: Endpoint) throws {
        guard Saved.write(endpoint) else { throw FleetError.unclear("This phone couldn’t store the login. Unlock it, then use a new link.") }
        // The same Fleet, so what you'd typed is still there.
        if let link, link.origin == endpoint.url { link.renew(endpoint); return }
        link?.forget()
        link = Connection(endpoint)
        link?.resume()
    }

    private func leave() {
        guard Saved.erase() else { cannotForget = true; return }
        link?.forget()
        link = nil
    }
}

/// One Fleet, for as long as this phone stays signed in to it.
@MainActor
final class Connection {
    let origin: URL
    let store: Store
    let state: WindowState
    private let login: Login
    private var isPaused = true
    private var leaving: Leaving?

    /// Read from wherever a request is made.
    private final class Login: Sendable {
        let endpoint: Mutex<Endpoint>
        init(_ endpoint: Endpoint) { self.endpoint = Mutex(endpoint) }
    }

    /// One time of leaving the app. iOS can call back about an earlier one after you've left again.
    private final class Leaving { var id = UIBackgroundTaskIdentifier.invalid }

    init(_ endpoint: Endpoint) {
        let login = Login(endpoint)
        (self.login, origin) = (login, endpoint.url)
        store = Store(api: Client { login.endpoint.withLock { $0 } })
        state = WindowState(store: store, defaults: .standard)
        if let left = Unsent.read(origin) { store.restore(left) }
    }

    func renew(_ endpoint: Endpoint) {
        login.endpoint.withLock { $0 = endpoint }
        Unsent.write(nil, origin)
        store.signIn()
    }

    func resume() {
        end()
        isPaused = false
        guard !store.signedOut else { return }
        Unsent.write(nil, origin)
        store.start()
    }

    /// Locking the phone right after answering is normal, so an answer still gets its few seconds and is then sent.
    func pause() {
        guard !isPaused else { return }
        isPaused = true
        // iOS can close the app at any time from here without saying so.
        save()
        // Losing it would cancel the answer that's waiting, and sending doesn't need it.
        store.stop()
        guard isBusy else { return }
        let mine = Leaving()
        leaving = mine
        mine.id = UIApplication.shared.beginBackgroundTask { [weak self] in MainActor.assumeIsolated { self?.cutShort(mine) } }
        guard mine.id != .invalid else { cutShort(mine); return }
        Task {
            while leaving === mine, isBusy { try? await Task.sleep(for: .milliseconds(100)) }
            guard leaving === mine else { return }
            save()
            end()
        }
    }

    /// Sends nothing more. What had already gone can't be taken back.
    func forget() {
        store.cancelAll(because: "You disconnected, so nothing was sent.")
        store.stop()
        isPaused = true
        // What's on its way can fail with nobody looking, so that is kept for when you connect again.
        Unsent.write(store.isSending ? store.unfinished : nil, origin)
        end()
    }

    private var isBusy: Bool { store.isSending || !store.unsent.isEmpty }

    private func save() { Unsent.write(store.unfinished, origin) }

    private func cutShort(_ one: Leaving) {
        guard leaving === one else { return }
        store.cancelAll(because: "Your phone paused Fleet, so nothing was sent.")
        save()
        end()
    }

    private func end() {
        guard let one = leaving else { return }
        leaving = nil
        if one.id != .invalid { UIApplication.shared.endBackgroundTask(one.id) }
    }
}

/// What you'd typed when you left the app, in case iOS closes it. It's for one Fleet and never sent by itself.
private enum Unsent {
    private struct Kept: Codable { var origin: URL; var left: Store.Unfinished }
    private static var file: URL { .applicationSupportDirectory.appending(path: "unsent.json") }

    static func read(_ origin: URL) -> Store.Unfinished? {
        guard let data = try? Data(contentsOf: file), let kept = try? JSONDecoder().decode(Kept.self, from: data), kept.origin == origin else { return nil }
        return kept.left
    }

    static func write(_ left: Store.Unfinished?, _ origin: URL) {
        guard let left, !left.isEmpty, let data = try? JSONEncoder().encode(Kept(origin: origin, left: left)) else { try? FileManager.default.removeItem(at: file); return }
        try? FileManager.default.createDirectory(at: .applicationSupportDirectory, withIntermediateDirectories: true)
        // The phone can already be locked by the time this is written.
        try? data.write(to: file, options: [.atomic, .completeFileProtectionUnlessOpen])
        var (kept, values) = (file, URLResourceValues())
        values.isExcludedFromBackup = true
        try? kept.setResourceValues(values)
    }
}

/// The login, in the Keychain. It never leaves this phone, not even in a backup.
private enum Saved {
    private static var item: [CFString: Any] { [kSecClass: kSecClassGenericPassword, kSecAttrService: "com.fleet.phone", kSecAttrAccount: "endpoint"] }

    static func read() -> Endpoint? {
        var found: CFTypeRef?
        guard SecItemCopyMatching(item.merging([kSecReturnData: true]) { $1 } as CFDictionary, &found) == errSecSuccess, let data = found as? Data else { return nil }
        return try? JSONDecoder().decode(Endpoint.self, from: data)
    }

    static func write(_ endpoint: Endpoint) -> Bool {
        guard let data = try? JSONEncoder().encode(endpoint), erase() else { return false }
        return SecItemAdd(item.merging([kSecValueData: data, kSecAttrAccessible: kSecAttrAccessibleWhenUnlockedThisDeviceOnly]) { $1 } as CFDictionary, nil) == errSecSuccess
    }

    static func erase() -> Bool { [errSecSuccess, errSecItemNotFound].contains(SecItemDelete(item as CFDictionary)) }
}

/// Trades a link from your Mac for a login.
private struct SignInView: View {
    /// The Fleet it was signed in to, until that stopped accepting its login.
    var known: URL?
    var enter: (Endpoint) throws -> Void
    @State private var text = ""
    @State private var problem: String?
    @State private var isBusy = false
    @State private var isScanning = false
    @State private var scanned: String?
    @State private var cannotScan = false
    /// A link to some other Fleet than the known one.
    @State private var stranger: String?
    private var isAgain: Bool { known != nil }
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        // Read, so the text is drawn again at a new size.
        let _ = typeSize
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                Glyph("fleet", size: 42, color: Theme.ops)
                Text(isAgain ? "Connect to your Mac again" : "Connect to your Mac").font(.fleet(24, 660, width: 94)).accessibilityAddTraits(.isHeader)
                Text(isAgain ? "Fleet no longer accepts this phone’s login. On your Mac, run this in a terminal:" : "This phone reaches Fleet through Tailscale. On your Mac, run this in a terminal:").font(.fleet(14)).foregroundStyle(Theme.muted)
                Text("fleet open --remote").font(.code(14, weight: .medium)).padding(.horizontal, 14).padding(.vertical, 11).background(Theme.field, in: .rect(cornerRadius: 8)).textSelection(.enabled)
                Text(LoginScanner.isSupported ? "Within 30 seconds, scan the code it shows, or paste the link below it. It works once." : "Copy the link it prints, then paste it here within 30 seconds. It works once.").font(.fleet(14)).foregroundStyle(Theme.muted)
                if LoginScanner.isSupported {
                    Button("Scan code") { scan() }.buttonStyle(FleetButton(look: .solid)).disabled(isBusy)
                }
                TextField("https://", text: $text).font(.code(13)).textInputAutocapitalization(.never).autocorrectionDisabled().keyboardType(.URL).submitLabel(.go).onSubmit { connect(text) }
                    .padding(.horizontal, 14).frame(minHeight: 48).background(Theme.raised, in: .rect(cornerRadius: 8)).overlay { RoundedRectangle(cornerRadius: 8).strokeBorder(Theme.rule) }
                    .accessibilityLabel("Login link")
                if let problem { NoticeRow(notice: Notice(text: problem, bad: true)) }
                HStack(spacing: 14) {
                    PasteButton(payloadType: String.self) { found in
                        guard let first = found.first else { return }
                        Task { @MainActor in text = first; connect(first) }
                    }
                    .buttonBorderShape(.roundedRectangle(radius: 8)).tint(Theme.text)
                    if !text.isEmpty { Button("Connect") { connect(text) }.buttonStyle(FleetButton(look: .outline)) }
                    if isBusy { ProgressView() }
                }
                .disabled(isBusy)
            }
            .foregroundStyle(Theme.text).padding(Measure.edge + 4).padding(.top, 20).frame(maxWidth: 520, alignment: .leading).frame(maxWidth: .infinity)
        }
        .scrollBounceBehavior(.basedOnSize).scrollDismissesKeyboard(.interactively).background { Theme.ground.ignoresSafeArea() }
        // Once it has closed, since a question asked before then might not appear.
        .sheet(isPresented: $isScanning, onDismiss: { if let link = scanned { scanned = nil; connect(link) } }) {
            NavigationStack {
                LoginScanner { found in guard isScanning else { return }; isScanning = false; scanned = found } failed: { guard isScanning else { return }; isScanning = false; problem = "The camera isn’t available right now. Try again, or paste the link." }
                    .ignoresSafeArea()
                    .navigationTitle("Scan the code on your Mac").navigationBarTitleDisplayMode(.inline)
                    .toolbar { ToolbarItem(placement: .topBarTrailing) { Button("Cancel") { isScanning = false } } }
            }
        }
        .alert("Connect to a different Mac?", isPresented: Binding { stranger != nil } set: { if !$0 { stranger = nil } }, presenting: stranger) { link in
            Button("Connect") { connect(link, isSure: true) }
            Button("Cancel", role: .cancel) {}
        } message: { link in Text("This link leads to \(SignIn.origin(of: link)?.absoluteString ?? "another Mac"), not \(known?.absoluteString ?? "yours").") }
        .alert("Fleet can’t use the camera", isPresented: $cannotScan) {
            Button("Open Settings") { if let url = URL(string: UIApplication.openSettingsURLString) { UIApplication.shared.open(url) } }
            Button("Cancel", role: .cancel) {}
        } message: { Text("Allow it in Settings to scan the code, or paste the link instead.") }
        #if targetEnvironment(simulator)
        // The simulator can be handed a link without anyone pasting it.
        .task { if let link = ProcessInfo.processInfo.environment["FLEET_LINK"] { connect(link) } }
        #endif
    }

    private func scan() {
        problem = nil
        Task { if await AVCaptureDevice.requestAccess(for: .video) { isScanning = !isBusy } else { cannotScan = true } }
    }

    private func connect(_ link: String, isSure: Bool = false) {
        guard !isBusy else { return }
        if !isSure, let known, let origin = SignIn.origin(of: link), origin != known { stranger = link; return }
        (isBusy, problem) = (true, nil)
        Task {
            do { try enter(try await SignIn.open(link)) } catch { problem = (error as? FleetError)?.text ?? "Couldn’t connect." }
            isBusy = false
        }
    }
}
#endif
