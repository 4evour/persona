import AppKit
import PersonaMacKit
import WebKit

/// The hub's own web page for a route no native screen covers, shown in the main window's detail area instead of the
/// default browser. The rules (origin, deep links, pin scope, the token script) are `WebEmbedPolicy`'s; this
/// is the AppKit side. The web view keeps its site data in memory only, so the signed-in page leaves nothing on disk.
@MainActor
final class WebPane: NSView, WKNavigationDelegate, WKUIDelegate, WKDownloadDelegate {
    private let account: HubAccount
    private let policy: WebEmbedPolicy
    private let controller: AppController
    private let webView: WKWebView
    private let backButton = NSButton()
    private let forwardButton = NSButton()
    private let reloadButton = NSButton()
    private let browserButton = NSButton()
    private let titleLabel = NSTextField(labelWithString: "")
    private let progress = NSProgressIndicator()
    private let failure = NSTextField(wrappingLabelWithString: "")
    private var observations: [NSKeyValueObservation] = []

    /// The hub-relative path and query the pane shows now; what "Open in Browser" opens.
    var currentPath: String? { policy.route(of: webView.url) }

    init(account: HubAccount, controller: AppController) {
        self.account = account
        self.controller = controller
        policy = WebEmbedPolicy(hub: account.url)
        let config = WKWebViewConfiguration()
        config.websiteDataStore = .nonPersistent()
        config.applicationNameForUserAgent = "PersonaMac"
        config.userContentController.addUserScript(
            WKUserScript(source: policy.credentialScript(token: account.token), injectionTime: .atDocumentStart, forMainFrameOnly: true))
        webView = WKWebView(frame: .zero, configuration: config)
        super.init(frame: .zero)
        webView.navigationDelegate = self
        webView.uiDelegate = self
        webView.allowsBackForwardNavigationGestures = true
        webView.allowsMagnification = true
        buildLayout()
        observations = [
            webView.observe(\.canGoBack, options: [.initial, .new]) { [weak self] view, _ in MainActor.assumeIsolated { self?.backButton.isEnabled = view.canGoBack } },
            webView.observe(\.canGoForward, options: [.initial, .new]) { [weak self] view, _ in MainActor.assumeIsolated { self?.forwardButton.isEnabled = view.canGoForward } },
            webView.observe(\.title, options: [.initial, .new]) { [weak self] view, _ in MainActor.assumeIsolated { self?.titleLabel.stringValue = view.title ?? "" } },
            webView.observe(\.isLoading, options: [.initial, .new]) { [weak self] view, _ in
                MainActor.assumeIsolated {
                    guard let self else { return }
                    if view.isLoading { self.progress.startAnimation(nil) } else { self.progress.stopAnimation(nil) }
                    self.progress.isHidden = !view.isLoading
                }
            },
        ]
    }

    required init?(coder: NSCoder) { nil }

    private func button(_ b: NSButton, symbol: String, title: String, action: Selector) {
        b.image = NSImage(systemSymbolName: symbol, accessibilityDescription: title)
        b.toolTip = title
        b.setAccessibilityLabel(title)
        b.bezelStyle = .texturedRounded
        b.isBordered = false
        b.target = self
        b.action = action
        b.widthAnchor.constraint(equalToConstant: 28).isActive = true
    }

