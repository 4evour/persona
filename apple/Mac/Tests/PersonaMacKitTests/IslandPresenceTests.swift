import XCTest
@testable import PersonaMacKit

final class IslandPresenceTests: XCTestCase {
    func testHoverOpensForALookAndLeavingCloses() {
        var p = IslandPresence()
        p.hover(inside: true)
        XCTAssertEqual(p.openReason, .hover)
        p.hover(inside: false)
        XCTAssertFalse(p.isOpen)
    }

    func testATapPinsAHoverOpenedIslandAndASecondTapCloses() {
        var p = IslandPresence()
        p.hover(inside: true)
        p.tapPill()
        XCTAssertEqual(p.openReason, .click)
        p.hover(inside: false)
        XCTAssertTrue(p.isOpen, "leaving does not close what a click pinned")
        p.tapPill()
        XCTAssertFalse(p.isOpen)
    }

    func testATapOpensAClosedIslandAndAClickElsewhereCloses() {
        var p = IslandPresence()
        p.tapPill()
        XCTAssertEqual(p.openReason, .click)
        p.close()
        XCTAssertFalse(p.isOpen)
        p.hover(inside: false)
        XCTAssertFalse(p.isOpen)
    }

    func testTheCompactSidesUseTheIPhoneIslandSymbols() {
        let model = IslandModel.make(needsYou: 1, working: 2, unread: 3)
        XCTAssertEqual(model.left?.symbol, "exclamationmark.bubble.fill")
        XCTAssertEqual(model.right?.symbol, "gearshape.fill")
        XCTAssertEqual(IslandModel.make(needsYou: 0, working: 0, unread: 3).left?.symbol, "circle.fill")
    }
    func testTheContextMenuClosingCollapsesAHoverOpenedIslandAndHoverDoesNotReopenIt() {
        var p = IslandPresence()
        p.hover(inside: true)
        p.contextMenuClosed(pointerInside: true)
        XCTAssertFalse(p.isOpen)
        p.hover(inside: true)
        XCTAssertFalse(p.isOpen, "the pointer still on the island after the menu does not open it again")
        p.hover(inside: false)
        p.hover(inside: true)
        XCTAssertEqual(p.openReason, .hover, "after leaving once, hovering opens it again")
    }

    func testTheContextMenuClosingCollapsesAClickPinnedIsland() {
        var p = IslandPresence()
        p.tapPill()
        XCTAssertTrue(p.isOpen)
        p.contextMenuClosed(pointerInside: false)
        XCTAssertFalse(p.isOpen)
        p.hover(inside: true)
        XCTAssertEqual(p.openReason, .hover, "the pointer elsewhere does not hold hovering off")
    }

    func testATapStillOpensWhileHoveringIsHeldOff() {
        var p = IslandPresence()
        p.contextMenuClosed(pointerInside: true)
        p.tapPill()
        XCTAssertEqual(p.openReason, .click)
    }

    func testTheContextMenuOffersCollapseOnlyWhileOpen() {
        XCTAssertEqual(IslandPresence.contextMenuItems(expanded: true), [.collapse, .openPersona, .hideIsland])
        XCTAssertEqual(IslandPresence.contextMenuItems(expanded: false), [.openPersona, .hideIsland])
        XCTAssertEqual(IslandMenuItem.hideIsland.titleKey, "Island.Hide")
    }
}
