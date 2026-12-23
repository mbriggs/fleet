import FleetKit
import SwiftUI

/// A setting's name, then its control on the same line.
struct SettingRow<Content: View>: View {
    var label: String
    var changed = false
    @ViewBuilder var content: Content

    var body: some View {
        HStack(alignment: .top, spacing: 10) {
            Text(label).font(.fleet(13)).foregroundStyle(Theme.muted).frame(width: 96, height: 24, alignment: .leading)
                .overlay(alignment: .leading) { if changed { Circle().fill(Theme.now).frame(width: 7, height: 7).offset(x: -12).accessibilityHidden(true) } }
            content
            Spacer(minLength: 0)
        }
        .frame(minHeight: 26)
        // Or it takes only its minimum when offered less, and what's in it spills over its neighbors.
        .fixedSize(horizontal: false, vertical: true)
        .accessibilityElement(children: .contain).accessibilityHint(changed ? "Not saved yet" : "")
    }
}

/// A choice that reads as plain text until you want to change it.
struct QuietMenu<Value: Hashable>: View {
    var label: String
    var all: [Value]
    @Binding var value: Value
    /// False when the value comes from somewhere else, such as a routine's agent.
    var isOwn = true
    var name: (Value) -> String
    /// What the closed menu says, if that isn't the choice's own name.
    var shows: String?
    /// For a choice that deserves a second look.
    var tint: Color?
    @State private var pointed = false

    var body: some View {
        Menu {
            ForEach(all, id: \.self) { option in Toggle(name(option), isOn: Binding { option == value } set: { _ in value = option }) }
        } label: {
            HStack(spacing: 6) {
                Text(verbatim: shows ?? name(value)).font(.fleet(13, 500)).foregroundStyle(tint ?? (isOwn ? Theme.text : Theme.muted)).lineLimit(1)
                Image(systemName: "chevron.down").font(.system(size: 8, weight: .bold)).foregroundStyle(Theme.muted)
            }
            .padding(.horizontal, 7).frame(height: 24).background(Theme.field.opacity(pointed ? 0.9 : 0), in: .rect(cornerRadius: 4)).contentShape(.rect).onHover { pointed = $0 }
        }
        // The words line up with everything around them, not the box.
        .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).padding(.horizontal, -7).accessibilityLabel("\(label), \(shows ?? name(value))")
    }
}

/// One line of text, with a field drawn only faintly until it has the keyboard.
struct QuietField: View {
    var label: String
    @Binding var text: String
    var prompt = ""
    var mono = false
    var size = 13.0
    var bad = false
    var width: Double?
    /// Drawn as text alone until it's pointed at.
    var bare = false
    var left: () -> Void = {}
    @FocusState private var focused: Bool
    @State private var pointed = false

    var body: some View {
        TextField(text: $text) { EmptyView() }
            .textFieldStyle(.plain).font(mono ? .system(size: size - 0.5, design: .monospaced) : .fleet(size, size > 13 ? 400 : 500)).foregroundStyle(bad ? Theme.failed : Theme.text).focused($focused)
            .opacity(mono && !focused && !text.isEmpty ? 0 : 1)
            // A path's end says the most, so that's what stays when it doesn't fit.
            .overlay(alignment: .leading) { if mono, !focused { Text(verbatim: text).font(.system(size: size - 0.5, design: .monospaced)).foregroundStyle(bad ? Theme.failed : Theme.text).lineLimit(1).truncationMode(.head).allowsHitTesting(false).accessibilityHidden(true) } }
            .onKeyPress(.escape) { focused = false; return .handled }
            .onSubmit { focused = false }
            .onChange(of: focused) { if !focused { left() } }
            // A field draws its own placeholder in the text's color.
            .overlay(alignment: .leading) { if text.isEmpty { Text(prompt).font(.fleet(size)).foregroundStyle(Theme.muted).lineLimit(1).allowsHitTesting(false).accessibilityHidden(true) } }
            .padding(.horizontal, 7).frame(height: 24).frame(maxWidth: width ?? .infinity)
            .background((bare || text.isEmpty) && !focused && !pointed ? .clear : Theme.field.opacity(text.isEmpty || focused ? 0.35 : 0.6), in: .rect(cornerRadius: 4))
            .overlay { if focused { RoundedRectangle(cornerRadius: 4).strokeBorder(Theme.text, lineWidth: 1.4) } }
            .onHover { pointed = $0 }
            // The words line up with everything around them, not the box.
            .padding(.leading, -7).accessibilityLabel(label)
    }
}

