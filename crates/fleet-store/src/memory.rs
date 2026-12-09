use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::SystemTime;

use chrono::{DateTime, Duration, Utc};
use fleet_core::error::{FleetError, Result};
use fleet_core::ids::{AgentId, RelMemoryPath, clip_chars};
use fleet_core::message::{
    MemoryFileSummary, MemoryMetricChart, MemoryMetricPoint, MemorySearchHit, MemoryTarget,
};
use tokio::sync::Mutex;

use crate::atomic_fs::{
    FileVisibility, atomic_write_sync, ensure_no_symlink_components, read_file_no_symlink,
};
use crate::sqlite::Database;

const MAX_MEMORY_FILE_BYTES: usize = 4 * 1024 * 1024;
const MAX_APPEND_NOTE_BYTES: usize = 64 * 1024;

type FtsReadResult = (
    Vec<(RelMemoryPath, String, String)>,
    Vec<(RelMemoryPath, SystemTime)>,
);

/// Single daemon-side owner for Markdown memory files under `$FLEET_HOME/memory/`
/// plus synchronization into the derived SQLite FTS5 search index.
#[derive(Debug, Clone)]
pub struct MemoryStore {
    root: PathBuf,
    db: Database,
    write_lock: Arc<Mutex<()>>,
    indexed_mtimes: Arc<Mutex<HashMap<RelMemoryPath, SystemTime>>>,
}

impl MemoryStore {
    #[must_use]
    pub fn new(root: PathBuf, db: Database) -> Self {
        Self {
            root,
            db,
            write_lock: Arc::new(Mutex::new(())),
            indexed_mtimes: Arc::new(Mutex::new(HashMap::new())),
        }
    }

    #[must_use]
    pub fn root(&self) -> &Path {
        &self.root
    }

    /// Resolve a typed [`MemoryTarget`] into a validated [`RelMemoryPath`].
    pub fn resolve_target(
        target: &MemoryTarget,
        caller_agent: Option<&AgentId>,
    ) -> Result<RelMemoryPath> {
        match target {
            MemoryTarget::LongTerm => Ok(RelMemoryPath::long_term()),
            MemoryTarget::Daily { date } => {
                let ymd = date
                    .as_deref()
                    .map_or_else(|| Utc::now().format("%Y-%m-%d").to_string(), str::to_owned);
                RelMemoryPath::daily(&ymd)
            }
            MemoryTarget::Agent { agent_id } => Ok(RelMemoryPath::for_agent(agent_id)),
            MemoryTarget::AgentSelf => {
                let id = caller_agent.ok_or_else(|| {
                    FleetError::InvalidInput(
                        "agent-self memory target requires an active agent session".to_owned(),
                    )
                })?;
                Ok(RelMemoryPath::for_agent(id))
            }
        }
    }

    /// List every Markdown file under `$FLEET_HOME/memory/`.
    pub async fn list(&self) -> Result<Vec<MemoryFileSummary>> {
        let root = self.root.clone();
        tokio::task::spawn_blocking(move || scan_memory_files_sync(&root))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking memory list failed: {e}")))
    }

    /// Scan every Markdown file under `$FLEET_HOME/memory/` and extract fenced ```` ```metric ```` charts.
    pub async fn list_charts(&self) -> Result<Vec<MemoryMetricChart>> {
        let root = self.root.clone();
        tokio::task::spawn_blocking(move || scan_memory_charts_sync(&root))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking memory chart scan failed: {e}")))
    }

