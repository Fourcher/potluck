import AVFoundation
import PDFKit
import PhotosUI
import Speech
import SwiftUI
import UIKit
import UniformTypeIdentifiers

struct ChatView: View {
    @Environment(AppModel.self) private var model
    @State private var draft = ""
    @State private var attachments: [Attachment] = []
    @State private var pickedPhotos: [PhotosPickerItem] = []
    @State private var importing = false
    @State private var showChats = false
    @State private var showModels = false
    @State private var showTasks = false
    @State private var note: String?
    @State private var nearBottom = true
    @State private var dictator = SpeechDictation()
    @FocusState private var focused: Bool

    var body: some View {
        let chat = model.current
        VStack(spacing: 0) {
            StatusBar(showModels: $showModels)
            if model.isDemo {
                HStack(spacing: 8) {
                    Label("Demo: no AI model is answering. Install Potluck on a computer to chat for real.", systemImage: "info.circle")
                        .font(.footnote)
                    Spacer(minLength: 4)
                    Button("Leave") { model.forget() }.font(.footnote.weight(.semibold))
                }
                .padding(.horizontal, 16).padding(.vertical, 8)
                .background(Color.accentColor.opacity(0.12))
            }
            QuestionsBanner()
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 18) {
                        if let chat, !chat.messages.isEmpty {
                            ForEach(chat.messages) { m in
                                MessageRow(message: m, live: model.streaming == chat.id && m.id == chat.messages.last?.id)
                                    .id(m.id)
                            }
                        } else {
                            Welcome { s in draft = s; focused = true }
                        }
                        Color.clear.frame(height: 1).id("end")
                            .onAppear { nearBottom = true }
                            .onDisappear { nearBottom = false }
                    }
                    .padding(.horizontal, 16)
                    .padding(.vertical, 12)
                }
                .scrollDismissesKeyboard(.interactively)
                .onChange(of: chat?.messages.last?.content) { _, _ in
                    if nearBottom { proxy.scrollTo("end", anchor: .bottom) }
                }
                .onChange(of: chat?.messages.count) { _, _ in
                    nearBottom = true
                    withAnimation { proxy.scrollTo("end", anchor: .bottom) }
                }
                .onChange(of: model.currentID) { _, _ in
                    nearBottom = true
                    proxy.scrollTo("end", anchor: .bottom)
                }
                .overlay(alignment: .bottomTrailing) {
                    if !nearBottom && !(chat?.messages.isEmpty ?? true) {
                        Button {
                            nearBottom = true
                            withAnimation { proxy.scrollTo("end", anchor: .bottom) }
                        } label: {
                            Image(systemName: "arrow.down")
                                .font(.system(size: 14, weight: .bold))
                                .frame(width: 36, height: 36)
                                .background(.regularMaterial, in: Circle())
                                .overlay(Circle().stroke(Color(.separator).opacity(0.6)))
                                .shadow(color: .black.opacity(0.15), radius: 6, y: 2)
                        }
                        .buttonStyle(.plain)
                        .padding(.trailing, 16)
                        .padding(.bottom, 12)
                        .accessibilityLabel("Scroll to latest message")
                    }
                }
            }
            Composer(draft: $draft, attachments: $attachments, pickedPhotos: $pickedPhotos, importing: $importing, focused: $focused, note: $note, dictator: dictator)
        }
        .navigationTitle(chat?.displayTitle ?? "Potluck")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .topBarLeading) {
                Button { showChats = true } label: { Image(systemName: "line.3.horizontal") }
                    .accessibilityLabel("Chats and settings")
            }
            ToolbarItem(placement: .topBarTrailing) {
                Button { showTasks = true } label: { Image(systemName: "checklist") }
                    .accessibilityLabel("Tasks")
                    .disabled(model.isDemo)
            }
            ToolbarItem(placement: .topBarTrailing) {
                Button {
                    dictator.stop()
                    model.newChat()
                    draft = ""
                    attachments = []
                    note = nil
                    focused = true
                } label: { Image(systemName: "square.and.pencil") }
                    .accessibilityLabel("New chat")
                    .disabled(model.current?.messages.isEmpty ?? true)
            }
        }
        .sheet(isPresented: $showChats) { ChatsSheet() }
        .sheet(isPresented: $showModels) { ModelsSheet() }
        .sheet(isPresented: $showTasks) { TasksSheet() }
        .onChange(of: model.openTaskID, initial: true) { _, id in
            if id != nil && !model.isDemo { showTasks = true }
        }
        .onChange(of: pickedPhotos) { _, items in
            guard !items.isEmpty else { return }
            let chosen = items
            pickedPhotos = []
            addPhotos(chosen)
        }
        .onDisappear { dictator.stop() }
        .fileImporter(isPresented: $importing, allowedContentTypes: [.plainText, .text, .sourceCode, .json, .commaSeparatedText, .xml, .html, .pdf, .data],
                      allowsMultipleSelection: true) { result in
            if case .success(let urls) = result { add(urls) }
        }
        .dropDestination(for: URL.self) { urls, _ in add(urls); return true }
    }

    private func addPhotos(_ items: [PhotosPickerItem]) {
        let supportsVision = model.state?.vision == true
        Task {
            var loaded: [Data] = []
            for item in items {
                if let data = try? await item.loadTransferable(type: Data.self) {
                    loaded.append(data)
                }
            }
            let added = await Task.detached(priority: .userInitiated) { () -> [Attachment] in
                var out: [Attachment] = []
                for (idx, raw) in loaded.enumerated() {
                    guard let url = Self.downscaledJPEGDataURL(raw, maxDimension: 1600, quality: 0.82) else { continue }
                    out.append(Attachment(name: "Photo \(idx + 1).jpg", text: "", imageDataURL: url))
                }
                return out
            }.value
            attachments.append(contentsOf: added)
            if added.isEmpty {
                note = "Could not load the selected photo."
            } else if !supportsVision {
                note = "Photo attached. Note: the currently running model may not support images unless loaded with vision."
            } else {
                note = nil
            }
        }
    }

    nonisolated private static func downscaledJPEGDataURL(_ data: Data, maxDimension: CGFloat, quality: CGFloat) -> String? {
        guard let img = UIImage(data: data) else { return nil }
        let size = img.size
        let longest = max(size.width, size.height)
        let target: UIImage
        if longest > maxDimension && longest > 0 {
            let scale = maxDimension / longest
            let newSize = CGSize(width: floor(size.width * scale), height: floor(size.height * scale))
            let fmt = UIGraphicsImageRendererFormat()
            fmt.scale = 1
            target = UIGraphicsImageRenderer(size: newSize, format: fmt).image { _ in
                img.draw(in: CGRect(origin: .zero, size: newSize))
            }
        } else {
            target = img
        }
        guard let jpeg = target.jpegData(compressionQuality: quality) else { return nil }
        return "data:image/jpeg;base64," + jpeg.base64EncodedString()
    }

    /// Reads files as text (PDFs through PDFKit) off the main thread with size checks.
    private func add(_ urls: [URL]) {
        Task {
            let (added, skipped) = await Task.detached(priority: .userInitiated) { () -> ([Attachment], [String]) in
                var ok: [Attachment] = []
                var bad: [String] = []
                for u in urls {
                    let scoped = u.startAccessingSecurityScopedResource()
                    defer { if scoped { u.stopAccessingSecurityScopedResource() } }
                    let isPDF = u.pathExtension.lowercased() == "pdf"
                    let limit = isPDF ? 25_000_000 : 2_000_000
                    if let sz = try? u.resourceValues(forKeys: [.fileSizeKey]).fileSize, sz > limit {
                        bad.append(u.lastPathComponent)
                        continue
                    }
                    var text: String?
                    if isPDF {
                        text = PDFDocument(url: u)?.string
                    } else if let d = try? Data(contentsOf: u), d.count <= limit {
                        text = String(data: d, encoding: .utf8) ?? String(data: d, encoding: .isoLatin1).flatMap { $0.contains("\u{0}") ? nil : $0 }
                    }
                    if let t = text, !t.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, !t.contains("\u{0}") {
                        ok.append(Attachment(name: u.lastPathComponent, text: String(t.prefix(120_000))))
                    } else {
                        bad.append(u.lastPathComponent)
                    }
                }
                return (ok, bad)
            }.value
            attachments.append(contentsOf: added)
            note = skipped.isEmpty ? nil : "Could not read \(skipped.joined(separator: ", ")) as text. The model reads text and PDFs."
        }
    }
}

