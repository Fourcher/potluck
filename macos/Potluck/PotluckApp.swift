import AppKit
import ServiceManagement
import SwiftUI
import UserNotifications
import WebKit

@main
struct PotluckApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var delegate

    var body: some Scene {
        MenuBarExtra {
            MenuContent().environment(delegate.engine).environment(delegate.updater)
        } label: {
            MenuIcon().environment(delegate.engine)
        }
        .menuBarExtraStyle(.window)

        Window("Welcome to Potluck", id: "welcome") {
            WelcomeView().environment(delegate.engine).environment(delegate.helper)
        }
        .windowResizability(.contentSize)

        Window("Ask Potluck", id: "helper") {
            HelperView().environment(delegate.helper)
        }
        .defaultSize(width: 560, height: 640)

        Window("Potluck", id: "chat") {
            WebView(url: PotluckEngine.chatURL, running: delegate.engine.running).frame(minWidth: 720, minHeight: 520)
        }
        .defaultSize(width: 1100, height: 780)

        Window("Potluck control panel", id: "panel") {
            WebView(url: PotluckEngine.panelURL, running: delegate.engine.running).frame(minWidth: 720, minHeight: 520)
        }
        .defaultSize(width: 1100, height: 820)

        Settings {
            SettingsView().environment(delegate.engine).environment(delegate.updater)
        }
    }
}

/// Starts Potluck when the app opens, and answers task questions from notifications.
@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate, UNUserNotificationCenterDelegate {
    let engine = PotluckEngine()
    let updater = Updater()
    let helper = HelperChat()
    var openChatRequested: (() -> Void)?
    private var terminating = false

    func applicationDidFinishLaunching(_ n: Notification) {
        NotificationCenter.default.addObserver(forName: NSWindow.willCloseNotification, object: nil, queue: .main) { note in
            let closingID = (note.object as? NSWindow).map(ObjectIdentifier.init)
            Task { @MainActor in
                try? await Task.sleep(for: .milliseconds(150))
                let visible = NSApp.windows.contains { w in
                    ObjectIdentifier(w) != closingID && w.isVisible && w.canBecomeMain && !(w is NSPanel)
                }
                if !visible {
                    NSApp.setActivationPolicy(.accessory)
                }
            }
        }
        MoveToApplications.offerIfNeeded()
        let center = UNUserNotificationCenter.current()
        center.delegate = self
        let yes = UNNotificationAction(identifier: "YES", title: "Yes")
        let no = UNNotificationAction(identifier: "NO", title: "No", options: [.destructive])
        let reply = UNTextInputNotificationAction(identifier: "REPLY", title: "Reply…", options: [], textInputButtonTitle: "Send", textInputPlaceholder: "Your answer")
        center.setNotificationCategories([UNNotificationCategory(identifier: "POTLUCK_QUESTION", actions: [yes, no, reply], intentIdentifiers: [])])
        center.requestAuthorization(options: [.alert, .sound, .badge]) { _, _ in }
        Task { @MainActor in
            engine.onNewQuestion = { q in
                let c = UNMutableNotificationContent()
                c.title = "Potluck needs you"
                c.body = q.title + ((q.detail ?? "").isEmpty || q.kind == "plan" ? "" : "\n" + String((q.detail ?? "").prefix(180)))
                c.categoryIdentifier = "POTLUCK_QUESTION"
                c.sound = .default
                c.userInfo = ["session": q.session, "question": q.id]
                center.add(UNNotificationRequest(identifier: q.id, content: c, trigger: nil))
            }
            engine.begin()
            updater.beforeRestart = { [engine] in await engine.shutDown() }
            updater.checkSoon()
        }
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ app: NSApplication) -> Bool { false } // the menu bar item stays

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        if terminating || !engine.running { return .terminateNow }
        terminating = true
        Task { @MainActor in
            await engine.shutDown()
            sender.reply(toApplicationShouldTerminate: true)
        }
        return .terminateLater
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent n: UNNotification) async -> UNNotificationPresentationOptions {
        [.banner, .sound, .list]
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive r: UNNotificationResponse) async {
        let info = r.notification.request.content.userInfo
        guard let s = info["session"] as? String, let q = info["question"] as? String else { return }
        let answer: String? = switch r.actionIdentifier {
        case "YES": "yes"
        case "NO": "no"
        case "REPLY": (r as? UNTextInputNotificationResponse)?.userText
        default: nil
        }
        await handleNotificationResponse(session: s, question: q, answer: answer)
    }

    private func handleNotificationResponse(session: String, question: String, answer: String?) async {
        if let a = answer, !a.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            await engine.answer(session: session, question: question, text: a)
        } else {
            openChatRequested?()
            NSApp.activate()
        }
    }
}

