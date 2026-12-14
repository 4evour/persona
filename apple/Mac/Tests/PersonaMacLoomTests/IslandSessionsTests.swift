import Foundation
import LoomCore
import XCTest
@testable import PersonaMacLoom

final class IslandSessionsTests: XCTestCase {
    private func sessions(_ json: String) throws -> [Value] {
        try XCTUnwrap(ValueJSON.value(data: Data(json.utf8)).asList)
    }

    private func ids(_ rows: [Value]) -> [String] {
        rows.compactMap { if case let .record(r) = $0 { return r["session_id"]?.asString } else { return nil } }
    }

    func testUnreadOnlyListsRowsAndStaysSlimUntilHovered() throws {
        let p = IslandSessions.project(try sessions(#"""
        [{"machine_id":"m","session_id":"a","state":"unread","state_since":"2026-12-13T10:00:00Z"},
         {"machine_id":"m","session_id":"b","state":"unread","state_since":"2026-12-13T11:00:00Z"}]
        """#))
        XCTAssertEqual([p.needsYou, p.working, p.unread], [0, 0, 2])
        XCTAssertEqual(ids(p.rows), ["b", "a"], "unread sessions are listed, the newest first")
        XCTAssertEqual(IslandSessions.panelHeight(rows: p.rows.count, expanded: false), 32, "closed: a slim pill")
        XCTAssertEqual(IslandSessions.panelHeight(rows: 0, expanded: true), 32, "nothing to list: still the pill")
        XCTAssertEqual(IslandSessions.panelHeight(rows: 2, expanded: true), 32 + 2 * 24 + 2 + 8)
        XCTAssertEqual(IslandSessions.panelHeight(rows: 9, expanded: true), 32 + 5 * 24 + 4 * 2 + 8, "at most five rows")
    }

    func testAssistantArchivedAndHiddenSessionsAreNotCounted() throws {
        let p = IslandSessions.project(try sessions(#"""
        [{"machine_id":"m","session_id":"agent","state":"unread"},
         {"machine_id":"m","session_id":"chat","state":"unread","assistant":true},
         {"machine_id":"m","session_id":"old","state":"unread","archived":true},
         {"machine_id":"m","session_id":"gone","state":"unread","deleted":true},
         {"machine_id":"m","session_id":"dir","state":"unread","hidden_by_directory":true}]
        """#))
        XCTAssertEqual(p.unread, 1)
        XCTAssertEqual(ids(p.rows), ["agent"])
    }

    func testChildrenFoldUnderTheirParent() throws {
        let p = IslandSessions.project(try sessions(#"""
        [{"machine_id":"m","session_id":"parent","state":"idle","children":{"working":2}},
         {"machine_id":"m","session_id":"c1","state":"working","folded_under":"parent"},
         {"machine_id":"m","session_id":"c2","state":"unread","folded_under":"parent"},
         {"machine_id":"m","session_id":"sub","state":"working","is_subagent":true},
         {"machine_id":"n","session_id":"far","state":"working","folded_under":"parent","folded_under_machine_id":"m"},
         {"machine_id":"m","session_id":"orphan","state":"unread","folded_under":"missing"}]
        """#))
        XCTAssertEqual([p.needsYou, p.working, p.unread], [0, 1, 1], "the parent counts once, as working; an orphan stays a row")
        XCTAssertEqual(ids(p.rows), ["parent", "orphan"])
    }

    func testAViewDecidesTheStateAndWhetherNeedsYouCounts() throws {
        let p = IslandSessions.project(try sessions(#"""
        [{"machine_id":"m","session_id":"ask","state":"idle","view":{"phase":"needs_you","counted":true}},
         {"machine_id":"m","session_id":"muted","state":"needs_you","view":{"phase":"needs_you","counted":false}},
         {"machine_id":"m","session_id":"run","state":"idle","view":{"phase":"working"}},
         {"machine_id":"m","session_id":"new","state":"idle","state_since":"2026-12-13T12:00:00Z","view":{"phase":"done","reason":{"kind":"unseen"}}},
         {"machine_id":"m","session_id":"asks","state":"idle","state_since":"2026-12-13T11:00:00Z","view":{"phase":"done","reason":{"kind":"asks","unseen":true}}},
         {"machine_id":"m","session_id":"seen","state":"unread","view":{"phase":"done","reason":{"kind":"seen"}}},
         {"machine_id":"m","session_id":"off","state":"offline","view":{"phase":"idle","reason":{"kind":"not_running"}}}]
        """#))
        XCTAssertEqual([p.needsYou, p.working, p.unread], [1, 1, 2])
        XCTAssertEqual(ids(p.rows), ["ask", "run", "new", "asks"], "needs you, working, then unread newest first")
    }


    func testRowsAreCappedAndOrderedByUrgencyThenRecency() throws {
        var rows: [String] = []
        for i in 0..<4 { rows.append(#"{"machine_id":"m","session_id":"u\#(i)","state":"unread","state_since":"2026-12-13T10:0\#(i):00Z"}"#) }
        for i in 0..<3 { rows.append(#"{"machine_id":"m","session_id":"w\#(i)","state":"working","state_since":"2026-12-13T09:0\#(i):00Z"}"#) }
        rows.append(#"{"machine_id":"m","session_id":"n","state":"needs_you","state_since":"2026-12-13T08:00:00Z"}"#)
        let p = IslandSessions.project(try sessions("[" + rows.joined(separator: ",") + "]"))
        XCTAssertEqual([p.needsYou, p.working, p.unread], [1, 3, 4])
        XCTAssertEqual(ids(p.rows), ["n", "w2", "w1", "w0", "u3"])
        XCTAssertEqual(IslandSessions.project(try sessions("[" + rows.joined(separator: ",") + "]"), limit: 8).rows.count, 8)
    }
}
