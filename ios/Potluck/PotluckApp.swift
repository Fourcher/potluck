import SwiftUI

@main
struct PotluckApp: App {
    @UIApplicationDelegateAdaptor(AppDelegate.self) private var delegate
    /// Made by the app delegate at launch: an answer tapped on an alert while the app was not
    /// running starts the app in the background with no window, and must still reach it.
    private var model: AppModel { delegate.model }
    @Environment(\.scenePhase) private var phase
    @State private var pendingPair: PairingCode?
    @State private var pairError: String?
    @State private var alertsRequested = false

    var body: some Scene {
        WindowGroup {
            RootView()
                .environment(model)
                #if DEBUG
                // For App Store screenshots: -demo opens the demo, -demoAsk also asks a question.
                .task {
                    let args = ProcessInfo.processInfo.arguments
                    if args.contains("-demo") || args.contains("-demoAsk") { model.startDemo() }
                    if args.contains("-demoAsk") {
                        try? await Task.sleep(for: .seconds(1))
                        model.send("How do I connect my computer?", attachments: [])
                    }
                }
                #endif
                .tint(Color.accentColor)
                .onOpenURL { url in
                    // A pairing link opened from the Camera app or another app.
                    guard let code = PairingCode(link: url.absoluteString) else { return }
                    if model.computer != nil && !model.isDemo && !model.notPaired {
                        pendingPair = code
                    } else {
                        Task { await runPair(code) }
                    }
                }
                .alert("Switch paired computer?", isPresented: Binding(get: { pendingPair != nil }, set: { if !$0 { pendingPair = nil } }), presenting: pendingPair) { code in
                    Button("Pair with \(code.name)") { Task { await runPair(code) } }
                    Button("Cancel", role: .cancel) { pendingPair = nil }
                } message: { code in
                    Text("Replace \(model.computer?.name ?? "your current computer") with \(code.name)? Your chats stay on this phone.")
                }
                .alert("Could not pair", isPresented: Binding(get: { pairError != nil }, set: { if !$0 { pairError = nil } })) {
                    Button("OK", role: .cancel) { pairError = nil }
                } message: {
                    Text(pairError ?? "")
                }
        }
        .onChange(of: phase) { _, p in
            if p == .active {
                model.ensureComputerLoaded()
                model.ensureChatsLoaded()
                if model.computer != nil {
                    model.startPolling()
                    if !model.isDemo && !alertsRequested {
                        alertsRequested = true
                        delegate.enableAlerts()
                    }
                }
            }
            if p == .background { model.stopPolling(); model.saveNow() }
        }
        // Right after pairing the app is already in the foreground, so ask for alerts then too.
        .onChange(of: model.computer != nil) { _, paired in
            if paired, !model.isDemo, !alertsRequested {
                alertsRequested = true
                delegate.enableAlerts()
            }
        }
    }

    @MainActor
    private func runPair(_ code: PairingCode) async {
        pendingPair = nil
        do {
            try await model.pair(code)
        } catch {
            pairError = error.localizedDescription
        }
    }
}

struct RootView: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        if model.computer == nil || model.notPaired {
            PairView()
        } else {
            NavigationStack { ChatView() }
                .task { model.startPolling() }
        }
    }
}
