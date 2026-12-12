import SwiftUI

/// The tasks running in Potluck: what each is doing, its report, and a way to tell one to
/// carry on or stop. What a task may do was decided on the computer; the phone does not
/// start new work here.
struct TasksSheet: View {
    @Environment(AppModel.self) private var model
    @Environment(\.dismiss) private var dismiss
    @State private var tasks: [PhoneTask] = []
    @State private var error: String?
    @State private var loaded = false
    @State private var navPath: [String] = []
    @State private var showNewTask = false
    @State private var newTaskText = ""
    @State private var creatingTask = false

    var body: some View {
        NavigationStack(path: $navPath) {
            List {
                if let error { Text(error).foregroundStyle(.red).font(.footnote) }
                if loaded && tasks.isEmpty && error == nil {
                    Text(model.fullOwner ? "No tasks yet. Tap + to start a background task on your computer, or start one from Potluck chat." : "No tasks yet. Start one in Potluck's chat on your computer; it keeps going there, and you can follow it here.")
                        .font(.footnote).foregroundStyle(.secondary)
                }
                ForEach(tasks) { t in
                    NavigationLink(value: t.id) {
                        VStack(alignment: .leading, spacing: 3) {
                            HStack {
                                Circle().fill(color(t.status)).frame(width: 8, height: 8)
                                Text(t.title).lineLimit(1)
                            }
                            Text(t.question.map { "Waiting for you: \($0.title)" } ?? (t.report ?? label(t.status)))
                                .font(.caption).foregroundStyle(.secondary).lineLimit(2)
                        }
                    }
                }
            }
            .navigationDestination(for: String.self) { id in
                TaskDetail(id: id, title: tasks.first { $0.id == id }?.title ?? "Task")
            }
            .navigationTitle("Tasks")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                if model.fullOwner {
                    ToolbarItem(placement: .topBarLeading) {
                        Button { showNewTask = true } label: { Image(systemName: "plus") }
                            .accessibilityLabel("New task")
                    }
                }
                ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } }
            }
            .alert("New task", isPresented: $showNewTask) {
                TextField("What should Potluck do?", text: $newTaskText)
                Button("Start") {
                    let t = newTaskText.trimmingCharacters(in: .whitespacesAndNewlines)
                    guard !t.isEmpty, let c = model.client else { return }
                    newTaskText = ""
                    creatingTask = true
                    Task {
                        defer { creatingTask = false }
                        do {
                            let tid = try await c.createTask(t)
                            await load()
                            navPath = [tid]
                        } catch {
                            self.error = error.localizedDescription
                        }
                    }
                }
                Button("Cancel", role: .cancel) { newTaskText = "" }
            } message: {
                Text("Runs in the background on \(model.computer?.name ?? "your computer").")
            }
            .refreshable { await load() }
            .task {
                await load()
                if let target = model.openTaskID {
                    model.openTaskID = nil
                    navPath = [target]
                }
            }
        }
    }

    private func load() async {
        guard let c = model.client else { return }
        do { tasks = try await c.tasks(); error = nil } catch { self.error = error.localizedDescription }
        loaded = true
    }
}

func color(_ status: String) -> Color {
    switch status {
    case "working": return .green
    case "waiting": return .orange
    case "error": return .red
    default: return .gray
    }
}

func label(_ status: String) -> String {
    ["working": "Working", "waiting": "Waiting for you", "error": "Stopped with an error", "stopped": "Stopped", "idle": "Finished"][status] ?? status
}

struct TaskDetail: View {
    @Environment(AppModel.self) private var model
    let id: String
    let title: String
    @State private var task: PhoneTask?
    @State private var loadError: String?
    @State private var draft = ""
    @State private var note: String?
    @State private var sending = false

