import Foundation
import LoomCore

/// What the island draws from `GET /api/v1/sessions`: the same agents, counts and rows as the web desktop's island
/// (web/src/lib/desktop-island.ts `islandState`), so the pill never counts a session the Agents list does not show.
///
/// The Agents list leaves out the assistant's own conversations, archived and directory-hidden rows, and child
/// sessions folded under a parent that is listed (web/src/lib/sessions.ts `listedAgents`, folded-rows.ts `foldRows`);
/// a parent is counted once, in its folded state. A row's state is `activityOf` (web/src/lib/format.ts): the hub's
/// `view` when it sends one, else the raw `state`. A Needs-you row the hub does not count (`view.counted == false`)
/// is left out too.
public enum IslandSessions {
    /// The most rows the island lists (ISLAND_ROWS on the web).
    public static let maxRows = 5

    public struct Projection {
        public var needsYou = 0
        public var working = 0
        public var unread = 0
        /// Up to `limit` rows (the island's `maxRows` by default): Needs you, then Working, then Unread, each newest-entered first.
        public var rows: [Value] = []
    }

    private static let rank = ["needs_you": 0, "working": 1, "unread": 2]

    public static func project(_ sessions: [Value], limit: Int = maxRows) -> Projection {
        let all = sessions.compactMap { value -> LoomRecord? in
            guard case let .record(r) = value, r["deleted"]?.isTruthy != true, r["hidden_by_directory"]?.isTruthy != true else { return nil }
            return r
        }
        let listed = Set(all.map { key(machine($0), id($0)) })
        var agents: [(row: LoomRecord, state: String)] = []
        for r in all {
            // A child is never a row of its own (the hub's `view.counted` is the one exception: a counted request stays).
            if !counted(r), r["is_subagent"]?.isTruthy == true || foldedIn(r, listed) { continue }
            if r["assistant"]?.isTruthy == true || r["archived"]?.isTruthy == true { continue }
            let state = foldedActivity(r)
            guard rank[state] != nil else { continue }
            // the hub's view says whether a Needs-you row counts (a muted agent or a held card does not); no view: it counts
            if state == "needs_you", let view = view(r), view["counted"]?.isTruthy != true { continue }
            agents.append((r, state))
        }
        var out = Projection()
        for agent in agents {
            switch agent.state {
            case "needs_you": out.needsYou += 1
            case "working": out.working += 1
            default: out.unread += 1
            }
        }
        out.rows = agents
            .sorted { a, b in
                let ra = rank[a.state] ?? 3, rb = rank[b.state] ?? 3
                return ra != rb ? ra < rb : since(a.row) > since(b.row)
            }
            .prefix(limit)
            .map { .record($0.row) }
        return out
    }

    /// The state the Agents list shows for a row (web `activityOf`, with `foldedState` for a row without a `view`).
    static func foldedActivity(_ r: LoomRecord) -> String {
        let own = activity(r)
        guard view(r) == nil, case let .record(children)? = r["children"] else { return own }
        let needs = children["needs_you"]?.asInt ?? 0
        let working = children["working"]?.asInt ?? 0
        if own == "needs_you" || needs > 0 { return "needs_you" }
        if working > 0, own != "unread", !(own == "idle" && r["awaits_reply"]?.isTruthy == true) { return "working" }
        return own
    }

    static func activity(_ r: LoomRecord) -> String {
        guard let view = view(r) else { return r["state"]?.asString ?? "" }
        let phase = view["phase"]?.asString ?? ""
        if phase == "working" || phase == "needs_you" { return phase }
        let reason: LoomRecord? = { if case let .record(x)? = view["reason"] { return x } else { return nil } }()
        let kind = reason?["kind"]?.asString
        if kind == "unseen" || (kind == "asks" && reason?["unseen"]?.isTruthy == true) { return "unread" }
        if kind == "not_running" { return "offline" }
        if kind == "host_unknown" { return "unknown" }
        return "idle"
    }

    private static func view(_ r: LoomRecord) -> LoomRecord? {
        if case let .record(v)? = r["view"] { return v }
        return nil
    }

    private static func counted(_ r: LoomRecord) -> Bool { view(r)?["counted"]?.isTruthy == true }

    private static func machine(_ r: LoomRecord) -> String { r["machine_id"]?.asString ?? "" }
    private static func id(_ r: LoomRecord) -> String { r["session_id"]?.asString ?? "" }
    private static func key(_ machine: String, _ id: String) -> String { machine + "\u{0}" + id }

    /// The row folds under a session the list holds (same machine, or `folded_under_machine_id`). A side session names its
    /// parent in `folded_side`; both fold the same way here.
    private static func foldedIn(_ r: LoomRecord, _ listed: Set<String>) -> Bool {
        let under = nonblank(r["folded_under"]) ?? nonblank(r["folded_side"])
        guard let under else { return false }
        let home = r["folded_under"]?.asString == under ? nonblank(r["folded_under_machine_id"]) ?? machine(r) : machine(r)
        return listed.contains(key(home, under))
    }

    private static func nonblank(_ v: Value?) -> String? {
        guard let s = v?.asString, !s.isEmpty else { return nil }
        return s
    }

    /// When the row entered its state (`state_since`, else `updated_at`), as seconds; 0 when neither parses.
    private static func since(_ r: LoomRecord) -> Double {
        for field in ["state_since", "updated_at"] {
            if let s = r[field]?.asString, let t = parse(s) { return t }
        }
        return 0
    }

    private static func parse(_ s: String) -> Double? {
        let plain = ISO8601DateFormatter()
        let fractional = ISO8601DateFormatter()
        fractional.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return (fractional.date(from: s) ?? plain.date(from: s))?.timeIntervalSince1970
    }

    /// The panel's height for `rows` rows (island.loom lays out a 32pt header, rows of 24pt with 2pt between, 8pt below):
    /// the slim pill while closed or with nothing to list, else the pill and its rows.
    public static func panelHeight(rows: Int, expanded: Bool) -> Double {
        let shown = min(rows, maxRows)
        guard expanded, shown > 0 else { return headerHeight }
        return headerHeight + Double(shown) * rowHeight + Double(shown - 1) * rowSpacing + bottomPadding
    }

    public static let headerHeight = 32.0
    public static let rowHeight = 24.0
    public static let rowSpacing = 2.0
    public static let bottomPadding = 8.0
}
