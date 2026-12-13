import Foundation
import LoomCore
import XCTest
@testable import PersonaMacLoom

final class ConversationSidebarTests: XCTestCase {
    func testModeDeterminesRequestAndImmediatelyRestoresClassicProjection() throws {
        XCTAssertEqual(ConversationSidebar.treePath(expandingConversations: false), "/api/v1/assistant/directions/tree")
        XCTAssertEqual(ConversationSidebar.treePath(expandingConversations: true), "/api/v1/assistant/directions/tree?conversation_homes=1")
        let classic = try value(#"{"directions":[{"id":"main","secretary":true},{"id":"pinned","tasks":[{"id":"classic"}]}]}"#)
        let expanded = try value(#"{"directions":[{"id":"main","secretary":true,"running":true,"tasks":[{"id":"main-task"}]},{"id":"pinned","tasks":[{"id":"expanded"}]}],"conversations":[{"id":"ordinary","tasks":[{"id":"ordinary-task"}]}]}"#)
        let ordinary = try value(#"{"session_id":"ordinary","assistant":true}"#)
        let on = fields(project(classic: classic, expanded: expanded, enabled: true, sessions: [ordinary]))
        XCTAssertEqual(fields(on["main"])["running"], .bool(true))
        XCTAssertEqual(rows(fields(on["main"])["tasks"]).map { $0["id"] }, [.string("main-task")])
        XCTAssertEqual(rows(rows(on["recent"]).first?["tasks"]).map { $0["id"] }, [.string("ordinary-task")])
        XCTAssertEqual(rows(rows(on["pinned"]).first?["tasks"]).map { $0["id"] }, [.string("expanded")])
        let off = fields(project(classic: classic, expanded: expanded, enabled: false, sessions: [ordinary]))
        XCTAssertEqual(off["main"], .null)
        XCTAssertEqual(rows(off["recent"]), [])
        XCTAssertEqual(rows(rows(off["pinned"]).first?["tasks"]).map { $0["id"] }, [.string("classic")])
    }

    func testAnOlderTreeKeepsPinnedAndOmitsMissingConversationHomes() throws {
        let legacy = try value(#"{"directions":[{"id":"main","secretary":true},{"id":"outside","external":true,"machine_id":"box","session_id":"work","running":false,"counts":{"working":1},"tasks":[{"id":"keep"}],"sessions":[{"machine_id":"box","session_id":"chat","state":"working","assistant":true,"agent":"claude"}]}]}"#)
        XCTAssertTrue(ConversationSidebar.isTree(legacy))
        XCTAssertFalse(ConversationSidebar.isTree(.record([:])))
        let projection = fields(project(classic: legacy, expanded: legacy, enabled: true))
        XCTAssertEqual(rows(projection["recent"]), [])
        let pinned = try XCTUnwrap(rows(projection["pinned"]).first)
        XCTAssertEqual(pinned["path"], .string("/s/box/work"))
        XCTAssertEqual(pinned["running"], .bool(false))
        XCTAssertEqual(rows(pinned["tasks"]).map { $0["id"] }, [.string("keep")])
        XCTAssertEqual(rows(pinned["agents"]).map { $0["path"] }, [.string("/persona/chat")])
        XCTAssertEqual(rows(pinned["agents"]).map { $0["agent"] }, [.string("claude")])
    }

    func testAttentionUsesScalarFallbackAndDoesNotCountUserChecksTwice() throws {
        let main = try value(#"{"directions":[{"id":"main","secretary":true,"counts":{"needs_you":3,"stuck":1,"review":3,"user_check":2}}]}"#)
        let chat = try value(#"{"session_id":"main","assistant":true,"pending_interactions":2}"#)
        let node = fields(fields(project(expanded: main, enabled: true, sessions: [chat]))["main"])
        XCTAssertEqual(node["needsYou"], .int(3))
        XCTAssertEqual(node["stuck"], .int(1))
        XCTAssertEqual(node["review"], .int(1))
        XCTAssertEqual(node["userCheck"], .int(2))
    }

    func testRecentKeepsRunningAndSelectedChatsAndSeparatesSingleAgentRoute() throws {
        let tree = try value(#"{"directions":[{"id":"main","secretary":true},{"id":"pinned"}],"conversations":[{"id":"active","running":true,"tasks":[{"id":"task","agents":[{"machine_id":"node","session_id":"agent/one"}]}]}]}"#)
        let ordinary = (1...7).map { n in
            Value.record(["session_id": .string("chat-\(n)"), "assistant": .bool(true),
                          "updated_at": .string("2026-01-0\(n)T11:49:02.123Z")])
        }
        let other = ["active", "main", "pinned", "background"].map { id in
            Value.record(["session_id": .string(id), "assistant": .bool(true)])
        }
        let assistant = try value(#"{"background_supervisor":"background"}"#)
        let recent = rows(fields(project(expanded: tree, enabled: true, sessions: ordinary + other,
                                         current: "chat-1", assistant: assistant))["recent"])
        XCTAssertEqual(recent.compactMap { $0["id"]?.asString }, ["chat-7", "chat-6", "chat-5", "chat-4", "chat-3", "chat-1", "active"])
        let task = try XCTUnwrap(rows(recent.last?["tasks"]).first)
        XCTAssertEqual(task["path"], .string("/todos/task"))
        XCTAssertEqual(rows(task["agents"]).map { $0["path"] }, [.string("/s/node/agent%2Fone")])
    }

    func testManagerRosterKeepsOlderRunningChatAbsentFromTheMachineList() throws {
        let tree = try value(#"{"directions":[{"id":"main","secretary":true}],"conversations":[{"id":"older","name":"Old title","running":true,"tasks":[{"id":"work"}]},{"id":"archived","running":true},{"id":"scheduled","running":true}]}"#)
        let newer = (1...6).map { day in
            Value.record(["session_id": .string("chat-\(day)"), "assistant": .bool(true),
                          "updated_at": .string("2026-01-0\(day)T11:49:02Z")])
        }
        let older = try value(#"{"session_id":"older","assistant":true,"title":"Reading list","state":"idle"}"#)
        let archived = try value(#"{"session_id":"archived","assistant":true,"archived":true}"#)
        let scheduled = try value(#"{"session_id":"scheduled","assistant":true,"origin":"task"}"#)
        let enrichment = try value(#"{"session_id":"chat-6","assistant":true,"machine_id":"hub","manager":"default","title":"Old live title","state":"working"}"#)
        let otherManager = try value(#"{"session_id":"other","assistant":true,"machine_id":"remote","manager":"other","state":"working"}"#)
        let metadata = Value.record(["machine_id": .string("hub"), "manager": .string("default"),
                                     "conversations": .list(newer + [older, archived, scheduled])])
        let recent = rows(fields(project(expanded: tree, enabled: true, sessions: [enrichment, otherManager], assistant: metadata))["recent"])
        XCTAssertEqual(recent.compactMap { $0["id"]?.asString }, ["chat-6", "chat-5", "chat-4", "chat-3", "chat-2", "older"])
        XCTAssertEqual(recent.first?["running"], .bool(true))
        XCTAssertNotEqual(recent.first?["title"], .string("Old live title"))
        XCTAssertEqual(recent.last?["title"], .string("Reading list"))
        XCTAssertEqual(rows(recent.last?["tasks"]).first?["id"], .string("work"))
        let fallback = ConversationSidebar.AssistantRoster(metadata).conversation("older")
        XCTAssertEqual(fields(fallback)["machine_id"], .string("hub"))
    }

    private func value(_ json: String) throws -> Value { try ValueJSON.value(data: Data(json.utf8)) }

    private func fields(_ value: Value?) -> LoomRecord {
        guard case .record(let record) = value else { return [:] }
        return record
    }

    private func rows(_ value: Value?) -> [LoomRecord] { (value?.asList ?? []).map { fields($0) } }

    private func project(classic: Value? = nil, expanded: Value?, enabled: Bool, sessions: [Value] = [],
                         current: String? = nil, assistant: Value? = nil) -> Value {
        ConversationSidebar.project(classic: classic, expanded: expanded, enabled: enabled, sessions: sessions,
                                    current: current, assistant: assistant.map(ConversationSidebar.AssistantRoster.init))
    }
}
