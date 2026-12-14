import Foundation
import PersonaWire

/// What the in-app web pane does with one navigation.
public enum WebNavigationDecision: Equatable, Sendable {
    /// Load it in the pane.
    case allow
    /// Hand it to the system (default browser, mail client, dialer); the pane stays where it is.
    case external(URL)
    /// A `persona://open…` link: the app opens the route itself.
    case deepLink(URL)
    case cancel
}

/// What to do with a TLS challenge the pane's web view receives.
public enum WebTrustDecision: Equatable, Sendable {
    /// The hub's certificate matches the pairing's pin: trust it.
    case usePinned
    /// The hub's certificate is not the paired one: fail the load.
    case reject
    /// Not the paired hub (or the pairing holds no pin): the system decides, as a browser would.
    case system
}

/// The rules of the web pane that shows hub web pages no native screen covers (docs/plans/plan-loom-mac.md "Web pane").
/// Pure: the AppKit side asks and acts, so the rules are tested without a web view.
public struct WebEmbedPolicy: Equatable, Sendable {
    public let hub: URL

    public init(hub: URL) { self.hub = hub }

    public func isHub(_ url: URL?) -> Bool { CloudflareAccess.sameOrigin(url, hub) }

    private static let handedToSystem: Set<String> = ["mailto", "tel", "sms", "facetime"]

    /// A navigation the pane's page started. The pane stays on the hub's origin: another web origin opens in the default
    /// browser, a frame inside the page may not leave the origin at all, and only the app's own `persona://open` links
    /// (never `persona://pair`, which would replace the pairing) reach the app.
    public func decide(_ url: URL?, mainFrame: Bool) -> WebNavigationDecision {
        guard let url, let scheme = url.scheme?.lowercased() else { return .cancel }
        switch scheme {
        case "http", "https":
            if isHub(url) { return .allow }
            return mainFrame ? .external(url) : .cancel
        case "persona":
            return AppRoute.deepLink(url) == nil ? .cancel : .deepLink(url)
        case "about":
            return url.absoluteString == "about:blank" || url.absoluteString == "about:srcdoc" ? .allow : .cancel
        case "blob", "data":
            return mainFrame ? .cancel : .allow
        default:
            return Self.handedToSystem.contains(scheme) && mainFrame ? .external(url) : .cancel
        }
    }

    /// A page asking for a new window (`target=_blank`, `window.open`): the hub's own pages load in the pane, the rest follow `decide`.
    public func decideNewWindow(_ url: URL?) -> WebNavigationDecision { decide(url, mainFrame: true) }

    /// The hub-relative path and query of a page URL (the form `HubAccount.webURL(route:)` takes), nil outside the hub.
    public func route(of url: URL?) -> String? {
        guard let url, isHub(url), var parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return nil }
        let prefix = URLComponents(url: hub, resolvingAgainstBaseURL: false)?.percentEncodedPath.trimmingSuffix("/") ?? ""
        var path = parts.percentEncodedPath
        if !prefix.isEmpty, path == prefix || path.hasPrefix(prefix + "/") { path = String(path.dropFirst(prefix.count)) }
        parts.percentEncodedPath = path.isEmpty ? "/" : path
        parts.fragment = nil
        guard let query = parts.percentEncodedQuery, !query.isEmpty else { return parts.percentEncodedPath }
        return parts.percentEncodedPath + "?" + query
    }

    /// The pin applies to the hub's own host and port, the same rule `PinnedSessionDelegate` applies to the app's requests.
    public func trust(host: String, port: Int, pin: HubPin?, pinMatches: (HubPin) -> Bool) -> WebTrustDecision {
        guard let pin, let hubHost = hub.host(percentEncoded: false)?.lowercased(), host.lowercased() == hubHost,
              port == (hub.port ?? (hub.scheme?.lowercased() == "http" ? 80 : 443)) else { return .system }
        return pinMatches(pin) ? .usePinned : .reject
    }

    /// A user script that gives the hub's page the app's device token before the page's own scripts run, so the page opens
    /// signed in. It sets only the token, never its id: the web client revokes by id when it signs out, and signing out in
    /// the pane must not revoke the Mac's credential. It writes only when the page's origin is the hub's, into the
    /// pane's in-memory (non-persistent) site data: nothing reaches disk, and nothing is put in a URL.
    public func credentialScript(token: String) -> String {
        "(function(){try{if(location.origin!==\(Self.literal(webOrigin)))return;localStorage.setItem(\"persona.token\",\(Self.literal(token)));}catch(e){}})();"
    }

    /// `location.origin` of the hub's pages.
    var webOrigin: String {
        guard let scheme = hub.scheme?.lowercased(), let host = hub.host(percentEncoded: false)?.lowercased() else { return "" }
        let isDefault = hub.port == nil || (scheme == "https" && hub.port == 443) || (scheme == "http" && hub.port == 80)
        return "\(scheme)://\(host)" + (isDefault ? "" : ":\(hub.port ?? 0)")
    }

    private static func literal(_ text: String) -> String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = .withoutEscapingSlashes
        guard let data = try? encoder.encode(text), let json = String(data: data, encoding: .utf8) else { return "\"\"" }
        return json.replacingOccurrences(of: "<", with: "\\u003c")
    }
}

private extension String {
    func trimmingSuffix(_ suffix: String) -> String {
        var s = self
        while s.hasSuffix(suffix) { s.removeLast(suffix.count) }
        return s
    }
}
