import SwiftUI
import UIKit
import UserNotifications

/// What tasks running in Potluck are waiting on. Each can be answered with Yes, No, or your own
/// words: here, or straight from the notification without opening the app.
struct QuestionsBanner: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        if !model.questions.isEmpty {
            VStack(alignment: .leading, spacing: 10) {
                Label(model.questions.count == 1 ? "A task is waiting for you" : "\(model.questions.count) tasks are waiting for you", systemImage: "hand.raised.fill")
                    .font(.subheadline.weight(.semibold))
                    .foregroundStyle(Color.accentColor)
                ForEach(model.questions) { q in QuestionCard(question: q) }
            }
            .padding(12)
            .background(Color.accentColor.opacity(0.08))
        }
    }
}

struct QuestionCard: View {
    @Environment(AppModel.self) private var model
    let question: TaskQuestion
    var onAnswered: (() -> Void)? = nil
    @State private var reply = ""
    @State private var busy = false
    @State private var error: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if let t = question.task, !t.isEmpty {
                Text(t).font(.caption).foregroundStyle(.secondary).lineLimit(1)
            }
            Text(question.title).font(.body.weight(.medium))
            if let d = question.detail, !d.isEmpty {
                ScrollView { Text(d).font(.caption.monospaced()).frame(maxWidth: .infinity, alignment: .leading).textSelection(.enabled) }
                    .frame(maxHeight: 140)
                    .padding(8)
                    .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 8))
            }
            HStack {
                Button { send("yes") } label: { Text("Yes").frame(maxWidth: .infinity) }
                    .buttonStyle(.borderedProminent)
                Button { send("no") } label: { Text("No").frame(maxWidth: .infinity) }
                    .buttonStyle(.bordered)
                    .tint(.secondary)
            }
            .disabled(busy)
            if question.kind != "ask" && question.kind != "plan" {
                Button { send("always") } label: { Text("Always in this task").frame(maxWidth: .infinity) }
                    .buttonStyle(.bordered)
                    .font(.footnote)
                    .disabled(busy)
            }
            HStack {
                TextField("Or answer in your own words", text: $reply, axis: .vertical)
                    .lineLimit(1...4)
                    .textFieldStyle(.roundedBorder)
                    .submitLabel(.send)
                    .onSubmit {
                        let t = reply.trimmingCharacters(in: .whitespacesAndNewlines)
                        if !t.isEmpty { reply = ""; send(t) }
                    }
                let trimmed = reply.trimmingCharacters(in: .whitespacesAndNewlines)
                if !trimmed.isEmpty {
                    Button("Send") { reply = ""; send(trimmed) }.disabled(busy)
                }
            }
            if let error { Text(error).font(.caption).foregroundStyle(.red) }
        }
        .padding(12)
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 12))
    }

    private func send(_ text: String) {
        busy = true
        error = nil
        Task {
            do {
                try await model.answer(question, text)
                onAnswered?()
            } catch { self.error = error.localizedDescription }
            busy = false
        }
    }
}

/// Notifications: asks once for permission, registers for Apple's push alerts, and answers from
/// the alert's own buttons (Yes, No, Reply) without opening the app.
@MainActor
final class AppDelegate: NSObject, UIApplicationDelegate, UNUserNotificationCenterDelegate {
    let model = AppModel()

    nonisolated static let category = "POTLUCK_QUESTION"
    nonisolated static let doneCategory = "POTLUCK_DONE"

    func application(_ app: UIApplication, didFinishLaunchingWithOptions opts: [UIApplication.LaunchOptionsKey: Any]? = nil) -> Bool {
        let center = UNUserNotificationCenter.current()
        center.delegate = self
        let yes = UNNotificationAction(identifier: "YES", title: "Yes", options: [])
        let always = UNNotificationAction(identifier: "ALWAYS", title: "Always in this task", options: [])
        let no = UNNotificationAction(identifier: "NO", title: "No", options: [.destructive])
        let reply = UNTextInputNotificationAction(identifier: "REPLY", title: "Reply…", options: [], textInputButtonTitle: "Send", textInputPlaceholder: "Your answer")
        let followUp = UNTextInputNotificationAction(identifier: "FOLLOWUP", title: "Follow up…", options: [], textInputButtonTitle: "Send", textInputPlaceholder: "Tell the task what to do next")
        let qCat = UNNotificationCategory(identifier: Self.category, actions: [yes, always, no, reply], intentIdentifiers: [], options: [])
        let dCat = UNNotificationCategory(identifier: Self.doneCategory, actions: [followUp], intentIdentifiers: [], options: [])
        center.setNotificationCategories([qCat, dCat])
        return true
    }

    /// Called once the phone is paired: ask to show alerts and register for them.
    func enableAlerts() {
        UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound, .badge]) { ok, _ in
            guard ok else { return }
            DispatchQueue.main.async { UIApplication.shared.registerForRemoteNotifications() }
        }
    }

    func application(_ app: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken token: Data) {
        let hex = token.map { String(format: "%02x", $0) }.joined()
        Task { @MainActor in self.model.registerPush(token: hex) }
    }

    func application(_ app: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: Error) {
        // Without push (no push key in Potluck, or a build without the push capability) the app
        // still shows waiting questions whenever it is open.
    }

    // An alert arrives while the app is open: show it anyway and refresh the list.
    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent n: UNNotification) async -> UNNotificationPresentationOptions {
        await MainActor.run { model.refreshNow() }
        return [.banner, .sound, .list]
    }

    // A button on the alert was pressed (or the alert itself).
    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse) async {
        let info = response.notification.request.content.userInfo
        let cat = response.notification.request.content.categoryIdentifier
        if cat == Self.doneCategory, let session = info["session"] as? String {
            if response.actionIdentifier == "FOLLOWUP",
               let text = (response as? UNTextInputNotificationResponse)?.userText.trimmingCharacters(in: .whitespacesAndNewlines),
               !text.isEmpty {
                let c = await MainActor.run { model.client }
                try? await c?.taskMessage(session, text)
            }
            await MainActor.run {
                model.openTaskID = session
                model.refreshNow()
            }
            return
        }
        guard let session = info["session"] as? String, let question = info["question"] as? String else { return }
        var answer: String?
        switch response.actionIdentifier {
        case "YES": answer = "yes"
        case "ALWAYS": answer = "always"
        case "NO": answer = "no"
        case "REPLY": answer = (response as? UNTextInputNotificationResponse)?.userText
        default: break // the alert itself: the app opens on the list
        }
        if let a = answer, !a.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            let sent = await MainActor.run { model }.answer(session: session, question: question, text: a)
            if !sent, let again = response.notification.request.content.mutableCopy() as? UNMutableNotificationContent {
                // Never lose an answer quietly: show the question again, saying why.
                again.subtitle = "Your answer didn't reach your computer. Try again."
                try? await center.add(UNNotificationRequest(identifier: UUID().uuidString, content: again, trigger: nil))
            }
        } else {
            await MainActor.run { model.refreshNow() }
        }
    }
}
