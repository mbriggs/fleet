#if os(iOS)
import FleetKit
import SwiftUI
import VisionKit

/// The camera, until it sees a login link. It passes over any other code.
struct LoginScanner: UIViewControllerRepresentable {
    static var isSupported: Bool { DataScannerViewController.isSupported }

    var found: (String) -> Void
    var failed: () -> Void
    /// Leaving the app stops the camera, so coming back has to start it again.
    @Environment(\.scenePhase) private var phase

    func makeUIViewController(context: Context) -> LoginCamera { LoginCamera(found: found, failed: failed) }
    func updateUIViewController(_ camera: LoginCamera, context: Context) { camera.isActive = phase == .active }
    static func dismantleUIViewController(_ camera: LoginCamera, coordinator: ()) { camera.finish() }
}

/// Scans only while it's on screen, because the scanner can't start before then.
final class LoginCamera: UIViewController, DataScannerViewControllerDelegate {
    var isActive = false { didSet { if isActive != oldValue { run() } } }
    private let scanner = DataScannerViewController(recognizedDataTypes: [.barcode(symbologies: [.qr])], recognizesMultipleItems: true, isHighlightingEnabled: true)
    private let found: (String) -> Void
    private let failed: () -> Void
    private var isShown = false
    /// A link works once, and the camera can see it many times.
    private var isDone = false

    init(found: @escaping (String) -> Void, failed: @escaping () -> Void) {
        (self.found, self.failed) = (found, failed)
        super.init(nibName: nil, bundle: nil)
    }

    @available(*, unavailable) required init?(coder: NSCoder) { nil }

    override func viewDidLoad() {
        super.viewDidLoad()
        scanner.delegate = self
        addChild(scanner)
        scanner.view.frame = view.bounds
        scanner.view.autoresizingMask = [.flexibleWidth, .flexibleHeight]
        view.addSubview(scanner.view)
        scanner.didMove(toParent: self)
    }

    override func viewDidAppear(_ animated: Bool) {
        super.viewDidAppear(animated)
        isShown = true
        run()
    }

    override func viewWillDisappear(_ animated: Bool) {
        super.viewWillDisappear(animated)
        isShown = false
        run()
    }

    /// Nothing seen after this counts.
    func finish() {
        isDone = true
        run()
    }

    private func run() {
        guard isShown, isActive, !isDone else { scanner.stopScanning(); return }
        guard !scanner.isScanning else { return }
        // Closing the sheet from here could change a view while it's being updated.
        do { try scanner.startScanning() } catch { Task { fail() } }
    }

    private func fail() {
        // Out of sight, the camera is only interrupted, and starts again afterwards.
        guard isShown, isActive, !isDone else { return }
        finish()
        failed()
    }

    private func look(at items: [RecognizedItem]) {
        guard isShown, isActive, !isDone else { return }
        for case .barcode(let code) in items {
            guard let text = code.payloadStringValue, SignIn.origin(of: text) != nil else { continue }
            finish()
            found(text)
            return
        }
    }

    func dataScanner(_ scanner: DataScannerViewController, didAdd added: [RecognizedItem], allItems: [RecognizedItem]) { look(at: added) }
    // A blurred code is found first and read later.
    func dataScanner(_ scanner: DataScannerViewController, didUpdate updated: [RecognizedItem], allItems: [RecognizedItem]) { look(at: updated) }
    func dataScanner(_ scanner: DataScannerViewController, becameUnavailableWithError error: DataScannerViewController.ScanningUnavailable) { fail() }
}
#endif
