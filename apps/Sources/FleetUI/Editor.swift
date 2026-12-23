import FleetKit
import SwiftUI

#if os(macOS)
/// Plain monospaced text. SwiftUI's editor can turn straight quotes and dashes into curly ones, which
/// would break the settings and commands in these files.
struct PlainEditor: NSViewRepresentable {
    @Binding var text: String
    var active: Bool
    var label: String
    var takesFocus = true
    var inset = 10.0
    var escape: () -> Void

    final class Coordinator: NSObject, NSTextViewDelegate {
        var parent: PlainEditor
        init(_ parent: PlainEditor) { self.parent = parent }

        func textDidChange(_ notification: Notification) {
            if let view = notification.object as? NSTextView { parent.text = view.string }
        }

        func textView(_ view: NSTextView, doCommandBy command: Selector) -> Bool {
            guard command == #selector(NSResponder.cancelOperation(_:)) else { return false }
            parent.escape()
            return true
        }
    }

    /// Takes the keyboard as soon as it's on screen.
    private final class Focusing: NSTextView {
        var takesFocus = true

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            if takesFocus { window?.makeFirstResponder(self) }
        }
    }

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeNSView(context: Context) -> NSScrollView {
        let scroll = NSScrollView(), view = Focusing()
        view.takesFocus = takesFocus
        scroll.drawsBackground = false
        scroll.hasVerticalScroller = true
        scroll.documentView = view
        view.autoresizingMask = .width
        view.isVerticallyResizable = true
        view.maxSize = NSSize(width: Double.greatestFiniteMagnitude, height: .greatestFiniteMagnitude)
        view.delegate = context.coordinator
        view.isRichText = false
        view.allowsUndo = true
        view.usesFindBar = true
        view.isAutomaticQuoteSubstitutionEnabled = false
        view.isAutomaticDashSubstitutionEnabled = false
        view.isAutomaticTextReplacementEnabled = false
        view.isAutomaticSpellingCorrectionEnabled = false
        view.isContinuousSpellCheckingEnabled = false
        view.smartInsertDeleteEnabled = false
        view.drawsBackground = false
        view.font = .monospacedSystemFont(ofSize: 12.5, weight: .regular)
        view.textColor = NSColor(Theme.text)
        view.insertionPointColor = NSColor(Theme.text)
        view.textContainerInset = NSSize(width: inset, height: inset == 10 ? 12 : inset)
        // Wraps to the panel instead of scrolling sideways.
        view.textContainer?.widthTracksTextView = true
        view.isHorizontallyResizable = false
        view.setAccessibilityLabel(label)
        view.string = text
        view.setSelectedRange(NSRange())
        return scroll
    }

    func updateNSView(_ scroll: NSScrollView, context: Context) {
        let was = context.coordinator.parent.active
        context.coordinator.parent = self
        guard let view = scroll.documentView as? NSTextView else { return }
        if view.string != text { view.string = text }
        guard active != was else { return }
        // While a question is open, Return and Escape belong to it.
        Task { view.window?.makeFirstResponder(active ? view : nil) }
    }
}
#else
struct PlainEditor: View {
    @Binding var text: String
    var active: Bool
    var label: String
    var takesFocus = true
    var inset = 10.0
    var escape: () -> Void

    var body: some View {
        TextEditor(text: $text).font(.system(size: 13, design: .monospaced)).autocorrectionDisabled().textInputAutocapitalization(.never)
            .scrollContentBackground(.hidden).accessibilityLabel(label)
    }
}
#endif

func copyText(_ text: String) {
    #if os(macOS)
    NSPasteboard.general.clearContents()
    NSPasteboard.general.setString(text, forType: .string)
    #else
    UIPasteboard.general.string = text
    #endif
}

extension WindowState {
    /// Opens the editor once the file has loaded. If you've gone elsewhere by then, it stays shut.
    public func edit(_ file: FleetFile, _ store: Store) {
        guard overlay == nil else { return }
        // Instructions are edited where they are.
        guard case .memory = file else { writing = writing == file ? nil : file; return }
        let from = (page, store.lane)
        Task {
            guard await store.edit(file) else { return }
            if overlay == nil, (page, store.lane) == from { overlay = .edit(file) } else if store.edits[file]?.isChanged == false { store.discard(file) }
        }
    }