/// A whole or decimal number, or nothing for no limit. What isn't a number is never kept.
private struct NumberField: View {
    var label: String
    @Binding var value: JSON
    var prompt = ""
    var unit = ""
    /// How many of what Fleet stores make one of what's shown, such as 60 for minutes.
    var scale = 1.0
    var whole = true
    var optional = false
    /// Fleet refuses less than this.
    var least = 0.0
    @State private var text = ""

    var body: some View {
        HStack(spacing: 6) {
            QuietField(label: label, text: $text, prompt: prompt, bad: parse(text) == nil, width: 58) { text = shown }
            if !unit.isEmpty, value != .null { Text(unit).font(.fleet(13)).foregroundStyle(Theme.muted).fixedSize() }
        }
        .onAppear { text = shown }
        .onChange(of: text) { if let new = parse(text), new.double != value.double { value = new } }
        // Never while it says the same thing another way, such as 0.50.
        .onChange(of: value) { if parse(text).map({ $0.double != value.double }) ?? true { text = shown } }
    }

    private var shown: String { value.double.map { ($0 / scale).formatted(.number.grouping(.never).precision(.fractionLength(0...6))) } ?? "" }

    private func parse(_ text: String) -> JSON? {
        let text = text.trimmingCharacters(in: CharacterSet(charactersIn: " $"))
        if text.isEmpty { return optional ? .null : nil }
        guard let number = Double(text), number.isFinite, number >= least, number < 1_000_000 else { return nil }
        if whole, scale == 1, number != number.rounded() { return nil }
        return whole ? .int(Int64((number * scale).rounded())) : .number(number * scale)
    }
}

/// Commands and lists, one per line, in plain text that nothing autocorrects.
private struct LinesField: View {
    var label: String
    @Binding var value: JSON
    var read: (String) -> JSON
    var write: (JSON) -> String
    @State private var text = ""

    var body: some View {
        let lines = min(max(text.components(separatedBy: "\n").count, 1), 8)
        if read(write(value)) != value {
            Text("This has values that take several lines, so change it in the file.").font(.fleet(13)).foregroundStyle(Theme.text).fixedSize(horizontal: false, vertical: true)
        } else {
            editor(lines)
        }
    }

    private func editor(_ lines: Int) -> some View {
        PlainEditor(text: $text, active: true, label: label, takesFocus: false, inset: 6) { leaveText() }
            .frame(height: Double(lines) * 15.5 + 14).background(Theme.field.opacity(0.6), in: .rect(cornerRadius: 4))
            .onChange(of: text) { if read(text) != value { value = read(text) } }
            .onChange(of: value, initial: true) { if read(text) != value { text = write(value) } }
    }
}

@MainActor func leaveText() {
    #if os(macOS)
    NSApp.keyWindow?.makeFirstResponder(nil)
    #endif
}

private let harnesses = ["claude", "codex", "agy", "script"]
private let permissions = ["read-only", "workspace-write", "full-access"]

/// What each value in a definition means, in words.
@MainActor private func words(_ key: String, _ value: String) -> String {
    let all: [String: [String: String]] = [
        "harness": ["claude": "Claude", "codex": "Codex", "agy": "Antigravity", "script": "Shell script"],
        "permissions": ["read-only": "Nothing", "workspace-write": "Its workspace", "full-access": "Anything on this Mac"],
        "workspace": ["auto": "Automatic", "lane": "Its own worktree", "main": "The main checkout", "readonly": "Read only"],
        "notify": ["quiet": "When a run fails", "always": "After every run", "never": "Never"],
        "overlap": ["skip": "Skip this one", "queue": "Wait its turn", "allow": "Run both", "cancel-previous": "Stop the old one"],
        "missed_schedule": ["coalesce": "Run once when back", "skip": "Skip it"],
        "memory": ["read-write": "Read and write", "append-only": "Read and add", "read-only": "Read only"],
        "effort": ["xhigh": "Extra high"],
        "handoff_default": ["send": "Doing the work", "ask": "Answering only", "design": "Planning first"],
        "delivery": ["pr": deliveryName("pr"), "main": deliveryName("main"), "report": deliveryName("report")],
    ]
    return all[key]?[value] ?? value.prefix(1).uppercased() + value.dropFirst()
}

