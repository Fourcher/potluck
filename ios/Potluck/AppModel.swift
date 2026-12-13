import Foundation
import Network
import Observation
import SwiftUI
import UIKit

struct Attachment: Codable, Equatable, Identifiable {
    var id = UUID()
    var name: String
    var text: String
    var imageDataURL: String? = nil
    var isImage: Bool { imageDataURL != nil }
}

struct Message: Codable, Equatable, Identifiable {
    var id = UUID()
    var role: String // user | assistant
    var content: String = ""
    var reasoning: String = ""
    var attachments: [Attachment] = []
    var stats: Stats?
    var error: String?
    var date = Date()
}

struct Conversation: Codable, Equatable, Identifiable {
    var id = UUID()
    var title: String = ""
    var messages: [Message] = []
    var updated = Date()

    var displayTitle: String { title.isEmpty ? "New chat" : title }
}

enum Link: Equatable {
    case connecting
    case connected
    case offline(String)
}

@MainActor
@Observable
final class AppModel {
    // Pairing
    private(set) var computer: Computer?
    private(set) var client: PotluckClient?
    var fullOwner = false
    var link: Link = .connecting
    var notPaired = false

    // What the computer is doing
    var state: ServerState?
    /// Questions tasks are waiting on (Potluck's sessions), refreshed with the status.
    var questions: [TaskQuestion] = []
    var models: [ModelEntry] = []
    /// Optional model ID when chatting with a Crew member or external AI setup (e.g. "crew:..." or "ext:...").
    var selectedModelID: String?
    var selectedModelTitle: String?
    /// Pending task ID to open when the user taps a POTLUCK_DONE notification.
    var openTaskID: String?

    // Chats, kept on this phone only
    var chats: [Conversation] = []
    var currentID: UUID?
    var streaming: UUID? // the chat whose answer is being written
    var think: Bool { didSet { UserDefaults.standard.set(think, forKey: "think") } }

    private var sendTask: Task<Void, Never>?
    private var pollTask: Task<Void, Never>?
    private var saveTask: Task<Void, Never>?
    private var pathMonitor: NWPathMonitor?
    private var lastPathKey: String = ""
    private var pendingPushToken: String?
    private var registeredPushToken: String?

    init() {
        think = UserDefaults.standard.bool(forKey: "think")
        loadSavedComputer()
        loadChats()
    }

    private func loadSavedComputer() {
        guard computer == nil,
              let d = UserDefaults.standard.data(forKey: "computer"),
              let c = try? JSONDecoder().decode(Computer.self, from: d),
              let key = Keychain.load(account: c.id) else { return }
        computer = c
        client = PotluckClient(computer: c, key: key)
    }

    /// Re-checks Keychain when returning to foreground (handles pre-unlock background launch).
    func ensureComputerLoaded() {
        if computer == nil {
            loadSavedComputer()
        }
    }

    var current: Conversation? {
        get { chats.first { $0.id == currentID } }
    }

    // MARK: pairing

