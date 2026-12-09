use std::path::PathBuf;
use std::sync::Arc;

use fleet_core::agent::{AgentDef, parse_agent_markdown, render_agent_markdown};
use fleet_core::error::{FleetError, Result};
use fleet_core::ids::AgentId;
use tokio::sync::Mutex;

use crate::atomic_fs::{
    FileVisibility, atomic_write_noclobber_sync, atomic_write_sync, read_file_no_symlink,
};

const MAX_AGENT_FILE_BYTES: usize = 256 * 1024;

/// Single daemon-side owner for `agents/*.md` files.
/// Serializes all mutations and writes atomically via temp-file rename.
#[derive(Debug, Clone)]
pub struct AgentStore {
    dir: PathBuf,
    write_lock: Arc<Mutex<()>>,
}

impl AgentStore {
    #[must_use]
    pub fn new(dir: PathBuf) -> Self {
        Self {
            dir,
            write_lock: Arc::new(Mutex::new(())),
        }
    }

    #[must_use]
    pub fn dir(&self) -> &std::path::Path {
        &self.dir
    }

    #[must_use]
    pub fn path_for(&self, id: &AgentId) -> PathBuf {
        self.dir.join(format!("{}.md", id.as_str()))
    }

    /// Load all valid agent definitions sorted by name. Malformed files are logged and skipped
    /// during listing so one broken file does not hide healthy agents.
    pub async fn list(&self) -> Result<Vec<AgentDef>> {
        let dir = self.dir.clone();
        tokio::task::spawn_blocking(move || load_all_sync(&dir))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking agent list failed: {e}")))?
    }

