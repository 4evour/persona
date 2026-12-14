import AppKit
import LoomCore
import PersonaMacKit
import PersonaMacLoom

/// A small black panel around the notch (or the top centre of a screen without one) showing the island screen:
/// the two most urgent counts closed, the waiting sessions on hover. Clicking a row opens that session.
/// The panel is exactly as big as what the screen draws (a slim pill closed, the pill and its rows open), so no
/// black or transparent area is left over the windows beneath it.
@MainActor
final class IslandWindow {
    private unowned let controller: AppController
    private var panel: NSPanel?
    private var screen: HostedScreen?
    private var enabled = false
    private var model: IslandModel = .empty
    private var rows = 0
    private var expanded = false
    private let width: CGFloat = 360

    init(controller: AppController) {
        self.controller = controller
    }

    func setEnabled(_ on: Bool) {
        enabled = on
        refresh()
    }

    func update(model: IslandModel, sessions: [Value]) {
        self.model = model
        rows = min(sessions.count, IslandSessions.maxRows)
        screen?.set("left", side(model.left))
        screen?.set("right", side(model.right))
        screen?.set("rows", .list(sessions))
        refresh()
    }

    func deliver(type: String, event: Value) {}

    private func side(_ side: IslandModel.Side?) -> Value {
        guard let side else { return .record(["category": .string(""), "count": .int(0), "symbol": .string("")]) }
        return .record(["category": .string(side.category), "count": .int(side.count), "symbol": .string(side.symbol)])
    }

    private func refresh() {
        guard enabled, !model.isHidden, let display = NSScreen.main else {
            panel?.orderOut(nil)
            return
        }
        let panel = self.panel ?? makePanel()
        let frame = display.frame
        let height = CGFloat(IslandSessions.panelHeight(rows: rows, expanded: expanded))
        panel.setFrame(NSRect(x: frame.midX - width / 2, y: frame.maxY - height, width: width, height: height), display: true)
        panel.orderFrontRegardless()
    }

    private func makePanel() -> NSPanel {
        let panel = NSPanel(contentRect: NSRect(x: 0, y: 0, width: width, height: CGFloat(IslandSessions.headerHeight)),
                            styleMask: [.borderless, .nonactivatingPanel], backing: .buffered, defer: false)
        panel.level = .statusBar
        panel.isOpaque = false
        panel.backgroundColor = .clear
        panel.hasShadow = false
        panel.collectionBehavior = [.canJoinAllSpaces, .stationary, .fullScreenAuxiliary, .ignoresCycle]
        panel.isReleasedWhenClosed = false
        if let screen = HostedScreen.make("island", controller: controller, state: ["left": side(model.left), "right": side(model.right)]) {
            screen.view.frame = panel.contentView?.bounds ?? .zero
            screen.view.autoresizingMask = [.width, .height]
            panel.contentView?.addSubview(screen.view)
            screen.view.onEmit = { [weak self] name, args in
                if name == "expanded", let on = args.first {
                    self?.expanded = on.isTruthy
                    self?.refresh()
                    return
                }
                guard name == "open", args.count >= 2, let mid = args[0].asString, let sid = args[1].asString else { return }
                self?.controller.window.show()
                self?.controller.open(path: AppRoute.sessionPath(machineID: mid, sessionID: sid))
            }
            self.screen = screen
        }
        self.panel = panel
        return panel
    }
}
