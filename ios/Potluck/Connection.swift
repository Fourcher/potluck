import CryptoKit
import Foundation
import os
import Security

// The connection to the computer running Potluck. Everything goes over HTTPS to the
// computer's own certificate, which the pairing code names by its fingerprint: the app
// accepts that certificate and no other, so nobody on the network can stand in for it.

/// A computer this phone is paired with. Its key lives in the Keychain, not here.
struct Computer: Codable, Equatable {
    var name: String
    var addrs: [String]
    var port: Int
    var fingerprint: String
    var id: String
    var lastAddr: String?
}

/// What a pairing code (QR or link) carries.
struct PairingCode: Equatable {
    var name: String
    var addrs: [String]
    var port: Int
    var fingerprint: String
    var secret: String

    /// Reads potluck://pair?n=…&a=ip1,ip2&p=7721&f=…&s=…
    init?(link: String) {
        let text = link.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let c = URLComponents(string: text), c.scheme == "potluck", c.host == "pair" else { return nil }
        var q: [String: String] = [:]
        for item in c.queryItems ?? [] { q[item.name] = item.value ?? "" }
        guard let a = q["a"], let p = q["p"].flatMap(Int.init), (1...65535).contains(p),
              let f = q["f"], f.count == 64, f.allSatisfy(\.isHexDigit),
              let s = q["s"], !s.isEmpty else { return nil }
        let badChars = CharacterSet.whitespacesAndNewlines.union(CharacterSet(charactersIn: "/?#@"))
        let addrs = a.split(separator: ",").map(String.init).filter { !$0.isEmpty && $0.rangeOfCharacter(from: badChars) == nil }
        guard !addrs.isEmpty else { return nil }
        name = q["n"] ?? "Your computer"
        self.addrs = addrs
        port = p
        fingerprint = f.lowercased()
        secret = s
    }
}

enum PotluckError: LocalizedError {
    case unreachable(String)
    case server(String)
    case notPaired

    var errorDescription: String? {
        switch self {
        case .unreachable(let s): return s
        case .server(let s): return s
        case .notPaired: return "This phone is not paired with that computer any more. Pair it again from Potluck's control panel."
        }
    }
}

/// Accepts the computer's certificate only if its SHA-256 fingerprint matches.
final class PinnedTrust: NSObject, URLSessionDelegate, URLSessionTaskDelegate, @unchecked Sendable {
    let fingerprint: String
    private let mismatch = OSAllocatedUnfairLock(initialState: false)
    init(fingerprint: String) { self.fingerprint = fingerprint }

    var hadPinMismatch: Bool { mismatch.withLock { $0 } }
    func resetMismatch() { mismatch.withLock { $0 = false } }

    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge) async
        -> (URLSession.AuthChallengeDisposition, URLCredential?) {
        guard challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodServerTrust,
              let trust = challenge.protectionSpace.serverTrust,
              let chain = SecTrustCopyCertificateChain(trust) as? [SecCertificate],
              let leaf = chain.first else {
            return (.cancelAuthenticationChallenge, nil)
        }
        let der = SecCertificateCopyData(leaf) as Data
        let hex = SHA256.hash(data: der).map { String(format: "%02x", $0) }.joined()
        if hex == fingerprint {
            return (.useCredential, URLCredential(trust: trust))
        }
        mismatch.withLock { $0 = true }
        return (.cancelAuthenticationChallenge, nil)
    }
}

struct Hello: Decodable { var name: String; var version: String; var phone: String?; var fullOwner: Bool? }

struct ServerState: Decodable, Equatable {
    struct Model: Decodable, Equatable { var title: String; var file: String; var size: Int64 }
    struct Step: Decodable, Equatable { var text: String; var state: String }
    struct Node: Decodable, Equatable { var name: String; var role: String; var online: Bool; var held: Int64?; var linkMs: Double? }
    var version: String?
    var phase: String
    var error: String?
    var model: Model?
    var steps: [Step]?
    var nodes: [Node]?
    var ctx: Int?
    var tps: Double?
    var vision: Bool?

    var helpers: Int { (nodes ?? []).filter { $0.role == "worker" && $0.online }.count }
    var head: String? { (nodes ?? []).first { $0.role == "head" }?.name }
}

struct ModelEntry: Decodable, Identifiable, Equatable {
    var title: String
    var file: String
    var size: Int64
    var node: String
    var nodeName: String
    var running: Bool
    var id: String { node + "/" + file }
}

