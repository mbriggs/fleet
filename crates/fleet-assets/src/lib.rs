//! Embedded static assets (dashboard HTML and built-in agent skills).
//! Isolated into a leaf crate so HTML/skill edits never recompile backend crates.

pub use include_dir::Dir;
use include_dir::include_dir;

/// Embedded dashboard HTML served at `/`.
pub const DASHBOARD_HTML: &str = include_str!("../../../assets/dashboard/index.html");

/// Embedded static dashboard directory (CSS + unbundled ES modules served at `/assets/*`).
pub static DASHBOARD_DIR: Dir<'_> = include_dir!("$CARGO_MANIFEST_DIR/../../assets/dashboard");

/// Embedded agent skills installed into user skill directories by `fleet install` / `fleet skills`.
pub static SKILLS_DIR: Dir<'_> = include_dir!("$CARGO_MANIFEST_DIR/../../assets/skills");

/// Return the top-level skill names discovered directly from [`SKILLS_DIR`].
#[must_use]
pub fn skill_names() -> Vec<&'static str> {
    let mut names: Vec<&'static str> = SKILLS_DIR
        .dirs()
        .filter_map(|d| d.path().file_name().and_then(|n| n.to_str()))
        .filter(|name| !name.starts_with('.'))
        .collect();
    names.sort_unstable();
    names
}