// MARK: - status

struct StatusBar: View {
    @Environment(AppModel.self) private var model
    @Binding var showModels: Bool

    var body: some View {
        let (dot, line, sub) = describe()
        Button {
            if case .offline = model.link {
                model.refreshNow()
            } else {
                showModels = true
            }
        } label: {
            HStack(spacing: 10) {
                Circle().fill(dot).frame(width: 9, height: 9)
                VStack(alignment: .leading, spacing: 1) {
                    Text(line).font(.subheadline.weight(.semibold)).lineLimit(1)
                    Text(sub).font(.caption).foregroundStyle(.secondary).lineLimit(2)
                }
                Spacer()
                Image(systemName: "chevron.up.chevron.down").font(.caption).foregroundStyle(.secondary)
            }
            .padding(.horizontal, 16)
            .padding(.vertical, 8)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .background(.bar)
        .accessibilityHint("Choose a model")
        .accessibilityIdentifier("modelStatus")
    }

    private func describe() -> (Color, String, String) {
        let name = model.computer?.name ?? "your computer"
        switch model.link {
        case .connecting: return (.gray, "Connecting to \(name)…", "")
        case .offline(let why): return (.red, "Can't reach \(name)", why)
        case .connected: break
        }
        guard let s = model.state else { return (.gray, name, "") }
        if let selTitle = model.selectedModelTitle {
            return (.green, selTitle, "Selected via \(name)")
        }
        let title = s.model?.title ?? "No model"
        switch s.phase {
        case "running":
            let whereText = s.helpers > 0 ? "Running on \(s.helpers + 1) computers" : "Running on \(s.head ?? name)"
            let speedTag = (s.tps ?? 0) > 0 ? String(format: " · %.1f tok/s", s.tps ?? 0) : ""
            return (.green, title, whereText + speedTag)
        case "resting": return (.green.opacity(0.35), title, "Resting to free memory · wakes with your message")
        case "starting":
            let step = s.steps?.last { $0.state == "doing" }?.text ?? s.steps?.last?.text ?? "Loading"
            return (.orange, title, step + "…")
        case "stopping": return (.orange, title, "Stopping…")
        case "error": return (.red, title, s.error ?? "The model stopped with an error.")
        default: return (.gray, "No model running", "Tap to choose one on \(name)")
        }
    }
}

// MARK: - messages

struct MessageRow: View {
    @Environment(AppModel.self) private var model
    let message: Message
    let live: Bool
    @State private var showThinking = false