struct Stats: Codable, Equatable {
    var tokensIn: Int
    var tokensOut: Int
    var perSecond: Double
}

enum ChatEvent {
    case reasoning(String)
    case content(String)
    case stats(Stats)
}

struct APIMessage: Encodable, Sendable {
    struct ImageURL: Encodable, Sendable { let url: String }
    struct Part: Encodable, Sendable {
        let type: String
        let text: String?
        let image_url: ImageURL?
        static func text(_ s: String) -> Part { Part(type: "text", text: s, image_url: nil) }
        static func image(_ url: String) -> Part { Part(type: "image_url", text: nil, image_url: ImageURL(url: url)) }
    }
    enum Content: Encodable, Sendable {
        case text(String)
        case parts([Part])
        var plainText: String {
            switch self {
            case .text(let s): return s
            case .parts(let p): return p.compactMap(\.text).joined(separator: "\n")
            }
        }
        func encode(to encoder: Encoder) throws {
            var c = encoder.singleValueContainer()
            switch self {
            case .text(let s): try c.encode(s)
            case .parts(let p): try c.encode(p)
            }
        }
    }
    let role: String
    let content: Content
}

private struct ChatRequestBody: Encodable, Sendable {
    struct StreamOptions: Encodable, Sendable { let include_usage: Bool }
    let messages: [APIMessage]
    let stream: Bool
    let stream_options: StreamOptions
    let cache_prompt: Bool
    let thinking: String
    let model: String?
}

final class PotluckClient: @unchecked Sendable {
    let computer: Computer
    private let key: String
    private let trust: PinnedTrust
    private let session: URLSession
    private let addrLock: OSAllocatedUnfairLock<String?>

    var addr: String? {
        get { addrLock.withLock { $0 } }
        set { addrLock.withLock { $0 = newValue } }
    }

    init(computer: Computer, key: String) {
        self.computer = computer
        self.key = key
        let t = PinnedTrust(fingerprint: computer.fingerprint)
        self.trust = t
        let conf = URLSessionConfiguration.ephemeral
        conf.timeoutIntervalForRequest = 900 // a model that was let go loads again first
        conf.waitsForConnectivity = false
        session = URLSession(configuration: conf, delegate: t, delegateQueue: nil)
        addrLock = OSAllocatedUnfairLock(initialState: computer.lastAddr)
    }

    deinit {
        session.finishTasksAndInvalidate()
    }

    static func isTailscaleAddr(_ addr: String) -> Bool {
        let low = addr.lowercased()
        if low.hasPrefix("fd7a:115c:a1e0:") { return true }
        let parts = addr.split(separator: ".").compactMap { Int($0) }
        return parts.count == 4 && parts[0] == 100 && (64...127).contains(parts[1])
    }

    static func url(_ addr: String, _ port: Int, _ path: String) -> URL {
        // Bracket bare IPv6 addresses and percent-escape zone IDs; an invalid address fails safely.
        let escaped = addr.contains(":") ? addr.replacingOccurrences(of: "%", with: "%25") : addr
        let host = (escaped.contains(":") && !escaped.hasPrefix("[")) ? "[\(escaped)]" : escaped
        return URL(string: "https://\(host):\(port)\(path)") ?? URL(string: "https://invalid.invalid:\(port)")!
    }