/// Reads and changes one definition. Every control goes through it, so all of them make the same draft.
@MainActor private struct Settings {
    var store: Store
    var file: FleetFile
    /// The agent's own definition, whose values a routine takes on where it has none.
    var parent: FleetFile?

    var draft: Draft? { store.definitions[file] }
    func has(_ path: String) -> Bool { draft?.changes(path) == true }
    func value(_ path: String) -> Binding<JSON> { Binding { draft?[path] ?? .null } set: { store.definitions[file]?[path] = $0 } }

    /// Empty text leaves the setting out.
    func text(_ path: String) -> Binding<String> {
        Binding { draft?[path].text ?? "" } set: { store.definitions[file]?[path] = $0.allSatisfy(\.isWhitespace) ? .null : .string($0) }
    }

    /// What applies when this definition says nothing.
    func inherited(_ path: String) -> String? { parent.flatMap { store.definitions[$0]?[path].text } }

    func menu(_ label: String, _ path: String, _ all: [String], otherwise: String? = nil) -> some View {
        let own = draft?[path].text, taken = inherited(path)
        let options = (otherwise == nil && parent == nil ? [] : [""]) + (own.map { all.contains($0) ? all : all + [$0] } ?? all)
        let fallback = otherwise ?? "Same as the agent"
        return SettingRow(label: label, changed: has(path)) {
            QuietMenu(label: label, all: options, value: text(path), isOwn: own != nil, name: { $0.isEmpty ? fallback + (taken.map { ": " + words(path, $0) } ?? "") : words(path, $0) },
                      shows: own == nil ? taken.map { words(path, $0) } ?? otherwise ?? "Default" : nil, tint: own.flatMap { risk(path, $0) })
        }
    }

    /// Red for what nothing holds back, and amber for what skips a review.
    private func risk(_ path: String, _ value: String) -> Color? { path == "permissions" && value == "full-access" ? Theme.failed : path == "delivery" && value == "main" ? Theme.care : nil }

    /// For a setting whose default is one of its choices, which it then shows.
    func menu(_ label: String, _ path: String, _ all: [String], usually: String) -> some View {
        SettingRow(label: label, changed: has(path)) {
            QuietMenu(label: label, all: all, value: Binding { draft?[path].text ?? usually } set: { store.definitions[file]?[path] = $0 == usually && draft?.base[path] == .null ? .null : .string($0) }) { words(path, $0) }
        }
    }

    func model(_ prompt: String) -> some View {
        SettingRow(label: "Model", changed: has("model")) { QuietField(label: "Model", text: text("model"), prompt: inherited("model") ?? prompt) }
    }

    @ViewBuilder func effort(_ harness: String?) -> some View {
        if harness == "claude" || harness == "agy" || has("effort") { menu("Effort", "effort", ["low", "medium", "high", "xhigh", "max"], otherwise: parent == nil ? "Default" : nil) }
    }

    func command(_ label: String, _ path: String, _ help: String) -> some View {
        block(label, help) {
            LinesField(label: label, value: value(path), read: { $0.allSatisfy(\.isWhitespace) ? .null : .string($0) }, write: { $0.text ?? "" })
        }
    }

    func list(_ label: String, _ path: String, _ help: String) -> some View {
        block(label, help) {
            LinesField(label: label, value: value(path), read: { .array($0.components(separatedBy: "\n").filter { !$0.allSatisfy(\.isWhitespace) }.map(JSON.string)) }, write: { $0.list.joined(separator: "\n") })
        }
    }

    func environment() -> some View {
        let all = draft?.environment ?? [:], long = all.filter { $0.value.contains("\n") }
        let shown = Binding<JSON> { .object((draft?.environment ?? [:]).filter { !$0.value.contains("\n") }.mapValues(JSON.string)) } set: { new in
            if case .object(let new) = new { store.definitions[file]?.environment = new.compactMapValues(\.text).merging(long) { mine, _ in mine } }
        }
        return block("Environment", "NAME=value, one per line." + (long.isEmpty ? "" : " Change \(long.keys.sorted().formatted(.list(type: .and))) in the file, since it takes several lines.")) {
            LinesField(label: "Environment", value: shown) { text in
                .object(Dictionary(text.components(separatedBy: "\n").filter { !$0.allSatisfy(\.isWhitespace) }.map { line in
                    let parts = line.split(separator: "=", maxSplits: 1, omittingEmptySubsequences: false).map(String.init)
                    return (parts[0].trimmingCharacters(in: .whitespaces), .string(parts.count == 2 ? parts[1] : ""))
                }, uniquingKeysWith: { $1 }))
            } write: { value in
                if case .object(let all) = value { all.sorted { $0.key < $1.key }.map { $0.key + "=" + ($0.value.text ?? "") }.joined(separator: "\n") } else { "" }
            }
        }
    }

