import AppKit
import LoomCore
import PersonaMacKit
import PersonaMacLoom

/// The notch island: a black shape hanging from the top edge of the main screen (around the camera on a MacBook),
/// drawn by the island screen in a clear borderless panel. Closed it shows the two most urgent counts; hovering opens it
/// for a look and a click on the pill pins it open (IslandPresence); open it lists up to five agents, a row opens that
/// session in the main window and Allow / Deny settle a permission that asks for nothing more. A click anywhere else
/// closes it. A right-click (or control-click) shows a context menu: Collapse (while open), Open Persona, Hide island; when
/// the menu goes away an open island collapses.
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
    private var contextMonitor: Any?
    private var menuOpen = false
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
        if !on { setPresence { $0.close() } }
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
        if menuOpen { return }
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
        host.onContextClick = { [weak self] event in self?.showContextMenu(event) }
        installContextMonitor()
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

    /// Right-clicks and control-clicks on the island, wherever in the panel they land (the screen's view gets them first
    /// and has no menu of its own). A local monitor sees them before any view; the host view's own handlers are a fallback.
    private func installContextMonitor() {
        guard contextMonitor == nil else { return }
        contextMonitor = NSEvent.addLocalMonitorForEvents(matching: [.rightMouseDown, .leftMouseDown]) { [weak self] event in
            let context = MainActor.assumeIsolated { () -> Bool in
                guard let self, let panel = self.panel, panel.isVisible, event.window === panel else { return false }
                return event.type == .rightMouseDown || event.modifierFlags.contains(.control)
            }
            guard context else { return event }
            DispatchQueue.main.async { MainActor.assumeIsolated { self?.showContextMenu(event) } }
            return nil
        }
    }

    /// Shows the island's context menu under the pointer. Afterwards an open island collapses (IslandPresence).
    private func showContextMenu(_ event: NSEvent) {
        guard !menuOpen, let panel, let host else { return }
        menuOpen = true
        hoverWork?.cancel()
        let wasOpen = presence.isOpen
        let menu = NSMenu()
        menu.autoenablesItems = false
        for item in IslandPresence.contextMenuItems(expanded: wasOpen) {
            let entry = NSMenuItem(title: controller.l10n(item.titleKey), action: #selector(IslandMenuTarget.run(_:)), keyEquivalent: "")
            entry.target = menuTarget
            entry.representedObject = item
            menu.addItem(entry)
        }
        menuTarget.chosen = nil
        let point = host.convert(event.locationInWindow, from: nil)
        menu.popUp(positioning: nil, at: NSPoint(x: point.x, y: point.y - 4), in: host)
        menuOpen = false
        let chosen = menuTarget.chosen
        if chosen == .openPersona {
            controller.window.show()
        } else if chosen == .hideIsland {
            try? controller.settings.set("island", .bool(false))
        }
        let inside = panel.frame.contains(NSEvent.mouseLocation)
        setPresence { $0.contextMenuClosed(pointerInside: inside) }
    }

    private let menuTarget = IslandMenuTarget()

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
/// (a LoomView's own hover tracking is only active in the key window, which this panel never is), and right-clicks and
/// control-clicks that reach it.
final class IslandHostView: NSView {
    var onHover: ((Bool) -> Void)?
    var onContextClick: ((NSEvent) -> Void)?

    override func rightMouseDown(with event: NSEvent) { onContextClick?(event) }

    override func mouseDown(with event: NSEvent) {
        if event.modifierFlags.contains(.control) { onContextClick?(event) } else { super.mouseDown(with: event) }
    }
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

/// Receives the context menu's choices.
@MainActor
final class IslandMenuTarget: NSObject {
    var chosen: IslandMenuItem?

    @objc func run(_ sender: NSMenuItem) {
        chosen = sender.representedObject as? IslandMenuItem
    }
}