    /// Pairs with a computer: swaps the code's one-time secret for a key of this phone's own.
    /// Races all candidate addresses in parallel so an unreachable Tailscale or LAN IP does not stall pairing.
    static func pair(_ code: PairingCode, phoneName: String) async throws -> (Computer, String) {
        guard !code.addrs.isEmpty else { throw PotluckError.unreachable("No addresses in pairing code.") }
        let payload = try JSONSerialization.data(withJSONObject: ["secret": code.secret, "name": phoneName])
        return try await withThrowingTaskGroup(of: (paired: (Computer, String)?, err: Error?, pin: Bool).self) { group in
            for addr in code.addrs {
                group.addTask {
                    let conf = URLSessionConfiguration.ephemeral
                    conf.timeoutIntervalForRequest = 15
                    let trust = PinnedTrust(fingerprint: code.fingerprint)
                    let session = URLSession(configuration: conf, delegate: trust, delegateQueue: nil)
                    defer { session.finishTasksAndInvalidate() }
                    var req = URLRequest(url: url(addr, code.port, "/phone/pair"))
                    req.httpMethod = "POST"
                    req.setValue("application/json", forHTTPHeaderField: "Content-Type")
                    req.httpBody = payload
                    do {
                        let (data, resp) = try await session.data(for: req)
                        try check(data, resp)
                        struct Res: Decodable { var key: String; var id: String; var name: String }
                        let r = try JSONDecoder().decode(Res.self, from: data)
                        let c = Computer(name: r.name, addrs: code.addrs, port: code.port, fingerprint: code.fingerprint, id: r.id, lastAddr: addr)
                        return ((c, r.key), nil, false)
                    } catch {
                        if trust.hadPinMismatch { return (nil, friendly(error, name: code.name, pinMismatch: true), true) }
                        return (nil, error, false)
                    }
                }
            }
            var lastError: Error = PotluckError.unreachable("Could not reach \(code.name).")
            var pinError: Error?
            var serverError: Error?
            for try await res in group {
                if let paired = res.paired {
                    group.cancelAll()
                    return paired
                }
                if let err = res.err {
                    if res.pin { pinError = err }
                    if let pe = err as? PotluckError, case .server = pe { serverError = pe }
                    lastError = err
                }
            }
            if let pinError { throw pinError }
            if let serverError { throw serverError }
            let tried = code.addrs.map { isTailscaleAddr($0) ? "\($0) (Tailscale)" : "\($0) (home network)" }.joined(separator: " and ")
            var hint = "Check the phone is on the same Wi-Fi as \(code.name), and that Potluck is running there."
            if code.addrs.contains(where: { isTailscaleAddr($0) }) {
                hint = "If this phone has Tailscale, turn it on in the Tailscale app and try again: it reaches \(code.name) from anywhere, and some computers only accept phones that way. Otherwise check the phone is on the same Wi-Fi."
            }
            if lastError is URLError {
                throw PotluckError.unreachable("No answer from \(code.name) at \(tried). \(hint)")
            }
            throw friendly(lastError, name: code.name, pinMismatch: false)
        }
    }

    // MARK: the demo (no computer): for trying the app, and for App Review

    static let demoID = "potluck-demo"
    var isDemo: Bool { computer.id == Self.demoID }

    static func demoAnswer(_ q: String) -> String {
        let t = q.lowercased()
        if t.contains("how") && (t.contains("connect") || t.contains("pair") || t.contains("set up") || t.contains("start")) {
            return "To use Potluck for real:\n\n1. Install Potluck on your computer (free for Mac, Windows and Linux at potluck-ai.lovable.app).\n2. On the computer, open Potluck, go to Computers, Your iPhone, and choose Pair a phone.\n3. In this app, tap Leave the demo, then Scan the pairing code.\n\nFrom then on your chats go to the AI model on your own computer: private, free, and with no account."
        }
        if t.contains("private") || t.contains("privacy") || t.contains("data") {
            return "Potluck keeps everything at home. This app talks only to your own computer, encrypted, over your home network or Tailscale. No one else's servers are involved, there is no account, and your chats stay on this phone."
        }
        if t.contains("model") {
            return "Potluck runs open AI models on your computers: one computer alone, or several pooled together for bigger models. From this app you can see what's running and switch between the models on your computers. This is the demo, so no real model is answering right now."
        }
        return "This is Potluck's demo, so no AI model is answering yet. With Potluck installed on your computer (free for Mac, Windows and Linux), this chat goes to the AI model running there: private and free, with no account. Ask me \"how do I connect my computer?\" to see the steps."
    }

    /// Finds an address that answers by racing all known addresses concurrently.
    func connect() async throws -> Hello {
        if isDemo { return Hello(name: computer.name, version: "demo", phone: nil, fullOwner: false) }
        var order = computer.addrs
        if let a = addr, let i = order.firstIndex(of: a) { order.remove(at: i); order.insert(a, at: 0) }
        trust.resetMismatch()
        enum ProbeResult: Sendable {
            case ok(String, Hello)
            case notPaired
            case fail(Error)
        }
        var lastError: Error = PotluckError.unreachable("Could not reach \(computer.name).")
        let found: (String, Hello)? = try await withThrowingTaskGroup(of: ProbeResult.self) { group in
            for a in order {
                group.addTask { [self] in
                    do {
                        var req = request(a, "/phone/hello")
                        req.timeoutInterval = 5
                        let (data, resp) = try await session.data(for: req)
                        try Self.check(data, resp)
                        let hello = try JSONDecoder().decode(Hello.self, from: data)
                        return .ok(a, hello)
                    } catch PotluckError.notPaired {
                        return .notPaired
                    } catch {
                        return .fail(error)
                    }
                }
            }
            for try await res in group {
                switch res {
                case .ok(let a, let hello):
                    group.cancelAll()
                    return (a, hello)
                case .notPaired:
                    group.cancelAll()
                    throw PotluckError.notPaired
                case .fail(let err):
                    lastError = err
                }
            }
            return nil
        }
        if let (a, hello) = found {
            addr = a
            return hello
        }
        throw Self.friendly(lastError, name: computer.name, pinMismatch: trust.hadPinMismatch)
    }