// MARK: - menu bar

struct MenuIcon: View {
    @Environment(PotluckEngine.self) private var engine
    @Environment(\.openWindow) private var openWindow
    @State private var welcomed = false
    var body: some View {
        icon
            // The first time (or while nothing is set up yet) the welcome window opens by itself,
            // so a new person never faces just an icon in the menu bar.
            .onChange(of: engine.checked) { _, ok in
                guard ok, !welcomed else { return }
                welcomed = true
                if engine.role.isEmpty || (engine.role != "helper" && !engine.hasModel) || !UserDefaults.standard.bool(forKey: "welcomed") {
                    NSApp.setActivationPolicy(.regular)
                    openWindow(id: "welcome")
                    NSApp.activate()
                }
            }
            .onAppear {
                if let del = NSApp.delegate as? AppDelegate {
                    del.openChatRequested = {
                        NSApp.setActivationPolicy(.regular)
                        openWindow(id: "chat")
                        NSApp.activate()
                    }
                }
            }
    }

    @ViewBuilder private var icon: some View {
        // Three dots in a circle; filled while a model runs, with a badge when a task waits.
        let symbol = engine.waiting.isEmpty ? (engine.phase == "running" ? "circle.grid.cross.fill" : "circle.grid.cross") : "exclamationmark.circle.fill"
        Image(systemName: symbol)
            .symbolRenderingMode(.hierarchical)
            .accessibilityLabel(engine.waiting.isEmpty ? "Potluck" : "Potluck: a task is waiting for you")
    }
}

struct MenuQuestionRow: View {
    let q: PotluckEngine.Question
    let onAnswer: (String) -> Void
    @State private var reply = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(q.title).font(.callout)
            if let d = q.detail, !d.isEmpty {
                Text(d).font(.caption.monospaced()).lineLimit(6).foregroundStyle(.secondary)
            }
            HStack {
                Button("Yes") { onAnswer("yes") }
                Button("No") { onAnswer("no") }
                TextField("Or your answer", text: $reply).onSubmit {
                    let r = reply.trimmingCharacters(in: .whitespacesAndNewlines)
                    guard !r.isEmpty else { return }
                    reply = ""
                    onAnswer(r)
                }
            }
        }
    }
}