    /// Read a single memory file; returns `NotFound` if absent.
    pub async fn read(&self, rel: &RelMemoryPath) -> Result<String> {
        let root = self.root.clone();
        let rel_str = rel.as_str().to_owned();
        tokio::task::spawn_blocking(move || {
            let full = ensure_no_symlink_components(&root, Path::new(&rel_str))?;
            read_file_no_symlink(&full, MAX_MEMORY_FILE_BYTES)?
                .ok_or_else(|| FleetError::not_found("memory file", rel_str))
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking memory read failed: {e}")))?
    }

    /// Read an optional memory file, returning `None` if it does not exist.
    pub async fn read_optional(&self, rel: &RelMemoryPath) -> Result<Option<String>> {
        match self.read(rel).await {
            Ok(content) => Ok(Some(content)),
            Err(FleetError::NotFound { .. }) => Ok(None),
            Err(err) => Err(err),
        }
    }

    /// Replace a memory document atomically and update the FTS5 index.
    pub async fn write(&self, rel: &RelMemoryPath, content: &str) -> Result<()> {
        if content.len() > MAX_MEMORY_FILE_BYTES {
            return Err(FleetError::InvalidInput(format!(
                "memory file exceeds maximum size of {MAX_MEMORY_FILE_BYTES} bytes"
            )));
        }
        let _guard = self.write_lock.lock().await;
        let root = self.root.clone();
        let rel_str = rel.as_str().to_owned();
        let bytes = content.as_bytes().to_vec();
        let mtime = tokio::task::spawn_blocking(move || -> Result<SystemTime> {
            let full = ensure_no_symlink_components(&root, Path::new(&rel_str))?;
            atomic_write_sync(&full, &bytes, FileVisibility::Default)?;
            let meta = std::fs::symlink_metadata(&full)
                .map_err(|e| FleetError::io(format!("stat {}", full.display()), e))?;
            Ok(meta.modified().unwrap_or_else(|_| SystemTime::now()))
        })
        .await
        .map_err(|e| FleetError::Internal(format!("blocking memory write failed: {e}")))??;

        self.db
            .upsert_memory_doc(rel.clone(), rel.scope(), content.to_owned())
            .await?;
        self.indexed_mtimes.lock().await.insert(rel.clone(), mtime);
        Ok(())
    }

    /// Append a timestamped bullet entry under the write lock, atomically, and update FTS5.
    pub async fn append(&self, rel: &RelMemoryPath, note: &str) -> Result<()> {
        let trimmed = note.trim();
        if trimmed.is_empty() {
            return Err(FleetError::InvalidInput(
                "memory note cannot be empty".to_owned(),
            ));
        }
        if trimmed.len() > MAX_APPEND_NOTE_BYTES {
            return Err(FleetError::InvalidInput(format!(
                "memory note exceeds maximum size of {MAX_APPEND_NOTE_BYTES} bytes"
            )));
        }

        let _guard = self.write_lock.lock().await;
        let root = self.root.clone();
        let rel_str = rel.as_str().to_owned();
        let title = default_heading_for(rel);
        let entry = format!(
            "- {} — {trimmed}\n",
            Utc::now().format("%Y-%m-%d %H:%M UTC")
        );

        let (updated_content, mtime) =
            tokio::task::spawn_blocking(move || -> Result<(String, SystemTime)> {
                let full = ensure_no_symlink_components(&root, Path::new(&rel_str))?;
                let mut content = read_file_no_symlink(&full, MAX_MEMORY_FILE_BYTES)?
                    .unwrap_or_else(|| format!("# {title}\n\n"));
                if !content.is_empty() && !content.ends_with('\n') {
                    content.push('\n');
                }
                if content.len().saturating_add(entry.len()) > MAX_MEMORY_FILE_BYTES {
                    return Err(FleetError::InvalidInput(format!(
                        "memory file exceeds maximum size of {MAX_MEMORY_FILE_BYTES} bytes"
                    )));
                }
                content.push_str(&entry);
                atomic_write_sync(&full, content.as_bytes(), FileVisibility::Default)?;
                let mtime = std::fs::symlink_metadata(&full)
                    .ok()
                    .and_then(|m| m.modified().ok())
                    .unwrap_or_else(SystemTime::now);
                Ok((content, mtime))
            })
            .await
            .map_err(|e| FleetError::Internal(format!("blocking memory append failed: {e}")))??;

        self.db
            .upsert_memory_doc(rel.clone(), rel.scope(), updated_content)
            .await?;
        self.indexed_mtimes.lock().await.insert(rel.clone(), mtime);
        Ok(())
    }

    /// Incrementally sync any externally edited or newly created Markdown files into FTS5.
    /// Serialized with `write`/`append` via `write_lock` and reconciled against persisted FTS rows
    /// so files deleted while the daemon was stopped are pruned on boot.
    pub async fn sync_fts(&self) -> Result<usize> {
        let _guard = self.write_lock.lock().await;
        let root = self.root.clone();
        let snapshot = tokio::task::spawn_blocking(move || scan_with_mtimes_sync(&root))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking memory scan failed: {e}")))?;

        let persisted_paths = self.db.list_indexed_memory_paths().await?;

        let mut changed_paths = Vec::new();
        let mut removed_paths = Vec::new();
        {
            let prev = self.indexed_mtimes.lock().await;
            for (rel, mtime) in &snapshot {
                if prev.get(rel) != Some(mtime) {
                    changed_paths.push((rel.clone(), *mtime));
                }
            }
            for old in prev.keys() {
                if !snapshot.contains_key(old) {
                    removed_paths.push(old.clone());
                }
            }
            for persisted in persisted_paths {
                if !snapshot.contains_key(&persisted) && !removed_paths.contains(&persisted) {
                    removed_paths.push(persisted);
                }
            }
        }

        if changed_paths.is_empty() && removed_paths.is_empty() {
            return Ok(0);
        }

        let root_read = self.root.clone();
        let to_read = changed_paths;
        let (docs, read_mtimes) = tokio::task::spawn_blocking(move || -> Result<FtsReadResult> {
                let mut out = Vec::with_capacity(to_read.len());
                let mut mtimes = Vec::with_capacity(to_read.len());
                for (rel, mtime) in to_read {
                    let Ok(full) = ensure_no_symlink_components(&root_read, Path::new(rel.as_str()))
                    else {
                        tracing::warn!(path = %rel, "skipping symlinked memory path during FTS sync");
                        continue;
                    };
                    match read_file_no_symlink(&full, MAX_MEMORY_FILE_BYTES) {
                        Ok(Some(content)) => {
                            let scope = rel.scope();
                            out.push((rel.clone(), scope, content));
                            mtimes.push((rel, mtime));
                        }
                        Ok(None) => {}
                        Err(err) => {
                            tracing::warn!(path = %rel, error = %err, "skipping unreadable memory file during FTS sync");
                        }
                    }
                }
                Ok((out, mtimes))
            },
        )
        .await
        .map_err(|e| FleetError::Internal(format!("blocking memory read failed: {e}")))??;

        let updated = docs.len() + removed_paths.len();
        self.db
            .apply_memory_fts_delta(docs, removed_paths.clone())
            .await?;

        let mut cache = self.indexed_mtimes.lock().await;
        for (rel, mtime) in read_mtimes {
            cache.insert(rel, mtime);
        }
        for rel in removed_paths {
            cache.remove(&rel);
        }

        Ok(updated)
    }

    /// Sync any modified files and run an FTS5 search.
    pub async fn search(&self, query: &str, limit: usize) -> Result<Vec<MemorySearchHit>> {
        if let Err(err) = self.sync_fts().await {
            tracing::warn!(error = %err, "memory FTS sync failed before search");
        }
        self.db.search_memory(query.to_owned(), limit).await
    }

    /// Build shared memory context (`MEMORY.md` + today's and yesterday's daily logs) for briefings.
    pub async fn load_shared_context(&self) -> Result<String> {
        let mut sections = Vec::new();
        if let Some(long_term) = self.read_optional(&RelMemoryPath::long_term()).await?
            && !long_term.trim().is_empty()
        {
            sections.push(format!(
                "### Long-term memory (`MEMORY.md`)\n{}",
                clip_chars(long_term.trim(), 4_000)
            ));
        }

        let today = Utc::now().date_naive();
        for offset in [0_i64, 1_i64] {
            let day = today - Duration::days(offset);
            let ymd = day.format("%Y-%m-%d").to_string();
            if let Ok(rel) = RelMemoryPath::daily(&ymd)
                && let Some(body) = self.read_optional(&rel).await?
                && !body.trim().is_empty()
            {
                sections.push(format!(
                    "### Daily log (`{}`)\n{}",
                    rel,
                    clip_chars(body.trim(), 3_000)
                ));
            }
        }

        Ok(sections.join("\n\n"))
    }
}

fn default_heading_for(rel: &RelMemoryPath) -> String {
    if rel.as_str() == "MEMORY.md" {
        "Long-term Memory".to_owned()
    } else if let Some(agent) = rel
        .as_str()
        .strip_prefix("agents/")
        .and_then(|s| s.strip_suffix(".md"))
    {
        format!("Agent Notes: {agent}")
    } else {
        rel.as_str().trim_end_matches(".md").to_owned()
    }
}

fn scan_memory_files_sync(root: &Path) -> Vec<MemoryFileSummary> {
    if !root.exists() {
        return Vec::new();
    }
    let mut out = Vec::new();
    walk_md(root, &mut |rel, meta| {
        let updated_at = meta
            .modified()
            .ok()
            .map_or_else(Utc::now, DateTime::<Utc>::from);
        let bytes = usize::try_from(meta.len()).unwrap_or(usize::MAX);
        out.push(MemoryFileSummary {
            scope: rel.scope(),
            path: rel,
            bytes,
            updated_at,
        });
    });
    out.sort_by(|a, b| a.path.cmp(&b.path));
    out
}

fn scan_memory_charts_sync(root: &Path) -> Vec<MemoryMetricChart> {
    if !root.exists() {
        return Vec::new();
    }
    let mut files = Vec::new();
    walk_md(root, &mut |rel, _| files.push(rel));
    files.sort();
    let mut charts = Vec::new();
    for rel in files {
        let Ok(full) = ensure_no_symlink_components(root, Path::new(rel.as_str())) else {
            continue;
        };
        if let Ok(Some(md)) = read_file_no_symlink(&full, MAX_MEMORY_FILE_BYTES) {
            charts.extend(parse_metric_blocks(&rel, &md));
        }
    }
    charts
}

struct ActiveChart {
    title: String,
    unit: Option<String>,
    target: Option<f64>,
    points: Vec<MemoryMetricPoint>,
}

/// Extract all fenced ```` ```metric ```` blocks from a Markdown document.
#[must_use]
pub fn parse_metric_blocks(rel: &RelMemoryPath, markdown: &str) -> Vec<MemoryMetricChart> {
    let scope = rel.scope();
    let fallback_title = rel
        .as_str()
        .rsplit('/')
        .next()
        .unwrap_or(rel.as_str())
        .trim_end_matches(".md")
        .to_owned();

    let mut charts = Vec::new();
    let mut active: Option<ActiveChart> = None;

    for raw_line in markdown.lines() {
        let trimmed = raw_line.trim();
        if let Some(chart) = &mut active {
            if trimmed == "```" {
                let pts = std::mem::take(&mut chart.points);
                if !pts.is_empty() {
                    charts.push(MemoryMetricChart {
                        path: rel.as_str().to_owned(),
                        scope: scope.clone(),
                        title: chart.title.clone(),
                        unit: chart.unit.clone(),
                        target: chart.target,
                        points: pts,
                    });
                }
                active = None;
            } else if !trimmed.is_empty()
                && !trimmed.starts_with('#')
                && let Some(pt) = parse_metric_point_line(trimmed)
            {
                chart.points.push(pt);
            }
        } else if let Some(rest) = trimmed.strip_prefix("```metric")
            && (rest.is_empty() || rest.starts_with(char::is_whitespace))
        {
            let (title, unit, target) = parse_metric_fence_header(rest.trim(), &fallback_title);
            active = Some(ActiveChart {
                title,
                unit,
                target,
                points: Vec::new(),
            });
        }
    }
    charts
}

fn parse_metric_fence_header(
    header: &str,
    fallback_title: &str,
) -> (String, Option<String>, Option<f64>) {
    let mut title = None;
    let mut unit = None;
    let mut target = None;
    let mut found_kv = false;
    let mut rest = header.trim();

    while !rest.is_empty() {
        let Some(eq_idx) = rest.find('=') else {
            break;
        };
        let key = rest[..eq_idx].trim();
        if key.contains(char::is_whitespace) {
            break;
        }
        found_kv = true;
        let after_eq = &rest[eq_idx + 1..];
        let (val, next_rest) = take_header_value(after_eq);
        rest = next_rest.trim_start();
        match key {
            "title" | "name" if !val.is_empty() => title = Some(val.to_owned()),
            "unit" if !val.is_empty() => unit = Some(val.to_owned()),
            "target" | "goal" => {
                if let Ok(n) = val.parse::<f64>()
                    && n.is_finite()
                {
                    target = Some(n);
                }
            }
            _ => {}
        }
    }

    let resolved_title = title.unwrap_or_else(|| {
        if !found_kv && !header.is_empty() {
            header.to_owned()
        } else {
            fallback_title.to_owned()
        }
    });
    (resolved_title, unit, target)
}

fn take_header_value(raw: &str) -> (&str, &str) {
    let mut chars = raw.chars();
    match chars.next() {
        Some(q @ ('"' | '\'')) => {
            let inner = chars.as_str();
            if let Some(end) = inner.find(q) {
                (inner[..end].trim(), &inner[end + 1..])
            } else {
                (inner.trim(), "")
            }
        }
        _ => match raw.find(char::is_whitespace) {
            Some(end) => (raw[..end].trim(), &raw[end..]),
            None => (raw.trim(), ""),
        },
    }
}

fn parse_metric_point_line(line: &str) -> Option<MemoryMetricPoint> {
    let (lhs, rhs) = line.split_once(',')?;
    let label = lhs.trim();
    let mut parts = rhs.splitn(2, ',');
    let value = parts.next()?.trim().parse::<f64>().ok()?;
    if !value.is_finite() || label.is_empty() {
        return None;
    }
    let note = parts
        .next()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToOwned::to_owned);
    Some(MemoryMetricPoint {
        label: label.to_owned(),
        value,
        note,
    })
}

fn scan_with_mtimes_sync(root: &Path) -> HashMap<RelMemoryPath, SystemTime> {
    if !root.exists() {
        return HashMap::new();
    }
    let mut out = HashMap::new();
    walk_md(root, &mut |rel, meta| {
        let mtime = meta.modified().unwrap_or(SystemTime::UNIX_EPOCH);
        out.insert(rel, mtime);
    });
    out
}

fn is_hidden(entry: &walkdir::DirEntry) -> bool {
    entry.depth() > 0
        && entry
            .file_name()
            .to_str()
            .is_some_and(|name| name.starts_with('.'))
}

fn walk_md(root: &Path, visit: &mut impl FnMut(RelMemoryPath, &std::fs::Metadata)) {
    for entry in walkdir::WalkDir::new(root)
        .into_iter()
        .filter_entry(|e| !is_hidden(e))
        .filter_map(std::result::Result::ok)
    {
        if !entry.file_type().is_file() {
            continue;
        }
        let path = entry.path();
        if path.extension().and_then(|s| s.to_str()) == Some("md")
            && let Ok(meta) = entry.metadata()
            && let Ok(rel_os) = path.strip_prefix(root)
            && let Some(rel_str) = rel_os.to_str()
            && let Ok(rel) = RelMemoryPath::parse(rel_str)
        {
            visit(rel, &meta);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn sync_fts_indexes_external_edits_and_prunes_deleted_files() {
        let tmp = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().unwrap();
        let store = MemoryStore::new(tmp.path().to_path_buf(), db);

        // External write on disk -> sync_fts indexes it.
        let note_path = tmp.path().join("MEMORY.md");
        std::fs::write(&note_path, "Fleet uses WAL SQLite for state.\n").unwrap();
        let updated = store.sync_fts().await.unwrap();
        assert_eq!(updated, 1);

        let hits = store.search("SQLite", 5).await.unwrap();
        assert_eq!(hits.len(), 1);
        assert_eq!(hits[0].path.as_str(), "MEMORY.md");

        // Second sync without changes is a no-op.
        assert_eq!(store.sync_fts().await.unwrap(), 0);

        // Removing the file on disk removes it from FTS on next sync.
        std::fs::remove_file(&note_path).unwrap();
        assert_eq!(store.sync_fts().await.unwrap(), 1);
        assert!(store.search("SQLite", 5).await.unwrap().is_empty());

        // Offline deletion across a MemoryStore restart is reconciled on boot sync.
        let note2 = tmp.path().join("agents/perf.md");
        std::fs::create_dir_all(note2.parent().unwrap()).unwrap();
        std::fs::write(&note2, "Restart reconciliation marker.\n").unwrap();
        assert_eq!(store.sync_fts().await.unwrap(), 1);
        assert_eq!(store.search("reconciliation", 5).await.unwrap().len(), 1);

        let db_clone = store.db.clone();
        drop(store);
        std::fs::remove_file(&note2).unwrap();
        let restarted = MemoryStore::new(tmp.path().to_path_buf(), db_clone);
        assert_eq!(restarted.sync_fts().await.unwrap(), 1);
        assert!(
            restarted
                .search("reconciliation", 5)
                .await
                .unwrap()
                .is_empty()
        );

        // File-backed ```metric charts parse titles, units, targets, and point notes.
        let chart_path = tmp.path().join("metrics/perf-latency.md");
        std::fs::create_dir_all(chart_path.parent().unwrap()).unwrap();
        std::fs::write(
            &chart_path,
            "# Latency\n\n```metric title=\"perf · p95\" unit=\"ms\" target=100\n# comment\n2026-12-08, 84.5, cold start\n2026-12-09, 72.0\n```\n",
        )
        .unwrap();
        let charts = restarted.list_charts().await.unwrap();
        assert_eq!(charts.len(), 1);
        assert_eq!(charts[0].title, "perf · p95");
        assert_eq!(charts[0].unit.as_deref(), Some("ms"));
        assert_eq!(charts[0].target, Some(100.0));
        assert_eq!(charts[0].points.len(), 2);
        assert_eq!(charts[0].points[0].note.as_deref(), Some("cold start"));
        assert_eq!(charts[0].points[1].note, None);
    }
}
