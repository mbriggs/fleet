import SwiftUI

/// A bar that runs out at `end`. Core Animation draws it apart from the app's own work, so it moves at
/// the display's full rate and stays smooth while the window is busy.
struct Countdown: View {
    var end: Date
    var total: Double
    var color: Color

    var body: some View { Bar(end: end, total: total, color: color).frame(height: 3).accessibilityHidden(true) }
}

#if os(macOS)
private typealias Base = NSView
private typealias Wrapper = NSViewRepresentable
#else
private typealias Base = UIView
private typealias Wrapper = UIViewRepresentable
#endif

private struct Bar: Wrapper {
    var end: Date
    var total: Double
    var color: Color

    #if os(macOS)
    func makeNSView(context: Context) -> BarView { BarView() }
    func updateNSView(_ view: BarView, context: Context) { view.run(to: end, of: total, NSColor(color).cgColor) }
    #else
    func makeUIView(context: Context) -> BarView { BarView() }
    func updateUIView(_ view: BarView, context: Context) { view.run(to: end, of: total, UIColor(color).cgColor) }
    #endif
}

private final class BarView: Base {
    private let bar = CALayer()
    private var end: Date?

    init() {
        super.init(frame: .zero)
        #if os(macOS)
        wantsLayer = true
        layer?.addSublayer(bar)
        #else
        layer.addSublayer(bar)
        #endif
        bar.anchorPoint = CGPoint(x: 0, y: 0)
    }

    required init?(coder: NSCoder) { nil }

    func run(to end: Date, of total: Double, _ color: CGColor) {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        bar.backgroundColor = color
        CATransaction.commit()
        guard self.end != end else { return }
        self.end = end
        let left = max(end.timeIntervalSinceNow, 0)
        let shrink = CABasicAnimation(keyPath: "transform.scale.x")
        (shrink.fromValue, shrink.toValue, shrink.duration) = (min(left / total, 1), 0, left)
        shrink.preferredFrameRateRange = CAFrameRateRange(minimum: 60, maximum: 120, preferred: 120)
        // Stays empty after it runs out, while the answer is being sent.
        (shrink.fillMode, shrink.isRemovedOnCompletion) = (.forwards, false)
        bar.add(shrink, forKey: "shrink")
    }

    private func fit() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        bar.bounds = bounds
        bar.position = .zero
        CATransaction.commit()
    }

    #if os(macOS)
    override func layout() { super.layout(); fit() }
    #else
    override func layoutSubviews() { super.layoutSubviews(); fit() }
    #endif
}
