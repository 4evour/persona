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
}