    func check(_ label: String, on: Bool, tint: Color = Theme.text, set: @escaping (Bool) -> Void) -> some View {
        Button { set(!on) } label: {
            HStack(spacing: 8) {
                Image(systemName: on ? "checkmark.square.fill" : "square").font(.system(size: 13)).foregroundStyle(on ? tint : Theme.muted)
                Text(label).font(.fleet(13)).foregroundStyle(Theme.text)
            }
            .frame(minHeight: 24).contentShape(.rect)
        }
        .buttonStyle(.plain).accessibilityAddTraits(on ? .isSelected : [])
    }

    private func block(_ label: String, _ help: String, @ViewBuilder _ content: () -> some View) -> some View {
        VStack(alignment: .leading, spacing: 5) {
            Text(label).font(.fleet(13)).foregroundStyle(Theme.muted)
            content()
            Text(help).font(.fleet(12)).foregroundStyle(Theme.muted).fixedSize(horizontal: false, vertical: true)
        }
        .padding(.vertical, 6)
    }
}

/// Folds away what's rarely changed, but says what's in there.
private struct More<Content: View>: View {
    var title = "More"
    var changed = false
    var summary: [String]
    /// Red when what's folded away lets it change anything.
    var isRisky = false
    @Binding var isOpen: Bool
    @ViewBuilder var content: Content

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            Button { isOpen.toggle() } label: {
                HStack(alignment: .firstTextBaseline, spacing: 7) {
                    Image(systemName: "chevron.right").font(.system(size: 8, weight: .bold)).rotationEffect(.degrees(isOpen ? 90 : 0)).foregroundStyle(Theme.muted).accessibilityHidden(true)
                    Text(title).font(.fleet(13, 560)).foregroundStyle(Theme.text)
                    if changed, !isOpen { Circle().fill(Theme.now).frame(width: 7, height: 7).accessibilityLabel("Unsaved changes") }
                    if !isOpen, !summary.isEmpty { Text(summary.joined(separator: ", ")).font(.fleet(13)).foregroundStyle(isRisky ? Theme.failed : Theme.muted).lineLimit(1) }
                }
                .frame(height: 26).contentShape(.rect)
            }
            .buttonStyle(.plain).accessibilityValue(isOpen ? "Shown" : "Hidden")
            if isOpen { content }
        }
    }
}

/// How an agent runs, beside what it does.
struct AgentSettings: View {
    var store: Store
    var state: WindowState
    var agent: String
    var suggestion: AgentDetail.Suggestion?

