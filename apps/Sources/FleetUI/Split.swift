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
