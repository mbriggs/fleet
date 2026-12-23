import SwiftUI

/// How tall the timeline's tracks are, and how tall they may get.
struct Split: Equatable {
    /// Enough to show every track.
    var content = 0.0
    var area = 0.0
    /// What's below by default, and what it can't do without however far you drag.
    var roomy = 0.0, tight = 0.0

    /// Every track, up to a little under half the window. More than that scrolls.
    var fitted: Double { min(content, max(300, area * 0.45), max(100, area - roomy)) }
    var shortest: Double { min(ScoreRow.tall * 2, content) }
    var tallest: Double { max(min(content, area - tight), fitted, shortest) }
    /// Chosen by making the tracks as tall as they go, so that agents added later show as well.
    static let everything = 1_000_000.0

    func height(_ chosen: Double?) -> Double { chosen.map { min(max($0, shortest), tallest) } ?? fitted }

    /// What to keep when you ask for `height`. In a window too small for what you chose before, asking for
    /// more changes nothing.
    func choice(_ height: Double, over chosen: Double?) -> Double? {
        if tallest < content, height > tallest, self.height(chosen) == tallest { return chosen }
        return height >= content ? Self.everything : self.height(height)
    }
}

// Only these read the height, so a drag doesn't redraw the rest of the window.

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
        Capsule().fill(lit ? Theme.text : Theme.rule).frame(width: 36, height: 3)
            .frame(maxWidth: .infinity).frame(height: Self.thick).contentShape(.rect)
            .overlay(alignment: .bottom) { Theme.rule.opacity(0.6).frame(height: 1) }
            .onHover { pointed = $0 }
            #if os(macOS)
            .pointerStyle(.rowResize)
            #endif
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
