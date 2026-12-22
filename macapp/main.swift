// Clustoscope K3s.app: a native window around the Go server in Contents/Resources.
import AppKit
import WebKit

final class AppDelegate: NSObject, NSApplicationDelegate, NSWindowDelegate, NSMenuItemValidation,
    WKNavigationDelegate, WKUIDelegate, WKDownloadDelegate {

    private var window: NSWindow!
    private var web: WKWebView!
    private var server: Process?
    private var serverInput: Pipe?   // kept open: the server exits when it closes
    private var serverURL: URL?
    private var demo = CommandLine.arguments.contains("--demo")
    private let defaults = UserDefaults.standard
    private let logURL = FileManager.default.homeDirectoryForCurrentUser
        .appendingPathComponent("Library/Logs/Clustoscope-K3s.log")

    // MARK: lifecycle

    func applicationDidFinishLaunching(_ note: Notification) {
        buildMenu()
        web = WKWebView(frame: .zero, configuration: WKWebViewConfiguration())
        web.navigationDelegate = self
        web.uiDelegate = self
        web.underPageBackgroundColor = NSColor(red: 0.06, green: 0.08, blue: 0.13, alpha: 1)

        window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1360, height: 860),
                          styleMask: [.titled, .closable, .miniaturizable, .resizable],
                          backing: .buffered, defer: false)
        window.title = "Clustoscope K3s"
        window.appearance = NSAppearance(named: .darkAqua)
        window.minSize = NSSize(width: 900, height: 560)
        window.isReleasedWhenClosed = false
        window.contentView = web
        window.center()
        window.setFrameAutosaveName("Main")
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
        startServer()
    }

    // Closing the window keeps port-forwards alive; the Dock icon reopens it.
    func applicationShouldTerminateAfterLastWindowClosed(_ app: NSApplication) -> Bool { false }

    func applicationShouldHandleReopen(_ app: NSApplication, hasVisibleWindows: Bool) -> Bool {
        window.makeKeyAndOrderFront(nil)
        return true
    }

    func applicationShouldTerminate(_ app: NSApplication) -> NSApplication.TerminateReply {
        confirmStoppingForwards(action: "Quit") { app.reply(toApplicationShouldTerminate: $0) }
        return .terminateLater
    }

    func applicationWillTerminate(_ note: Notification) { stopServer() }

    /// Asks first when port-forwards are active, since they would be closed.
    private func confirmStoppingForwards(action: String, _ done: @escaping (Bool) -> Void) {
        var answered = false
        func finish(_ count: Int) {
            if answered { return }
            answered = true
            if count == 0 { return done(true) }
            let a = NSAlert()
            a.messageText = count == 1 ? "1 port forward is active" : "\(count) port forwards are active"
            a.informativeText = "They will be closed if you continue."
            a.addButton(withTitle: action)
            a.addButton(withTitle: "Cancel")
            done(a.runModal() == .alertFirstButtonReturn)
        }
        web.evaluateJavaScript("Number(document.querySelector('#pfCount')?.textContent) || 0") { v, _ in
            finish((v as? NSNumber)?.intValue ?? 0)
        }
        // Never let an unresponsive page block quitting. Common modes, because
        // the run loop is in modal-panel mode while termination is pending.
        let timer = Timer(timeInterval: 1.5, repeats: false) { _ in finish(0) }
        RunLoop.main.add(timer, forMode: .common)
        RunLoop.main.add(timer, forMode: .modalPanel)
    }

    // MARK: server process

    private func startServer() {
        guard let bin = Bundle.main.url(forResource: "clustoscope-server", withExtension: nil) else {
            return fatal("The app bundle is incomplete. Rebuild it with “make app”.")
        }
        var args = ["-app", "-port=7421"]  // the original app uses 7420
        if demo { args.append("-demo") }
        if let p = defaults.string(forKey: "projects"), !p.isEmpty { args.append("-projects=\(p)") }
        if let k = defaults.string(forKey: "k3s"), !k.isEmpty { args.append("-k3s=\(k)") }
        if let g = defaults.string(forKey: "gcloud"), !g.isEmpty { args.append("-gcloud=\(g)") }

        let p = Process(), input = Pipe(), output = Pipe()
        p.executableURL = bin
        p.arguments = args
        p.currentDirectoryURL = FileManager.default.homeDirectoryForCurrentUser
        p.standardInput = input
        p.standardOutput = output
        FileManager.default.createFile(atPath: logURL.path, contents: nil, attributes: [.posixPermissions: 0o600])
        p.standardError = (try? FileHandle(forWritingTo: logURL)) ?? FileHandle.nullDevice

        var received = Data()
        output.fileHandleForReading.readabilityHandler = { [weak self] h in
            let chunk = h.availableData
            if chunk.isEmpty { h.readabilityHandler = nil; return }
            received.append(chunk)
            guard let nl = received.firstIndex(of: 10) else { return }
            h.readabilityHandler = nil
            let line = String(decoding: received[..<nl], as: UTF8.self)
            DispatchQueue.main.async {
                guard let self, self.server === p, let url = URL(string: line) else { return }
                self.serverURL = url
                self.web.load(URLRequest(url: url))
            }
        }
        p.terminationHandler = { [weak self] _ in
            DispatchQueue.main.async {
                guard let self, self.server === p else { return }  // stopped on purpose
                self.serverStoppedUnexpectedly()
            }
        }
        do { try p.run() } catch { return fatal("Could not start the server: \(error.localizedDescription)") }
        server = p
        serverInput = input
    }

    private func stopServer() {
        let p = server
        server = nil
        serverURL = nil
        serverInput = nil
        if let p, p.isRunning {
            p.terminate()
            p.waitUntilExit()  // bounded: the server gives itself 3 s, then the port is free again
        }
    }

    private func restartServer() {
        confirmStoppingForwards(action: "Restart") { ok in
            guard ok else { return }
            self.stopServer()
            self.startServer()
        }
    }

    private func serverStoppedUnexpectedly() {
        server = nil
        serverInput = nil
        let a = NSAlert()
        a.messageText = "Clustoscope K3s’s background server stopped"
        a.informativeText = "Port forwards are closed. Details are in \(logURL.path)."
        a.addButton(withTitle: "Restart")
        a.addButton(withTitle: "Quit")
        if a.runModal() == .alertFirstButtonReturn { startServer() } else { NSApp.terminate(nil) }
    }

    private func fatal(_ msg: String) {
        let a = NSAlert()
        a.messageText = "Clustoscope K3s could not start"
        a.informativeText = msg
        a.runModal()
        NSApp.terminate(nil)
    }

    // MARK: web view

    private func isOwn(_ url: URL) -> Bool {
        url.host == serverURL?.host && url.port == serverURL?.port
    }

    private func openExternally(_ url: URL) {
        if ["http", "https"].contains(url.scheme?.lowercased() ?? "") { NSWorkspace.shared.open(url) }
    }

    func webView(_ w: WKWebView, decidePolicyFor action: WKNavigationAction,
                 decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        guard let url = action.request.url else { return decisionHandler(.cancel) }
        if action.shouldPerformDownload { return decisionHandler(.download) }
        if action.targetFrame == nil || isOwn(url) || url.scheme == "about" { return decisionHandler(.allow) }
        openExternally(url)
        decisionHandler(.cancel)
    }

    // target="_blank": forwarded services and Google sign-in go to the real browser.
    func webView(_ w: WKWebView, createWebViewWith c: WKWebViewConfiguration,
                 for action: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        if let url = action.request.url { openExternally(url) }
        return nil
    }

    func webViewWebContentProcessDidTerminate(_ w: WKWebView) { reloadPage(nil) }

    func webView(_ w: WKWebView, navigationAction: WKNavigationAction, didBecome download: WKDownload) {
        download.delegate = self
    }

    func download(_ d: WKDownload, decideDestinationUsing r: URLResponse, suggestedFilename name: String,
                  completionHandler: @escaping (URL?) -> Void) {
        let panel = NSSavePanel()
        panel.nameFieldStringValue = name
        panel.beginSheetModal(for: window) { resp in
            guard resp == .OK, let url = panel.url else { return completionHandler(nil) }
            // The panel already confirmed replacing; WKDownload refuses existing files.
            try? FileManager.default.removeItem(at: url)
            completionHandler(url)
        }
    }

    func download(_ d: WKDownload, didFailWithError error: Error, resumeData: Data?) {
        if (error as NSError).code == NSURLErrorCancelled { return }
        let a = NSAlert(error: error)
        a.beginSheetModal(for: window)
    }

    // MARK: menu actions

    @objc private func reloadPage(_ s: Any?) {
        if let url = serverURL { web.load(URLRequest(url: url)) }
    }
    @objc private func zoomIn(_ s: Any?) { web.pageZoom = min(web.pageZoom + 0.1, 2) }
    @objc private func zoomOut(_ s: Any?) { web.pageZoom = max(web.pageZoom - 0.1, 0.6) }
    @objc private func zoomReset(_ s: Any?) { web.pageZoom = 1 }
    @objc private func showWindow(_ s: Any?) { window.makeKeyAndOrderFront(nil) }
    @objc private func showLog(_ s: Any?) { NSWorkspace.shared.open(logURL) }

    @objc private func toggleDemo(_ s: Any?) {
        confirmStoppingForwards(action: "Continue") { ok in
            guard ok else { return }
            self.demo.toggle()
            self.stopServer()
            self.startServer()
        }
    }

    func validateMenuItem(_ item: NSMenuItem) -> Bool {
        if item.action == #selector(toggleDemo) { item.state = demo ? .on : .off }
        return true
    }

    @objc private func showSettings(_ s: Any?) {
        func field(_ key: String, _ hint: String) -> NSTextField {
            let f = NSTextField(string: defaults.string(forKey: key) ?? "")
            f.placeholderString = hint
            f.widthAnchor.constraint(equalToConstant: 360).isActive = true
            return f
        }
        let projects = field("projects", "All projects you can access")
        let k3s = field("k3s", "project/zone/vm")
        let gcloud = field("gcloud", "Found automatically")
        let stack = NSStackView(views: [
            NSTextField(labelWithString: "Project IDs, separated by commas:"), projects,
            NSTextField(labelWithString: "VMs that run k3s, separated by commas:"), k3s,
            NSTextField(labelWithString: "Path to gcloud:"), gcloud,
        ])
        stack.orientation = .vertical
        stack.alignment = .leading
        stack.frame = NSRect(x: 0, y: 0, width: 360, height: 165)

        let a = NSAlert()
        a.messageText = "Settings"
        a.informativeText = "Leave a field empty to use the default. Saving restarts the connection."
        a.accessoryView = stack
        a.addButton(withTitle: "Save")
        a.addButton(withTitle: "Cancel")
        a.window.initialFirstResponder = projects
        guard a.runModal() == .alertFirstButtonReturn else { return }

        // Checked here too, because the server refuses to start with a bad entry.
        let vms = k3s.stringValue.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
        let pattern = "^([a-z0-9.-]+:)?[a-z][a-z0-9-]*(/[a-z]([a-z0-9-]*[a-z0-9])?){2}$"
        if let bad = vms.first(where: { $0.range(of: pattern, options: .regularExpression) == nil }) {
            let e = NSAlert()
            e.messageText = "“\(bad)” is not a valid k3s VM"
            e.informativeText = "Write it as project/zone/vm, for example my-project/europe-west1-b/my-vm."
            e.runModal()
            return
        }
        let path = (gcloud.stringValue.trimmingCharacters(in: .whitespacesAndNewlines) as NSString).expandingTildeInPath
        if !path.isEmpty && !FileManager.default.isExecutableFile(atPath: path) {
            let e = NSAlert()
            e.messageText = "gcloud was not found at that path"
            e.informativeText = path
            e.runModal()
            return
        }
        defaults.set(projects.stringValue.trimmingCharacters(in: .whitespacesAndNewlines), forKey: "projects")
        defaults.set(vms.joined(separator: ","), forKey: "k3s")
        defaults.set(path, forKey: "gcloud")
        restartServer()
    }

    private func buildMenu() {
        let bar = NSMenu()
        func menu(_ title: String, _ items: [NSMenuItem]) -> NSMenu {
            let m = NSMenu(title: title)
            items.forEach(m.addItem)
            let top = NSMenuItem()
            top.submenu = m
            bar.addItem(top)
            return m
        }
        func item(_ t: String, _ sel: Selector, _ key: String = "", _ mods: NSEvent.ModifierFlags = .command) -> NSMenuItem {
            let i = NSMenuItem(title: t, action: sel, keyEquivalent: key)
            i.keyEquivalentModifierMask = mods
            return i
        }
        _ = menu("Clustoscope K3s", [
            item("About Clustoscope K3s", #selector(NSApplication.orderFrontStandardAboutPanel(_:))),
            .separator(),
            item("Settings…", #selector(showSettings), ","),
            item("Demo Mode", #selector(toggleDemo)),
            .separator(),
            item("Hide Clustoscope K3s", #selector(NSApplication.hide(_:)), "h"),
            item("Hide Others", #selector(NSApplication.hideOtherApplications(_:)), "h", [.command, .option]),
            .separator(),
            item("Quit Clustoscope K3s", #selector(NSApplication.terminate(_:)), "q"),
        ])
        _ = menu("Edit", [
            item("Undo", Selector(("undo:")), "z"),
            item("Redo", Selector(("redo:")), "z", [.command, .shift]),
            .separator(),
            item("Cut", #selector(NSText.cut(_:)), "x"),
            item("Copy", #selector(NSText.copy(_:)), "c"),
            item("Paste", #selector(NSText.paste(_:)), "v"),
            item("Select All", #selector(NSText.selectAll(_:)), "a"),
        ])
        _ = menu("View", [
            item("Reload", #selector(reloadPage), "r"),
            .separator(),
            item("Actual Size", #selector(zoomReset), "0"),
            item("Zoom In", #selector(zoomIn), "="),
            item("Zoom Out", #selector(zoomOut), "-"),
        ])
        NSApp.windowsMenu = menu("Window", [
            item("Close", #selector(NSWindow.performClose(_:)), "w"),
            item("Minimize", #selector(NSWindow.performMiniaturize(_:)), "m"),
            item("Show Main Window", #selector(showWindow), "1"),
        ])
        NSApp.helpMenu = menu("Help", [item("Show Log", #selector(showLog))])
        NSApp.mainMenu = bar
    }
}

let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.setActivationPolicy(.regular)
app.run()
