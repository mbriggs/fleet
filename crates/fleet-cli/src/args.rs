use clap::{Parser, Subcommand};

#[derive(Debug, Parser)]
#[command(
    name = "fleet",
    version,
    about = "Local harness-agnostic agent daemon and CLI"
)]
pub struct Cli {
    #[command(subcommand)]
    pub command: Commands,
}

#[derive(Debug, Subcommand)]
pub enum Commands {
    /// Run the foreground daemon (admin.sock, agent.sock, web dashboard, scheduler, Telegram).
    Daemon,
    /// Show daemon status, dashboard URL, and active counts.
    Status {
        #[arg(long)]
        json: bool,
    },
    /// List persisted notifications (deterministic daemon alerts and agent notices).
    Notifications {
        #[arg(long, alias = "job")]
        agent: Option<String>,
        #[arg(long)]
        since: Option<String>,
        #[arg(long, default_value_t = 30)]
        limit: usize,
        #[arg(long)]
        json: bool,
    },
    /// Open the authenticated web dashboard in the default browser.
    Open,
    /// Install binary, skills, PATH config, and macOS `LaunchAgent`.
    Install {
        #[arg(long)]
        no_service: bool,
    },
    /// Restart the macOS `LaunchAgent` and wait until ready.
    Restart,
    /// Uninstall `LaunchAgent`, skills, binary, and optionally purge `$FLEET_HOME`.
    Uninstall {
        #[arg(long)]
        purge: bool,
    },
    /// Reinstall/sync embedded agent skills into local skill directories.
    Skills,
    /// Check local install, skills, daemon PATH, harnesses, and hallpass.
    Doctor {
        #[arg(long)]
        verbose: bool,
        #[arg(long)]
        json: bool,
    },
    /// Manage agents (`agents/<name>/agent.md`).
    #[command(alias = "job")]
    Agent {
        #[command(subcommand)]
        cmd: AgentCmd,
    },
    /// Manage named routines owned by an agent (`agents/<name>/routines/<routine>.md`).
    Routine {
        #[command(subcommand)]
        cmd: RoutineCmd,
    },
    /// Trigger an agent or routine run (`<agent>` or `<agent>:<routine>`).
    Run {
        target: String,
        #[arg(long)]
        prompt: Option<String>,
        #[arg(long)]
        calibrate: bool,
        #[arg(long)]
        wait: bool,
        #[arg(long)]
        json: bool,
    },
    /// Pause an agent (master switch across its routines) or a single routine (`<agent>[:<routine>]`).
    Pause { target: String },
    /// Unpause an agent or routine (`<agent>[:<routine>]`).
    Unpause { target: String },
    /// Send a message or handoff to an agent.
    #[command(visible_alias = "send", alias = "handoff")]
    Message {
        agent: String,
        text: String,
        /// Optional handoff mode (`send`, `ask`, `design`).
        #[arg(long)]
        mode: Option<String>,
        #[arg(long)]
        wait: bool,
        #[arg(long)]
        json: bool,
    },
    /// List recent sessions.
    #[command(alias = "runs")]
    Sessions {
        #[arg(long, alias = "job")]
        agent: Option<String>,
        #[arg(long, default_value_t = 20)]
        limit: usize,
        #[arg(long)]
        json: bool,
    },
    /// Show timeline events or raw log for a session.
    Logs {
        session_id: String,
        #[arg(long)]
        raw: bool,
        #[arg(long)]
        json: bool,
    },
    /// Resume a parked, completed, failed, or interrupted session headlessly.
    Resume {
        session_id: String,
        prompt: String,
        #[arg(long)]
        wait: bool,
        #[arg(long)]
        json: bool,
    },
    /// Attach interactively to a session's native harness in its worktree.
    Attach {
        session_id: String,
        #[arg(long)]
        rex: bool,
    },
    /// Cancel an active or parked session.
    Cancel { session_id: String },
    /// Rate a session for retrospectives (`1` or `-1`).
    Rate {
        session_id: String,
        rating: i32,
        #[arg(long)]
        note: Option<String>,
    },
    /// Ask the human a question (scoped inside a running session; exits 75 when parked).
    Ask {
        question: String,
        #[arg(long = "option")]
        options: Vec<String>,
        #[arg(long)]
        wait_secs: Option<u64>,
        #[arg(long)]
        json: bool,
    },
    /// Send a fire-and-forget notification.
    Notify {
        body: String,
        #[arg(long, alias = "job")]
        agent: Option<String>,
    },
    /// Answer a pending question.
    Answer { question_id: String, answer: String },
    /// List questions.
    #[command(alias = "messages")]
    Questions {
        #[arg(long)]
        pending: bool,
        #[arg(long, default_value_t = 30)]
        limit: usize,
        #[arg(long)]
        json: bool,
    },
    /// Read, append to, or search Markdown memory.
    Memory {
        #[command(subcommand)]
        cmd: MemoryCmd,
    },
    /// Record or query quantitative SQLite metrics.
    Metric {
        #[command(subcommand)]
        cmd: MetricCmd,
    },
    /// Attach or list session artifacts.
    Artifact {
        #[command(subcommand)]
        cmd: ArtifactCmd,
    },
    /// Manage one-shot schedules.
    Schedule {
        #[command(subcommand)]
        cmd: ScheduleCmd,
    },
    /// Manage local secrets (`secrets.toml` + macOS Keychain sync).
    Secret {
        #[command(subcommand)]
        cmd: SecretCmd,
    },
    /// Configure Telegram bot integration.
    Telegram {
        #[command(subcommand)]
        cmd: TelegramCmd,
    },
}