struct MenuContent: View {
    @Environment(PotluckEngine.self) private var engine
    @Environment(Updater.self) private var updater
    @Environment(\.openWindow) private var openWindow
    @Environment(\.openSettings) private var openSettings

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: 8) {
                Circle().fill(dotColor).frame(width: 9, height: 9)
                VStack(alignment: .leading, spacing: 1) {
                    Text(headline).font(.headline).lineLimit(2)
                    Text(subline).font(.caption).foregroundStyle(.secondary).lineLimit(3)
                }
            }
            if !engine.problem.isEmpty {
                Text(engine.problem).font(.caption).foregroundStyle(.red)
            }

            if !engine.waiting.isEmpty {
                Divider()
                Text(engine.waiting.count == 1 ? "A task is waiting for you" : "\(engine.waiting.count) tasks are waiting for you")
                    .font(.subheadline.weight(.semibold)).foregroundStyle(.orange)
                ForEach(engine.waiting.prefix(3)) { q in
                    MenuQuestionRow(q: q) { ans in Task { await engine.answer(q, ans) } }
                }
            }

            if !engine.computers.isEmpty {
                Divider()
                ForEach(Array(engine.computers.enumerated()), id: \.offset) { _, c in
                    HStack {
                        Circle().fill(c.online ? .green : .gray).frame(width: 6, height: 6)
                        Text(c.name).font(.caption)
                        Spacer()
                        Text(c.role == "head" ? "runs the model" : c.role == "worker" ? "holds part of it" : c.online ? "connected" : "offline")
                            .font(.caption).foregroundStyle(.secondary)
                    }
                }
            }

            Divider()
            if engine.role != "helper" {
                Button { open("helper") } label: { Label("Ask Potluck…", systemImage: "sparkles") }
                Button { open("chat") } label: { Label("Open chat", systemImage: "bubble.left.and.bubble.right") }
            }
            Button { open("panel") } label: { Label("Control panel", systemImage: "slider.horizontal.3") }
            if engine.running {
                if engine.role != "helper" {
                    if engine.phase == "running" {
                        Button { Task { await engine.sleepModel() } } label: { Label("Sleep model (free memory)", systemImage: "moon.zzz") }
                    }
                    if !engine.localModels.isEmpty {
                        Menu {
                            ForEach(engine.localModels) { m in
                                Button {
                                    Task { await engine.switchModel(m) }
                                } label: {
                                    let gb = String(format: "%.1f GB", Double(m.size) / 1_000_000_000)
                                    let label = "\(m.title.isEmpty ? m.file : m.title) (\(gb))"
                                    if m.running {
                                        Label(label, systemImage: "checkmark")
                                    } else {
                                        Text(label)
                                    }
                                }
                                .disabled(m.running || engine.switchingModel)
                            }
                        } label: {
                            Label(engine.switchingModel ? "Switching model…" : "Switch model", systemImage: "arrow.left.arrow.right")
                        }
                    }
                    if engine.phase == "running" || engine.phase == "starting" {
                        Button { Task { await engine.stopModel() } } label: { Label("Stop the model", systemImage: "stop.circle") }
                    } else if !engine.modelTitle.isEmpty {
                        Button { Task { await engine.startModel() } } label: { Label("Load \(engine.modelTitle)", systemImage: "play.circle") }
                    }
                }
                Button { Task { await engine.shutDown() } } label: { Label("Pause Potluck", systemImage: "pause.circle") }
            } else {
                Button { Task { await engine.ensureRunning() } } label: { Label("Start Potluck", systemImage: "play.circle.fill") }
            }
            if let u = updater.available {
                Button { Task { await updater.install() } } label: { Label(updater.busy ? "Updating…" : "Update to \(u)", systemImage: "arrow.down.circle") }
                    .disabled(updater.busy)
            } else {
                Button { Task { await updater.check(force: true) } } label: { Label(updater.busy ? "Checking for updates…" : "Check for updates", systemImage: "arrow.triangle.2.circlepath") }
                    .disabled(updater.busy)
            }
            if !updater.note.isEmpty {
                Text(updater.note).font(.caption).foregroundStyle(.secondary).lineLimit(3)
            }
            Divider()
            HStack {
                Button("Settings…") { NSApp.setActivationPolicy(.regular); NSApp.activate(); openSettings() }
                Spacer()
                Button("Quit") { NSApp.terminate(nil) }
            }
            .buttonStyle(.borderless)
        }
        .buttonStyle(.borderless)
        .padding(14)
        .frame(width: 320)
        .task { await engine.loadModels() }
    }

    private func open(_ id: String) {
        NSApp.setActivationPolicy(.regular) // a Dock icon while a window is open
        openWindow(id: id)
        NSApp.activate()
    }

    private var dotColor: Color {
        if !engine.running { return .gray }
        if engine.role == "helper" {
            switch engine.linkPhase {
            case "connected": return .green
            case "pairing": return .orange
            default: return .gray
            }
        }
        switch engine.phase {
        case "running": return .green
        case "starting", "stopping": return .orange
        case "error": return .red
        case "resting": return .green.opacity(0.4)
        default: return .gray
        }
    }

    private var headline: String {
        if !engine.running { return "Potluck is not running" }
        if engine.role == "helper" {
            switch engine.linkPhase {
            case "connected": return engine.mainName.isEmpty ? "Lending to main computer" : "Lending to \(engine.mainName)"
            case "pairing": return engine.pairCode.isEmpty ? "Waiting for approval" : "Pair code: \(engine.pairCode)"
            default: return "Looking for main computer…"
            }
        }
        switch engine.phase {
        case "running", "resting", "starting": return engine.modelTitle.isEmpty ? "Potluck" : engine.modelTitle
        case "error": return "The model stopped"
        default: return "No model is running"
        }
    }

    private var subline: String {
        if !engine.running { return "Start it to use your models here and from your phone." }
        if engine.role == "helper" {
            if !engine.linkNote.isEmpty { return engine.linkNote }
            return engine.linkPhase == "connected" ? "Connected and ready to help." : "Open Potluck on your main computer."
        }
        let onlineHelpers = engine.computers.filter { $0.online }.count
        let helperTag = engine.computers.count > 1 ? " · \(onlineHelpers)/\(engine.computers.count) online" : ""
        switch engine.phase {
        case "running": return (engine.tps > 0 ? String(format: "Running · %.1f tok/s", engine.tps) : "Running") + helperTag
        case "resting": return "Resting to free memory · wakes on next message" + helperTag
        case "starting": return (engine.stepText.isEmpty ? "Loading…" : engine.stepText + "…")
        case "stopping": return "Stopping…"
        case "error": return engine.errorText
        default: return "Choose one in the control panel." + helperTag
        }
    }
}

