import Foundation
import Observation

public enum Span: Double, CaseIterable, Identifiable, Sendable {
    case hour = 1, sixHours = 6, day = 24
    public var id: Self { self }
    public var seconds: Double { rawValue * 3600 }
    public var label: String { "\(Int(rawValue)) h" }

    var tick: Double {
        switch self {
        case .hour: 600
        case .sixHours: 3600
        case .day: 4 * 3600
        }
    }

    /// By ratio, which is how pinching feels.
    static func nearest(_ seconds: Double) -> Span { allCases.min { abs(log($0.seconds / seconds)) < abs(log($1.seconds / seconds)) }! }
}

/// Maps moments to positions on the shared time axis.
struct Axis {
    var from, to: Date
    var width: Double

    func x(_ at: Date) -> Double { at.timeIntervalSince(from) / to.timeIntervalSince(from) * width }
    func date(_ x: Double) -> Date { from.addingTimeInterval(x / width * to.timeIntervalSince(from)) }

    func ticks(every step: Double) -> [Date] {
        let midnight = Calendar.current.startOfDay(for: from)
        let first = (from.timeIntervalSince(midnight) / step).rounded(.up)
        return (0..<48).map { midnight.addingTimeInterval((first + Double($0)) * step) }.prefix { $0 < to }.map { $0 }
    }
}

/// The stretch of time a window's tracks show. Everything that moves it goes through here, so what's drawn, dragged and
/// remembered is always the same stretch.
@MainActor @Observable
final class Timeline {
    /// Where it ends, or nil while it follows now.
    private(set) var until: Date? { didSet { if isPast != (until != nil) { isPast = until != nil } } }
    /// For what would otherwise be rebuilt at every step of a drag.
    private(set) var isPast = false
    /// How much of it shows, which is between two spans during a pinch.
    private(set) var seconds = Span.sixHours.seconds
    private var chosen = Span.sixHours
    /// The first run that's loaded.
    @ObservationIgnored var first: () -> Date? = { nil }
    /// Counts everything but dragging, so a drag that's still gliding on can tell it's no longer wanted.
    @ObservationIgnored private(set) var turns = 0
    /// What stays where it is during a pinch: a moment, a share of the way along, or now if there's no moment.
    @ObservationIgnored private var held: (moment: Date?, share: Double, first: Date, past: Double, target: Span?)?

    /// Changing it keeps the middle of a past view in place.
    var span: Span {
        get { chosen }
        set {
            // In place of wherever a pinch was going.
            held = nil
            turns += 1
            let longer = newValue.seconds - seconds
            (chosen, seconds) = (newValue, newValue.seconds)
            if let until { move(to: until + longer / 2) }
        }
    }

    func axis(_ now: Date, width: Double) -> Axis {
        // Not held to `now`, which can be some seconds old and would hold a slow drag still.
        let to = until ?? now
        return Axis(from: to - seconds, to: to, width: width)
    }

    private func move(to date: Date) { until = date >= .now ? nil : date }

    /// Ends a pinch, and any glide, where it was going.
    func stop() {
        settle()
        turns += 1
    }

    func end(at date: Date) {
        stop()
        move(to: date)
    }

    func followNow() {
        stop()
        until = nil
    }

    func restore(_ span: Span, _ until: Date?) {
        held = nil
        turns += 1
        (chosen, seconds) = (span, span.seconds)
        self.until = until
    }

    /// Moves through time. It catches on now, and stops at the first run that's loaded.
    func pan(by change: Double) {
        settle()
        let now = Date.now, end = (until ?? now) + change
        // Opening the first run centers it, which is already past that stop. Going earlier mustn't jump forward.
        let to = max(end, min((first() ?? now) + seconds, until ?? now))
        until = to >= now || (change > 0 && to >= now - seconds / 100) ? nil : to
    }

    // MARK: Pinching

    /// Takes hold of a moment. While following now, it stays with now when that's as close as `end`.
    func hold(at share: Double, end: Double = 0.75) {
        stop()
        let share = min(max(share, 0), 1), now = Date.now, axis = axis(now, width: 1), first = first() ?? now
        // It can already show time before the first run, and mustn't jump forward out of it.
        held = (!isPast && share > end ? nil : axis.date(share), share, isPast ? min(first, axis.from) : first, isPast ? seconds : 0, nil)
    }

    /// Lets go of it on the way to a span, or the nearest one.
    func aim(at span: Span? = nil) { held?.target = span ?? Span.nearest(seconds) }

    var target: Span? { held?.target }

    func stretch(to seconds: Double) {
        guard let held else { return }
        self.seconds = min(max(seconds, Span.hour.seconds), Span.day.seconds)
        guard let moment = held.moment else { until = nil; return }
        let now = Date.now, to = max(moment + (1 - held.share) * self.seconds, held.first + self.seconds)
        // It catches on now, as dragging does, because the time goes on during a pinch. Looking closer at the past doesn't.
        until = to >= now - (self.seconds < held.past ? 0 : self.seconds / 100) ? nil : to
    }

    /// Ends a pinch on one of the spans, wherever it had got to.
    func settle() {
        guard let held else { return }
        chosen = held.target ?? Span.nearest(seconds)
        stretch(to: chosen.seconds)
        self.held = nil
    }
}
