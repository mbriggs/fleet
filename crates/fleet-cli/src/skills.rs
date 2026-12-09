//! Atomic installation and freshness checking of embedded fleet skills.

use std::fs;
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, bail};
use fleet_assets::{Dir, SKILLS_DIR, skill_names};
use uuid::Uuid;

/// Detect existing agent skill directories under `home`.
#[must_use]
pub fn detect_skill_dirs(home: &Path) -> Vec<PathBuf> {
    let candidates = [
        home.join(".claude/skills"),
        home.join(".agents/skills"),
        home.join(".gemini/config/skills"),
    ];
    candidates.into_iter().filter(|p| p.is_dir()).collect()
}

/// Atomically install embedded skills into `target_dir` using temp staging + swap.
pub fn install_into(target_dir: &Path) -> Result<Vec<String>> {
    fs::create_dir_all(target_dir).with_context(|| format!("creating {}", target_dir.display()))?;
    let mut installed = Vec::new();
    for name in skill_names() {
        let Some(embedded) = SKILLS_DIR.get_dir(name) else {
            continue;
        };
        let dest = target_dir.join(name);
        let existing_meta = fs::symlink_metadata(&dest).ok();
        if let Some(meta) = &existing_meta
            && meta.file_type().is_symlink()
        {
            bail!(
                "refusing to overwrite symlinked skill path {}",
                dest.display()
            );
        }

        let stage = target_dir.join(format!(".{name}.stage.{}", Uuid::new_v4().simple()));
        let backup = target_dir.join(format!(".{name}.bak.{}", Uuid::new_v4().simple()));

        if let Err(err) = write_dir_recursive(embedded, &stage) {
            let _ = fs::remove_dir_all(&stage);
            return Err(err);
        }

        let had_existing = existing_meta.is_some();
        if had_existing && let Err(err) = fs::rename(&dest, &backup) {
            let _ = fs::remove_dir_all(&stage);
            return Err(err).with_context(|| format!("backing up {}", dest.display()));
        }
        if let Err(err) = fs::rename(&stage, &dest) {
            if had_existing {
                let _ = fs::rename(&backup, &dest);
            }
            let _ = fs::remove_dir_all(&stage);
            return Err(err).with_context(|| format!("installing skill '{name}'"));
        }
        if had_existing {
            let _ = fs::remove_dir_all(&backup);
        }
        installed.push(name.to_owned());
    }
    Ok(installed)
}

pub fn uninstall_from(target_dir: &Path) -> Result<Vec<String>> {
    let mut removed = Vec::new();
    for name in skill_names() {
        let dest = target_dir.join(name);
        if let Ok(meta) = fs::symlink_metadata(&dest) {
            if meta.file_type().is_symlink() {
                bail!("refusing to remove symlinked skill path {}", dest.display());
            }
            if meta.file_type().is_dir() {
                fs::remove_dir_all(&dest)
                    .with_context(|| format!("removing {}", dest.display()))?;
                removed.push(name.to_owned());
            }
        }
    }
    Ok(removed)
}

#[must_use]
pub fn is_current(target_dir: &Path) -> bool {
    for name in skill_names() {
        let Some(embedded) = SKILLS_DIR.get_dir(name) else {
            continue;
        };
        if !dir_matches(embedded, &target_dir.join(name)) {
            return false;
        }
    }
    true
}

fn is_dotfile(name: &std::ffi::OsStr) -> bool {
    name.to_str().is_some_and(|s| s.starts_with('.'))
}

fn write_dir_recursive(dir: &Dir<'_>, dest: &Path) -> Result<()> {
    fs::create_dir_all(dest).with_context(|| format!("creating {}", dest.display()))?;
    for file in dir.files() {
        if let Some(name) = file.path().file_name()
            && !is_dotfile(name)
        {
            let target = dest.join(name);
            fs::write(&target, file.contents())
                .with_context(|| format!("writing {}", target.display()))?;
        }
    }
    for sub in dir.dirs() {
        if let Some(name) = sub.path().file_name()
            && !is_dotfile(name)
        {
            write_dir_recursive(sub, &dest.join(name))?;
        }
    }
    Ok(())
}

fn dir_matches(dir: &Dir<'_>, dest: &Path) -> bool {
    if !fs::symlink_metadata(dest).is_ok_and(|m| m.file_type().is_dir()) {
        return false;
    }
    for file in dir.files() {
        let Some(name) = file.path().file_name() else {
            continue;
        };
        if is_dotfile(name) {
            continue;
        }
        let Ok(disk) = fs::read(dest.join(name)) else {
            return false;
        };
        if disk != file.contents() {
            return false;
        }
    }
    for sub in dir.dirs() {
        if let Some(name) = sub.path().file_name()
            && !is_dotfile(name)
            && !dir_matches(sub, &dest.join(name))
        {
            return false;
        }
    }
    true
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn install_is_current_and_uninstall_roundtrip() {
        let tmp = tempfile::tempdir().unwrap();
        assert!(!is_current(tmp.path()));
        let added = install_into(tmp.path()).unwrap();
        assert!(!added.is_empty());
        assert!(is_current(tmp.path()));
        let removed = uninstall_from(tmp.path()).unwrap();
        assert_eq!(added, removed);
        assert!(!is_current(tmp.path()));
    }
}
