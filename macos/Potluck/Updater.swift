import AppKit
import CryptoKit
import Foundation
import Observation
import Security

/// Updates Potluck from its releases: finds a newer version, downloads the Mac app, checks it
/// against the release's checksums, swaps it in and starts the new one.
@MainActor @Observable
final class Updater {
    var available: String?   // the newer version, when there is one
    var busy = false
    var note = ""

    private let api = URL(string: "https://api.github.com/repos/Fourcher/potluck/releases/latest")!
    /// Potluck's releases are signed by this Apple developer team.
    nonisolated private static let releaseTeam = "JMC2566X2S"
    /// Run before the new version starts: stops the running Potluck program, so the new app
    /// starts its own instead of finding the old one still answering.
    var beforeRestart: (() async -> Void)?
    private var asset: URL?
    private var sums: URL?
    private var checkTask: Task<Void, Never>?

    var current: String { Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "0" }

    func checkSoon() {
        checkTask?.cancel()
        checkTask = Task {
            try? await Task.sleep(for: .seconds(10))
            guard !Task.isCancelled else { return }
            await check(force: false)
            // Then once a day while the app runs.
            while !Task.isCancelled {
                try? await Task.sleep(for: .seconds(24 * 3600))
                guard !Task.isCancelled else { return }
                await check(force: false)
            }
        }
    }