    /// Load a single agent by validated ID. Distinguishes `NotFound` from `Config` parse errors.
    pub async fn get(&self, id: &AgentId) -> Result<AgentDef> {
        let path = self.path_for(id);
        let id_owned = id.clone();
        tokio::task::spawn_blocking(move || {
            let Some(raw) = read_file_no_symlink(&path, MAX_AGENT_FILE_BYTES)? else {
                return Err(FleetError::not_found("agent", id_owned.as_str()));
            };
            parse_agent_markdown(&raw, &path)
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking agent get failed: {e}")))?
    }

    /// Read raw Markdown source of an agent definition.
    pub async fn read_source(&self, id: &AgentId) -> Result<(PathBuf, String)> {
        let path = self.path_for(id);
        let id_owned = id.clone();
        tokio::task::spawn_blocking(move || {
            let Some(raw) = read_file_no_symlink(&path, MAX_AGENT_FILE_BYTES)? else {
                return Err(FleetError::not_found("agent", id_owned.as_str()));
            };
            Ok((path, raw))
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking agent read_source failed: {e}")))?
    }

    /// Create a brand-new agent file; returns `Conflict` if it already exists.
    pub async fn create(&self, agent: &AgentDef) -> Result<AgentDef> {
        let _guard = self.write_lock.lock().await;
        let path = self.path_for(&agent.meta.name);
        let dir = self.dir.clone();
        let rendered = render_agent_markdown(agent)?;
        let mut stored = agent.clone();
        stored.source_path.clone_from(&path);
        let name = agent.meta.name.clone();

        tokio::task::spawn_blocking(move || {
            let expected_filename = format!("{name}.md");
            if let Ok(entries) = std::fs::read_dir(&dir) {
                for entry in entries.flatten() {
                    if let Some(fname) = entry.file_name().to_str()
                        && fname.eq_ignore_ascii_case(&expected_filename)
                    {
                        return Err(FleetError::Conflict(format!(
                            "agent '{name}' already exists"
                        )));
                    }
                }
            }
            let created =
                atomic_write_noclobber_sync(&path, rendered.as_bytes(), FileVisibility::Default)?;
            if !created {
                return Err(FleetError::Conflict(format!(
                    "agent '{name}' already exists"
                )));
            }
            Ok(stored)
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking agent create failed: {e}")))?
    }

    /// Save an updated [`AgentDef`] atomically.
    pub async fn save(&self, agent: &AgentDef) -> Result<AgentDef> {
        let _guard = self.write_lock.lock().await;
        let path = self.path_for(&agent.meta.name);
        let rendered = render_agent_markdown(agent)?;
        let mut stored = agent.clone();
        stored.source_path.clone_from(&path);

        tokio::task::spawn_blocking(move || {
            atomic_write_sync(&path, rendered.as_bytes(), FileVisibility::Default)?;
            Ok(stored)
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking agent save failed: {e}")))?
    }

    /// Validate and atomically overwrite an agent's raw Markdown source.
    pub async fn save_source(&self, id: &AgentId, content: &str) -> Result<AgentDef> {
        let _guard = self.write_lock.lock().await;
        let path = self.path_for(id);
        let parsed = parse_agent_markdown(content, &path)?;
        if &parsed.meta.name != id {
            return Err(FleetError::InvalidInput(format!(
                "frontmatter name '{}' must match agent '{}'",
                parsed.meta.name, id
            )));
        }
        let bytes = content.as_bytes().to_vec();
        tokio::task::spawn_blocking(move || {
            atomic_write_sync(&path, &bytes, FileVisibility::Default)?;
            Ok(parsed)
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking agent save_source failed: {e}")))?
    }

    /// Delete an agent definition file.
    pub async fn delete(&self, id: &AgentId) -> Result<()> {
        let _guard = self.write_lock.lock().await;
        let path = self.path_for(id);
        let id_owned = id.clone();
        tokio::task::spawn_blocking(move || {
            let meta = match std::fs::symlink_metadata(&path) {
                Ok(m) => m,
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                    return Err(FleetError::not_found("agent", id_owned.as_str()));
                }
                Err(e) => return Err(FleetError::io(format!("stat {}", path.display()), e)),
            };
            if meta.file_type().is_symlink() {
                return Err(FleetError::Forbidden(format!(
                    "refusing to delete symlinked agent file {}",
                    path.display()
                )));
            }
            if !meta.file_type().is_file() {
                return Err(FleetError::not_found("agent", id_owned.as_str()));
            }
            std::fs::remove_file(&path)
                .map_err(|e| FleetError::io(format!("removing {}", path.display()), e))
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking agent delete failed: {e}")))?
    }
}

fn load_all_sync(dir: &std::path::Path) -> Result<Vec<AgentDef>> {
    if !dir.exists() {
        return Ok(Vec::new());
    }
    let entries = std::fs::read_dir(dir)
        .map_err(|e| FleetError::io(format!("reading agents dir {}", dir.display()), e))?;
    let mut agents = Vec::new();
    for entry in entries {
        let Ok(entry) = entry else {
            continue;
        };
        let Ok(file_type) = entry.file_type() else {
            continue;
        };
        if !file_type.is_file() {
            continue;
        }
        let path = entry.path();
        if path.extension().and_then(|s| s.to_str()) != Some("md") {
            continue;
        }
        match read_file_no_symlink(&path, MAX_AGENT_FILE_BYTES).and_then(|opt| match opt {
            Some(raw) => parse_agent_markdown(&raw, &path),
            None => Err(FleetError::not_found("agent", path.display().to_string())),
        }) {
            Ok(def) => agents.push(def),
            Err(err) => {
                tracing::warn!(path = %path.display(), error = %err, "skipping invalid agent file");
            }
        }
    }
    agents.sort_by(|a, b| a.meta.name.cmp(&b.meta.name));
    Ok(agents)
}

#[cfg(test)]
mod tests {
    use super::*;
    use fleet_core::agent::{AgentTemplate, HarnessKind, build_template_agent};

    #[tokio::test]
    async fn agent_store_distinguishes_not_found_from_parse_error() {
        let tmp = tempfile::tempdir().unwrap();
        let store = AgentStore::new(tmp.path().to_path_buf());
        let id = AgentId::new("broken").unwrap();

        assert!(matches!(
            store.get(&id).await,
            Err(FleetError::NotFound { .. })
        ));

        std::fs::write(tmp.path().join("broken.md"), "not valid frontmatter").unwrap();
        assert!(matches!(store.get(&id).await, Err(FleetError::Config(_))));
    }

    #[tokio::test]
    async fn agent_store_create_update_delete_lifecycle() {
        let tmp = tempfile::tempdir().unwrap();
        let store = AgentStore::new(tmp.path().to_path_buf());
        let id = AgentId::new("perf").unwrap();
        let draft = build_template_agent(
            id.clone(),
            AgentTemplate::PerfMonitor,
            HarnessKind::Script,
            None,
            None,
            tmp.path(),
        );

        let created = store.create(&draft).await.unwrap();
        assert_eq!(created.meta.name, id);
        assert!(matches!(
            store.create(&draft).await,
            Err(FleetError::Conflict(_))
        ));
        assert_eq!(store.list().await.unwrap().len(), 1);

        store.delete(&id).await.unwrap();
        assert!(store.list().await.unwrap().is_empty());
    }
}
