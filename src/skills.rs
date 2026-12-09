use std::fs;
use std::path::{Path, PathBuf};

use anyhow::{Context, Result};
use include_dir::{Dir, include_dir};

static EMBEDDED_SKILLS: Dir<'_> = include_dir!("$CARGO_MANIFEST_DIR/assets/skills");

const SKILL_NAMES: &[&str] = &["fleet", "fleet-run"];

/// Detect installed agent skill directories under `home` matching `hallpass` conventions
/// plus Antigravity (`~/.gemini/config/skills` or `~/.gemini/skills`).
#[must_use]
pub fn detect_skill_dirs(home: &Path) -> Vec<PathBuf> {
    let mut dirs = Vec::new();
    if home.join(".claude").exists() {
        dirs.push(home.join(".claude/skills"));
    }
    if home.join(".agents").exists() || home.join(".codex").exists() {
        dirs.push(home.join(".agents/skills"));
    }
    if home.join(".gemini/config").exists() {
        dirs.push(home.join(".gemini/config/skills"));
    } else if home.join(".gemini").exists() {
        dirs.push(home.join(".gemini/skills"));
    }
    dirs
}

/// Report whether every embedded skill in `dir` matches this binary's copy.
/// Symlinked skill directories are treated as current and left untouched.
#[must_use]
pub fn is_current(dir: &Path) -> bool {
    for skill in SKILL_NAMES {
        if is_symlink(&dir.join(skill)) {
            continue;
        }
        let Some(sub) = EMBEDDED_SKILLS.get_dir(skill) else {
            return false;
        };
        if !dir_matches(sub, &dir.join(skill)) {
            return false;
        }
    }
    true
}

/// Install or update every embedded skill into `dir`, leaving symlinked skill directories intact.
pub fn install_into(dir: &Path) -> Result<Vec<String>> {
    fs::create_dir_all(dir).with_context(|| format!("creating {}", dir.display()))?;
    let mut installed = Vec::new();
    for skill in SKILL_NAMES {
        let target = dir.join(skill);
        if is_symlink(&target) {
            continue;
        }
        if target.exists() {
            fs::remove_dir_all(&target)
                .with_context(|| format!("removing stale skill {}", target.display()))?;
        }
        if let Some(sub) = EMBEDDED_SKILLS.get_dir(skill) {
            write_dir_recursive(sub, &target)?;
            installed.push((*skill).to_owned());
        }
    }
    Ok(installed)
}

/// Remove installed non-symlinked fleet skills from `dir`.
pub fn uninstall_from(dir: &Path) -> Result<Vec<String>> {
    let mut removed = Vec::new();
    for skill in SKILL_NAMES {
        let target = dir.join(skill);
        if is_symlink(&target) || !target.exists() {
            continue;
        }
        fs::remove_dir_all(&target)
            .with_context(|| format!("removing skill {}", target.display()))?;
        removed.push((*skill).to_owned());
    }
    Ok(removed)
}

/// Return the embedded SKILL.md content for `name` (defaults to `fleet`).
#[must_use]
pub fn show_embedded_skill(name: &str) -> Option<&'static str> {
    let path = format!("{name}/SKILL.md");
    EMBEDDED_SKILLS.get_file(path)?.contents_utf8()
}

fn dir_matches(embedded: &Dir<'_>, dst: &Path) -> bool {
    for file in embedded.files() {
        let Some(name) = file.path().file_name() else {
            return false;
        };
        let path = dst.join(name);
        let Ok(actual) = fs::read(&path) else {
            return false;
        };
        if actual != file.contents() {
            return false;
        }
    }
    for sub in embedded.dirs() {
        let Some(name) = sub.path().file_name() else {
            return false;
        };
        if !dir_matches(sub, &dst.join(name)) {
            return false;
        }
    }
    true
}

fn write_dir_recursive(embedded: &Dir<'_>, dst: &Path) -> Result<()> {
    fs::create_dir_all(dst).with_context(|| format!("creating {}", dst.display()))?;
    for file in embedded.files() {
        if let Some(name) = file.path().file_name() {
            let p = dst.join(name);
            fs::write(&p, file.contents())
                .with_context(|| format!("writing embedded skill file {}", p.display()))?;
        }
    }
    for sub in embedded.dirs() {
        if let Some(name) = sub.path().file_name() {
            write_dir_recursive(sub, &dst.join(name))?;
        }
    }
    Ok(())
}

fn is_symlink(path: &Path) -> bool {
    fs::symlink_metadata(path).is_ok_and(|m| m.file_type().is_symlink())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn install_check_and_uninstall_respects_symlinks() {
        let tmp = tempfile::tempdir().unwrap();
        let skills_dir = tmp.path().join("skills");
        fs::create_dir_all(&skills_dir).unwrap();

        let installed = install_into(&skills_dir).unwrap();
        assert_eq!(installed, vec!["fleet", "fleet-run"]);
        assert!(is_current(&skills_dir));

        let removed = uninstall_from(&skills_dir).unwrap();
        assert_eq!(removed, vec!["fleet", "fleet-run"]);
        assert!(!is_current(&skills_dir));
    }

    #[test]
    fn embedded_skills_are_readable() {
        assert!(show_embedded_skill("fleet").is_some());
        assert!(show_embedded_skill("fleet-run").is_some());
    }
}