    private func buildLayout() {
        button(backButton, symbol: "chevron.left", title: controller.l10n("Web.Back"), action: #selector(goBack))
        button(forwardButton, symbol: "chevron.right", title: controller.l10n("Web.Forward"), action: #selector(goForward))
        button(reloadButton, symbol: "arrow.clockwise", title: controller.l10n("Action.Refresh"), action: #selector(reloadPage))
        button(browserButton, symbol: "safari", title: controller.l10n("Action.OpenInBrowser"), action: #selector(openInBrowser))
        titleLabel.lineBreakMode = .byTruncatingTail
        titleLabel.textColor = .secondaryLabelColor
        titleLabel.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        progress.style = .spinning
        progress.controlSize = .small
        progress.isDisplayedWhenStopped = false
        let spacer = NSView()
        spacer.setContentHuggingPriority(.defaultLow, for: .horizontal)
        let bar = NSStackView(views: [backButton, forwardButton, reloadButton, titleLabel, spacer, progress, browserButton])
        bar.orientation = .horizontal
        bar.spacing = 6
        bar.edgeInsets = NSEdgeInsets(top: 4, left: 10, bottom: 4, right: 10)
        failure.alignment = .center
        failure.isHidden = true
        let rule = NSBox()
        rule.boxType = .separator
        let column = NSStackView(views: [bar, rule, failure, webView])
        column.orientation = .vertical
        column.spacing = 0
        column.alignment = .leading
        column.translatesAutoresizingMaskIntoConstraints = false
        addSubview(column)
        NSLayoutConstraint.activate([
            column.leadingAnchor.constraint(equalTo: leadingAnchor),
            column.trailingAnchor.constraint(equalTo: trailingAnchor),
            column.topAnchor.constraint(equalTo: topAnchor),
            column.bottomAnchor.constraint(equalTo: bottomAnchor),
            bar.widthAnchor.constraint(equalTo: column.widthAnchor),
            rule.widthAnchor.constraint(equalTo: column.widthAnchor),
            failure.widthAnchor.constraint(equalTo: column.widthAnchor),
            webView.widthAnchor.constraint(equalTo: column.widthAnchor),
            webView.heightAnchor.constraint(greaterThanOrEqualToConstant: 100),
        ])
        webView.setContentHuggingPriority(.defaultLow, for: .vertical)
    }

    /// Show a hub path (`/mail?x=1`). False when it cannot be a hub URL: the caller falls back to the browser.
    func load(path: String) -> Bool {
        guard path.hasPrefix("/"), !path.hasPrefix("//"), let url = account.webURL(route: path), policy.isHub(url) else { return false }
        if policy.route(of: webView.url) != policy.route(of: url) || webView.url == nil {
            failure.isHidden = true
            webView.load(URLRequest(url: url))
        }
        return true
    }

    func reload() {
        failure.isHidden = true
        if webView.url == nil { _ = load(path: "/") } else { webView.reload() }
    }

    /// Stop the page and let go of its content; the pane is not used again.
    func shutdown() {
        webView.stopLoading()
        webView.navigationDelegate = nil
        webView.uiDelegate = nil
        observations = []
        removeFromSuperview()
    }

    @objc private func goBack() { webView.goBack() }
    @objc private func goForward() { webView.goForward() }
    @objc private func reloadPage() { reload() }
    @objc private func openInBrowser() { controller.openWeb(path: currentPath ?? "/") }

    // MARK: Navigation

    private func act(on decision: WebNavigationDecision) {
        switch decision {
        case let .external(url): NSWorkspace.shared.open(url)
        case let .deepLink(url): controller.handle(url: url)
        case .allow, .cancel: break
        }
    }

    func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction) async -> WKNavigationActionPolicy {
        let decision = policy.decide(navigationAction.request.url, mainFrame: navigationAction.targetFrame?.isMainFrame ?? true)
        act(on: decision)
        return decision == .allow ? .allow : .cancel
    }

    func webView(_ webView: WKWebView, decidePolicyFor navigationResponse: WKNavigationResponse) async -> WKNavigationResponsePolicy {
        navigationResponse.canShowMIMEType ? .allow : .download
    }

    func webView(_ webView: WKWebView, navigationAction: WKNavigationAction, didBecome download: WKDownload) { download.delegate = self }
    func webView(_ webView: WKWebView, navigationResponse: WKNavigationResponse, didBecome download: WKDownload) { download.delegate = self }

    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration, for navigationAction: WKNavigationAction,
                 windowFeatures: WKWindowFeatures) -> WKWebView? {
        let decision = policy.decideNewWindow(navigationAction.request.url)
        if decision == .allow { webView.load(navigationAction.request) } else { act(on: decision) }
        return nil
    }

    /// The hub's certificate is trusted only when it is the paired one; any other host gets the system's default.
    func webView(_ webView: WKWebView, respondTo challenge: URLAuthenticationChallenge) async -> (URLSession.AuthChallengeDisposition, URLCredential?) {
        let space = challenge.protectionSpace
        guard space.authenticationMethod == NSURLAuthenticationMethodServerTrust, let trust = space.serverTrust else {
            return (.performDefaultHandling, nil)
        }
        switch policy.trust(host: space.host, port: space.port, pin: account.pin, pinMatches: { $0.matches(trust) }) {
        case .usePinned: return (.useCredential, URLCredential(trust: trust))
        case .reject: return (.cancelAuthenticationChallenge, nil)
        case .system: return (.performDefaultHandling, nil)
        }
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) { loadFailed(error) }
    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) { loadFailed(error) }
    func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) { failure.isHidden = true }

    private func loadFailed(_ error: Error) {
        let code = (error as NSError).code
        // a navigation the policy cancelled (a link out, a download) is not a failure
        if (error as NSError).domain == NSURLErrorDomain, code == NSURLErrorCancelled { return }
        if (error as NSError).domain == "WebKitErrorDomain", code == 102 || code == 101 { return }
        failure.stringValue = controller.l10n("Web.LoadFailed")
        failure.isHidden = false
    }

    // MARK: Dialogs and files

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo) async {
        let alert = NSAlert()
        alert.messageText = message
        _ = await present(alert)
    }

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo) async -> Bool {
        let alert = NSAlert()
        alert.messageText = message
        alert.addButton(withTitle: controller.l10n("Common.OK"))
        alert.addButton(withTitle: controller.l10n("Common.Cancel"))
        return await present(alert) == .alertFirstButtonReturn
    }

    private func present(_ alert: NSAlert) async -> NSApplication.ModalResponse {
        guard let window else { return alert.runModal() }
        return await alert.beginSheetModal(for: window)
    }

    func webView(_ webView: WKWebView, runOpenPanelWith parameters: WKOpenPanelParameters, initiatedByFrame frame: WKFrameInfo) async -> [URL]? {
        let panel = NSOpenPanel()
        panel.allowsMultipleSelection = parameters.allowsMultipleSelection
        panel.canChooseDirectories = parameters.allowsDirectories
        panel.canChooseFiles = true
        guard let window else { return panel.runModal() == .OK ? panel.urls : nil }
        return await panel.beginSheetModal(for: window) == .OK ? panel.urls : nil
    }

    // MARK: Downloads

    func download(_ download: WKDownload, decideDestinationUsing response: URLResponse, suggestedFilename: String) async -> URL? {
        let panel = NSSavePanel()
        panel.nameFieldStringValue = suggestedFilename
        let answer: NSApplication.ModalResponse
        if let window { answer = await panel.beginSheetModal(for: window) } else { answer = panel.runModal() }
        return answer == .OK ? panel.url : nil
    }
}
