import Foundation

/// The sidebar's Inbox and To-dos badges and the Resources hint, as the web's sidebar shows them
/// (web/src/views/SidebarParts.tsx `useNavPages`): the current assistant's numbers, which on the Mac is the default
/// manager's. Inbox is the roster's `inbox_needs_you` (`GET /api/v1/managers`, docs/protocol/protocol.md), To-dos the
/// counts view's `todos_needs_you`, Resources "online/total" of that assistant's computers (all computers while only one
/// assistant owns any).
public struct SidebarCounts: Equatable, Sendable {
    public var inbox = 0
    public var todos = 0
    public var machinesHint = ""

    public init(inbox: Int = 0, todos: Int = 0, machinesHint: String = "") {
        self.inbox = inbox
        self.todos = todos
        self.machinesHint = machinesHint
    }

    private struct Roster: Decodable {
        struct Manager: Decodable {
            let id: String
            let isDefault: Bool?
            let inboxNeedsYou: Int?
            enum CodingKeys: String, CodingKey { case id, isDefault = "default", inboxNeedsYou = "inbox_needs_you" }
        }
        let managers: [Manager]
        let `default`: String?
    }

    private struct Machines: Decodable {
        struct Machine: Decodable {
            let online: Bool?
            let manager: String?
        }
        let machines: [Machine]?
    }

    /// The default manager of a `GET /api/v1/managers` answer and its open Needs-you inbox items (0 when not known).
    public static func roster(_ data: Data) -> (manager: String?, inbox: Int) {
        guard let roster = try? JSONDecoder().decode(Roster.self, from: data) else { return (nil, 0) }
        let id = roster.default.flatMap { $0.isEmpty ? nil : $0 } ?? roster.managers.first { $0.isDefault == true }?.id ?? roster.managers.first?.id
        return (id, max(0, roster.managers.first { $0.id == id }?.inboxNeedsYou ?? 0))
    }

    /// "online/total" for a `GET /api/v1/machines` answer or a `machines` event, or "" with no computers.
    public static func machinesHint(_ data: Data, manager: String?) -> String {
        let all = (try? JSONDecoder().decode(Machines.self, from: data))?.machines ?? []
        let owners = Set(all.compactMap(\.manager))
        let mine = owners.count > 1 && manager.map(owners.contains) == true ? all.filter { $0.manager == manager } : all
        return mine.isEmpty ? "" : "\(mine.filter { $0.online == true }.count)/\(mine.count)"
    }
}
