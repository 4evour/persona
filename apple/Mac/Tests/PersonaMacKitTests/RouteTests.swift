import XCTest
@testable import PersonaMacKit

final class RouteTests: XCTestCase {
    func testWebPathsMapToTheWebRouteNames() {
        let cases: [(String, String, [String: String])] = [
            ("/", "persona", [:]),
            ("/s/laptop/s-1", "session", ["mid": "laptop", "sid": "s-1"]),
            ("/persona/new", "persona-new", [:]),
            ("/persona/c-1", "persona", ["sid": "c-1"]),
            ("/j/c-1", "persona", ["sid": "c-1"]),
            ("/j/new", "persona-new", [:]),
            ("/overview", "home", [:]),
            ("/agents", "agent-list", [:]),
            ("/agents/archived", "agent-archives", [:]),
            ("/agents/new", "agent-new", [:]),
            ("/machines/laptop", "machine", ["mid": "laptop"]),
            ("/terminal/laptop/t1", "terminal", ["mid": "laptop", "id": "t1"]),
            ("/kb/projects/p1", "kb", ["kind": "projects", "id": "p1"]),
            ("/todos/t9", "todos", ["id": "t9"]),
            ("/mail", "module", ["module": "mail"]),
        ]
        for (path, name, params) in cases {
            let route = AppRoute.parse(path: path)
            XCTAssertEqual(route.name, name, path)
            XCTAssertEqual(route.params, params, path)
        }
        XCTAssertEqual(AppRoute.parse(path: "/tasks", query: "id=x").params, ["id": "x"])
        // the web reads `persona` and the legacy `j` as the assistant (compatibility.ts assistantPath), never `c`
        XCTAssertNotEqual(AppRoute.parse(path: "/c/c-1").name, "persona")
    }

    func testDeepLinks() {
        XCTAssertEqual(AppRoute.deepLink(URL(string: "persona://open/todos")!)?.name, "todos")
        XCTAssertEqual(AppRoute.deepLink(URL(string: "persona://open?machine=m&session=s")!)?.params, ["mid": "m", "sid": "s"])
        XCTAssertNil(AppRoute.deepLink(URL(string: "https://example.com/todos")!))
        // an id written as one escaped segment stays one id (docs/protocol/deep-links.md)
        let kb = AppRoute.deepLink(URL(string: "persona://open/kb/projects/a%2Fb")!)
        XCTAssertEqual(kb?.name, "kb")
        XCTAssertEqual(kb?.params, ["kind": "projects", "id": "a/b"])
        XCTAssertEqual(AppRoute.deepLink(URL(string: "persona://open/s/m%201/s%2F2")!)?.params, ["mid": "m 1", "sid": "s/2"])
    }

    func testCommandJSwitchesASessionBetweenChatAndTerminal() {
        XCTAssertEqual(AppRoute.parse(path: "/s/laptop/s-1").chatTerminalCounterpart, "/terminal/laptop/s-1")
        XCTAssertEqual(AppRoute.parse(path: "/terminal/laptop/s-1").chatTerminalCounterpart, "/s/laptop/s-1")
        XCTAssertEqual(AppRoute.parse(path: "/s/my%20mac/a%2Fb").chatTerminalCounterpart, "/terminal/my%20mac/a%2Fb")
        XCTAssertNil(AppRoute.parse(path: "/agents").chatTerminalCounterpart)
        XCTAssertNil(AppRoute.parse(path: "/terminal").chatTerminalCounterpart)
        XCTAssertTrue(Shortcuts.all.contains { $0.key == "j" && $0.modifiers == [.command] && $0.target == .action(.toggleTerminal) })
    }

    func testShortcutsDoNotClash() {
        XCTAssertEqual(Shortcuts.conflicts(), [])
        XCTAssertEqual(Shortcuts.conflicts([Shortcut("1", [.command], .route("a"), title: "A"), Shortcut("1", [.command], .route("b"), title: "B")]).count, 1)
    }

    func testTheSidePanelFollowsTheSessionPageOnly() {
        let session = AppRoute.parse(path: "/s/m1/s%2F2")
        XCTAssertEqual(session.panelSession?.machine, "m1")
        XCTAssertEqual(session.panelSession?.session, "s/2")
        XCTAssertNil(AppRoute.parse(path: "/todos").panelSession)
        XCTAssertNil(AppRoute.parse(path: "/terminal/m1/s1").panelSession)
        XCTAssertNil(AppRoute.parse(path: "/persona/c-1").panelSession)
        XCTAssertTrue(Shortcuts.all.contains { $0.target == .action(.togglePanel) && $0.key == "b" && $0.modifiers == [.command] })
    }