    var body: some View {
        if message.role == "user" {
            VStack(alignment: .trailing, spacing: 6) {
                ForEach(message.attachments) { a in
                    if let img = decodeDataURLImage(a.imageDataURL) {
                        Image(uiImage: img)
                            .resizable()
                            .scaledToFill()
                            .frame(maxWidth: 220, maxHeight: 220)
                            .clipShape(RoundedRectangle(cornerRadius: 14))
                    } else {
                        Label(a.name, systemImage: "doc.text").font(.caption)
                            .padding(.horizontal, 10).padding(.vertical, 6)
                            .background(Color(.secondarySystemBackground), in: Capsule())
                    }
                }
                if !message.content.isEmpty {
                    Text(message.content)
                        .textSelection(.enabled)
                        .padding(.horizontal, 14).padding(.vertical, 10)
                        .background(Color.accentColor.opacity(0.14), in: RoundedRectangle(cornerRadius: 18))
                }
            }
            .frame(maxWidth: .infinity, alignment: .trailing)
            .padding(.leading, 40)
            .contextMenu { Button("Copy", systemImage: "doc.on.doc") { UIPasteboard.general.string = message.content } }
        } else {
            VStack(alignment: .leading, spacing: 8) {
                if !message.reasoning.isEmpty {
                    DisclosureGroup(isExpanded: $showThinking) {
                        Text(message.reasoning).font(.footnote).foregroundStyle(.secondary).textSelection(.enabled)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    } label: {
                        Label(live && message.content.isEmpty ? "Thinking…" : "Thought about it", systemImage: "lightbulb")
                            .font(.footnote).foregroundStyle(.secondary)
                    }
                }
                if !message.content.isEmpty {
                    MarkdownView(text: message.content)
                } else if live && message.reasoning.isEmpty {
                    HStack(spacing: 8) {
                        ProgressView()
                        Text(waitingText).font(.footnote).foregroundStyle(.secondary)
                    }
                }
                if let e = message.error {
                    HStack {
                        Label(e, systemImage: "exclamationmark.triangle").font(.footnote).foregroundStyle(.red)
                        Spacer()
                        if model.streaming == nil && model.current?.messages.last?.id == message.id {
                            Button("Try again") { model.retry() }.font(.footnote).buttonStyle(.bordered)
                        }
                    }
                }
                if !live && !message.content.isEmpty {
                    HStack(spacing: 12) {
                        if let s = message.stats {
                            Text("\(s.tokensOut) tokens" + (s.perSecond > 0 ? String(format: " · %.1f/s", s.perSecond) : ""))
                                .font(.caption2).foregroundStyle(.tertiary)
                        }
                        Spacer()
                        Button { UIPasteboard.general.string = message.content } label: {
                            Image(systemName: "doc.on.doc").font(.caption2)
                        }
                        .buttonStyle(.plain).foregroundStyle(.secondary)
                        .accessibilityLabel("Copy reply")
                        if model.streaming == nil && model.current?.messages.last?.id == message.id {
                            Button { model.retry() } label: {
                                Image(systemName: "arrow.clockwise").font(.caption2)
                            }
                            .buttonStyle(.plain).foregroundStyle(.secondary)
                            .accessibilityLabel("Regenerate reply")
                        }
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .contextMenu {
                Button("Copy", systemImage: "doc.on.doc") { UIPasteboard.general.string = message.content }
                if !live { ShareLink(item: message.content) }
            }
        }
    }

    private var waitingText: String {
        switch model.state?.phase {
        case "resting", "idle": return "Loading the model again…"
        case "starting": return "The model is loading…"
        default: return "Reading…"
        }
    }
}

struct Welcome: View {
    @Environment(AppModel.self) private var model
    var pick: (String) -> Void
    var body: some View {
        VStack(spacing: 14) {
            LogoMark(size: 56).padding(.top, 50)
            Text("What shall we work on?").font(.title2.bold())
            Text("Running privately on \(model.computer?.name ?? "your computer").")
                .font(.subheadline).foregroundStyle(.secondary)
            VStack(spacing: 8) {
                ForEach(["Help me plan my week", "Draft a polite email declining a meeting", "Explain a topic like I'm new to it", "Summarize a file I attach"], id: \.self) { s in
                    Button { pick(s) } label: {
                        Text(s).font(.subheadline).frame(maxWidth: .infinity, alignment: .leading).padding(12)
                            .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 12))
                    }
                    .buttonStyle(.plain)
                }
            }
            .padding(.top, 10)
        }
        .frame(maxWidth: .infinity)
    }
}

// MARK: - composer

private func decodeDataURLImage(_ dataURL: String?) -> UIImage? {
    guard let s = dataURL, let comma = s.firstIndex(of: ",") else { return nil }
    let b64 = String(s[s.index(after: comma)...])
    guard let data = Data(base64Encoded: b64) else { return nil }
    return UIImage(data: data)
}

@MainActor
@Observable
final class SpeechDictation {
    var recording = false
    var error: String?