    func state() async throws -> ServerState {
        if isDemo {
            return ServerState(version: "demo", phase: "running", error: nil,
                               model: .init(title: "Demo (no real model)", file: "demo", size: 0), steps: nil,
                               nodes: [.init(name: "Demo computer", role: "head", online: true)], ctx: 8192)
        }
        return try await get("/potluck/state")
    }

    func models() async throws -> [ModelEntry] {
        if isDemo { return [ModelEntry(title: "Demo (no real model)", file: "demo", size: 0, node: "demo", nodeName: "Demo computer", running: true)] }
        struct Res: Decodable { var models: [ModelEntry]? }
        let r: Res = try await get("/potluck/models")
        return r.models ?? []
    }

    func switchModel(_ m: ModelEntry, ctx: Int) async throws {
        if isDemo { return }
        var req = try request("/phone/switch")
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSONSerialization.data(withJSONObject: ["file": m.file, "node": m.node, "ctx": ctx])
        req.timeoutInterval = 30
        let (data, resp) = try await session.data(for: req)
        try Self.check(data, resp)
    }

    /// Streams one answer. `messages` are OpenAI-style {role, content} (text or multimodal parts).
    func chat(messages: [APIMessage], think: Bool, model: String? = nil) -> AsyncThrowingStream<ChatEvent, Error> {
        AsyncThrowingStream { cont in
            if self.isDemo {
                let answer = Self.demoAnswer(messages.last?.content.plainText ?? "")
                let task = Task {
                    for word in answer.split(separator: " ", omittingEmptySubsequences: false) {
                        if Task.isCancelled { break }
                        cont.yield(.content(String(word) + " "))
                        try? await Task.sleep(for: .milliseconds(35))
                    }
                    cont.finish()
                }
                cont.onTermination = { _ in task.cancel() }
                return
            }
            let task = Task {
                do {
                    trust.resetMismatch()
                    var req = try request("/v1/chat/completions")
                    req.httpMethod = "POST"
                    req.setValue("application/json", forHTTPHeaderField: "Content-Type")
                    let chosen = (model?.isEmpty == false) ? model : nil
                    let payload = ChatRequestBody(
                        messages: messages,
                        stream: true,
                        stream_options: .init(include_usage: true),
                        cache_prompt: true,
                        // Potluck's one thinking switch: the computer turns it into what the model
                        // reads (its effort level or enable_thinking), with a backstop budget.
                        thinking: think ? "high" : "off",
                        model: chosen
                    )
                    req.httpBody = try JSONEncoder().encode(payload)
                    let (bytes, resp) = try await session.bytes(for: req)
                    if let h = resp as? HTTPURLResponse, h.statusCode != 200 {
                        var data = Data()
                        for try await b in bytes { data.append(b); if data.count > 65536 { break } }
                        try Self.check(data, resp)
                    }
                    for try await line in bytes.lines {
                        guard line.hasPrefix("data:") else { continue }
                        let payload = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
                        if payload == "[DONE]" { break }
                        guard let d = payload.data(using: .utf8),
                              let j = try? JSONSerialization.jsonObject(with: d) as? [String: Any] else { continue }
                        if let err = j["error"] as? [String: Any] {
                            throw PotluckError.server(err["message"] as? String ?? "The model stopped with an error.")
                        } else if let errStr = j["error"] as? String, !errStr.isEmpty {
                            throw PotluckError.server(errStr)
                        }
                        for ch in j["choices"] as? [[String: Any]] ?? [] {
                            let delta = ch["delta"] as? [String: Any] ?? [:]
                            if let r = delta["reasoning_content"] as? String, !r.isEmpty { cont.yield(.reasoning(r)) }
                            if let c = delta["content"] as? String, !c.isEmpty { cont.yield(.content(c)) }
                        }
                        if j["usage"] != nil || j["timings"] != nil {
                            let u = j["usage"] as? [String: Any] ?? [:]
                            let t = j["timings"] as? [String: Any] ?? [:]
                            let s = Stats(tokensIn: (u["prompt_tokens"] as? Int) ?? (t["prompt_n"] as? Int) ?? 0,
                                          tokensOut: (u["completion_tokens"] as? Int) ?? (t["predicted_n"] as? Int) ?? 0,
                                          perSecond: (t["predicted_per_second"] as? Double) ?? 0)
                            cont.yield(.stats(s))
                        }
                    }
                    cont.finish()
                } catch {
                    cont.finish(throwing: Task.isCancelled ? CancellationError() : Self.friendly(error, name: computer.name, pinMismatch: trust.hadPinMismatch))
                }
            }
            cont.onTermination = { _ in task.cancel() }
        }
    }