    /// Leaves the text you're typing in. False when there's nothing to leave, so Escape can close the page.
    public func stopTyping(inText: Bool) -> Bool {
        guard page == .definition, overlay == nil, confirming == nil, inText || writing != nil else { return false }
        leaveText()
        writing = nil
        return true
    }

    /// Closes whatever covers the window, as Escape would.
    public func closePanel(_ store: Store) {
        if case .edit(let file) = overlay { closeEditor(file, store) } else { overlay = nil }
    }

    /// Closes the editor, after asking if that would lose anything.
    func closeEditor(_ file: FleetFile, _ store: Store) {
        if store.edits[file]?.isChanged == true { confirming = .discard(file) } else {
            store.discard(file)
            overlay = nil
        }
    }

    public func save(_ store: Store) {
        guard case .edit(let file) = overlay else {
            guard overlay == nil, page == .definition, let agent = store.lane else { return }
            confirming = nil
            // A field gives its text up as it loses the keyboard.
            leaveText()
            Task { if await store.saveDefinitions(of: agent), store.lane == agent { writing = nil } }
            return
        }
        confirming = nil
        Task { if await store.save(file), store.edits[file]?.isChanged == false { close(file, store) } }
    }

    /// Saves your version over the one that changed.
    public func replaceTheirs(_ store: Store) {
        guard let file = clash(store) else { return }
        guard case .memory = file else { store.resolve(file, keepingMine: true); save(store); return }
        Task { if await store.replaceTheirs(file), store.edits[file]?.isChanged == false { close(file, store) } }
    }

    public func useTheirs(_ store: Store) {
        guard let file = clash(store) else { return }
        if case .memory = file { store.useTheirs(file) } else { store.resolve(file, keepingMine: false); writing = nil }
    }

    /// What's on screen that changed while you were editing it.
    public func clash(_ store: Store) -> FleetFile? {
        if case .edit(let file) = overlay { return store.edits[file]?.theirs == nil ? nil : file }
        guard overlay == nil, page == .definition, let agent = store.lane else { return nil }
        // Not one that's folded away, which its shortcuts would settle unseen.
        return ([routine.map { .routine($0, agent: agent) }, .agent(agent)] as [FleetFile?]).compactMap { $0 }.first { store.definitions[$0]?.theirs != nil }
    }

    /// True when ⌘S would save something.
    public func canSave(_ store: Store) -> Bool {
        guard clash(store) == nil else { return false }
        if case .edit(let file) = overlay { return store.edits[file]?.isChanged == true }
        guard overlay == nil, page == .definition, let agent = store.lane else { return false }
        let unsaved = store.unsaved(of: agent)
        return !unsaved.isEmpty && unsaved.allSatisfy { store.definitions[$0]?.theirs == nil }
    }

    /// Opens something with unsaved changes, wherever that's edited.
    public func show(_ file: FleetFile, _ store: Store) {
        switch file {
        case .memory: overlay = .edit(file)
        case .agent(let name): overlay = nil; openDefinition(of: name, store)
        case .routine(let name, let agent): overlay = nil; open(routine: name, of: agent, store)
        }
    }

    /// Leaves another panel that opened during the save alone.
    fileprivate func close(_ file: FleetFile, _ store: Store) {
        store.discard(file)
        if overlay == .edit(file) { overlay = nil }
    }
}

/// Edits one file over the window. The draft belongs to the file, not to what's behind the panel.
struct EditorPanel: View {
    var store: Store
    var state: WindowState
    var file: FleetFile
    @State private var theirs: [(id: Int, text: String, new: Bool)] = []

