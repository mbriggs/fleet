use std::path::{Path, PathBuf};
use std::sync::Arc;

use fleet_core::agent::{AgentDef, parse_agent_markdown, render_agent_markdown};
use fleet_core::error::{FleetError, Result};
use fleet_core::ids::{AgentId, RoutineId};
use fleet_core::routine::{RoutineDef, parse_routine_markdown, render_routine_markdown};
use tokio::sync::Mutex;

use crate::atomic_fs::{
    FileVisibility, atomic_write_noclobber_sync, atomic_write_sync, read_file_no_symlink,
};

const AVATAR_FILE: &str = "fleet-avatar.png";
const AVATAR_SIDE: u32 = 160;
pub const AVATAR_BYTES: usize = (AVATAR_SIDE * AVATAR_SIDE * 4) as usize;

const MAX_AGENT_FILE_BYTES: usize = 256 * 1024;

/// Single daemon-side owner for `agents/<name>/agent.md` and `agents/<name>/routines/<routine>.md`.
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
    pub fn dir(&self) -> &Path {
        &self.dir
    }

    /// Canonical path for an agent definition (`agents/<id>/agent.md`).
    #[must_use]
    pub fn path_for(&self, id: &AgentId) -> PathBuf {
        self.dir.join(id.as_str()).join("agent.md")
    }

    #[must_use]
    pub fn routines_dir_for(&self, id: &AgentId) -> PathBuf {
        self.dir.join(id.as_str()).join("routines")
    }

    #[must_use]
    pub fn routine_path_for(&self, agent_id: &AgentId, routine_id: &RoutineId) -> PathBuf {
        self.routines_dir_for(agent_id)
            .join(format!("{}.md", routine_id.as_str()))
    }

    /// Load all valid agent definitions sorted by name, including each agent's routines.
    /// Malformed files are logged and skipped during listing so one broken file does not hide healthy agents.
    pub async fn list(&self) -> Result<Vec<AgentDef>> {
        let dir = self.dir.clone();
        tokio::task::spawn_blocking(move || load_all_sync(&dir))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking agent list failed: {e}")))?
    }

    /// Load a single agent by validated ID. Distinguishes `NotFound` from `Config` parse errors.
    pub async fn get(&self, id: &AgentId) -> Result<AgentDef> {
        let dir = self.dir.clone();
        let id_owned = id.clone();
        tokio::task::spawn_blocking(move || load_one_sync(&dir, &id_owned))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking agent get failed: {e}")))?
    }

    pub async fn avatar(&self, id: &AgentId) -> Result<Vec<u8>> {
        let root = self.dir.clone();
        let id = id.clone();
        tokio::task::spawn_blocking(move || {
            let path = avatar_path(&root, &id)?;
            crate::atomic_fs::read_bytes_no_symlink(&path, AVATAR_BYTES * 2)?
                .ok_or_else(|| FleetError::not_found("avatar", id.as_str()))
        })
        .await
        .map_err(|e| FleetError::Internal(format!("reading agent image: {e}")))?
    }

    /// Accept only a fixed-size RGBA raster. The daemon encodes a fresh PNG
    /// without parsing user-supplied image containers or retaining metadata.
    pub async fn set_avatar(&self, id: &AgentId, pixels: Option<Vec<u8>>) -> Result<()> {
        let _guard = self.write_lock.lock().await;
        let root = self.dir.clone();
        let id = id.clone();
        tokio::task::spawn_blocking(move || {
            let path = avatar_path(&root, &id)?;
            let Some(pixels) = pixels else {
                return remove_regular_file_sync(&path, "avatar", id.as_str());
            };
            if pixels.len() != AVATAR_BYTES {
                return Err(FleetError::InvalidInput(format!(
                    "expected {AVATAR_SIDE}×{AVATAR_SIDE} RGBA pixels"
                )));
            }
            let mut data = Vec::new();
            let mut encoder = png::Encoder::new(&mut data, AVATAR_SIDE, AVATAR_SIDE);
            encoder.set_color(png::ColorType::Rgba);
            encoder.set_depth(png::BitDepth::Eight);
            encoder
                .write_header()
                .and_then(|mut writer| writer.write_image_data(&pixels))
                .map_err(|e| FleetError::Internal(format!("encoding agent image: {e}")))?;
            atomic_write_sync(&path, &data, FileVisibility::OwnerOnly)
        })
        .await
        .map_err(|e| FleetError::Internal(format!("saving agent image: {e}")))?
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

    /// Create a brand-new agent under `agents/<name>/agent.md`; returns `Conflict` if it already exists.
    pub async fn create(&self, agent: &AgentDef) -> Result<AgentDef> {
        let _guard = self.write_lock.lock().await;
        let path = self.path_for(&agent.meta.name);
        let dir = self.dir.clone();
        let rendered = render_agent_markdown(agent)?;
        let mut stored = agent.clone();
        stored.source_path.clone_from(&path);
        let name = agent.meta.name.clone();

        tokio::task::spawn_blocking(move || {
            ensure_no_case_collision_sync(&dir, name.as_str(), "agent", name.as_str())?;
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

    /// Save an updated [`AgentDef`] atomically to `agents/<name>/agent.md`.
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
        let routines_dir = self.routines_dir_for(id);
        let id_owned = id.clone();
        let content_owned = content.to_owned();

        tokio::task::spawn_blocking(move || {
            let mut parsed = parse_agent_markdown(&content_owned, &path)?;
            if parsed.meta.name != id_owned {
                return Err(FleetError::InvalidInput(format!(
                    "frontmatter name '{}' must match agent '{id_owned}'",
                    parsed.meta.name
                )));
            }
            atomic_write_sync(&path, content_owned.as_bytes(), FileVisibility::Default)?;
            parsed.routines = load_routines_sync(&routines_dir)?;
            Ok(parsed)
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking agent save_source failed: {e}")))?
    }

    /// Delete an agent directory (`agents/<name>/`) and all routines inside it.
    pub async fn delete(&self, id: &AgentId) -> Result<()> {
        let _guard = self.write_lock.lock().await;
        let agent_dir = self.dir.join(id.as_str());
        let id_owned = id.clone();
        tokio::task::spawn_blocking(move || remove_agent_dir_sync(&agent_dir, &id_owned))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking agent delete failed: {e}")))?
    }

    // --- Routine CRUD ---

    /// Load a single routine belonging to `agent_id`.
    pub async fn get_routine(
        &self,
        agent_id: &AgentId,
        routine_id: &RoutineId,
    ) -> Result<RoutineDef> {
        let path = self.routine_path_for(agent_id, routine_id);
        let label = format!("{agent_id}:{routine_id}");
        tokio::task::spawn_blocking(move || {
            let Some(raw) = read_file_no_symlink(&path, MAX_AGENT_FILE_BYTES)? else {
                return Err(FleetError::not_found("routine", label));
            };
            parse_routine_markdown(&raw, &path)
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking routine get failed: {e}")))?
    }

    /// Read raw Markdown source of a routine.
    pub async fn read_routine_source(
        &self,
        agent_id: &AgentId,
        routine_id: &RoutineId,
    ) -> Result<(PathBuf, String)> {
        let path = self.routine_path_for(agent_id, routine_id);
        let label = format!("{agent_id}:{routine_id}");
        tokio::task::spawn_blocking(move || {
            let Some(raw) = read_file_no_symlink(&path, MAX_AGENT_FILE_BYTES)? else {
                return Err(FleetError::not_found("routine", label));
            };
            Ok((path, raw))
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking routine read_source failed: {e}")))?
    }

    /// Create a brand-new routine under `agents/<agent>/routines/<routine>.md`.
    pub async fn create_routine(
        &self,
        agent_id: &AgentId,
        routine: &RoutineDef,
    ) -> Result<RoutineDef> {
        let _guard = self.write_lock.lock().await;
        let agent_md = self.path_for(agent_id);
        let routines_dir = self.routines_dir_for(agent_id);
        let path = self.routine_path_for(agent_id, &routine.meta.name);
        let agent_owned = agent_id.clone();
        let rendered = render_routine_markdown(routine)?;
        let mut stored = routine.clone();
        stored.source_path.clone_from(&path);

        tokio::task::spawn_blocking(move || {
            if std::fs::symlink_metadata(&agent_md).is_err() {
                return Err(FleetError::not_found("agent", agent_owned.as_str()));
            }
            let expected = format!("{}.md", stored.meta.name);
            let label = format!("{agent_owned}:{}", stored.meta.name);
            ensure_no_case_collision_sync(&routines_dir, &expected, "routine", &label)?;
            let created =
                atomic_write_noclobber_sync(&path, rendered.as_bytes(), FileVisibility::Default)?;
            if !created {
                return Err(FleetError::Conflict(format!(
                    "routine '{label}' already exists"
                )));
            }
            Ok(stored)
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking routine create failed: {e}")))?
    }

    /// Validate and atomically overwrite a routine's raw Markdown source.
    pub async fn save_routine_source(
        &self,
        agent_id: &AgentId,
        routine_id: &RoutineId,
        content: &str,
    ) -> Result<RoutineDef> {
        let _guard = self.write_lock.lock().await;
        let agent_md = self.path_for(agent_id);
        let path = self.routine_path_for(agent_id, routine_id);
        let agent_owned = agent_id.clone();
        let routine_owned = routine_id.clone();
        let parsed = parse_routine_markdown(content, &path)?;
        if parsed.meta.name != routine_owned {
            return Err(FleetError::InvalidInput(format!(
                "frontmatter name '{}' must match routine '{routine_owned}'",
                parsed.meta.name
            )));
        }
        let bytes = content.as_bytes().to_vec();

        tokio::task::spawn_blocking(move || {
            if std::fs::symlink_metadata(&agent_md).is_err() {
                return Err(FleetError::not_found("agent", agent_owned.as_str()));
            }
            atomic_write_sync(&path, &bytes, FileVisibility::Default)?;
            Ok(parsed)
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking routine save_source failed: {e}")))?
    }

    /// Delete a routine file from `agents/<agent>/routines/<routine>.md`.
    pub async fn delete_routine(&self, agent_id: &AgentId, routine_id: &RoutineId) -> Result<()> {
        let _guard = self.write_lock.lock().await;
        let path = self.routine_path_for(agent_id, routine_id);
        let label = format!("{agent_id}:{routine_id}");
        tokio::task::spawn_blocking(move || remove_regular_file_sync(&path, "routine", &label))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking routine delete failed: {e}")))?
    }
}

fn ensure_no_case_collision_sync(
    dir: &Path,
    expected_name: &str,
    entity: &str,
    label: &str,
) -> Result<()> {
    if let Ok(entries) = std::fs::read_dir(dir) {
        for entry in entries.flatten() {
            if let Some(fname) = entry.file_name().to_str()
                && fname.eq_ignore_ascii_case(expected_name)
            {
                return Err(FleetError::Conflict(format!(
                    "{entity} '{label}' already exists"
                )));
            }
        }
    }
    Ok(())
}

fn avatar_path(root: &Path, id: &AgentId) -> Result<PathBuf> {
    let dir = crate::atomic_fs::ensure_no_symlink_components(root, Path::new(id.as_str()))?;
    if !std::fs::symlink_metadata(dir.join("agent.md")).is_ok_and(|m| m.is_file()) {
        return Err(FleetError::not_found("agent", id.as_str()));
    }
    let path = dir.join(AVATAR_FILE);
    if std::fs::symlink_metadata(&path).is_ok_and(|meta| !meta.is_file()) {
        return Err(FleetError::Forbidden(
            "expected a regular agent image file".into(),
        ));
    }
    Ok(path)
}

fn avatar_version(path: &Path) -> Option<String> {
    let meta = std::fs::symlink_metadata(path.with_file_name(AVATAR_FILE)).ok()?;
    if !meta.is_file() {
        return None;
    }
    Some(
        meta.modified()
            .ok()?
            .duration_since(std::time::UNIX_EPOCH)
            .ok()?
            .as_nanos()
            .to_string(),
    )
}

fn load_one_sync(dir: &Path, id: &AgentId) -> Result<AgentDef> {
    let path = dir.join(id.as_str()).join("agent.md");
    let Some(raw) = read_file_no_symlink(&path, MAX_AGENT_FILE_BYTES)? else {
        return Err(FleetError::not_found("agent", id.as_str()));
    };
    let mut def = parse_agent_markdown(&raw, &path)?;
    def.avatar_version = avatar_version(&path);
    def.routines = load_routines_sync(&dir.join(id.as_str()).join("routines"))?;
    Ok(def)
}

fn load_all_sync(dir: &Path) -> Result<Vec<AgentDef>> {
    if !dir.exists() {
        return Ok(Vec::new());
    }
    let entries = std::fs::read_dir(dir)
        .map_err(|e| FleetError::io(format!("reading agents dir {}", dir.display()), e))?;
    let mut agents = Vec::new();
    for entry in entries.flatten() {
        let Ok(ft) = entry.file_type() else {
            continue;
        };
        if !ft.is_dir() {
            continue;
        }
        let path = entry.path().join("agent.md");
        if std::fs::symlink_metadata(&path).is_err() {
            continue;
        }
        if let Some(def) = try_load_agent_file(&path, &entry.path().join("routines")) {
            agents.push(def);
        }
    }
    agents.sort_by(|a, b| a.meta.name.cmp(&b.meta.name));
    Ok(agents)
}

fn try_load_agent_file(path: &Path, routines_dir: &Path) -> Option<AgentDef> {
    match read_file_no_symlink(path, MAX_AGENT_FILE_BYTES).and_then(|opt| match opt {
        Some(raw) => {
            let mut def = parse_agent_markdown(&raw, path)?;
            def.avatar_version = avatar_version(path);
            def.routines = load_routines_sync(routines_dir)?;
            Ok(def)
        }
        None => Err(FleetError::not_found("agent", path.display().to_string())),
    }) {
        Ok(def) => Some(def),
        Err(err) => {
            tracing::warn!(path = %path.display(), error = %err, "skipping invalid agent file");
            None
        }
    }
}

fn load_routines_sync(routines_dir: &Path) -> Result<Vec<RoutineDef>> {
    if !routines_dir.exists() {
        return Ok(Vec::new());
    }
    let meta = std::fs::symlink_metadata(routines_dir)
        .map_err(|e| FleetError::io(format!("stat {}", routines_dir.display()), e))?;
    if meta.file_type().is_symlink() || !meta.file_type().is_dir() {
        return Ok(Vec::new());
    }
    let entries = std::fs::read_dir(routines_dir).map_err(|e| {
        FleetError::io(
            format!("reading routines dir {}", routines_dir.display()),
            e,
        )
    })?;
    let mut routines = Vec::new();
    for entry in entries.flatten() {
        let Ok(ft) = entry.file_type() else {
            continue;
        };
        let path = entry.path();
        if !ft.is_file() || path.extension().and_then(|s| s.to_str()) != Some("md") {
            continue;
        }
        match read_file_no_symlink(&path, MAX_AGENT_FILE_BYTES).and_then(|opt| match opt {
            Some(raw) => parse_routine_markdown(&raw, &path),
            None => Err(FleetError::not_found("routine", path.display().to_string())),
        }) {
            Ok(def) => routines.push(def),
            Err(err) => {
                tracing::warn!(path = %path.display(), error = %err, "skipping invalid routine file");
            }
        }
    }
    routines.sort_by(|a, b| a.meta.name.cmp(&b.meta.name));
    Ok(routines)
}

fn remove_agent_dir_sync(agent_dir: &Path, id: &AgentId) -> Result<()> {
    let meta = match std::fs::symlink_metadata(agent_dir) {
        Ok(m) => m,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            return Err(FleetError::not_found("agent", id.as_str()));
        }
        Err(e) => return Err(FleetError::io(format!("stat {}", agent_dir.display()), e)),
    };
    if meta.file_type().is_symlink() {
        return Err(FleetError::Forbidden(format!(
            "refusing to delete symlinked agent directory {}",
            agent_dir.display()
        )));
    }
    if !meta.file_type().is_dir() {
        return Err(FleetError::not_found("agent", id.as_str()));
    }
    let avatar = agent_dir.join(AVATAR_FILE);
    if std::fs::symlink_metadata(&avatar).is_ok_and(|m| m.is_file()) {
        remove_regular_file_sync(&avatar, "avatar", id.as_str())?;
    }
    let agent_md = agent_dir.join("agent.md");
    if std::fs::symlink_metadata(&agent_md).is_ok() {
        remove_regular_file_sync(&agent_md, "agent", id.as_str())?;
    }
    remove_routines_dir_sync(&agent_dir.join("routines"))?;
    let _ = std::fs::remove_dir(agent_dir);
    Ok(())
}

fn remove_routines_dir_sync(routines_dir: &Path) -> Result<()> {
    let Ok(rmeta) = std::fs::symlink_metadata(routines_dir) else {
        return Ok(());
    };
    if rmeta.file_type().is_symlink() {
        return Err(FleetError::Forbidden(format!(
            "refusing to delete symlinked routines dir {}",
            routines_dir.display()
        )));
    }
    if rmeta.file_type().is_dir() {
        for entry in std::fs::read_dir(routines_dir)
            .map_err(|e| FleetError::io(format!("reading {}", routines_dir.display()), e))?
            .flatten()
        {
            let p = entry.path();
            remove_regular_file_sync(&p, "routine", &p.display().to_string())?;
        }
        let _ = std::fs::remove_dir(routines_dir);
    }
    Ok(())
}

fn remove_regular_file_sync(path: &Path, entity: &'static str, label: &str) -> Result<()> {
    let meta = match std::fs::symlink_metadata(path) {
        Ok(m) => m,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            return Err(FleetError::not_found(entity, label));
        }
        Err(e) => return Err(FleetError::io(format!("stat {}", path.display()), e)),
    };
    if meta.file_type().is_symlink() {
        return Err(FleetError::Forbidden(format!(
            "refusing to delete symlinked {entity} file {}",
            path.display()
        )));
    }
    if !meta.file_type().is_file() {
        return Err(FleetError::not_found(entity, label));
    }
    std::fs::remove_file(path)
        .map_err(|e| FleetError::io(format!("removing {}", path.display()), e))
}

#[cfg(test)]
mod tests {
    use super::*;
    use fleet_core::agent::{AgentTemplate, HarnessKind, build_template_agent};
    use fleet_core::routine::{RoutineTemplate, build_template_routine};

    #[tokio::test]
    async fn agent_store_distinguishes_not_found_from_parse_error() {
        let tmp = tempfile::tempdir().unwrap();
        let store = AgentStore::new(tmp.path().to_path_buf());
        let id = AgentId::new("broken").unwrap();

        assert!(matches!(
            store.get(&id).await,
            Err(FleetError::NotFound { .. })
        ));

        let broken_dir = tmp.path().join("broken");
        std::fs::create_dir_all(&broken_dir).unwrap();
        std::fs::write(broken_dir.join("agent.md"), "not valid frontmatter").unwrap();
        assert!(matches!(store.get(&id).await, Err(FleetError::Config(_))));
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn agent_image_does_not_follow_symlinks() {
        let tmp = tempfile::tempdir().unwrap();
        let store = AgentStore::new(tmp.path().to_path_buf());
        let id = AgentId::new("demo").unwrap();
        let dir = tmp.path().join("demo");
        std::fs::create_dir(&dir).unwrap();
        std::fs::write(dir.join("agent.md"), "untouched").unwrap();
        std::os::unix::fs::symlink("agent.md", dir.join(AVATAR_FILE)).unwrap();
        assert!(matches!(
            store.avatar(&id).await,
            Err(FleetError::Forbidden(_))
        ));
        assert!(matches!(
            store.set_avatar(&id, Some(vec![0; AVATAR_BYTES])).await,
            Err(FleetError::Forbidden(_))
        ));
        assert!(matches!(
            store.set_avatar(&id, None).await,
            Err(FleetError::Forbidden(_))
        ));
        assert_eq!(
            std::fs::read_to_string(dir.join("agent.md")).unwrap(),
            "untouched"
        );
    }

    #[tokio::test]
    async fn agent_images_persist_separately_and_follow_agent_deletion() {
        let tmp = tempfile::tempdir().unwrap();
        let store = AgentStore::new(tmp.path().to_path_buf());
        let id = AgentId::new("demo").unwrap();
        let draft = build_template_agent(
            id.clone(),
            AgentTemplate::Workspace,
            HarnessKind::Script,
            None,
            None,
            tmp.path(),
        );
        let pixels = vec![128; AVATAR_BYTES];
        assert!(matches!(
            store.set_avatar(&id, Some(pixels.clone())).await,
            Err(FleetError::NotFound { .. })
        ));
        store.create(&draft).await.unwrap();
        let source = store.read_source(&id).await.unwrap();
        assert!(matches!(
            store.set_avatar(&id, Some(vec![0])).await,
            Err(FleetError::InvalidInput(_))
        ));
        assert!(store.get(&id).await.unwrap().avatar_version.is_none());
        store.set_avatar(&id, Some(pixels.clone())).await.unwrap();
        let reopened = AgentStore::new(tmp.path().to_path_buf());
        let version = reopened.get(&id).await.unwrap().avatar_version;
        assert!(version.is_some());
        assert_eq!(reopened.list().await.unwrap()[0].avatar_version, version);
        assert_eq!(source, reopened.read_source(&id).await.unwrap());
        let png = reopened.avatar(&id).await.unwrap();
        let mut decoder = png::Decoder::new(std::io::Cursor::new(png))
            .read_info()
            .unwrap();
        let mut decoded = vec![0; AVATAR_BYTES];
        decoder.next_frame(&mut decoded).unwrap();
        assert_eq!(pixels, decoded);
        reopened.set_avatar(&id, None).await.unwrap();
        assert!(matches!(
            reopened.avatar(&id).await,
            Err(FleetError::NotFound { .. })
        ));
        reopened.set_avatar(&id, Some(pixels)).await.unwrap();
        reopened.delete(&id).await.unwrap();
        assert!(!tmp.path().join("demo").exists());
    }

    #[tokio::test]
    async fn agent_store_create_update_delete_and_routines_lifecycle() {
        let tmp = tempfile::tempdir().unwrap();
        let store = AgentStore::new(tmp.path().to_path_buf());
        let id = AgentId::new("gs").unwrap();
        let draft = build_template_agent(
            id.clone(),
            AgentTemplate::Workspace,
            HarnessKind::Script,
            Some("~/src/gs".to_owned()),
            None,
            tmp.path(),
        );

        let created = store.create(&draft).await.unwrap();
        assert_eq!(created.meta.name, id);
        assert!(tmp.path().join("gs/agent.md").exists());
        assert!(matches!(
            store.create(&draft).await,
            Err(FleetError::Conflict(_))
        ));
        assert_eq!(store.list().await.unwrap().len(), 1);

        let r_id = RoutineId::new("perf-monitor").unwrap();
        let r_draft = build_template_routine(
            r_id.clone(),
            RoutineTemplate::PerfMonitor,
            None,
            None,
            &store.routines_dir_for(&id),
        );
        let created_r = store.create_routine(&id, &r_draft).await.unwrap();
        assert_eq!(created_r.meta.name, r_id);
        assert!(matches!(
            store.create_routine(&id, &r_draft).await,
            Err(FleetError::Conflict(_))
        ));

        let loaded = store.get(&id).await.unwrap();
        assert_eq!(loaded.routines.len(), 1);
        assert_eq!(loaded.routines[0].meta.name, r_id);

        let (_, src) = store.read_routine_source(&id, &r_id).await.unwrap();
        let updated_src = src.replace("0 7 * * *", "0 9 * * *");
        let saved_r = store
            .save_routine_source(&id, &r_id, &updated_src)
            .await
            .unwrap();
        assert_eq!(saved_r.meta.schedule.as_deref(), Some("0 9 * * *"));

        store.delete_routine(&id, &r_id).await.unwrap();
        assert!(store.get(&id).await.unwrap().routines.is_empty());

        store.delete(&id).await.unwrap();
        assert!(store.list().await.unwrap().is_empty());
    }
}