    func testSubPagesAndQueriesTheWebReadsAreKept() {
        XCTAssertEqual(AppRoute.parse(path: "/machines/m1/files", query: "path=/tmp&range=6h").params, ["mid": "m1", "subview": "files", "path": "/tmp", "range": "6h"])
        XCTAssertEqual(AppRoute.parse(path: "/machines/m1", query: "range=6h").params, ["mid": "m1", "range": "6h"])
        XCTAssertEqual(AppRoute.parse(path: "/settings/sent").params, ["subpath": "sent"])
        XCTAssertEqual(AppRoute.parse(path: "/settings", query: "tab=devices").params, ["tab": "devices"])
        XCTAssertEqual(AppRoute.parse(path: "/settings", query: "tab=").params, [:])
        XCTAssertEqual(AppRoute.parse(path: "/todos", query: "view=calendar").params, ["view": "calendar"])
        XCTAssertEqual(AppRoute.parse(path: "/todos", query: "id=t9&manager=m2").params, ["id": "t9", "manager": "m2"])
        XCTAssertEqual(AppRoute.parse(path: "/todos", query: "direction=d1").params, ["direction": "d1"])
        XCTAssertEqual(AppRoute.parse(path: "/inbox/i1", query: "manager=m2").params, ["id": "i1", "manager": "m2"])
        XCTAssertEqual(AppRoute.parse(path: "/inbox", query: "view=history").params, ["view": "history"])
        XCTAssertEqual(AppRoute.parse(path: "/persona/c-1", query: "machine=hub&manager=m2&at=i9").params, ["sid": "c-1", "machine": "hub", "manager": "m2", "at": "i9"])
        XCTAssertEqual(AppRoute.parse(path: "/s/m/s", query: "view=terminal&at=i1&work=1&standalone=1").params,
                       ["mid": "m", "sid": "s", "view": "terminal", "at": "i1", "work": "1", "standalone": "1"])
    }

    func testOnlyWhatANativeScreenDrawsOpensNatively() {
        let screens: Set<String> = ["persona", "session", "terminal", "machine", "machines", "kb", "home", "agent-list", "todos",
                                    "inbox", "starred", "routines", "settings", "island", "sidebar", "setup", "persona-new", "agent-new"]
        func native(_ path: String, _ query: String = "") -> Bool { AppRoute.parse(path: path, query: query).opensNatively(screens: screens) }
        for (path, query) in [("/", ""), ("/persona/c-1", ""), ("/s/m/s", ""), ("/terminal/m/s", ""), ("/machines/m1", ""), ("/machines", ""),
                              ("/kb", ""), ("/kb/projects", ""), ("/overview", ""), ("/agents", ""), ("/todos", ""), ("/inbox", ""),
                              ("/starred", ""), ("/routines", ""), ("/settings", ""), ("/persona/new", ""), ("/j/new", ""),
                              ("/agents/new", ""), ("/agents/new", "machine=m1&cwd=/src")] {
            XCTAssertTrue(native(path, query), "\(path)?\(query)")
        }
        for (path, query) in [("/todos/t9", ""), ("/todos", "id=t9"), ("/todos", "view=calendar"), ("/todos", "direction=d1"),
                              ("/inbox/i1", ""), ("/notifications", ""), ("/inbox", "view=history"), ("/inbox", "manager=m2"),
                              ("/kb/projects/p1", ""), ("/kb/recordings", ""), ("/machines/m1/files", ""), ("/machines/m1", "range=6h"),
                              ("/settings", "tab=devices"), ("/settings/sent", ""), ("/persona/c-1", "at=i9"), ("/persona", "machine=hub"),
                              ("/persona", "manager=m2"), ("/s/m/s", "view=terminal"), ("/s/m/s", "at=i1"), ("/s/m/s", "work=1"),
                              ("/s/m/s", "standalone=1"), ("/terminal", ""), ("/terminal", "view=terminals"), ("/s/m", ""),
                              ("/agents/archived", ""), ("/mail", "")] {
            XCTAssertFalse(native(path, query), "\(path)?\(query)")
        }
        XCTAssertFalse(AppRoute.parse(path: "/todos").opensNatively(screens: []), "a screen the profile lacks")
        XCTAssertFalse(AppRoute.parse(path: "/persona/new").opensNatively(screens: ["persona"]), "no new-chat screen: the web page")
        XCTAssertEqual(AppRoute.parse(path: "/agents/new", query: "machine=m1&cwd=/src").params, ["mid": "m1", "cwd": "/src"])
    }