    var body: some View {
        @Bindable var state = state
        let set = Settings(store: store, file: .agent(agent))
        if let draft = set.draft {
            let harness = draft["harness"].text, hasRepo = draft["repo"].text != nil
            // What you've changed stays in view, since it's saved whether or not it still applies.
            let shows = { (path: String, applies: Bool) in applies || set.has(path) }
            VStack(alignment: .leading, spacing: 5) {
                set.menu("Runs with", "harness", harnesses)
                if shows("model", harness != "script") { set.model("Default") }
                set.effort(harness)
                gap
                SettingRow(label: "Repository", changed: set.has("repo")) {
                    QuietField(label: "Repository", text: set.text("repo"), prompt: "None", mono: hasRepo)
                    #if os(macOS)
                    Button { choose() } label: { Image(systemName: "folder").font(.system(size: 12)).foregroundStyle(Theme.muted).frame(width: 22, height: 24).contentShape(.rect) }
                        .buttonStyle(.plain).help("Choose a folder").accessibilityLabel("Choose a repository")
                    #endif
                }
                if shows("workspace", hasRepo) || set.has("delivery") || set.has("handoff_default") {
                    set.menu("Workspace", "workspace", ["auto", "lane", "main", "readonly"])
                    set.menu("Delivers by", "delivery", ["pr", "main", "report"])
                    set.menu("Responds by", "handoff_default", ["send", "ask", "design"], usually: "send")
                }
                set.menu("Can change", "permissions", permissions)
                set.menu("Tells you", "notify", ["quiet", "always", "never"])
                gap
                Text("Each run stops at").font(.fleet(13, 640)).foregroundStyle(Theme.text).frame(height: 26).accessibilityAddTraits(.isHeader)
                SettingRow(label: "Time", changed: set.has("guardrails.timeout_secs")) { NumberField(label: "Time in minutes", value: set.value("guardrails.timeout_secs"), unit: "min", scale: 60, least: 1 / 60) }
                if shows("guardrails.max_turns", harness != "script") {
                    SettingRow(label: "Turns", changed: set.has("guardrails.max_turns")) { NumberField(label: "Turns", value: set.value("guardrails.max_turns"), prompt: "No limit", optional: true, least: 1) }
                }
                if shows("guardrails.max_budget_usd", harness == "claude") {
                    SettingRow(label: "Cost", changed: set.has("guardrails.max_budget_usd")) { NumberField(label: "Cost in dollars", value: set.value("guardrails.max_budget_usd"), prompt: "No limit", unit: "dollars", whole: false, optional: true, least: 0.000_001) }
                }
                if let suggestion, state.suggested != nil {
                    HStack(alignment: .firstTextBaseline, spacing: 10) {
                        Text((suggestion.sampleSessions == 1 ? "Its last run suggests " : "Its last \(suggestion.sampleSessions) runs suggest ") + suggestion.suggested.text + ".").font(.fleet(12.5)).foregroundStyle(Theme.muted).fixedSize(horizontal: false, vertical: true)
                        Button("Use that") { store.fill(suggestion.suggested, agent) }.buttonStyle(FleetButton(look: .plain, ink: Theme.text)).tip(.limits, "Put the suggested limits in the fields")
                    }
                    .padding(.vertical, 5)
                }
                SettingRow(label: "Pauses after", changed: set.has("guardrails.max_consecutive_failures")) {
                    NumberField(label: "Failures in a row before its schedules pause", value: set.value("guardrails.max_consecutive_failures"), unit: "failures in a row")
                }
                gap
                More(changed: Self.rare.contains(where: set.has) || draft.changesEnvironment, summary: summary(draft), isOpen: $state.showsMore) { more(set, draft) }
            }
        }
    }

    private var gap: some View { Theme.rule.opacity(0.6).frame(height: 1).padding(.vertical, 12) }

    @ViewBuilder private func more(_ set: Settings, _ draft: Draft) -> some View {
        set.menu("If still running", "overlap", ["skip", "queue", "allow", "cancel-previous"])
        SettingRow(label: "Waits", changed: set.has("guardrails.ask_park_grace_secs")) {
            NumberField(label: "Seconds it waits for an answer before it parks", value: set.value("guardrails.ask_park_grace_secs"), unit: "s for an answer")
        }
        set.command("Check before a run", "pre_check", "The run is skipped unless this command succeeds.")
        set.command("Check after a run", "post_check", "The run counts as failed unless this command succeeds.")
        set.list("Secrets", "secrets", "Names from Fleet’s secrets file, one per line.")
        set.environment()
        set.list("Extra arguments", "extra_args", "Passed to the program, one per line.")
        VStack(alignment: .leading, spacing: 0) {
            Text("Also allowed to").font(.fleet(13)).foregroundStyle(Theme.muted).padding(.bottom, 2)
            ForEach([("dispatch_agents", "Direct other agents, as Ops does"), ("manage_schedules", "Change schedules"), ("write_shared_memory", "Write shared notes")], id: \.0) { id, name in
                let all = draft["capabilities"].list
                set.check(name, on: all.contains(id), tint: id == "dispatch_agents" ? Theme.ops : Theme.text) { on in store.definitions[set.file]?["capabilities"] = .array((on ? all + [id] : all.filter { $0 != id }).map(JSON.string)) }
            }
            let linked = draft["channel"].text != nil
            set.check("Answer you on Telegram", on: linked, tint: Theme.ops) { on in store.definitions[set.file]?["channel"] = on ? .string("telegram_default") : .null }
        }
        .padding(.vertical, 6)
    }

    private static let rare = ["overlap", "guardrails.ask_park_grace_secs", "pre_check", "post_check", "secrets", "extra_args", "capabilities", "channel"]