    func check(force: Bool) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        var r = URLRequest(url: api)
        r.setValue("potluck-app", forHTTPHeaderField: "User-Agent")
        r.timeoutInterval = 20
        guard let (d, resp) = try? await URLSession.shared.data(for: r), (resp as? HTTPURLResponse)?.statusCode == 200,
              let j = try? JSONSerialization.jsonObject(with: d) as? [String: Any] else {
            if force { note = "Could not reach Potluck's releases just now." }
            return
        }
        let tag = (j["tag_name"] as? String ?? "").trimmingCharacters(in: CharacterSet(charactersIn: "v"))
        let assets = j["assets"] as? [[String: Any]] ?? []
        asset = assets.first { ($0["name"] as? String ?? "").hasSuffix("-mac.zip") }.flatMap { URL(string: $0["browser_download_url"] as? String ?? "") }
        sums = assets.first { ($0["name"] as? String) == "SHA256SUMS.txt" }.flatMap { URL(string: $0["browser_download_url"] as? String ?? "") }
        if newer(tag, than: current), asset != nil, sums != nil {
            available = tag
            note = "Potluck \(tag) is available."
        } else {
            available = nil
            if force { note = "You have the newest Potluck (\(current))." }
        }
    }

    private func newer(_ a: String, than b: String) -> Bool {
        let x = a.split(separator: ".").map { Int($0.prefix { $0.isNumber }) ?? 0 }
        let y = b.split(separator: ".").map { Int($0.prefix { $0.isNumber }) ?? 0 }
        for i in 0..<max(x.count, y.count) {
            let p = i < x.count ? x[i] : 0, q = i < y.count ? y[i] : 0
            if p != q { return p > q }
        }
        return false
    }

    /// Downloads, verifies and installs the new version, then restarts into it.
    func install() async {
        guard !busy, let asset, let sums else { return }
        busy = true
        defer { busy = false }
        do {
            let (zip, zipResp) = try await URLSession.shared.download(from: asset)
            defer { try? FileManager.default.removeItem(at: zip) }
            guard (zipResp as? HTTPURLResponse)?.statusCode == 200 else {
                note = "The download failed to start."
                return
            }
            let (sumData, sumResp) = try await URLSession.shared.data(from: sums)
            guard (sumResp as? HTTPURLResponse)?.statusCode == 200 else {
                note = "Could not download the release checksums, so the update was not installed."
                return
            }
            let wantName = asset.lastPathComponent
            let want = String(decoding: sumData, as: UTF8.self)
                .split(whereSeparator: \.isNewline)
                .compactMap { line -> String? in
                    let parts = line.split(whereSeparator: \.isWhitespace)
                    guard parts.count == 2 else { return nil }
                    let file = String(parts[1])
                    guard file == wantName || file == "*\(wantName)" else { return nil }
                    return String(parts[0]).lowercased()
                }
                .first ?? ""
            // Stream SHA-256 off the main thread so large downloads never spike memory.
            let got = try await Task.detached { try Self.sha256File(zip) }.value
            guard !want.isEmpty, want == got else { note = "The download did not match its checksum, so it was not installed."; return }
            let here = Bundle.main.bundleURL
            let parentDir = here.deletingLastPathComponent()
            let stageDir = parentDir.appendingPathComponent(".Potluck-update-\(UUID().uuidString)")
            defer { try? FileManager.default.removeItem(at: stageDir) }
            try FileManager.default.createDirectory(at: stageDir, withIntermediateDirectories: true)
            try await Self.run("/usr/bin/ditto", ["-x", "-k", zip.path, stageDir.path])
            guard let newApp = try FileManager.default.contentsOfDirectory(at: stageDir, includingPropertiesForKeys: [.isSymbolicLinkKey]).first(where: { $0.pathExtension == "app" }) else {
                note = "The download has no app in it."
                return
            }
            // Verify signature off the main thread against Apple Developer ID CA, bundle ID, and team OU.
            let expectedTeam = await Task.detached { Self.teamID(here) ?? Self.releaseTeam }.value
            let validSig = await Task.detached { Self.verifyBundle(newApp, expectedTeam: expectedTeam) }.value
            guard validSig else {
                note = "The new version is not validly signed by Potluck's developer, so it was not installed."
                return
            }
            // Swap the app on the same volume, putting the old one back if the swap fails halfway.
            let old = parentDir.appendingPathComponent(".Potluck-old.app")
            try? FileManager.default.removeItem(at: old)
            try FileManager.default.moveItem(at: here, to: old)
            do {
                try FileManager.default.moveItem(at: newApp, to: here)
            } catch {
                try? FileManager.default.moveItem(at: old, to: here)
                throw error
            }
            try? FileManager.default.removeItem(at: old)
            // Stop the running Potluck program, then wait for this PID to exit before opening the new app.
            await beforeRestart?()
            let pid = ProcessInfo.processInfo.processIdentifier
            let relaunch = Process()
            relaunch.executableURL = URL(fileURLWithPath: "/bin/sh")
            relaunch.arguments = ["-c", "i=0; while kill -0 \"$1\" 2>/dev/null && [ $i -lt 50 ]; do sleep 0.2; i=$((i+1)); done; /usr/bin/open \"$2\"", "relaunch", String(pid), here.path]
            try relaunch.run()
            NSApp.terminate(nil)
        } catch {
            note = "The update did not install: \(error.localizedDescription)"
        }
    }

    nonisolated private static func sha256File(_ url: URL) throws -> String {
        let fh = try FileHandle(forReadingFrom: url)
        defer { try? fh.close() }
        var hasher = SHA256()
        while let chunk = try fh.read(upToCount: 1 << 20), !chunk.isEmpty {
            hasher.update(data: chunk)
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }

    /// Rejects symlinks and verifies Apple Developer ID signature, bundle ID, and team ID.
    nonisolated static func verifyBundle(_ url: URL, expectedTeam: String) -> Bool {
        if let vals = try? url.resourceValues(forKeys: [.isSymbolicLinkKey]), vals.isSymbolicLink == true {
            return false
        }
        var code: SecStaticCode?
        guard SecStaticCodeCreateWithPath(url as CFURL, [], &code) == errSecSuccess, let code else { return false }
        let reqStr = "anchor apple generic and identifier \"io.github.fourcher.potluck.mac\" and certificate leaf[subject.OU] = \"\(expectedTeam)\"" as CFString
        var req: SecRequirement?
        guard SecRequirementCreateWithString(reqStr, [], &req) == errSecSuccess, let req else { return false }
        let strict = SecCSFlags(rawValue: kSecCSCheckAllArchitectures | kSecCSStrictValidate | kSecCSCheckNestedCode)
        return SecStaticCodeCheckValidity(code, strict, req) == errSecSuccess
    }

    /// The Apple developer team that signed an app, when its signature is valid (every part
    /// of it, for every processor); nil when it is unsigned, altered or signed by no team.
    nonisolated static func teamID(_ url: URL) -> String? {
        var code: SecStaticCode?
        guard SecStaticCodeCreateWithPath(url as CFURL, [], &code) == errSecSuccess, let code else { return nil }
        let strict = SecCSFlags(rawValue: kSecCSCheckAllArchitectures | kSecCSStrictValidate | kSecCSCheckNestedCode)
        guard SecStaticCodeCheckValidity(code, strict, nil) == errSecSuccess else { return nil }
        var info: CFDictionary?
        guard SecCodeCopySigningInformation(code, SecCSFlags(rawValue: kSecCSSigningInformation), &info) == errSecSuccess,
              let d = info as? [String: Any] else { return nil }
        return d[kSecCodeInfoTeamIdentifier as String] as? String
    }

    /// Runs a program and waits for it without holding up the main thread.
    nonisolated static func run(_ path: String, _ args: [String]) async throws {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: path)
        p.arguments = args
        try await withCheckedThrowingContinuation { (c: CheckedContinuation<Void, Error>) in
            p.terminationHandler = { p in
                if p.terminationStatus == 0 { c.resume() } else { c.resume(throwing: NSError(domain: "Potluck", code: Int(p.terminationStatus), userInfo: [NSLocalizedDescriptionKey: "\(path) ended with \(p.terminationStatus)"])) }
            }
            do { try p.run() } catch { c.resume(throwing: error) }
        }
    }
}
