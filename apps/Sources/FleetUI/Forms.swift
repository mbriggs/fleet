import FleetKit
import SwiftUI

struct Field: View {
    var label: String
    var prompt: String
    @Binding var text: String
    var mono = false
    var takesFocus = false
    @FocusState private var focused: Bool

    init(_ label: String, text: Binding<String>, prompt: String = "", mono: Bool = false, focused: Bool = false) {
        (self.label, self.prompt, _text, self.mono, takesFocus) = (label, prompt, text, mono, focused)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 5) {
            Text(label).font(.fleet(12.5)).foregroundStyle(Theme.muted).accessibilityHidden(true)
            TextField(text: $text) { Text(prompt).foregroundStyle(Theme.muted) }
                .textFieldStyle(.plain).font(mono ? .system(size: 13, design: .monospaced) : .fleet(14)).foregroundStyle(Theme.text).focused($focused)
                .padding(.horizontal, 10).frame(height: 32).background(Theme.raised, in: .rect(cornerRadius: 4))
                .overlay { RoundedRectangle(cornerRadius: 4).strokeBorder(focused ? Theme.text : Theme.rule, lineWidth: focused ? 1.6 : 1) }
                .accessibilityLabel(label)
        }
        .onAppear { if takesFocus { focused = true } }
    }
}

/// A few exclusive choices side by side.
struct Choices<Value: Hashable>: View {
    var all: [Value]
    @Binding var picked: Value
    var name: (Value) -> String

    var body: some View {
        HStack(spacing: 0) {
            ForEach(all, id: \.self) { option in
                let on = picked == option
                Button { picked = option } label: {
                    Text(name(option)).font(.fleet(12.5, 560)).foregroundStyle(on ? Theme.ground : Theme.muted)
                        .padding(.horizontal, 11).frame(height: 23).background(on ? Theme.accent : .clear).contentShape(.rect)
                }
                .buttonStyle(.plain).accessibilityAddTraits(on ? .isSelected : [])
            }
        }
        .clipShape(.rect(cornerRadius: 4)).overlay { RoundedRectangle(cornerRadius: 4).strokeBorder(Theme.rule) }.fixedSize()
    }
}

/// A labelled menu for choices that are too many to sit side by side.
private struct Picked<Value: Hashable>: View {
    var label: String
    var all: [Value]
    @Binding var value: Value
    var name: (Value) -> String

    var body: some View {
        VStack(alignment: .leading, spacing: 5) {
            Text(label).font(.fleet(12.5)).foregroundStyle(Theme.muted).accessibilityHidden(true)
            Menu {
                ForEach(all, id: \.self) { option in Toggle(name(option), isOn: Binding { option == value } set: { _ in value = option }) }
            } label: {
                HStack {
                    Text(name(value)).font(.fleet(14)).foregroundStyle(Theme.text)
                    Spacer(minLength: 6)
                    Image(systemName: "chevron.down").font(.system(size: 9, weight: .semibold)).foregroundStyle(Theme.muted)
                }
                .padding(.horizontal, 10).frame(height: 32).background(Theme.raised, in: .rect(cornerRadius: 4))
                .overlay { RoundedRectangle(cornerRadius: 4).strokeBorder(Theme.rule) }.contentShape(.rect)
            }
            .menuStyle(.button).buttonStyle(.plain).menuIndicator(.hidden).accessibilityLabel("\(label), \(name(value))")
        }
    }
}

/// A form's main button, which ⌘↩ also presses. SwiftUI ignores a button's own ⌘↩ until the keyboard
/// has moved off the form's first field, so on a Mac the window's key handler runs `submit` instead.
/// `action` has to check for itself that the form is ready.
struct SubmitButton: View {
    var state: WindowState
    var verb: String
    var ready: Bool
    var action: () -> Void
    @State private var id = UUID()

    var body: some View {
        let button = Button(action: action) { HStack(spacing: 10) { Text(verb); Text("⌘↩").font(.time(11)).opacity(0.75).accessibilityHidden(true) } }
            .buttonStyle(FleetButton(look: .solid)).disabled(!ready).fixedSize().help("\(verb) (⌘↩)")
        #if os(macOS)
        button.onAppear { state.submits.append((id, state.overlay, action)) }.onDisappear { state.submits.removeAll { $0.id == id } }
        #else
        button.keyboardShortcut(.return)
        #endif
    }
}

/// The last row of a form: what's wrong, or what happens next, then the button.
private struct Finish: View {
    var store: Store
    var state: WindowState
    var key, hint, verb: String
    var ready: Bool
    var action: () -> Void

    var body: some View {
        let busy = store.working.contains(key)
        HStack(alignment: .center, spacing: 14) {
            if let notice = store.problems[key] { NoticeRow(notice: notice) } else {
                Text(hint).font(.fleet(12.5)).foregroundStyle(Theme.muted).fixedSize(horizontal: false, vertical: true)
            }
            Spacer(minLength: 0)
            SubmitButton(state: state, verb: verb, ready: ready && !busy && store.offline == nil, action: action)
        }
    }
}