    // MARK: tasks waiting on the person (Potluck's sessions)

    func questions() async throws -> [TaskQuestion] {
        if isDemo { return [] }
        struct R: Decodable { let questions: [TaskQuestion]? }
        let r: R = try await get("/phone/questions")
        return r.questions ?? []
    }

    func answer(session: String, question: String, answer: String) async throws {
        if isDemo { return }
        try await post("/phone/answer", ["session": session, "question": question, "answer": answer])
    }

    // MARK: tasks: read them and tell one to carry on (the computer decides what it may do)

    func tasks() async throws -> [PhoneTask] {
        if isDemo { return [] }
        struct R: Decodable { let tasks: [PhoneTask]? }
        let r: R = try await get("/phone/tasks")
        return r.tasks ?? []
    }

    func task(_ id: String) async throws -> PhoneTask {
        try await get("/phone/tasks/\(id)")
    }

    func createTask(_ text: String, kind: String = "") async throws -> String {
        var req = try request("/phone/tasks")
        req.httpMethod = "POST"
        req.timeoutInterval = 20
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        var body: [String: String] = ["text": text]
        if !kind.isEmpty { body["kind"] = kind }
        req.httpBody = try JSONSerialization.data(withJSONObject: body)
        let (data, resp) = try await session.data(for: req)
        try Self.check(data, resp)
        struct Res: Decodable { let id: String }
        return try JSONDecoder().decode(Res.self, from: data).id
    }

    /// Streams live SSE updates for one task so TaskDetail refreshes immediately on new events.
    func taskEvents(_ id: String) -> AsyncThrowingStream<String, Error> {
        AsyncThrowingStream { cont in
            let t = Task {
                do {
                    var req = try request("/phone/tasks/\(id)/events")
                    req.timeoutInterval = 900
                    let (bytes, resp) = try await session.bytes(for: req)
                    guard let http = resp as? HTTPURLResponse, http.statusCode == 200 else {
                        throw PotluckError.server("Could not follow task events.")
                    }
                    for try await line in bytes.lines {
                        if line.hasPrefix("data:") {
                            let payload = String(line.dropFirst(5)).trimmingCharacters(in: .whitespaces)
                            if !payload.isEmpty { cont.yield(payload) }
                        }
                    }
                    cont.finish()
                } catch {
                    cont.finish(throwing: Task.isCancelled ? CancellationError() : error)
                }
            }
            cont.onTermination = { _ in t.cancel() }
        }
    }

    func taskMessage(_ id: String, _ text: String) async throws {
        try await post("/phone/tasks/\(id)/message", ["text": text])
    }

    func taskStop(_ id: String) async throws {
        try await post("/phone/tasks/\(id)/stop", [:])
    }

    func sleepModel() async throws {
        if isDemo { return }
        try await post("/phone/sleep", [:])
    }

    func stopModel() async throws {
        if isDemo { return }
        try await post("/phone/stop", [:])
    }

    func unpairSelf() async {
        if isDemo { return }
        guard var req = try? request("/phone/self") else { return }
        req.httpMethod = "DELETE"
        req.timeoutInterval = 6
        _ = try? await session.data(for: req)
    }

    func registerPush(token: String, development: Bool) async throws {
        if isDemo { return }
        try await post("/phone/push", ["token": token, "env": development ? "development" : "production"])
    }

    private func post(_ path: String, _ body: [String: String]) async throws {
        var req = try request(path)
        req.httpMethod = "POST"
        req.timeoutInterval = 20
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSONSerialization.data(withJSONObject: body)
        let (data, resp) = try await session.data(for: req)
        try Self.check(data, resp)
    }

    func close() { session.invalidateAndCancel() }