    var body: some View {
        VStack(spacing: 0) {
            ScrollViewReader { proxy in
                ScrollView {
                    VStack(alignment: .leading, spacing: 12) {
                        if let t = task {
                            Label(label(t.status), systemImage: "circle.fill").foregroundStyle(color(t.status)).font(.footnote)
                            if let e = t.error, !e.isEmpty, t.status != "working" { Text(e).font(.footnote).foregroundStyle(.red) }
                            if let q = t.question {
                                QuestionCard(question: q) {
                                    task?.question = nil
                                    Task { await load() }
                                }
                            }
                            if let r = t.report, !r.isEmpty {
                                VStack(alignment: .leading, spacing: 6) {
                                    Text("Report").font(.headline)
                                    MarkdownView(text: r).font(.footnote)
                                }
                                .padding(12).frame(maxWidth: .infinity, alignment: .leading)
                                .background(.quaternary.opacity(0.5), in: RoundedRectangle(cornerRadius: 12))
                            }
                            ForEach(Array((t.messages ?? []).enumerated()), id: \.offset) { _, m in
                                switch m.role {
                                case "step":
                                    Label(m.text, systemImage: "wrench.and.screwdriver").font(.caption).foregroundStyle(.secondary).lineLimit(2)
                                case "user":
                                    Text(m.text).padding(10).background(Color.accentColor.opacity(0.15), in: RoundedRectangle(cornerRadius: 12))
                                        .frame(maxWidth: .infinity, alignment: .trailing)
                                default:
                                    MarkdownView(text: m.text)
                                }
                            }
                            Color.clear.frame(height: 1).id("taskBottom")
                        } else if let loadError {
                            VStack(spacing: 10) {
                                Text(loadError).font(.footnote).foregroundStyle(.red)
                                Button("Retry") { Task { await load() } }.buttonStyle(.bordered)
                            }
                            .frame(maxWidth: .infinity)
                            .padding(.top, 24)
                        } else {
                            ProgressView().frame(maxWidth: .infinity)
                        }
                        if let note { Text(note).font(.footnote).foregroundStyle(.secondary) }
                    }
                    .padding(16)
                }
                .onChange(of: task?.messages?.count ?? 0) { _, _ in
                    withAnimation { proxy.scrollTo("taskBottom", anchor: .bottom) }
                }
            }
            HStack(spacing: 8) {
                TextField(task?.status == "working" ? "Add a note for its next step" : "Tell it to carry on", text: $draft, axis: .vertical)
                    .textFieldStyle(.roundedBorder).lineLimit(1...4)
                Button { Task { await send() } } label: { Image(systemName: "arrow.up.circle.fill").font(.title2) }
                    .disabled(draft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || sending || task?.status == "waiting")
                    .accessibilityLabel("Send")
            }
            .padding(12)
        }
        .navigationTitle(title)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            if task?.status == "working" || task?.status == "waiting" {
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Stop", role: .destructive) {
                        Task {
                            do {
                                try await model.client?.taskStop(id)
                                await load()
                            } catch {
                                note = error.localizedDescription
                            }
                        }
                    }
                }
            }
        }
        .task {
            await load()
            guard let c = model.client else { return }
            // Stream live task events over SSE; fall back to 10s refresh if the stream disconnects.
            while !Task.isCancelled {
                do {
                    for try await raw in c.taskEvents(id) {
                        if raw.contains("\"message\"") || raw.contains("\"question\"") || raw.contains("\"status\"") || raw.contains("\"sync\"") {
                            await load()
                        }
                    }
                } catch {}
                if Task.isCancelled { break }
                try? await Task.sleep(for: .seconds(5))
                await load()
            }
        }
    }

    private func load() async {
        guard let c = model.client else { return }
        do {
            task = try await c.task(id)
            loadError = nil
        } catch {
            if task == nil { loadError = error.localizedDescription }
            else { note = error.localizedDescription }
        }
    }

    private func send() async {
        guard let c = model.client else { return }
        sending = true
        defer { sending = false }
        do {
            try await c.taskMessage(id, draft)
            note = task?.status == "working" ? "Kept for its next step." : "Sent: it carries on."
            draft = ""
            await load()
        } catch {
            note = error.localizedDescription
        }
    }
}