// MARK: - settings

struct SettingsView: View {
    @Environment(PotluckEngine.self) private var engine
    @Environment(Updater.self) private var updater
    @State private var atLogin = SMAppService.mainApp.status == .enabled
    @State private var loginStatus = SMAppService.mainApp.status
    @State private var loginErr = ""
    @State private var dataDir = ""
    @State private var dataDirChanged = false

    private var loginBinding: Binding<Bool> {
        Binding(
            get: { atLogin },
            set: { on in
                do {
                    if on { try SMAppService.mainApp.register() } else { try SMAppService.mainApp.unregister() }
                    loginStatus = SMAppService.mainApp.status
                    atLogin = loginStatus == .enabled
                    loginErr = ""
                } catch {
                    loginStatus = SMAppService.mainApp.status
                    atLogin = loginStatus == .enabled
                    loginErr = error.localizedDescription
                }
            }
        )
    }

    var body: some View {
        Form {
            Toggle("Open Potluck when I log in", isOn: loginBinding)
            if loginStatus == .requiresApproval {
                HStack {
                    Text("macOS requires approval in Login Items before Potluck can start at login.")
                        .font(.caption).foregroundStyle(.orange)
                    Button("Open Login Items…") { SMAppService.openSystemSettingsLoginItems() }
                }
            }
            if !loginErr.isEmpty { Text(loginErr).font(.caption).foregroundStyle(.red) }
            LabeledContent("Data folder") {
                HStack {
                    Text(dataDir).font(.caption).lineLimit(1).truncationMode(.middle)
                    Button("Change…") {
                        let p = NSOpenPanel()
                        p.canChooseDirectories = true
                        p.canChooseFiles = false
                        p.canCreateDirectories = true
                        if p.runModal() == .OK, let u = p.url {
                            engine.dataDir = u.path
                            dataDir = u.path
                            dataDirChanged = true
                        }
                    }
                    if dataDirChanged {
                        Button("Restart Potluck") {
                            dataDirChanged = false
                            Task {
                                await engine.shutDown()
                                await engine.ensureRunning()
                            }
                        }
                    }
                }
            }
            Text("Where Potluck keeps its settings, logs and downloaded models. Takes effect the next time Potluck starts.")
                .font(.caption).foregroundStyle(.secondary)
            LabeledContent("Version") {
                HStack {
                    Text(Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "?")
                    Button(updater.busy ? "Checking…" : "Check for updates") { Task { await updater.check(force: true) } }.disabled(updater.busy)
                }
            }
            if !updater.note.isEmpty { Text(updater.note).font(.caption).foregroundStyle(.secondary) }
        }
        .formStyle(.grouped)
        .frame(width: 480)
        .onAppear {
            loginStatus = SMAppService.mainApp.status
            atLogin = loginStatus == .enabled
            dataDir = engine.dataDir
        }
    }
}