/// Fleet names agents and routines this way. It checks again when you create one.
func slug(_ text: String) -> String {
    text.lowercased().map { $0.isLetter || $0.isNumber || $0 == "_" ? String($0) : "-" }.joined()
        .split(separator: "-", omittingEmptySubsequences: true).joined(separator: "-")
}

struct RoutineForm: Equatable {
    var name = "", template = "default", schedule = "", purpose = ""
    var starts: Template { Template.routines.first { $0.id == template } ?? Template.routines[0] }
}

struct NewRoutine: View {
    var store: Store
    var state: WindowState
    var agent: String
    @FocusState private var focused: Bool

    var body: some View {
        let form = Binding { state.routineForms[agent] ?? RoutineForm() } set: { state.routineForms[agent] = $0 }
        let now = form.wrappedValue, cron = now.schedule.trimmingCharacters(in: .whitespaces)
        // A schedule you haven't touched follows the template.
        let template = Binding { now.template } set: { picked in
            var next = now
            next.template = picked
            if now.schedule == now.starts.schedule { next.schedule = next.starts.schedule }
            form.wrappedValue = next
        }
        Overlay(title: "New routine for \(agent)", width: 560, close: { state.overlay = nil }) {
            VStack(alignment: .leading, spacing: 14) {
                HStack(alignment: .top, spacing: 14) {
                    Field("Name", text: form.name, prompt: "nightly-tests").focused($focused)
                    Picked(label: "Start from", all: Template.routines.map(\.id), value: template) { id in Template.routines.first { $0.id == id }!.name }
                }
                Field("What it’s for", text: form.purpose, prompt: "Run the slow tests overnight")
                VStack(alignment: .leading, spacing: 6) {
                    Field("Schedule, or leave it empty to run it yourself", text: form.schedule, prompt: "30 2 * * *", mono: true)
                    let words = describe(schedule: cron)
                    Text(cron.isEmpty ? "Minute, hour, day of the month, month, day of the week." : words == cron ? "Fleet checks this when you create it." : words + ".")
                        .font(.fleet(12.5)).foregroundStyle(Theme.muted)
                }
                Finish(store: store, state: state, key: Store.newRoutine, hint: now.starts.help + (cron.isEmpty ? " You write its instructions next." : " It can run as soon as its time comes, so write its instructions next."),
                       verb: "Create", ready: !slug(now.name).isEmpty, action: create)
            }
            .padding(20)
        }
        .onAppear { focused = true; store.clearProblem(Store.newRoutine) }
    }

    private func create() {
        guard let form = state.routineForms[agent], !slug(form.name).isEmpty else { return }
        let name = slug(form.name)
        Task {
            guard await store.createRoutine(name, from: form.starts, schedule: form.schedule.trimmingCharacters(in: .whitespaces),
                                            description: form.purpose.trimmingCharacters(in: .whitespaces), for: agent) else { return }
            guard state.routineForms[agent] == form else { return }
            state.routineForms[agent] = nil
            guard state.overlay == .newRoutine(agent) else { return }
            state.overlay = nil
            state.open(routine: name, of: agent, store)
            state.writing = .routine(name, agent: agent)
        }
    }
}

struct AgentForm: Equatable {
    var name = "", template = "workspace", repo = "", harness = "", delivery = "pr"
    var kind: Template { Template.agents.first { $0.id == template } ?? Template.agents[0] }
}

struct NewAgent: View {
    var store: Store
    @Bindable var state: WindowState
    @FocusState private var focused: Bool

    var body: some View {
        let now = state.agentForm
        Overlay(title: "New agent", width: 560, close: { state.overlay = nil }) {
            VStack(alignment: .leading, spacing: 14) {
                Choices(all: Template.agents.map(\.id), picked: $state.agentForm.template) { id in Template.agents.first { $0.id == id }!.name }
                HStack(alignment: .top, spacing: 14) {
                    Field("Name", text: $state.agentForm.name, prompt: now.template == "workspace" ? "my-app" : now.template).focused($focused)
                    Picked(label: "Runs with", all: ["", "claude", "codex", "agy", "script"], value: $state.agentForm.harness) { $0.isEmpty ? "Fleet’s default" : $0 }
                }
                if now.template != "ops" {
                    HStack(alignment: .bottom, spacing: 8) {
                        Field("Folder it works in", text: $state.agentForm.repo, prompt: "~/src/my-app", mono: true)
                        #if os(macOS)
                        Button("Choose…", action: choose).buttonStyle(FleetButton(look: .outline))
                        #endif
                    }
                }
                if now.template == "workspace" {
                    Picked(label: "Delivers by", all: ["pr", "main", "report"], value: $state.agentForm.delivery, name: deliveryName)
                }
                Finish(store: store, state: state, key: Store.newAgent, hint: now.kind.help, verb: "Create", ready: !slug(now.name).isEmpty, action: create)
            }
            .padding(20)
        }
        .onAppear { focused = true; store.clearProblem(Store.newAgent) }
    }