    private let engine = AVAudioEngine()
    private var request: SFSpeechAudioBufferRecognitionRequest?
    private var task: SFSpeechRecognitionTask?

    func toggle(prefix: String, onText: @escaping @MainActor (String) -> Void) {
        if recording {
            stop()
            return
        }
        error = nil
        Task { @MainActor [weak self] in
            guard let self else { return }
            let speechOK = await withCheckedContinuation { cont in
                SFSpeechRecognizer.requestAuthorization { status in
                    cont.resume(returning: status == .authorized)
                }
            }
            guard speechOK else {
                error = "Enable Speech Recognition in Settings to dictate."
                return
            }
            let micOK = await AVAudioApplication.requestRecordPermission()
            guard micOK else {
                error = "Enable Microphone access in Settings to dictate."
                return
            }
            guard let recognizer = SFSpeechRecognizer(), recognizer.isAvailable else {
                error = "Speech recognition is not available right now."
                return
            }
            guard recognizer.supportsOnDeviceRecognition else {
                error = "On-device dictation is not available for this language. Potluck keeps voice private and never sends audio to cloud servers."
                return
            }
            do {
                let session = AVAudioSession.sharedInstance()
                try session.setCategory(.record, mode: .measurement, options: .duckOthers)
                try session.setActive(true, options: .notifyOthersOnDeactivation)

                let req = SFSpeechAudioBufferRecognitionRequest()
                req.shouldReportPartialResults = true
                req.requiresOnDeviceRecognition = true
                self.request = req

                let input = engine.inputNode
                let format = input.outputFormat(forBus: 0)
                input.removeTap(onBus: 0)
                // Audio tap runs on the realtime audio thread: only touch the local request.
                input.installTap(onBus: 0, bufferSize: 1024, format: format) { buffer, _ in
                    req.append(buffer)
                }
                engine.prepare()
                try engine.start()
                recording = true

                let base = prefix.trimmingCharacters(in: .whitespacesAndNewlines)
                self.task = recognizer.recognitionTask(with: req) { [weak self] result, err in
                    let transcript = result?.bestTranscription.formattedString
                    let isFinal = result?.isFinal ?? false
                    let errMsg = err?.localizedDescription
                    Task { @MainActor [weak self] in
                        guard let self, self.recording else { return }
                        if let transcript, !transcript.isEmpty {
                            onText(base.isEmpty ? transcript : base + " " + transcript)
                        }
                        if isFinal || errMsg != nil {
                            self.stop()
                        }
                    }
                }
            } catch {
                self.error = "Could not start dictation: \(error.localizedDescription)"
                stop()
            }
        }
    }

