import AppKit
import LoomCore
import PersonaMacKit
import PersonaMacLoom

/// The notch island: a black shape hanging from the top edge of the main screen (around the camera on a MacBook),
/// drawn by the island screen in a clear borderless panel. Closed it shows the two most urgent counts; hovering opens it
/// for a look and a click on the pill pins it open (IslandPresence); open it lists up to five agents, a row opens that
/// session in the main window and Allow / Deny settle a permission that asks for nothing more. A click anywhere else
/// closes it.
///
/// The panel is always exactly the size the screen says it draws (its "size" event), so no clear part of it sits over
/// the windows beneath; it grows before the shape springs open and shrinks after the shape has closed. The screen paints
/// on clear (`backgroundToken`): the theme's background behind it was what showed as a light edge around the black.
@MainActor
final class IslandWindow {
    private unowned let controller: AppController
    private var panel: NSPanel?
    private var host: IslandHostView?
    private var screen: HostedScreen?
    private var enabled = false
    private var model: IslandModel = .empty
    private var presence = IslandPresence()
    private var size = CGSize(width: 144, height: 32)
    private var hoverWork: DispatchWorkItem?
    private var shrinkWork: DispatchWorkItem?
    private var monitors: [Any] = []
    /// How long the pointer rests before hovering opens the island, and before leaving closes it.
    private let hoverDelay: TimeInterval = 0.25
    private let leaveDelay: TimeInterval = 0.35
    /// The shape's spring (island.loom) settles in about this long; the panel shrinks after it.
    private let springTime: TimeInterval = 0.45

    init(controller: AppController) {
        self.controller = controller
    }

    func setEnabled(_ on: Bool) {
        enabled = on
        refresh()
    }

    func update(model: IslandModel, counts: (needsYou: Int, working: Int, unread: Int) = (0, 0, 0), sessions: [Value]) {
        self.model = model
        screen?.set("left", side(model.left))
        screen?.set("right", side(model.right))
        screen?.set("counts", .record(["needs_you": .int(counts.needsYou), "working": .int(counts.working), "unread": .int(counts.unread)]))
        screen?.set("rows", .list(sessions))
        if model.isHidden { setPresence { $0.close() } }
        refresh()
        _ = screen?.view.handle("measure")
    }

    func deliver(type: String, event: Value) {}

    private func side(_ side: IslandModel.Side?) -> Value {
        guard let side else { return .record(["category": .string(""), "count": .int(0), "symbol": .string("")]) }
        return .record(["category": .string(side.category), "count": .int(side.count), "symbol": .string(side.symbol)])
    }

    private func refresh() {
        guard enabled, !model.isHidden, let display = NSScreen.main else {
            panel?.orderOut(nil)
            removeMonitors()
            return
        }
        let panel = self.panel ?? makePanel()
        screen?.set("notch", .int(Int(Self.notchWidth(display))))
        screen?.set("top", .int(Int(Self.topHeight(display))))
        _ = screen?.view.handle("measure")
        place(panel, on: display)
        panel.orderFrontRegardless()
    }

    /// The camera housing's width on a MacBook's built-in display, 0 elsewhere (the auxiliary areas are the menu bar's
    /// parts left and right of it).
    static func notchWidth(_ display: NSScreen) -> CGFloat {
        guard display.safeAreaInsets.top > 0, let left = display.auxiliaryTopLeftArea?.width,
              let right = display.auxiliaryTopRightArea?.width, left > 0, right > 0 else { return 0 }
        return max(0, display.frame.width - left - right)
    }

    /// The closed island's height: the notch's on a MacBook, so the counts sit beside the camera; else a slim pill.
    static func topHeight(_ display: NSScreen) -> CGFloat {
        display.safeAreaInsets.top > 0 ? display.safeAreaInsets.top : 32
    }

    private func place(_ panel: NSPanel, on display: NSScreen) {
        let frame = display.frame
        panel.setFrame(NSRect(x: (frame.midX - size.width / 2).rounded(), y: frame.maxY - size.height,
                              width: size.width, height: size.height), display: true)
        host?.updateTrackingAreas()
    }

    /// The screen's size: growing applies at once (before the shape springs out), shrinking once the shape has closed.
    private func resize(to next: CGSize) {
        shrinkWork?.cancel()
        let apply = { [weak self] in
            guard let self, let panel = self.panel, let display = NSScreen.main else { return }
            self.size = next
            self.place(panel, on: display)
        }
        if next.width >= size.width && next.height >= size.height {
            apply()
        } else {
            let work = DispatchWorkItem(block: apply)
            shrinkWork = work
            DispatchQueue.main.asyncAfter(deadline: .now() + springTime, execute: work)
        }
    }