    private func create() {
        let form = state.agentForm, name = slug(form.name)
        guard !name.isEmpty else { return }
        Task {
            guard await store.createAgent(name, from: form.kind, repo: form.repo.trimmingCharacters(in: .whitespaces), harness: form.harness, delivery: form.delivery) else { return }
            guard state.agentForm == form else { return }
            state.agentForm = AgentForm()
            guard state.overlay == .newAgent else { return }
            state.overlay = nil
            state.turn(to: name, store)
            state.visit(.definition, store)
        }
    }

    #if os(macOS)
    private func choose() {
        let panel = NSOpenPanel()
        (panel.canChooseDirectories, panel.canChooseFiles) = (true, false)
        if panel.runModal() == .OK, let folder = panel.url { state.agentForm.repo = (folder.path(percentEncoded: false) as NSString).abbreviatingWithTildeInPath }
    }
    #endif
}

func deliveryName(_ id: String) -> String {
    switch id {
    case "pr": "Pull request"
    case "main": "Merging to main"
    case "report": "Report only"
    default: id
    }
}

/// Deleting an agent can't be undone, so it takes its name.
struct DeleteAgent: View {
    var store: Store
    var state: WindowState
    var name: String
    @State private var typed = ""
    @FocusState private var focused: Bool

    var body: some View {
        let key = Store.key(nil, of: name)
        Overlay(title: "Delete \(name)?", width: 480, close: { state.overlay = nil }) {
            VStack(alignment: .leading, spacing: 14) {
                Text("This deletes its settings, instructions and routines. You can’t undo that. Its notes and past runs stay.")
                    .font(.fleet(14)).foregroundStyle(Theme.text).fixedSize(horizontal: false, vertical: true)
                Field("Type \(name) to delete it", text: $typed).focused($focused)
                if let notice = store.problems[key] { NoticeRow(notice: notice) }
                SubmitButton(state: state, verb: "Delete agent", ready: typed == name && store.offline == nil && !store.working.contains(key)) {
                    Task {
                        guard typed == name, await store.deleteAgent(name) else { return }
                        store.forget(name)
                        if state.overlay == .deleteAgent(name) { state.overlay = nil }
                        if store.lane != name { state.showActivity() }
                    }
                }
            }
            .padding(20)
        }
        .onAppear { focused = true; store.clearProblem(key) }
    }
}

/// Runs something a single time, at a time you pick.
struct RunLater: View {
    var store: Store
    var state: WindowState
    var agent: String
    @State private var routine: String
    @State private var at: Date
    @State private var text = ""

    init(store: Store, state: WindowState, agent: String, routine: String?) {
        (self.store, self.state, self.agent) = (store, state, agent)
        let found = store.snapshot.agents.first { $0.name == agent }
        _routine = State(initialValue: routine ?? (found?.startsAlone == true ? "" : found?.routines?.first?.name ?? ""))
        // The next whole hour that's at least a while away.
        _at = State(initialValue: Calendar.current.nextDate(after: .now + 1200, matching: DateComponents(minute: 0), matchingPolicy: .nextTime) ?? .now + 3600)
    }

    var body: some View {
        let found = store.snapshot.agents.first { $0.name == agent }, routines = found?.routines?.map(\.name) ?? [], alone = found?.startsAlone == true
        let isBlank = text.allSatisfy(\.isWhitespace)
        Overlay(title: "Run \(agent) once", width: 520, close: { state.overlay = nil }) {
            VStack(alignment: .leading, spacing: 14) {
                HStack(alignment: .top, spacing: 14) {
                    Picked(label: "What", all: [""] + routines, value: $routine) { $0.isEmpty ? (alone ? "Its own instructions" : "What you write below") : $0 }
                    VStack(alignment: .leading, spacing: 5) {
                        Text("When").font(.fleet(12.5)).foregroundStyle(Theme.muted).accessibilityHidden(true)
                        DatePicker("When", selection: $at, in: Date.now...).labelsHidden().frame(height: 32)
                    }
                    .fixedSize()
                }
                Field(routine.isEmpty && !alone ? "What to do" : "What to do this time, if it’s different", text: $text)
                Finish(store: store, state: state, key: Store.runLater, hint: found?.isHeld == true ? "\(agent) is paused, so this waits until you resume it." : "It runs once. The usual schedule stays as it is.", verb: "Schedule", ready: at > .now && (!routine.isEmpty || alone || !isBlank)) {
                    let mine = state.overlay
                    Task { if await store.schedule(agent, routine: routine.isEmpty ? nil : routine, at: at, saying: text.trimmingCharacters(in: .whitespacesAndNewlines)), state.overlay == mine { state.overlay = nil } }
                }
            }
            .padding(20)
        }
        .onAppear { store.clearProblem(Store.runLater) }
    }
}