    // MARK: - plumbing

    private func request(_ a: String, _ path: String) -> URLRequest {
        var req = URLRequest(url: Self.url(a, computer.port, path))
        req.setValue("Bearer \(key)", forHTTPHeaderField: "Authorization")
        return req
    }

    private func request(_ path: String) throws -> URLRequest {
        guard let a = addr else { throw PotluckError.unreachable("Not connected to \(computer.name).") }
        return request(a, path)
    }

    private func get<T: Decodable>(_ path: String) async throws -> T {
        var req = try request(path)
        req.timeoutInterval = 10
        let (data, resp) = try await session.data(for: req)
        try Self.check(data, resp)
        return try JSONDecoder().decode(T.self, from: data)
    }

    static func check(_ data: Data, _ resp: URLResponse) throws {
        guard let h = resp as? HTTPURLResponse else { return }
        if h.statusCode == 401 { throw PotluckError.notPaired }
        guard (200..<300).contains(h.statusCode) else {
            var msg = String(data: data, encoding: .utf8) ?? ""
            if let j = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
                if let e = j["error"] as? [String: Any], let m = e["message"] as? String { msg = m }
                else if let m = j["error"] as? String { msg = m }
            }
            msg = msg.replacingOccurrences(of: "Potluck: ", with: "")
            if msg.range(of: "context|exceed|too (long|large)", options: [.regularExpression, .caseInsensitive]) != nil {
                msg = "This conversation no longer fits in the model's memory. Start a new chat."
            }
            throw PotluckError.server(msg.isEmpty ? "The computer answered with an error (\(h.statusCode))." : String(msg.prefix(400)))
        }
    }

    static func friendly(_ error: Error, name: String, pinMismatch: Bool = false) -> Error {
        if error is PotluckError || error is CancellationError { return error }
        if pinMismatch {
            return PotluckError.unreachable("Something answered at \(name)'s address, but it is not \(name). The connection was refused to keep your chats private.")
        }
        let ns = error as NSError
        if ns.domain == NSURLErrorDomain {
            switch ns.code {
            case NSURLErrorCancelled:
                return CancellationError()
            case NSURLErrorServerCertificateUntrusted, NSURLErrorSecureConnectionFailed:
                return PotluckError.unreachable("Something answered at \(name)'s address, but its certificate could not be verified. The connection was refused to keep your chats private.")
            case NSURLErrorTimedOut, NSURLErrorCannotConnectToHost, NSURLErrorNetworkConnectionLost, NSURLErrorNotConnectedToInternet, NSURLErrorCannotFindHost:
                return PotluckError.unreachable("Could not reach \(name). Check that Potluck is open on it and that this phone is on the same network or on Tailscale.")
            default: break
            }
        }
        return error
    }
}

// MARK: - Keychain

enum Keychain {
    static let service = "io.github.fourcher.potluck"

    static func save(_ value: String, account: String) throws {
        let base: [String: Any] = [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service, kSecAttrAccount as String: account]
        SecItemDelete(base as CFDictionary)
        var add = base
        add[kSecValueData as String] = Data(value.utf8)
        add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        let status = SecItemAdd(add as CFDictionary, nil)
        guard status == errSecSuccess else {
            throw PotluckError.server("Could not save the pairing key in the Keychain (code \(status)).")
        }
    }

    static func load(account: String) -> String? {
        let q: [String: Any] = [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service, kSecAttrAccount as String: account,
                                kSecReturnData as String: true, kSecMatchLimit as String: kSecMatchLimitOne]
        var out: AnyObject?
        guard SecItemCopyMatching(q as CFDictionary, &out) == errSecSuccess, let d = out as? Data else { return nil }
        return String(data: d, encoding: .utf8)
    }

    static func delete(account: String) {
        let q: [String: Any] = [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service, kSecAttrAccount as String: account]
        SecItemDelete(q as CFDictionary)
    }
}


/// Something a task running in Potluck is waiting on: yes, no, or an answer in your own words.
struct PhoneTask: Decodable, Identifiable, Equatable {
    struct Msg: Decodable, Equatable {
        let role: String
        let text: String
    }
    let id: String
    let title: String
    let status: String
    let error: String?
    let report: String?
    var question: TaskQuestion?
    let messages: [Msg]?
}

struct TaskQuestion: Codable, Identifiable, Equatable {
    let id: String
    let session: String
    let title: String
    let detail: String?
    let kind: String
    let task: String?
}
