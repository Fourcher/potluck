import SwiftUI

/// Enough Markdown for chat answers: headings, lists, quotes, code blocks with a copy
/// button, and inline bold, italics, code and links.
struct MarkdownView: View {
    let text: String

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            ForEach(Array(Self.blocks(text).enumerated()), id: \.offset) { _, b in
                switch b {
                case .code(let lang, let code): CodeBlock(lang: lang, code: code)
                case .heading(let level, let t):
                    inline(t).font(level == 1 ? .title3.bold() : level == 2 ? .headline : .subheadline.bold())
                        .padding(.top, 4)
                case .bullet(let marker, let t, let indent):
                    HStack(alignment: .firstTextBaseline, spacing: 6) {
                        Text(marker).foregroundStyle(.secondary).monospacedDigit()
                        inline(t)
                    }
                    .padding(.leading, CGFloat(indent) * 14)
                case .quote(let t):
                    inline(t).foregroundStyle(.secondary)
                        .padding(.leading, 10)
                        .overlay(alignment: .leading) { Rectangle().fill(.tertiary).frame(width: 3) }
                case .table(let headers, let rows):
                    ScrollView(.horizontal, showsIndicators: false) {
                        Grid(alignment: .leading, horizontalSpacing: 12, verticalSpacing: 6) {
                            GridRow {
                                ForEach(Array(headers.enumerated()), id: \.offset) { _, cell in
                                    inline(cell).font(.footnote.bold())
                                }
                            }
                            Divider()
                            ForEach(Array(rows.enumerated()), id: \.offset) { _, row in
                                GridRow {
                                    ForEach(Array(row.enumerated()), id: \.offset) { _, cell in
                                        inline(cell).font(.footnote)
                                    }
                                }
                            }
                        }
                        .padding(10)
                        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 10))
                    }
                case .rule: Divider()
                case .paragraph(let t): inline(t)
                }
            }
        }
        .textSelection(.enabled)
    }

    private func inline(_ s: String) -> Text {
        let opts = AttributedString.MarkdownParsingOptions(interpretedSyntax: .inlineOnlyPreservingWhitespace)
        if let a = try? AttributedString(markdown: s, options: opts) { return Text(a) }
        return Text(s)
    }

    enum Block {
        case code(String, String)
        case heading(Int, String)
        case bullet(String, String, Int)
        case quote(String)
        case table([String], [[String]])
        case rule
        case paragraph(String)
    }

    private static func splitCells(_ line: String) -> [String] {
        var s = line.trimmingCharacters(in: .whitespaces)
        if s.hasPrefix("|") { s.removeFirst() }
        if s.hasSuffix("|") { s.removeLast() }
        var cells: [String] = []
        var cur = ""
        var inCode = false
        for ch in s {
            if ch == "`" {
                inCode.toggle()
                cur.append(ch)
            } else if ch == "|" && !inCode {
                cells.append(cur.trimmingCharacters(in: .whitespaces))
                cur = ""
            } else {
                cur.append(ch)
            }
        }
        cells.append(cur.trimmingCharacters(in: .whitespaces))
        return cells
    }

    static func blocks(_ text: String) -> [Block] {
        var out: [Block] = []
        var para: [String] = []
        var quote: [String] = []
        var code: [String]?
        var fenceChar: Character = "`"
        var fenceLen = 3
        var lang = ""
        func flushPara() {
            if !para.isEmpty {
                var joined = ""
                for (i, line) in para.enumerated() {
                    if i > 0 {
                        let prev = para[i - 1]
                        joined += (prev.hasSuffix("  ") || prev.hasSuffix("\\")) ? "\n" : " "
                    }
                    joined += line
                }
                out.append(.paragraph(joined))
                para = []
            }
        }
        func flushQuote() {
            if !quote.isEmpty { out.append(.quote(quote.joined(separator: "\n"))); quote = [] }
        }
        func flush() { flushPara(); flushQuote() }

        let normalized = text.replacingOccurrences(of: "\r\n", with: "\n").replacingOccurrences(of: "\r", with: "\n")
        let lines = normalized.components(separatedBy: "\n")
        var idx = 0
        while idx < lines.count {
            let raw = lines[idx]
            let line = raw.trimmingCharacters(in: .whitespaces)
            if var activeCode = code {
                if let ch = line.first, ch == fenceChar, line.allSatisfy({ $0 == fenceChar }), line.count >= fenceLen {
                    out.append(.code(lang, activeCode.joined(separator: "\n")))
                    code = nil
                } else {
                    activeCode.append(raw)
                    code = activeCode
                }
                idx += 1
                continue
            }
            if let m = line.firstMatch(of: /^(`{3,}|~{3,})\s*(.*)$/) {
                flush()
                let mark = String(m.1)
                fenceChar = mark.first ?? "`"
                fenceLen = mark.count
                lang = String(m.2).trimmingCharacters(in: .whitespaces)
                code = []
                idx += 1
                continue
            }
            if line.isEmpty { flush(); idx += 1; continue }
            if let m = line.firstMatch(of: /^>\s?(.*)$/) {
                flushPara()
                quote.append(String(m.1))
                idx += 1
                continue
            }
            flushQuote()
            if let m = line.firstMatch(of: /^(#{1,6})\s+(.*)$/) {
                flushPara(); out.append(.heading(m.1.count, String(m.2))); idx += 1; continue
            }
            if line.firstMatch(of: /^(-{3,}|\*{3,}|_{3,})$/) != nil { flushPara(); out.append(.rule); idx += 1; continue }
            if line.contains("|"), idx + 1 < lines.count,
               lines[idx + 1].trimmingCharacters(in: .whitespaces).firstMatch(of: /^\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?$/) != nil {
                flushPara()
                let headers = splitCells(line)
                idx += 2
                var rows: [[String]] = []
                while idx < lines.count {
                    let rline = lines[idx].trimmingCharacters(in: .whitespaces)
                    if rline.isEmpty || !rline.contains("|") { break }
                    var cells = splitCells(rline)
                    if cells.count < headers.count {
                        cells.append(contentsOf: Array(repeating: "", count: headers.count - cells.count))
                    } else if cells.count > headers.count {
                        cells = Array(cells.prefix(headers.count))
                    }
                    rows.append(cells)
                    idx += 1
                }
                out.append(.table(headers, rows))
                continue
            }
            let indent = min((raw.prefix { $0 == " " }.count) / 2, 6)
            if let m = line.firstMatch(of: /^[-*+]\s+(.*)$/) {
                flushPara(); out.append(.bullet("•", String(m.1), indent)); idx += 1; continue
            }
            if let m = line.firstMatch(of: /^(\d+)[.)]\s+(.*)$/) {
                flushPara(); out.append(.bullet(m.1 + ".", String(m.2), indent)); idx += 1; continue
            }
            para.append(line)
            idx += 1
        }
        if let c = code { out.append(.code(lang, c.joined(separator: "\n"))) } // still being written
        flush()
        return out
    }
}

struct CodeBlock: View {
    let lang: String
    let code: String
    @State private var copied = false

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            HStack {
                Text(lang.isEmpty ? "code" : lang).font(.caption).foregroundStyle(.secondary)
                Spacer()
                Button {
                    UIPasteboard.general.string = code
                    copied = true
                    Task { try? await Task.sleep(for: .seconds(1.5)); copied = false }
                } label: {
                    Label(copied ? "Copied" : "Copy", systemImage: copied ? "checkmark" : "doc.on.doc").font(.caption)
                }
                .buttonStyle(.borderless)
            }
            .padding(.horizontal, 10)
            .padding(.vertical, 6)
            ScrollView(.horizontal, showsIndicators: false) {
                Text(code).font(.system(.footnote, design: .monospaced)).padding(10)
            }
        }
        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 10))
    }
}