// MARK: - native windows around Potluck's pages

struct WebView: NSViewRepresentable {
    let url: URL
    let running: Bool
    func makeNSView(context: Context) -> WKWebView {
        let conf = WKWebViewConfiguration()
        conf.preferences.setValue(true, forKey: "developerExtrasEnabled")
        let v = WKWebView(frame: .zero, configuration: conf)
        v.setValue(false, forKey: "drawsBackground")
        v.navigationDelegate = context.coordinator
        v.uiDelegate = context.coordinator
        context.coordinator.wasRunning = running
        context.coordinator.targetURL = url
        v.load(URLRequest(url: url))
        return v
    }
    func updateNSView(_ v: WKWebView, context: Context) {
        context.coordinator.targetURL = url
        if running && !context.coordinator.wasRunning {
            v.load(URLRequest(url: url))
        }
        context.coordinator.wasRunning = running
    }
    func makeCoordinator() -> Coordinator { Coordinator() }

    final class Coordinator: NSObject, WKNavigationDelegate, WKUIDelegate, WKDownloadDelegate {
        var wasRunning = false
        var targetURL: URL?
        private var pendingDownloads: [ObjectIdentifier: (tmp: URL, dest: URL)] = [:]
        private static let potluckPorts: Set<Int> = [7716, 7720]

        func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
            let ns = error as NSError
            if ns.domain == NSURLErrorDomain && ns.code == NSURLErrorCancelled { return }
            let retryURL = targetURL ?? webView.url
            Task { @MainActor [weak webView] in
                try? await Task.sleep(for: .milliseconds(1500))
                if let u = retryURL, let w = webView { w.load(URLRequest(url: u)) }
            }
        }

        private func isPotluckOrigin(_ u: URL) -> Bool {
            guard let host = u.host?.lowercased(), host == "127.0.0.1" || host == "localhost" else { return false }
            guard let port = u.port else { return false }
            return Self.potluckPorts.contains(port)
        }