    private func setPresence(_ change: (inout IslandPresence) -> Void) {
        let wasOpen = presence.isOpen
        change(&presence)
        guard presence.isOpen != wasOpen else { return }
        _ = screen?.view.handle("expand", [.bool(presence.isOpen)])
        presence.isOpen ? installMonitors() : removeMonitors()
    }

    private func hover(_ inside: Bool) {
        hoverWork?.cancel()
        let work = DispatchWorkItem { [weak self] in self?.setPresence { $0.hover(inside: inside) } }
        hoverWork = work
        DispatchQueue.main.asyncAfter(deadline: .now() + (inside ? hoverDelay : leaveDelay), execute: work)
    }

    /// Closes the open island on a click outside it: in another app (global) or in one of this app's other windows (local).
    private func installMonitors() {
        guard monitors.isEmpty else { return }
        if let global = NSEvent.addGlobalMonitorForEvents(matching: [.leftMouseDown, .rightMouseDown], handler: { [weak self] _ in
            MainActor.assumeIsolated { self?.setPresence { $0.close() } }
        }) { monitors.append(global) }
        if let local = NSEvent.addLocalMonitorForEvents(matching: [.leftMouseDown, .rightMouseDown], handler: { [weak self] event in
            MainActor.assumeIsolated {
                if let self, event.window !== self.panel { self.setPresence { $0.close() } }
            }
            return event
        }) { monitors.append(local) }
    }

    private func removeMonitors() {
        monitors.forEach(NSEvent.removeMonitor)
        monitors.removeAll()
    }

    private func makePanel() -> NSPanel {
        let panel = NSPanel(contentRect: NSRect(origin: .zero, size: size),
                            styleMask: [.borderless, .nonactivatingPanel], backing: .buffered, defer: false)
        panel.level = .statusBar
        panel.isOpaque = false
        panel.backgroundColor = .clear
        panel.hasShadow = false
        panel.isMovable = false
        panel.isFloatingPanel = true
        panel.becomesKeyOnlyIfNeeded = true
        panel.collectionBehavior = [.canJoinAllSpaces, .stationary, .fullScreenAuxiliary, .ignoresCycle]
        panel.isReleasedWhenClosed = false
        let host = IslandHostView(frame: NSRect(origin: .zero, size: size))
        host.autoresizingMask = [.width, .height]
        host.onHover = { [weak self] inside in self?.hover(inside) }
        panel.contentView = host
        self.host = host
        if let screen = HostedScreen.make("island", controller: controller, state: ["left": side(model.left), "right": side(model.right)]) {
            screen.view.backgroundToken = "clear"
            screen.view.frame = host.bounds
            screen.view.autoresizingMask = [.width, .height]
            host.addSubview(screen.view)
            screen.view.onEmit = { [weak self] name, args in self?.screenEvent(name, args) }
            self.screen = screen
        }
        self.panel = panel
        return panel
    }

    private func screenEvent(_ name: String, _ args: [Value]) {
        switch name {
        case "size":
            guard args.count >= 2, let w = Self.number(args[0]), let h = Self.number(args[1]) else { return }
            resize(to: CGSize(width: w, height: h))
        case "toggle":
            hoverWork?.cancel()
            setPresence { $0.tapPill() }
        case "open":
            guard args.count >= 2, let mid = args[0].asString, let sid = args[1].asString else { return }
            setPresence { $0.close() }
            controller.window.show()
            controller.open(path: AppRoute.sessionPath(machineID: mid, sessionID: sid))
        default:
            break
        }
    }

    private static func number(_ value: Value) -> CGFloat? {
        switch value {
        case let .int(i): return CGFloat(i)
        case let .double(d): return CGFloat(d)
        default: return nil
        }
    }
}

/// The panel's content view: reports the pointer entering and leaving the island while the app is in the background
/// (a LoomView's own hover tracking is only active in the key window, which this panel never is).
final class IslandHostView: NSView {
    var onHover: ((Bool) -> Void)?
    private var area: NSTrackingArea?

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let area { removeTrackingArea(area) }
        let next = NSTrackingArea(rect: .zero, options: [.mouseEnteredAndExited, .activeAlways, .inVisibleRect], owner: self, userInfo: nil)
        addTrackingArea(next)
        area = next
    }

    override func mouseEntered(with event: NSEvent) { onHover?(true) }
    override func mouseExited(with event: NSEvent) { onHover?(false) }
}