    private func summary(_ draft: Draft) -> [String] {
        let env = draft.environment.count
        let checks = [draft["pre_check"], draft["post_check"]].count { $0.text != nil }
        return [checks > 0 ? counted(checks, "check", "checks") : nil, draft["secrets"].list.isEmpty ? nil : counted(draft["secrets"].list.count, "secret", "secrets"),
                env > 0 ? counted(env, "variable", "variables") : nil, draft["extra_args"].list.isEmpty ? nil : "extra arguments",
                draft["capabilities"].list.isEmpty ? nil : "extra access", draft["channel"].text == nil ? nil : "Telegram"].compactMap { $0 }
    }

    #if os(macOS)
    private func choose() {
        let panel = NSOpenPanel()
        (panel.canChooseDirectories, panel.canChooseFiles) = (true, false)
        if panel.runModal() == .OK, let folder = panel.url { store.definitions[.agent(agent)]?["repo"] = .string((folder.path(percentEncoded: false) as NSString).abbreviatingWithTildeInPath) }
    }
    #endif
}

/// When and how one routine runs. What it doesn't set comes from its agent, and is drawn quieter.
struct RoutineSettings<Middle: View>: View {
    var store: Store
    var state: WindowState
    var routine: String
    var agent: String
    @ViewBuilder var instructions: Middle

    var body: some View {
        @Bindable var state = state
        let set = Settings(store: store, file: .routine(routine, agent: agent), parent: .agent(agent)), parent = store.definitions[.agent(agent)]
        if let draft = set.draft {
            let harness = parent?["harness"].text
            VStack(alignment: .leading, spacing: 16) {
            VStack(alignment: .leading, spacing: 2) {
                SettingRow(label: "Purpose", changed: set.has("description")) {
                    QuietField(label: "Purpose", text: Binding { draft["description"].text ?? "" } set: { store.definitions[set.file]?["description"] = .string($0) }, prompt: "What it’s for")
                }
                SettingRow(label: "Runs", changed: set.has("schedule")) { ScheduleField(schedule: set.text("schedule"), discards: state.discards) }
            }
            .frame(maxWidth: 440, alignment: .leading)
            instructions
            // Folded, since most routines take all of it from their agent.
            More(title: "Settings of its own", changed: Self.own.contains(where: set.has), summary: summary(draft), isRisky: draft["permissions"].text == "full-access", isOpen: $state.showsMoreOfRoutine) {
                if harness != "script" || set.has("model") { set.model("Default") }
                set.effort(harness)
                set.menu("Can change", "permissions", Array(permissions.prefix((parent?["permissions"].text.flatMap(permissions.firstIndex) ?? 2) + 1)))
                if parent?["repo"].text != nil || set.has("delivery") { set.menu("Delivers by", "delivery", ["pr", "main", "report"]) }
                set.menu("Tells you", "notify", ["quiet", "always", "never"])
                    set.menu("Notes", "memory", ["read-write", "append-only", "read-only"], usually: "read-write")
                    set.menu("If still running", "overlap", ["skip", "queue", "allow", "cancel-previous"], usually: "skip")
                    set.menu("If missed", "missed_schedule", ["coalesce", "skip"], usually: "coalesce")
                    set.command("Check before a run", "pre_check", "The run is skipped unless this command succeeds.")
                    if draft["review_only"].isOn || parent?["capabilities"].list.contains("dispatch_agents") == true {
                        set.check("Only review threads", on: draft["review_only"].isOn) { store.definitions[set.file]?["review_only"] = $0 ? .bool(true) : .null }
                    }
                Text("What’s in grey comes from \(agent).").font(.fleet(12)).foregroundStyle(Theme.muted).padding(.top, 4)
            }
            .frame(maxWidth: 440, alignment: .leading)
            }
        }
    }

    private static var own: [String] { ["model", "effort", "permissions", "delivery", "notify", "memory", "overlap", "missed_schedule", "pre_check", "review_only"] }

    private func summary(_ draft: Draft) -> [String] {
        let all = [draft["model"].text] + ["effort", "permissions", "delivery", "notify"].map { path in draft[path].text.map { words(path, $0) } } + [
            draft["memory"].text.flatMap { $0 == "read-write" ? nil : "notes: " + words("memory", $0).lowercased() }, draft["overlap"].text.flatMap { $0 == "skip" ? nil : "if still running: " + words("overlap", $0).lowercased() },
            draft["missed_schedule"].text.flatMap { $0 == "coalesce" ? nil : "if missed: " + words("missed_schedule", $0).lowercased() }, draft["review_only"].isOn ? "only reviews threads" : nil, draft["pre_check"].text == nil ? nil : "a check first"]
        let found = all.compactMap { $0 }
        return found.isEmpty ? ["none, so it runs as \(agent) does"] : found
    }
}