#[derive(Debug, Subcommand)]
pub enum AgentCmd {
    List {
        #[arg(long)]
        json: bool,
    },
    Init {
        name: String,
        #[arg(long, default_value = "workspace")]
        template: String,
        #[arg(long)]
        harness: Option<String>,
        #[arg(long)]
        repo: Option<String>,
        #[arg(long)]
        description: Option<String>,
        #[arg(long)]
        workspace: Option<String>,
        #[arg(long)]
        delivery: Option<String>,
    },
    Show {
        name: String,
    },
    Calibrate {
        name: String,
        #[arg(long)]
        apply: bool,
        #[arg(long)]
        json: bool,
    },
    Delete {
        name: String,
    },
}

#[derive(Debug, Subcommand)]
pub enum RoutineCmd {
    /// List routines (omit agent inside a session to list your own; pass `--all` to list every agent's routines).
    List {
        agent: Option<String>,
        /// List routines across all agents even inside an active agent session.
        #[arg(long, conflicts_with = "agent")]
        all: bool,
        #[arg(long)]
        json: bool,
    },
    /// Create a routine (`<agent>:<routine>`, or `<routine>` inside an active session).
    Init {
        /// Target routine (`<agent>:<routine>`, or `<routine>` inside an active session).
        target: String,
        #[arg(long, default_value = "default")]
        template: String,
        #[arg(long)]
        schedule: Option<String>,
        #[arg(long)]
        description: Option<String>,
        #[arg(long)]
        instructions: Option<String>,
        /// Read routine body instructions from stdin.
        #[arg(long)]
        instructions_stdin: bool,
    },
    /// Print raw Markdown source of a routine (`<agent>:<routine>`, or `<routine>` inside a session).
    Show { target: String },
    /// Replace a routine's raw Markdown source from `--stdin` or `--file`.
    Edit {
        target: String,
        /// Read updated Markdown source (frontmatter + body) from stdin.
        #[arg(long)]
        stdin: bool,
        /// Read updated Markdown source (frontmatter + body) from a file.
        #[arg(long)]
        file: Option<String>,
    },
    /// Delete a routine (`<agent>:<routine>`, or `<routine>` inside a session).
    Delete { target: String },
}

#[derive(Debug, Subcommand)]
pub enum MemoryCmd {
    List {
        #[arg(long)]
        json: bool,
    },
    Show {
        path: Option<String>,
        #[arg(long)]
        long_term: bool,
        #[arg(long)]
        daily: bool,
        /// Show an agent's notes (omit value inside a run to target your own agent).
        #[arg(long, alias = "job")]
        agent: Option<Option<String>>,
    },
    Append {
        note: String,
        #[arg(long)]
        long_term: bool,
        #[arg(long)]
        daily: Option<Option<String>>,
        /// Append to an agent's notes (omit value inside a run to target your own agent).
        #[arg(long, alias = "job")]
        agent: Option<Option<String>>,
    },
    Search {
        query: String,
        #[arg(long, default_value_t = 20)]
        limit: usize,
        #[arg(long)]
        json: bool,
    },
}

#[derive(Debug, Subcommand)]
pub enum MetricCmd {
    Record {
        name: String,
        value: f64,
        #[arg(long)]
        unit: Option<String>,
        #[arg(long, alias = "job")]
        agent: Option<String>,
    },
    List {
        #[arg(long, alias = "job")]
        agent: Option<String>,
        #[arg(long)]
        name: Option<String>,
        #[arg(long, default_value_t = 50)]
        limit: usize,
        #[arg(long)]
        json: bool,
    },
}

#[derive(Debug, Subcommand)]
pub enum ArtifactCmd {
    Add {
        kind: String,
        label: String,
        location: String,
    },
    List {
        session_id: String,
        #[arg(long)]
        json: bool,
    },
}

#[derive(Debug, Subcommand)]
pub enum ScheduleCmd {
    Add {
        /// Target agent or routine (`<agent>` or `<agent>:<routine>`).
        target: String,
        #[arg(long)]
        at: String,
        #[arg(long)]
        prompt: Option<String>,
    },
    List {
        #[arg(long)]
        all: bool,
        #[arg(long)]
        json: bool,
    },
    Cancel {
        id: String,
    },
}

#[derive(Debug, Subcommand)]
pub enum SecretCmd {
    List,
    Set {
        key: String,
        value: Option<String>,
        /// Read the secret value from stdin instead of command-line arguments.
        #[arg(long)]
        stdin: bool,
    },
    Delete {
        key: String,
    },
    Sync,
}

#[derive(Debug, Subcommand)]
pub enum TelegramCmd {
    Setup {
        #[arg(long)]
        token: Option<String>,
        /// Read the bot token from stdin instead of command-line arguments.
        #[arg(long)]
        token_stdin: bool,
        #[arg(long)]
        user_id: i64,
    },
    Disable,
}
