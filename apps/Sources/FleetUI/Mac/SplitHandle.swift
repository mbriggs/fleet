#if os(macOS)
import FleetKit
import SwiftUI

struct TrackHeight: ViewModifier {
    var state: WindowState
    var split: Split

    func body(content: Content) -> some View { content.frame(height: split.height(state.trackHeight)) }
}

struct WithTrackHeight<Content: View>: View {
    var state: WindowState
    var split: Split
    @ViewBuilder var content: (Double) -> Content

    var body: some View { content(state.showsTimeline ? split.height(state.trackHeight) : 0) }
}

/// The edge between the timeline and what's below. Drag it to resize, or double-click it for the usual height.
struct SplitHandle: View {
    var state: WindowState
    @State private var from: Double?
    @GestureState private var dragging = false
    @State private var pointed = false
    @Environment(\.accessibilityReduceMotion) private var still

    var body: some View {
        let lit = pointed || from != nil
        Rectangle().fill(lit ? Theme.muted : Theme.rule).frame(height: 1)
            .frame(maxWidth: .infinity).frame(height: Self.thick, alignment: .bottom).contentShape(.rect)
            .onHover { pointed = $0 }
            .pointerStyle(.rowResize)
            .onTapGesture(count: 2) { fit() }
            // Measured against the window, since the handle moves with the drag.
            .gesture(DragGesture(minimumDistance: 4, coordinateSpace: .global)
                .onChanged { drag in
                    if from == nil { from = state.split.height(state.trackHeight) }
                    state.trackHeight = state.split.choice(from! + drag.translation.height, over: state.trackHeight)
                }
                .updating($dragging) { _, on, _ in on = true })
            // Also when something interrupts the drag, which doesn't count as its end.
            .onChange(of: dragging) { if !dragging { from = nil; state.keepHeight() } }
            .tip(.fit, "Drag to resize, double-click for the usual height")
            .accessibilityElement().accessibilityLabel("Timeline height").accessibilityValue("\(Int(state.split.height(state.trackHeight))) points")
            .accessibilityAdjustableAction { state.resize($0 == .increment ? 1 : -1) }
            .accessibilityAction { fit() }
    }

    static let thick = 10.0

    private func fit() { withAnimation(still ? nil : .snappy(duration: 0.22)) { state.fit() } }
}
#endif