    var body: some View {
        let edit = store.edits[file], busy = store.working.contains(Store.key(file)), asking = state.confirming == .discard(file)
        Overlay(title: file.name, width: edit?.theirs?.content == nil ? 820 : 1180, escapes: !asking, close: { state.closeEditor(file, store) }) {
            VStack(alignment: .leading, spacing: 0) {
                if asking {
                    ConfirmRow(question: "Discard your changes?", detail: "What you typed since the last save is lost.", verb: "Discard", state: state) {
                        state.close(file, store)
                    }
                    .padding(14)
                }
                if let changed = edit?.theirs { conflict(changed, busy: busy) }
                HStack(spacing: 0) {
                    PlainEditor(text: Binding { store.edits[file]?.text ?? "" } set: { store.edits[file]?.text = $0 },
                                active: !asking, label: "Your version of \(file.name)") { state.closeEditor(file, store) }
                    if edit?.theirs?.content != nil {
                        Theme.rule.frame(width: 1)
                        ScrollView {
                            LazyVStack(alignment: .leading, spacing: 0) {
                                ForEach(theirs, id: \.id) { line in
                                    Text(verbatim: line.text.isEmpty ? " " : clean(line.text)).padding(.horizontal, 12)
                                        .frame(maxWidth: .infinity, alignment: .leading).background { if line.new { Rectangle().fill(Theme.waiting) } }
                                        .accessibilityLabel((line.new ? "New: " : "") + line.text)
                                }
                            }
                            .font(.system(size: 12.5, design: .monospaced)).textSelection(.enabled).padding(.vertical, 12)
                        }
                        .accessibilityLabel("What the file holds now")
                    }
                }
                .foregroundStyle(Theme.text).frame(maxWidth: .infinity, maxHeight: .infinity)
                Theme.rule.frame(height: 1)
                HStack(spacing: 14) {
                    if let notice = store.problems[Store.key(file)] { NoticeRow(notice: notice) } else {
                        Text("Agents see your changes the next time they read this.").font(.fleet(12.5)).foregroundStyle(Theme.muted).lineLimit(2)
                    }
                    Spacer(minLength: 0)
                    if edit?.theirs == nil {
                        Button { state.save(store) } label: {
                            HStack(spacing: 10) { Text(busy ? "Saving" : "Save"); Text(Shortcut.save.keys).font(.time(11)).opacity(0.75).accessibilityHidden(true) }
                        }
                        .buttonStyle(FleetButton(look: .solid)).disabled(busy || store.offline != nil || edit?.isChanged != true).fixedSize().tip(.save, "Save these changes")
                    }
                }
                .padding(.horizontal, 20).padding(.vertical, 12)
            }
        }
        .onChange(of: edit?.theirs, initial: true) { _, now in
            theirs = now?.content == nil ? [] : (edit?.theirLines ?? []).enumerated().map { ($0.offset, $0.element.text, $0.element.new) }
        }
    }

    private func conflict(_ now: Version, busy: Bool) -> some View {
        VStack(alignment: .leading, spacing: 9) {
            Text(now.content == nil ? "This was deleted while you were editing" : "This file changed while you were editing").font(.fleet(14, 620)).foregroundStyle(Theme.text)
            Text(now.content != nil ? "What it holds now is on the right, with new lines marked. You can copy from there into yours before saving."
                : "Your text is still here.")
                .font(.fleet(13)).foregroundStyle(Theme.muted).fixedSize(horizontal: false, vertical: true)
            HStack(spacing: 8) {
                Button(now.content == nil ? "Save as a new file" : "Save mine over it") { state.replaceTheirs(store) }.tip(.replace)
                if now.content != nil { Button("Drop mine and use it") { store.useTheirs(file) }.tip(.useTheirs) } else {
                    Button("Copy my text") { copyText(store.edits[file]?.text ?? "") }
                }
            }
            .buttonStyle(FleetButton(look: .outline)).disabled(busy || store.offline != nil)
        }
        .padding(.horizontal, 20).padding(.vertical, 14).frame(maxWidth: .infinity, alignment: .leading)
        .overlay(alignment: .bottom) { Theme.rule.frame(height: 1) }
    }
}

/// Opens the editor, or goes back to a draft that was left open.
struct EditButton: View {
    var store: Store
    var state: WindowState
    var file: FleetFile

    var body: some View {
        Button(store.edits[file]?.isChanged == true ? "Continue editing" : "Edit") { state.edit(file, store) }
            .buttonStyle(FleetButton(look: .plain, ink: Theme.muted)).disabled(store.offline != nil).tip(.edit)
    }
}