    func testASessionDeepLinkEscapesItsIDs() throws {
        let route = try XCTUnwrap(AppRoute.deepLink(URL(string: "persona://open?machine=m%201&session=a%2Fb")!))
        XCTAssertEqual(route.params, ["mid": "m 1", "sid": "a/b"])
        XCTAssertEqual(route.path, "/s/m%201/a%2Fb")
        XCTAssertEqual(AppRoute.parse(path: route.path).params, ["mid": "m 1", "sid": "a/b"])
        XCTAssertEqual(AppRoute.segment("a/b c?d#e"), "a%2Fb%20c%3Fd%23e")
        XCTAssertEqual(AppRoute.sessionPath(machineID: "m 1", sessionID: "a/b"), "/s/m%201/a%2Fb")
        XCTAssertEqual(AppRoute.parse(path: AppRoute.sessionPath(machineID: "m 1", sessionID: "a/b")).params, ["mid": "m 1", "sid": "a/b"])
    }
}

final class IslandTests: XCTestCase {
    func testMostUrgentFirst() {
        let model = IslandModel.make(needsYou: 2, working: 3, unread: 1)
        XCTAssertEqual(model.left?.category, "needs_you")
        XCTAssertEqual(model.right?.category, "working")
        XCTAssertEqual(model.badge, 2)
        XCTAssertTrue(IslandModel.make(needsYou: 0, working: 0, unread: 0).isHidden)
        XCTAssertEqual(IslandModel.make(needsYou: 0, working: 0, unread: 4).left?.category, "unread")
    }

    func testCountsBookKeepsTheNewestViewPerManager() {
        var book = CountsBook()
        func event(_ rev: Int, _ n: Int, epoch: String = "e1") -> Data {
            Data("{\"type\":\"counts\",\"manager\":\"hub\",\"view\":{\"epoch\":\"\(epoch)\",\"rev\":\(rev),\"as_of\":0,\"build\":\"b\",\"counts\":{\"agents_needs_you\":{\"n\":\(n)},\"todos_needs_you\":{\"n\":1}}}}".utf8)
        }
        XCTAssertTrue(book.take(event: event(2, 3)))
        XCTAssertEqual(book.needsYou, 4)
        XCTAssertFalse(book.take(event: event(1, 9)), "an older rev is ignored")
        XCTAssertTrue(book.take(event: event(1, 0, epoch: "e2")), "a new epoch replaces")
        XCTAssertEqual(book.needsYou, 1)
    }

    func testSidebarCountsAreTheDefaultAssistants() {
        let roster = Data(#"{"managers":[{"id":"a","inbox_needs_you":2},{"id":"b","default":true,"inbox_needs_you":5},{"id":"c"}],"default":"a"}"#.utf8)
        XCTAssertEqual(SidebarCounts.roster(roster).manager, "a")
        XCTAssertEqual(SidebarCounts.roster(roster).inbox, 2)
        XCTAssertEqual(SidebarCounts.roster(Data(#"{"managers":[{"id":"b","default":true}]}"#.utf8)).manager, "b")
        XCTAssertEqual(SidebarCounts.roster(Data(#"{"managers":[{"id":"b","default":true}]}"#.utf8)).inbox, 0, "not known is 0")
        XCTAssertNil(SidebarCounts.roster(Data("nope".utf8)).manager)

        let machines = Data(#"{"machines":[{"online":true,"manager":"a"},{"online":true,"manager":"b"},{"online":true,"manager":"a"},{"online":false,"manager":"a"}]}"#.utf8)
        XCTAssertEqual(SidebarCounts.machinesHint(machines, manager: "a"), "2/3")
        XCTAssertEqual(SidebarCounts.machinesHint(machines, manager: nil), "3/4")
        XCTAssertEqual(SidebarCounts.machinesHint(Data(#"{"machines":[{"online":false}]}"#.utf8), manager: "a"), "0/1")
        XCTAssertEqual(SidebarCounts.machinesHint(Data(#"{"machines":[]}"#.utf8), manager: "a"), "")

        let windows = Data(#"{"accounts":[{"name":"Claude","provider":"claude","windows":[{"used_percent":86},{"used_percent":41}]},{"name":"Codex","windows":[{"used_percent":10}]}]}"#.utf8)
        XCTAssertEqual(SidebarCounts.quota(windows)?.name, "Claude")
        XCTAssertEqual(SidebarCounts.quota(windows)?.left, 14)
        XCTAssertNil(SidebarCounts.quota(Data(#"{"accounts":[]}"#.utf8)))

        var book = CountsBook()
        book.take(event: Data(#"{"manager":"a","view":{"epoch":"e","rev":1,"as_of":0,"build":"b","counts":{"todos_needs_you":{"n":6}}}}"#.utf8))
        book.take(event: Data(#"{"manager":"b","view":{"epoch":"e","rev":1,"as_of":0,"build":"b","counts":{"todos_needs_you":{"n":1}}}}"#.utf8))
        XCTAssertEqual(book.todosNeedsYou(manager: "a"), 6)
        XCTAssertEqual(book.todosNeedsYou(manager: nil), 7)
        XCTAssertEqual(book.todosNeedsYou(manager: "z"), 0, "nothing before its view came")
    }
}