    func stop() {
        if engine.isRunning {
            engine.stop()
        }
        engine.inputNode.removeTap(onBus: 0)
        request?.endAudio()
        request = nil
        task?.cancel()
        task = nil
        if recording {
            recording = false
            try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
        }
    }
}

struct Composer: View {
    @Environment(AppModel.self) private var model
    @Environment(\.colorScheme) private var colorScheme
    @Binding var draft: String
    @Binding var attachments: [Attachment]
    @Binding var pickedPhotos: [PhotosPickerItem]
    @Binding var importing: Bool
    var focused: FocusState<Bool>.Binding
    @Binding var note: String?
    var dictator: SpeechDictation

    var body: some View {
        @Bindable var model = model
        let busy = model.streaming != nil
        VStack(alignment: .leading, spacing: 8) {
            if let msg = dictator.error ?? note {
                HStack(spacing: 6) {
                    Text(msg).font(.caption).foregroundStyle(.orange)
                    Spacer(minLength: 4)
                    Button {
                        note = nil
                        dictator.error = nil
                    } label: {
                        Image(systemName: "xmark.circle.fill").font(.caption).foregroundStyle(.secondary)
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Dismiss notice")
                }
            }
            if !attachments.isEmpty {
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack {
                        ForEach(attachments) { a in
                            HStack(spacing: 6) {
                                if let img = decodeDataURLImage(a.imageDataURL) {
                                    Image(uiImage: img)
                                        .resizable()
                                        .scaledToFill()
                                        .frame(width: 22, height: 22)
                                        .clipShape(RoundedRectangle(cornerRadius: 5))
                                    Text(a.name).lineLimit(1)
                                } else {
                                    Image(systemName: "doc.text")
                                    Text(a.name).lineLimit(1)
                                    Text("· about \(max(1, a.text.count / 4)) tokens").foregroundStyle(.secondary)
                                }
                                Button { attachments.removeAll { $0.id == a.id } } label: { Image(systemName: "xmark.circle.fill") }
                                    .buttonStyle(.plain).foregroundStyle(.secondary)
                                    .accessibilityLabel("Remove \(a.name)")
                            }
                            .font(.caption)
                            .padding(.horizontal, 10).padding(.vertical, 6)
                            .background(Color(.secondarySystemBackground), in: Capsule())
                        }
                    }
                }
            }
            TextField("Message", text: $draft, axis: .vertical)
                .lineLimit(1...6)
                .focused(focused)
                .submitLabel(.return)
            HStack(spacing: 12) {
                Button { importing = true } label: { Image(systemName: "paperclip") }
                    .accessibilityLabel("Attach files")
                PhotosPicker(selection: $pickedPhotos, maxSelectionCount: 4, matching: .images) {
                    Image(systemName: "photo")
                }
                .accessibilityLabel("Attach photos")
                Button {
                    dictator.toggle(prefix: draft) { updated in
                        draft = updated
                    }
                } label: {
                    Image(systemName: dictator.recording ? "mic.fill" : "mic")
                        .foregroundStyle(dictator.recording ? Color.red : .primary)
                }
                .accessibilityLabel(dictator.recording ? "Stop dictation" : "Dictate privately on device")
                Button { model.think.toggle() } label: {
                    Label("Think", systemImage: "lightbulb")
                        .font(.footnote.weight(.medium))
                        .padding(.horizontal, 10).padding(.vertical, 5)
                        .background(model.think ? Color.accentColor.opacity(0.18) : Color.clear, in: Capsule())
                        .overlay(Capsule().stroke(model.think ? Color.accentColor : Color(.separator)))
                }
                .foregroundStyle(model.think ? Color.accentColor : .secondary)
                .accessibilityLabel(model.think ? "Thinking first: on" : "Thinking first: off")
                Spacer()
                Button {
                    if busy { model.stop() } else {
                        dictator.stop()
                        note = nil
                        dictator.error = nil
                        model.send(draft, attachments: attachments)
                        draft = ""
                        attachments = []
                    }
                } label: {
                    Image(systemName: busy ? "stop.fill" : "arrow.up")
                        .font(.system(size: 15, weight: .bold))
                        .frame(width: 32, height: 32)
                        .background(Circle().fill(busy || canSend ? Color.accentColor : Color(.systemGray4)))
                        .foregroundStyle(colorScheme == .dark && (busy || canSend) ? Color(red: 0x1B/255, green: 0x0F/255, blue: 0x08/255) : .white)
                }
                .disabled(!busy && !canSend)
                .accessibilityLabel(busy ? "Stop" : "Send")
            }
            .buttonStyle(.plain)
            .font(.title3)
        }
        .padding(12)
        .background(Color(.secondarySystemBackground).opacity(0.6), in: RoundedRectangle(cornerRadius: 20))
        .overlay(RoundedRectangle(cornerRadius: 20).stroke(Color(.separator).opacity(0.5)))
        .padding(.horizontal, 12)
        .padding(.bottom, 8)
    }

    private var canSend: Bool {
        guard case .connected = model.link else { return false }
        return !draft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || !attachments.isEmpty
    }
}