/// The usual schedules as choices, and cron for the rest.
struct ScheduleField: View {
    /// Empty when it only runs if asked.
    @Binding var schedule: String
    var discards: Int
    @State private var time = ""
    /// Stays on while you type, since half a schedule can look like one of the simpler ones.
    @State private var custom = false

    private enum Kind: String, CaseIterable { case never = "Only when asked", minutes = "Every few minutes", hourly = "Every hour", days = "At a set time", custom = "Custom" }

    var body: some View {
        let now = Repeat(schedule)
        VStack(alignment: .leading, spacing: 4) {
            Wrap(spacing: 12) {
                QuietMenu(label: "Runs", all: Kind.allCases, value: Binding { kind(now) } set: { pick($0) }, name: \.rawValue)
                switch custom ? .custom(schedule) : now {
                case .never: EmptyView()
                case .minutes(let step):
                    QuietMenu(label: "How often", all: Repeat.steps, value: Binding { step } set: { set(.minutes($0)) }) { "Every \($0) minutes" }
                case .hourly(let minute):
                    QuietMenu(label: "Minute", all: Array(Set(Array(stride(from: 0, to: 60, by: 5)) + [minute])).sorted(), value: Binding { minute } set: { set(.hourly(minute: $0)) }) { String(format: "at :%02d", $0) }
                case .at(let days, let hour, let minute):
                    QuietMenu(label: "Days", all: Repeat.Days.allCases, value: Binding { days } set: { set(.at($0, hour: hour, minute: minute)) }, name: name)
                    HStack(spacing: 12) {
                        Text("at").font(.fleet(13)).foregroundStyle(Theme.muted)
                        QuietField(label: "Time", text: $time, prompt: "09:00", bad: hourAndMinute(time) == nil, width: 58) { time = shown(hour, minute) }
                    }
                    .onChange(of: [hour, minute], initial: true) { if hourAndMinute(time).map({ [$0.hour, $0.minute] }) != [hour, minute] { time = shown(hour, minute) } }
                    .onChange(of: time) { if let new = hourAndMinute(time), [new.hour, new.minute] != [hour, minute] { set(.at(days, hour: new.hour, minute: new.minute)) } }
                case .custom:
                    QuietField(label: "Cron schedule", text: $schedule, prompt: "30 2 * * *", mono: true, width: 150)
                }
            }
            if kind(now) == .custom {
                let words = describe(schedule: schedule.trimmingCharacters(in: .whitespaces))
                Text(schedule.isEmpty || words == schedule.trimmingCharacters(in: .whitespaces) ? "Minute, hour, day of the month, month, day of the week." : words + ".").font(.fleet(12)).foregroundStyle(Theme.muted)
            }
        }
        .onAppear(perform: settle)
        .onChange(of: discards) { settle() }
    }

    private func settle() { if case .custom = Repeat(schedule) { custom = true } else { custom = false } }

    private func shown(_ hour: Int, _ minute: Int) -> String { String(format: "%02d:%02d", hour, minute) }

    private func name(_ days: Repeat.Days) -> String {
        switch days {
        case .every: "Every day"
        case .weekdays: "Weekdays"
        case .weekends: "Weekends"
        case .monday: "Mondays"
        case .tuesday: "Tuesdays"
        case .wednesday: "Wednesdays"
        case .thursday: "Thursdays"
        case .friday: "Fridays"
        case .saturday: "Saturdays"
        case .sunday: "Sundays"
        }
    }

    private func kind(_ now: Repeat) -> Kind {
        if custom { return .custom }
        return switch now {
        case .never: .never
        case .minutes: .minutes
        case .hourly: .hourly
        case .at: .days
        case .custom: .custom
        }
    }

    private func set(_ new: Repeat) { schedule = new.cron ?? "" }

    private func pick(_ kind: Kind) {
        custom = kind == .custom
        switch kind {
        case .never: set(.never)
        case .minutes: set(.minutes(15))
        case .hourly: set(.hourly(minute: 0))
        case .days: set(.at(.every, hour: 9, minute: 0))
        // Starts from what it was, as cron.
        case .custom: break
        }
    }
}