    func pair(_ code: PairingCode, phoneName: String? = nil) async throws {
        let trimmed = (phoneName ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let saved = UserDefaults.standard.string(forKey: "phoneName")?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let chosen = !trimmed.isEmpty ? trimmed : (!saved.isEmpty ? saved : UIDevice.current.name)
        if !trimmed.isEmpty {
            UserDefaults.standard.set(trimmed, forKey: "phoneName")
        }
        let (c, key) = try await PotluckClient.pair(code, phoneName: chosen)
        try Keychain.save(key, account: c.id)
        if let old = computer, old.id != c.id { Keychain.delete(account: old.id) }
        UserDefaults.standard.set(try JSONEncoder().encode(c), forKey: "computer")
        client?.close()
        computer = c
        client = PotluckClient(computer: c, key: key)
        notPaired = false
        selectedModelID = nil
        selectedModelTitle = nil
        registeredPushToken = nil
        link = .connecting
        startPolling()
        if let tok = pendingPushToken { registerPush(token: tok) }
    }

    /// Try Potluck without a computer: a clearly labelled demo that explains how it works.
    func startDemo() {
        let c = Computer(name: "Demo computer", addrs: [], port: 0, fingerprint: "", id: PotluckClient.demoID)
        client?.close()
        computer = c
        client = PotluckClient(computer: c, key: "")
        notPaired = false
        selectedModelID = nil
        selectedModelTitle = nil
        link = .connecting
        startPolling()
    }

    var isDemo: Bool { computer?.id == PotluckClient.demoID }

    func forget() {
        stop()
        stopPolling()
        let oldClient = client
        if let oldClient {
            Task {
                await oldClient.unpairSelf()
                oldClient.close()
            }
        }
        if let c = computer { Keychain.delete(account: c.id) }
        UserDefaults.standard.removeObject(forKey: "computer")
        client = nil
        computer = nil
        fullOwner = false
        state = nil
        questions = []
        models = []
        notPaired = false
        selectedModelID = nil
        selectedModelTitle = nil
        registeredPushToken = nil
    }

    // MARK: status

    /// Keeps the status fresh while the app is open: every 3 s while something changes,
    /// every 10 s otherwise. Also watches Wi-Fi / cellular / Tailscale path switches so the app
    /// fails over to the right address immediately instead of waiting for a poll timeout.
    func startPolling() {
        if pathMonitor == nil && !isDemo {
            let monitor = NWPathMonitor()
            monitor.pathUpdateHandler = { [weak self] path in
                let ifaces = path.availableInterfaces.map { "\($0.type.hashValue):\($0.name)" }.sorted().joined(separator: ",")
                let key = "\(path.status == .satisfied)|\(ifaces)"
                Task { @MainActor [weak self] in
                    guard let self, self.client != nil, !self.isDemo else { return }
                    let changed = !self.lastPathKey.isEmpty && self.lastPathKey != key
                    self.lastPathKey = key
                    if changed && path.status == .satisfied {
                        self.client?.addr = nil
                        self.startPolling()
                    }
                }
            }
            monitor.start(queue: DispatchQueue(label: "io.github.fourcher.potluck.netpath"))
            pathMonitor = monitor
        }
        pollTask?.cancel()
        pollTask = Task { [weak self] in
            var connected = false
            while !Task.isCancelled {
                guard let self, let client = self.client else { return }
                do {
                    if !connected {
                        if case .offline = self.link {} else { self.link = .connecting }
                        let hello = try await client.connect()
                        self.fullOwner = hello.fullOwner ?? false
                        connected = true
                        self.saveLastAddr()
                        if let tok = self.pendingPushToken, tok != self.registeredPushToken {
                            self.registerPush(token: tok)
                        }
                    }
                    let s = try await client.state()
                    if s != self.state { self.state = s }
                    if let q = try? await client.questions(), q != self.questions { self.questions = q }
                    self.link = .connected
                } catch PotluckError.notPaired {
                    self.notPaired = true
                    self.link = .offline(PotluckError.notPaired.localizedDescription)
                    return
                } catch is CancellationError {
                    return
                } catch {
                    connected = false
                    self.link = .offline(error.localizedDescription)
                }
                let busy = ["starting", "stopping"].contains(self.state?.phase ?? "") || self.streaming != nil
                try? await Task.sleep(for: .seconds(connected ? (busy ? 3 : 10) : 5))
            }
        }
    }

    func stopPolling() {
        pollTask?.cancel()
        pollTask = nil
        pathMonitor?.cancel()
        pathMonitor = nil
        lastPathKey = ""
    }

    /// Answers a task's question: "yes", "no", or the person's own words.
    func answer(_ q: TaskQuestion, _ text: String) async throws {
        guard let client else { return }
        try await client.answer(session: q.session, question: q.id, answer: text)
        questions.removeAll { $0.id == q.id }
    }

    /// Answers from a notification button, when the app may not even be open. The phone may
    /// just be waking up its network or moving between Wi-Fi and Tailscale, so it fails over
    /// addresses and tries a few times.
    func answer(session: String, question: String, text: String) async -> Bool {
        ensureComputerLoaded()
        guard let client else { return false }
        for wait in [0, 2, 5] {
            if wait > 0 { try? await Task.sleep(for: .seconds(wait)) }
            do {
                if client.addr == nil { _ = try await client.connect() }
                try await client.answer(session: session, question: question, answer: text)
                questions.removeAll { $0.id == question }
                return true
            } catch PotluckError.notPaired {
                notPaired = true
                return false
            } catch {
                // Fail over to another address (e.g. Tailscale) on transport failure.
                client.addr = nil
                continue
            }
        }
        return false
    }

    func registerPush(token: String) {
        pendingPushToken = token
        guard token != registeredPushToken, let client, !isDemo else { return }
        let dev = Self.pushIsDevelopment
        Task { [weak self] in
            do {
                if client.addr == nil { _ = try await client.connect() }
                try await client.registerPush(token: token, development: dev)
                self?.registeredPushToken = token
            } catch {
                // Retry once after reconnecting across addresses (Wi-Fi <-> Tailscale).
                client.addr = nil
                if (try? await client.connect()) != nil,
                   (try? await client.registerPush(token: token, development: dev)) != nil {
                    self?.registeredPushToken = token
                }
            }
        }
    }

    /// Which Apple push server this copy of the app talks to. It follows how the app was signed
    /// (Xcode/development profile = sandbox, App Store/TestFlight = production), not Debug/Release.
    static var pushIsDevelopment: Bool {
        guard let url = Bundle.main.url(forResource: "embedded", withExtension: "mobileprovision"),
              let data = try? Data(contentsOf: url) else { return false } // App Store builds have none
        let text = String(decoding: data, as: UTF8.self)
        guard let a = text.range(of: "<key>aps-environment</key>"),
              let b = text.range(of: "<string>", range: a.upperBound..<text.endIndex),
              let c = text.range(of: "</string>", range: b.upperBound..<text.endIndex) else { return true }
        return text[b.upperBound..<c.lowerBound] == "development"
    }

    func refreshNow() {
        startPolling()
    }

    private func saveLastAddr() {
        guard var c = computer, let a = client?.addr, c.lastAddr != a else { return }
        c.lastAddr = a
        computer = c
        UserDefaults.standard.set(try? JSONEncoder().encode(c), forKey: "computer")
    }

    func loadModels() async throws {
        guard let client else { return }
        models = try await client.models()
    }

    func switchTo(_ m: ModelEntry) async throws {
        guard let client else { return }
        if m.node.hasPrefix("ext:") || m.node.hasPrefix("crew:") {
            selectedModelID = m.file
            selectedModelTitle = "\(m.nodeName): \(m.title)"
            return
        }
        selectedModelID = nil
        selectedModelTitle = nil
        try await client.switchModel(m, ctx: 0)
        refreshNow()
    }

    // MARK: chats

    func newChat() {
        if let c = current, c.messages.isEmpty { return }
        let c = Conversation()
        chats.insert(c, at: 0)
        currentID = c.id
    }

    func open(_ id: UUID) { currentID = id }

    func delete(_ id: UUID) {
        if streaming == id { stop() }
        chats.removeAll { $0.id == id }
        if currentID == id { currentID = chats.first?.id }
        if currentID == nil { newChat() }
        scheduleSave()
    }

    private func update(_ id: UUID, _ f: (inout Conversation) -> Void) {
        guard let i = chats.firstIndex(where: { $0.id == id }) else { return }
        f(&chats[i])
    }

    func send(_ text: String, attachments: [Attachment]) {
        let text = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard (!text.isEmpty || !attachments.isEmpty), streaming == nil else { return }
        if currentID == nil || current == nil { newChat() }
        guard let id = currentID else { return }
        update(id) { c in
            c.messages.append(Message(role: "user", content: text, attachments: attachments))
            if c.title.isEmpty {
                let t = text.isEmpty ? (attachments.first?.name ?? "Files") : text
                c.title = String(t.prefix(60))
            }
            c.updated = Date()
        }
        // Newest chat first.
        if let i = chats.firstIndex(where: { $0.id == id }), i > 0 { chats.insert(chats.remove(at: i), at: 0) }
        answer(id)
    }

    /// Asks again for the last answer of a chat (after an error, or for another try).
    func retry() {
        guard let id = currentID, streaming == nil else { return }
        update(id) { c in
            if c.messages.last?.role == "assistant" { c.messages.removeLast() }
        }
        answer(id)
    }

    func stop() {
        sendTask?.cancel()
        sendTask = nil
    }

    private func answer(_ id: UUID) {
        guard let client, let conv = chats.first(where: { $0.id == id }) else { return }
        let history = apiMessages(conv.messages)
        let reply = Message(role: "assistant")
        update(id) { $0.messages.append(reply) }
        streaming = id
        let think = self.think
        let chosenModel = self.selectedModelID
        sendTask = Task { [weak self] in
            var pendingContent = ""
            var pendingReasoning = ""
            var lastFlush = ContinuousClock.now
            let flush: @MainActor () -> Void = { [weak self] in
                guard let self, !pendingContent.isEmpty || !pendingReasoning.isEmpty else { return }
                let addC = pendingContent, addR = pendingReasoning
                pendingContent = ""; pendingReasoning = ""
                self.update(id) { c in
                    guard let i = c.messages.lastIndex(where: { $0.id == reply.id }) else { return }
                    c.messages[i].reasoning += addR
                    c.messages[i].content += addC
                }
                lastFlush = .now
            }
            do {
                for try await ev in client.chat(messages: history, think: think, model: chosenModel) {
                    guard let self else { return }
                    switch ev {
                    case .reasoning(let r): pendingReasoning += r
                    case .content(let t): pendingContent += t
                    case .stats(let s):
                        flush()
                        self.update(id) { c in
                            if let i = c.messages.lastIndex(where: { $0.id == reply.id }) { c.messages[i].stats = s }
                        }
                    }
                    if ContinuousClock.now - lastFlush >= .milliseconds(50) {
                        flush()
                    }
                }
                flush()
            } catch is CancellationError {
                flush()
            } catch {
                flush()
                self?.update(id) { c in
                    if let i = c.messages.lastIndex(where: { $0.id == reply.id }) { c.messages[i].error = error.localizedDescription }
                }
            }
            guard let self else { return }
            self.update(id) { c in
                c.updated = Date()
                if let i = c.messages.lastIndex(where: { $0.id == reply.id }), Task.isCancelled, c.messages[i].content.isEmpty, c.messages[i].error == nil {
                    c.messages[i].error = "Stopped."
                }
            }
            if self.streaming == id { self.streaming = nil }
            self.scheduleSave()
            UIImpactFeedbackGenerator(style: .light).impactOccurred()
        }
    }

    /// The conversation as the model reads it. Attached files go in front of the message
    /// they came with; attached photos are sent as OpenAI multimodal image_url parts.
    /// Earlier thinking is left out: the engine does not read it back.
    private func apiMessages(_ msgs: [Message]) -> [APIMessage] {
        var out: [APIMessage] = [
            APIMessage(role: "system", content: .text("You are a helpful assistant, running privately on the user's own computer through Potluck. The user is writing from their phone, so keep answers easy to read on a small screen. Today is \(Date().formatted(date: .complete, time: .omitted))."))
        ]
        for m in msgs where m.error == nil || !m.content.isEmpty {
            let textAtts = m.attachments.filter { !$0.isImage }
            let imageAtts = m.attachments.compactMap(\.imageDataURL)
            var text = m.content
            if !textAtts.isEmpty {
                let files = textAtts.map { "File: \($0.name)\n```\n\($0.text)\n```" }.joined(separator: "\n\n")
                text = files + (text.isEmpty ? "" : "\n\n" + text)
            }
            if m.role == "assistant" && text.isEmpty { continue }
            if m.role == "user" && !imageAtts.isEmpty {
                var parts: [APIMessage.Part] = [.text(text.isEmpty ? "See the attached image." : text)]
                for url in imageAtts {
                    parts.append(.image(url))
                }
                out.append(APIMessage(role: m.role, content: .parts(parts)))
            } else {
                out.append(APIMessage(role: m.role, content: .text(text)))
            }
        }
        return out
    }

    // MARK: storage

    private var chatsURL: URL {
        let dir = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? FileManager.default.temporaryDirectory
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return dir.appendingPathComponent("chats.json")
    }

    /// Whether the saved chats have been read. Not yet, when the app was started in the
    /// background before the phone was first unlocked (an answer from an alert): the file can't
    /// be read then, and saving would replace every chat with what is open now.
    private var chatsLoaded = false

    private func loadChats() {
        readSavedChats()
        let c = Conversation()
        chats.insert(c, at: 0)
        currentID = c.id
    }

    /// Reads chats.json into chats, keeping chats already open here. A file that cannot be
    /// read yet is tried again before the next save; one that cannot be understood is moved
    /// aside, not written over.
    private func readSavedChats() {
        let url = chatsURL
        guard FileManager.default.fileExists(atPath: url.path) else { chatsLoaded = true; return }
        guard let d = try? Data(contentsOf: url) else { return } // locked: try again later
        chatsLoaded = true
        guard let saved = try? JSONDecoder().decode([Conversation].self, from: d) else {
            try? FileManager.default.moveItem(at: url, to: url.deletingPathExtension().appendingPathExtension("unreadable-\(Int(Date().timeIntervalSince1970)).json"))
            return
        }
        let open = Set(chats.map(\.id))
        chats = (chats + saved.filter { !open.contains($0.id) }).sorted { $0.updated > $1.updated }
    }

    /// Reads the saved chats if they could not be read at launch (the app is now open).
    func ensureChatsLoaded() { if !chatsLoaded { readSavedChats() } }

    /// Writes chats immediately under a short iOS background task assertion (used when backgrounding).
    func saveNow() {
        if !chatsLoaded { readSavedChats() }
        guard chatsLoaded else { return }
        saveTask?.cancel()
        saveTask = nil
        let snapshot = chats.filter { !$0.messages.isEmpty }
        let url = chatsURL
        var bgID: UIBackgroundTaskIdentifier = .invalid
        bgID = UIApplication.shared.beginBackgroundTask(withName: "SaveChats") {
            if bgID != .invalid { UIApplication.shared.endBackgroundTask(bgID); bgID = .invalid }
        }
        if let d = try? JSONEncoder().encode(snapshot) {
            try? d.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        }
        if bgID != .invalid { UIApplication.shared.endBackgroundTask(bgID); bgID = .invalid }
    }

    func scheduleSave() {
        if !chatsLoaded { readSavedChats() }
        guard chatsLoaded else { return } // still locked: saved later, never over the old file
        saveTask?.cancel()
        let snapshot = chats.filter { !$0.messages.isEmpty }
        let url = chatsURL
        saveTask = Task.detached(priority: .utility) {
            try? await Task.sleep(for: .milliseconds(400))
            if Task.isCancelled { return }
            if let d = try? JSONEncoder().encode(snapshot) {
                try? d.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
            }
        }
    }
}