        /// Only web and mail links go to the system: a file:// link to a program or an app in
        /// a page the model wrote would otherwise start it with one click.
        private func openOutside(_ u: URL) {
            if ["http", "https", "mailto"].contains(u.scheme?.lowercased() ?? "") { NSWorkspace.shared.open(u) }
        }
        // Links to other sites open in the person's browser; only Potluck's own local ports stay here.
        // Saving a file (Export all chats, Export as Markdown) is a download, kept here.
        func webView(_ w: WKWebView, decidePolicyFor a: WKNavigationAction) async -> WKNavigationActionPolicy {
            if a.shouldPerformDownload || ["blob", "data"].contains(a.request.url?.scheme ?? "") && a.navigationType == .linkActivated {
                return .download
            }
            if let u = a.request.url {
                let scheme = u.scheme?.lowercased() ?? ""
                if a.targetFrame?.isMainFrame == true {
                    if !isPotluckOrigin(u) {
                        if a.navigationType == .linkActivated { openOutside(u) }
                        return .cancel
                    }
                } else if scheme != "about" && scheme != "blob" && scheme != "data" && !isPotluckOrigin(u) {
                    if a.navigationType == .linkActivated { openOutside(u) }
                    return .cancel
                }
            }
            return .allow
        }
        func webView(_ w: WKWebView, createWebViewWith c: WKWebViewConfiguration, for a: WKNavigationAction, windowFeatures f: WKWindowFeatures) -> WKWebView? {
            if let u = a.request.url { openOutside(u) }
            return nil
        }
        func webView(_ w: WKWebView, navigationAction a: WKNavigationAction, didBecome d: WKDownload) { d.delegate = self }
        func webView(_ w: WKWebView, navigationResponse r: WKNavigationResponse, didBecome d: WKDownload) { d.delegate = self }
        /// Downloads to a temporary file first so an existing file is never lost if a download fails.
        func download(_ d: WKDownload, decideDestinationUsing r: URLResponse, suggestedFilename name: String) async -> URL? {
            let panel = NSSavePanel()
            panel.nameFieldStringValue = name
            panel.canCreateDirectories = true
            guard panel.runModal() == .OK, let dest = panel.url else { return nil }
            let tmp = FileManager.default.temporaryDirectory.appendingPathComponent("potluck-dl-\(UUID().uuidString)-\(dest.lastPathComponent)")
            pendingDownloads[ObjectIdentifier(d)] = (tmp: tmp, dest: dest)
            return tmp
        }
        func downloadDidFinish(_ d: WKDownload) {
            guard let pair = pendingDownloads.removeValue(forKey: ObjectIdentifier(d)) else { return }
            let fm = FileManager.default
            if fm.fileExists(atPath: pair.dest.path) {
                _ = try? fm.replaceItemAt(pair.dest, withItemAt: pair.tmp)
            } else {
                try? fm.moveItem(at: pair.tmp, to: pair.dest)
            }
        }
        func download(_ d: WKDownload, didFailWithError error: Error, resumeData: Data?) {
            if let pair = pendingDownloads.removeValue(forKey: ObjectIdentifier(d)) {
                try? FileManager.default.removeItem(at: pair.tmp)
            }
        }
        // File and folder choosers (attachments in the chat): WebKit on the Mac shows none unless
        // the app provides it.
        func webView(_ w: WKWebView, runOpenPanelWith p: WKOpenPanelParameters, initiatedByFrame f: WKFrameInfo) async -> [URL]? {
            let panel = NSOpenPanel()
            panel.allowsMultipleSelection = p.allowsMultipleSelection
            panel.canChooseDirectories = p.allowsDirectories
            panel.canChooseFiles = true
            return panel.runModal() == .OK ? panel.urls : nil
        }
        // The microphone, for dictation in the chat: only for Potluck's own local ports.
        func webView(_ w: WKWebView, decideMediaCapturePermissionsFor o: WKSecurityOrigin, initiatedBy f: WKFrameInfo, type: WKMediaCaptureType) async -> WKPermissionDecision {
            (o.host == "127.0.0.1" || o.host == "localhost") && Self.potluckPorts.contains(o.port) && type == .microphone ? .grant : .deny
        }
        private func presentAlert(_ alert: NSAlert, on window: NSWindow?) async -> NSApplication.ModalResponse {
            guard let window else { return alert.runModal() }
            return await withCheckedContinuation { cont in
                alert.beginSheetModal(for: window) { resp in cont.resume(returning: resp) }
            }
        }
        func webView(_ w: WKWebView, runJavaScriptConfirmPanelWithMessage m: String, initiatedByFrame f: WKFrameInfo) async -> Bool {
            let alert = NSAlert()
            alert.messageText = m
            alert.addButton(withTitle: "OK")
            alert.addButton(withTitle: "Cancel")
            return await presentAlert(alert, on: w.window) == .alertFirstButtonReturn
        }
        func webView(_ w: WKWebView, runJavaScriptAlertPanelWithMessage m: String, initiatedByFrame f: WKFrameInfo) async {
            let alert = NSAlert()
            alert.messageText = m
            _ = await presentAlert(alert, on: w.window)
        }
        func webView(_ w: WKWebView, runJavaScriptTextInputPanelWithPrompt p: String, defaultText d: String?, initiatedByFrame f: WKFrameInfo) async -> String? {
            let alert = NSAlert()
            alert.messageText = p
            let field = NSTextField(frame: NSRect(x: 0, y: 0, width: 300, height: 24))
            field.stringValue = d ?? ""
            alert.accessoryView = field
            alert.addButton(withTitle: "OK")
            alert.addButton(withTitle: "Cancel")
            return await presentAlert(alert, on: w.window) == .alertFirstButtonReturn ? field.stringValue : nil
        }
    }
}
