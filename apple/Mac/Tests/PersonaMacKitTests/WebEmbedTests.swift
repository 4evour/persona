import XCTest
@testable import PersonaMacKit

final class WebEmbedTests: XCTestCase {
    private let policy = WebEmbedPolicy(hub: URL(string: "https://hub.example.com:18663")!)

    private func decide(_ text: String, main: Bool = true) -> WebNavigationDecision {
        policy.decide(URL(string: text), mainFrame: main)
    }

    func testTheHubsOwnPagesLoadInThePane() {
        XCTAssertEqual(decide("https://hub.example.com:18663/mail"), .allow)
        XCTAssertEqual(decide("https://HUB.example.com:18663/x?y=1#z"), .allow)
        XCTAssertEqual(decide("https://hub.example.com:18663/app", main: false), .allow)
        XCTAssertEqual(policy.decideNewWindow(URL(string: "https://hub.example.com:18663/mail")), .allow)
    }

    func testOtherOriginsLeaveForTheDefaultBrowser() {
        let other = URL(string: "https://example.org/docs")!
        XCTAssertEqual(decide(other.absoluteString), .external(other))
        XCTAssertEqual(policy.decideNewWindow(other), .external(other))
        // same host, other port, other scheme, and a look-alike host are other origins
        for text in ["https://hub.example.com:18664/", "http://hub.example.com:18663/", "https://hub.example.com.evil.test:18663/", "https://hub.example.com/"] {
            XCTAssertEqual(decide(text), .external(URL(string: text)!), text)
        }
        XCTAssertEqual(decide("mailto:a@example.org"), .external(URL(string: "mailto:a@example.org")!))
    }

    func testAFrameInsideThePageNeverLeavesTheHub() {
        XCTAssertEqual(decide("https://example.org/embed", main: false), .cancel)
        XCTAssertEqual(decide("mailto:a@example.org", main: false), .cancel)
        XCTAssertEqual(decide("about:blank", main: false), .allow)
        XCTAssertEqual(decide("blob:https://hub.example.com:18663/1", main: false), .allow)
    }

    func testOnlyOpenDeepLinksReachTheApp() {
        let open = URL(string: "persona://open/todos")!
        XCTAssertEqual(decide(open.absoluteString), .deepLink(open))
        XCTAssertEqual(decide("persona://pair?token=jd_x"), .cancel)
        XCTAssertEqual(decide("persona://elsewhere"), .cancel)
    }

    func testOtherSchemesAreDropped() {
        for text in ["file:///etc/hosts", "javascript:alert(1)", "data:text/html,x", "blob:https://hub.example.com:18663/1", "ftp://example.org/x", "about:config"] {
            XCTAssertEqual(decide(text), .cancel, text)
        }
        XCTAssertEqual(policy.decide(nil, mainFrame: true), .cancel)
    }

    func testRouteOfAPageURL() {
        func route(_ hub: String, _ page: String) -> String? {
            WebEmbedPolicy(hub: URL(string: hub)!).route(of: URL(string: page))
        }
        XCTAssertEqual(route("https://hub.example.com:18663", "https://hub.example.com:18663/mail?x=1#frag"), "/mail?x=1")
        XCTAssertEqual(route("https://hub.example.com:18663", "https://hub.example.com:18663"), "/")
        XCTAssertEqual(route("https://hub.example.com/persona-hub/", "https://hub.example.com/persona-hub/mail"), "/mail")
        XCTAssertEqual(route("https://hub.example.com/persona-hub", "https://hub.example.com/persona-hub"), "/")
        XCTAssertNil(route("https://hub.example.com:18663", "https://example.org/mail"))
        XCTAssertNil(policy.route(of: nil))
    }

    func testThePinAppliesToTheHubHostOnly() {
        let pin = HubPin(digest: Data(repeating: 0xab, count: 32))
        XCTAssertEqual(policy.trust(host: "hub.example.com", port: 18663, pin: pin) { _ in true }, .usePinned)
        XCTAssertEqual(policy.trust(host: "Hub.Example.com", port: 18663, pin: pin) { _ in false }, .reject)
        XCTAssertEqual(policy.trust(host: "cdn.example.org", port: 443, pin: pin) { _ in false }, .system)
        XCTAssertEqual(policy.trust(host: "hub.example.com", port: 443, pin: pin) { _ in false }, .system)
        XCTAssertEqual(policy.trust(host: "hub.example.com", port: 18663, pin: nil) { _ in true }, .system)
        let plain = WebEmbedPolicy(hub: URL(string: "https://hub.example.com")!)
        XCTAssertEqual(plain.trust(host: "hub.example.com", port: 443, pin: pin) { _ in true }, .usePinned)
    }

    func testTheCredentialScriptIsGuardedAndEscaped() {
        let script = policy.credentialScript(token: "jd_abc")
        XCTAssertTrue(script.contains("location.origin!==\"https://hub.example.com:18663\""))
        XCTAssertTrue(script.contains("setItem(\"persona.token\",\"jd_abc\")"))
        XCTAssertFalse(script.contains("tokenId"))
        let hostile = policy.credentialScript(token: "a\"+alert(1)+\"</script>\\")
        XCTAssertFalse(hostile.contains("</script>"))
        XCTAssertTrue(hostile.contains("\\\"+alert(1)+\\\""))
        XCTAssertTrue(WebEmbedPolicy(hub: URL(string: "https://hub.example.com:443")!).credentialScript(token: "t").contains("\"https://hub.example.com\""))
    }
}
