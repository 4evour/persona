import Foundation
import PersonaWire

/// What the notch island and the Dock badge show, from the hub's counts views (`{"type":"counts"}` events, one view per
/// manager, decoded with PersonaWire's generated `CountsView`): the same categories and order as the desktop shell's
/// island (desktop/src/island-model.ts): Needs you, then Working, then Unread. Counts are the managers' own; the Mac adds
/// them up over managers and never counts on its own (docs/protocol/counts.md).
public struct IslandModel: Equatable, Sendable {
    public struct Side: Equatable, Sendable {
        public var category: String
        public var count: Int
        public var symbol: String
    }

    public var left: Side?
    public var right: Side?
    public var badge: Int

    public static let empty = IslandModel(left: nil, right: nil, badge: 0)

    public var isHidden: Bool { left == nil }

    public static func make(needsYou: Int, working: Int, unread: Int) -> IslandModel {
        let sides = [
            Side(category: "needs_you", count: needsYou, symbol: "exclamationmark.bubble.fill"),
            Side(category: "working", count: working, symbol: "gearshape.fill"),
            Side(category: "unread", count: unread, symbol: "circle.fill"),
        ].filter { $0.count > 0 }
        return IslandModel(left: sides.first, right: sides.dropFirst().first, badge: needsYou)
    }
}

/// Keeps the latest view per manager (a new epoch replaces, a higher rev wins within one) and adds them up.
public struct CountsBook: Sendable {
    public private(set) var views: [String: CountsView] = [:]

    public init() {}

    /// Takes one `counts` event; returns whether anything changed.
    @discardableResult
    public mutating func take(event json: Data) -> Bool {
        struct Event: Decodable {
            let manager: String?
            let view: CountsView
        }
        guard let event = try? JSONDecoder().decode(Event.self, from: json) else { return false }
        let manager = event.manager ?? ""
        if let kept = views[manager], kept.epoch == event.view.epoch, kept.rev >= event.view.rev { return false }
        views[manager] = event.view
        return true
    }

    public var needsYou: Int { views.values.reduce(0) { $0 + ($1.counts.agentsNeedsYou?.n ?? 0) + ($1.counts.todosNeedsYou?.n ?? 0) } }

    /// One manager's to-dos waiting on the user (the sidebar's To-dos badge; 0 before its view came), or every
    /// manager's while the current one is not known.
    public func todosNeedsYou(manager: String?) -> Int {
        guard let manager else { return views.values.reduce(0) { $0 + ($1.counts.todosNeedsYou?.n ?? 0) } }
        return views[manager]?.counts.todosNeedsYou?.n ?? 0
    }

    public var personaCards: Int { views.values.reduce(0) { $0 + ($1.counts.personaCards?.n ?? 0) } }
}

/// Whether the island is open and why (the notch apps' model: hover opens it for a look, a click pins it). Pure, so the
/// rules are tested without a window; IslandWindow feeds it the pointer and the screen's taps.
public struct IslandPresence: Equatable, Sendable {
    public enum Reason: Equatable, Sendable { case hover, click }

    public private(set) var openReason: Reason?
    /// Set when the context menu closes: the pointer still resting on the island does not hover it open again until it
    /// has left once.
    public private(set) var hoverHeldOff = false

    public init() {}

    public var isOpen: Bool { openReason != nil }

    /// The pointer rested on the island (after the host's short delay) or left it. Leaving closes only what hovering opened.
    public mutating func hover(inside: Bool) {
        guard inside else {
            hoverHeldOff = false
            if openReason == .hover { openReason = nil }
            return
        }
        if hoverHeldOff { return }
        if openReason == nil { openReason = .hover }
    }

    /// A tap on the pill: opens it, pins one hovering opened, closes one a click opened.
    public mutating func tapPill() {
        openReason = openReason == .click ? nil : .click
    }

    /// A click anywhere else, a session opened from a row, or nothing left to show.
    public mutating func close() { openReason = nil }

    /// The context menu (right-click or control-click) went away, dismissed or with an item chosen: an open island
    /// collapses, and hovering does not reopen it while the pointer stays on it.
    public mutating func contextMenuClosed(pointerInside: Bool) {
        openReason = nil
        hoverHeldOff = pointerInside
    }

    /// The items of the context menu, in order: Collapse only while the island is open.
    public static func contextMenuItems(expanded: Bool) -> [IslandMenuItem] {
        expanded ? [.collapse, .openPersona, .hideIsland] : [.openPersona, .hideIsland]
    }
}

/// An item of the island's right-click menu.
public enum IslandMenuItem: Equatable, Sendable {
    case collapse, openPersona, hideIsland

    /// The key of its title in the Loom profile's string tables.
    public var titleKey: String {
        switch self {
        case .collapse: return "Island.Collapse"
        case .openPersona: return "Island.OpenPersona"
        case .hideIsland: return "Island.Hide"
        }
    }
}
