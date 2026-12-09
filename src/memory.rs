use std::fs;
use std::path::{Component, Path, PathBuf};

use anyhow::{Context, Result, bail};
use chrono::{DateTime, Duration, Local, NaiveDate, Utc};
use serde::{Deserialize, Serialize};

use crate::domain::MemoryFileSummary;
use crate::workspaces::validate_workspace_name;

/// A single parsed data point inside a fenced ```` ```metric ```` Markdown block.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemoryMetricPoint {
    pub label: String,
    pub value: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note: Option<String>,
}

/// A parsed metric series embedded inside any Markdown memory file.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemoryMetricChart {
    pub path: String,
    pub scope: String,
    pub title: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unit: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target: Option<f64>,
    pub points: Vec<MemoryMetricPoint>,
}

/// Where a memory append or read targets inside `$FLEET_HOME/memory/`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MemoryTarget {
    /// Curated long-term memory (`MEMORY.md`).
    LongTerm,
    /// Daily append-only log (`YYYY-MM-DD.md`, defaults to today in local time).
    Daily(Option<NaiveDate>),
    /// Workspace-specific ongoing context (`workspaces/<name>.md`).
    Workspace(String),
    /// Per-job cross-run state & memory (`jobs/<name>.md`).
    Job(String),
    /// Cross-job metric series (`metrics/<name>.md`).
    Metric(String),
}

impl MemoryTarget {
    pub fn relative_path(&self) -> Result<String> {
        match self {
            Self::LongTerm => Ok("MEMORY.md".to_owned()),
            Self::Daily(date) => {
                let d = date.unwrap_or_else(|| Local::now().date_naive());
                Ok(format!("{}.md", d.format("%Y-%m-%d")))
            }
            Self::Workspace(name) => {
                validate_workspace_name(name)?;
                Ok(format!("workspaces/{name}.md"))
            }
            Self::Job(name) => {
                validate_workspace_name(name)?;
                Ok(format!("jobs/{name}.md"))
            }
            Self::Metric(name) => {
                validate_workspace_name(name)?;
                Ok(format!("metrics/{name}.md"))
            }
        }
    }

    #[must_use]
    pub fn scope_label(&self) -> String {
        match self {
            Self::LongTerm => "long_term".to_owned(),
            Self::Daily(_) => "daily".to_owned(),
            Self::Workspace(name) => format!("workspace:{name}"),
            Self::Job(name) => format!("job:{name}"),
            Self::Metric(name) => format!("metric:{name}"),
        }
    }
}

/// Validate a relative `.md` path inside `$FLEET_HOME/memory/` (no traversal or absolute paths).
pub fn resolve_safe_memory_path(memory_dir: &Path, rel_path: &str) -> Result<(String, PathBuf)> {
    let trimmed = rel_path.trim().trim_start_matches("./");
    if trimmed.is_empty() || !trimmed.ends_with(".md") {
        bail!("memory path must be a relative .md file (got '{rel_path}')");
    }
    let rel = Path::new(trimmed);
    let mut normalized = Vec::new();
    for comp in rel.components() {
        match comp {
            Component::Normal(part) => {
                let s = part
                    .to_str()
                    .context("memory path must be valid UTF-8")?;
                normalized.push(s.to_owned());
            }
            _ => bail!("invalid memory path '{rel_path}': traversal and absolute paths are forbidden"),
        }
    }
    if normalized.is_empty() || normalized.len() > 2 {
        bail!(
            "memory path must be `MEMORY.md`, `YYYY-MM-DD.md`, `workspaces/<name>.md`, `jobs/<name>.md`, or `metrics/<name>.md`"
        );
    }
    if normalized.len() == 2
        && normalized[0] != "workspaces"
        && normalized[0] != "jobs"
        && normalized[0] != "metrics"
    {
        bail!("nested memory files are only allowed under `workspaces/`, `jobs/`, or `metrics/`");
    }
    let clean = normalized.join("/");
    Ok((clean.clone(), memory_dir.join(clean)))
}

#[must_use]
pub fn scope_for_relative_path(rel_path: &str) -> String {
    if rel_path == "MEMORY.md" {
        "long_term".to_owned()
    } else if let Some(rest) = rel_path.strip_prefix("workspaces/") {
        format!("workspace:{}", rest.trim_end_matches(".md"))
    } else if let Some(rest) = rel_path.strip_prefix("jobs/") {
        format!("job:{}", rest.trim_end_matches(".md"))
    } else if let Some(rest) = rel_path.strip_prefix("metrics/") {
        format!("metric:{}", rest.trim_end_matches(".md"))
    } else {
        "daily".to_owned()
    }
}

pub fn list_memory_files(memory_dir: &Path) -> Result<Vec<MemoryFileSummary>> {
    let mut out = Vec::new();
    if !memory_dir.exists() {
        return Ok(out);
    }

    collect_dir(memory_dir, "", &mut out)?;
    let ws_dir = memory_dir.join("workspaces");
    if ws_dir.exists() {
        collect_dir(&ws_dir, "workspaces/", &mut out)?;
    }
    let jobs_dir = memory_dir.join("jobs");
    if jobs_dir.exists() {
        collect_dir(&jobs_dir, "jobs/", &mut out)?;
    }
    let metrics_dir = memory_dir.join("metrics");
    if metrics_dir.exists() {
        collect_dir(&metrics_dir, "metrics/", &mut out)?;
    }

    out.sort_by(|a, b| {
        let a_pin = usize::from(a.path != "MEMORY.md");
        let b_pin = usize::from(b.path != "MEMORY.md");
        a_pin.cmp(&b_pin).then_with(|| b.path.cmp(&a.path))
    });
    Ok(out)
}

fn collect_dir(dir: &Path, prefix: &str, out: &mut Vec<MemoryFileSummary>) -> Result<()> {
    for entry in fs::read_dir(dir).with_context(|| format!("reading {}", dir.display()))? {
        let entry = entry?;
        let path = entry.path();
        if !path.is_file() {
            continue;
        }
        let Some(name) = path.file_name().and_then(|n| n.to_str()) else {
            continue;
        };
        if !name.ends_with(".md") {
            continue;
        }
        let meta = entry.metadata()?;
        let modified: DateTime<Utc> = meta
            .modified()
            .map(DateTime::<Utc>::from)
            .unwrap_or_else(|_| Utc::now());
        let rel = format!("{prefix}{name}");
        out.push(MemoryFileSummary {
            scope: scope_for_relative_path(&rel),
            path: rel,
            bytes: usize::try_from(meta.len()).unwrap_or(0),
            updated_at: modified,
        });
    }
    Ok(())
}

pub fn read_memory_file(memory_dir: &Path, rel_path: &str) -> Result<String> {
    let (_, full) = resolve_safe_memory_path(memory_dir, rel_path)?;
    if !full.exists() {
        return Ok(String::new());
    }
    fs::read_to_string(&full).with_context(|| format!("reading memory file {}", full.display()))
}

pub fn write_memory_file(memory_dir: &Path, rel_path: &str, content: &str) -> Result<String> {
    let (clean, full) = resolve_safe_memory_path(memory_dir, rel_path)?;
    if let Some(parent) = full.parent() {
        fs::create_dir_all(parent)?;
    }
    fs::write(&full, content).with_context(|| format!("writing memory file {}", full.display()))?;
    Ok(clean)
}

/// Append a timestamped note to `MEMORY.md`, today's daily log, or a workspace memory file.
pub fn append_memory_note(
    memory_dir: &Path,
    target: &MemoryTarget,
    note: &str,
) -> Result<(String, String)> {
    let rel = target.relative_path()?;
    let existing = read_memory_file(memory_dir, &rel)?;
    let trimmed_note = note.trim();
    if trimmed_note.is_empty() {
        bail!("memory note cannot be empty");
    }

    let now_local = Local::now();
    let header = if existing.trim().is_empty() {
        match target {
            MemoryTarget::LongTerm => "# Fleet Long-Term Memory\n\n".to_owned(),
            MemoryTarget::Daily(date) => {
                let d = date.unwrap_or_else(|| now_local.date_naive());
                format!("# Daily Log — {}\n\n", d.format("%Y-%m-%d"))
            }
            MemoryTarget::Workspace(name) => format!("# Workspace Memory — {name}\n\n"),
            MemoryTarget::Job(name) => format!("# Job Memory — {name}\n\n"),
            MemoryTarget::Metric(name) => format!("# Metric — {name}\n\n"),
        }
    } else {
        let mut s = existing;
        if !s.ends_with('\n') {
            s.push('\n');
        }
        s
    };

    let formatted_entry = match target {
        MemoryTarget::Daily(_) => format!("- {} — {trimmed_note}\n", now_local.format("%H:%M")),
        MemoryTarget::LongTerm
        | MemoryTarget::Workspace(_)
        | MemoryTarget::Job(_)
        | MemoryTarget::Metric(_) => {
            format!("- [{}] {trimmed_note}\n", now_local.format("%Y-%m-%d"))
        }
    };

    let updated = format!("{header}{formatted_entry}");
    let clean = write_memory_file(memory_dir, &rel, &updated)?;
    Ok((clean, updated))
}

fn sanitize_slug(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    let mut prev_dash = false;
    for ch in raw.chars() {
        if ch.is_ascii_alphanumeric() {
            out.push(ch.to_ascii_lowercase());
            prev_dash = false;
        } else if matches!(ch, '_' | '-' | ':' | ' ' | '.') && !prev_dash && !out.is_empty() {
            out.push('-');
            prev_dash = true;
        }
    }
    while out.ends_with('-') {
        out.pop();
    }
    if out.is_empty() {
        "metric".to_owned()
    } else {
        out
    }
}

/// Append a numeric sample into a file-backed fenced ```` ```metric ```` block under `memory/metrics/`.
pub fn append_metric_sample(
    memory_dir: &Path,
    job_name: &str,
    metric_name: &str,
    value: f64,
    unit: Option<&str>,
) -> Result<(String, String)> {
    let slug = sanitize_slug(&format!("{job_name}-{metric_name}"));
    let rel = format!("metrics/{slug}.md");
    let existing = read_memory_file(memory_dir, &rel)?;
    let ts = Utc::now().format("%Y-%m-%dT%H:%MZ").to_string();
    let sample_line = format!("{ts}, {value}");
    let title = format!("{job_name} · {metric_name}");
    let unit_attr = unit
        .map(str::trim)
        .filter(|u| !u.is_empty())
        .map(|u| format!(" unit=\"{}\"", u.replace('"', "")))
        .unwrap_or_default();

    let updated = if existing.trim().is_empty() {
        format!(
            "# {title}\n\n```metric title=\"{title}\"{unit_attr}\n{sample_line}\n```\n"
        )
    } else {
        // Insert right before the closing fence of the last ```metric block if present.
        let lines: Vec<&str> = existing.lines().collect();
        let mut last_close_idx = None;
        let mut in_metric = false;
        for (idx, line) in lines.iter().enumerate() {
            let trimmed = line.trim();
            if !in_metric && trimmed.starts_with("```metric") {
                in_metric = true;
            } else if in_metric && trimmed == "```" {
                last_close_idx = Some(idx);
                in_metric = false;
            }
        }
        if let Some(close_idx) = last_close_idx {
            let mut rebuilt: Vec<String> = lines.iter().map(|s| (*s).to_owned()).collect();
            rebuilt.insert(close_idx, sample_line);
            let mut s = rebuilt.join("\n");
            s.push('\n');
            s
        } else {
            let mut s = existing;
            if !s.ends_with('\n') {
                s.push('\n');
            }
            s.push_str(&format!(
                "\n```metric title=\"{title}\"{unit_attr}\n{sample_line}\n```\n"
            ));
            s
        }
    };

    let clean = write_memory_file(memory_dir, &rel, &updated)?;
    Ok((clean, updated))
}

/// Extract all fenced ```` ```metric ```` blocks from a Markdown document.
#[must_use]
pub fn parse_metric_blocks(path: &str, markdown: &str) -> Vec<MemoryMetricChart> {
    let scope = scope_for_relative_path(path);
    let fallback_title = path
        .rsplit('/')
        .next()
        .unwrap_or(path)
        .trim_end_matches(".md")
        .to_owned();

    let mut charts = Vec::new();
    let mut in_block = false;
    let mut cur_title = String::new();
    let mut cur_unit: Option<String> = None;
    let mut cur_target: Option<f64> = None;
    let mut cur_points: Vec<MemoryMetricPoint> = Vec::new();

    for raw_line in markdown.lines() {
        let trimmed = raw_line.trim();
        if !in_block {
            if let Some(rest) = trimmed.strip_prefix("```metric")
                && (rest.is_empty() || rest.starts_with(char::is_whitespace))
            {
                in_block = true;
                let (t, u, tgt) = parse_metric_fence_header(rest.trim(), &fallback_title);
                cur_title = t;
                cur_unit = u;
                cur_target = tgt;
                cur_points = Vec::new();
            }
            continue;
        }

        if trimmed == "```" {
            if !cur_points.is_empty() {
                charts.push(MemoryMetricChart {
                    path: path.to_owned(),
                    scope: scope.clone(),
                    title: cur_title.clone(),
                    unit: cur_unit.clone(),
                    target: cur_target,
                    points: std::mem::take(&mut cur_points),
                });
            }
            in_block = false;
            continue;
        }

        if trimmed.is_empty() || trimmed.starts_with('#') {
            continue;
        }
        if let Some(pt) = parse_metric_point_line(trimmed) {
            cur_points.push(pt);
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

    let bytes = header.as_bytes();
    let mut i = 0;
    let mut found_kv = false;
    while i < bytes.len() {
        while i < bytes.len() && bytes[i].is_ascii_whitespace() {
            i += 1;
        }
        if i >= bytes.len() {
            break;
        }
        let key_start = i;
        while i < bytes.len() && bytes[i] != b'=' && !bytes[i].is_ascii_whitespace() {
            i += 1;
        }
        if i < bytes.len() && bytes[i] == b'=' {
            found_kv = true;
            let key = &header[key_start..i];
            i += 1;
            let val = if i < bytes.len() && (bytes[i] == b'"' || bytes[i] == b'\'') {
                let quote = bytes[i];
                i += 1;
                let v_start = i;
                while i < bytes.len() && bytes[i] != quote {
                    i += 1;
                }
                let slice = &header[v_start..i];
                if i < bytes.len() {
                    i += 1;
                }
                slice.trim().to_owned()
            } else {
                let v_start = i;
                while i < bytes.len() && !bytes[i].is_ascii_whitespace() {
                    i += 1;
                }
                header[v_start..i].trim().to_owned()
            };
            match key {
                "title" | "name" if !val.is_empty() => title = Some(val),
                "unit" if !val.is_empty() => unit = Some(val),
                "target" | "goal" => {
                    if let Ok(n) = val.parse::<f64>()
                        && n.is_finite()
                    {
                        target = Some(n);
                    }
                }
                _ => {}
            }
        } else {
            while i < bytes.len() && !bytes[i].is_ascii_whitespace() {
                i += 1;
            }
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

fn parse_metric_point_line(line: &str) -> Option<MemoryMetricPoint> {
    if let Some((lhs, rhs)) = line.split_once(',') {
        let label = lhs.trim();
        let mut parts = rhs.splitn(2, ',');
        let num_str = parts.next()?.trim();
        let value = num_str.parse::<f64>().ok()?;
        if !value.is_finite() || label.is_empty() {
            return None;
        }
        let note = parts
            .next()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToOwned::to_owned);
        return Some(MemoryMetricPoint {
            label: label.to_owned(),
            value,
            note,
        });
    }
    if let Some((lhs, rhs)) = line.split_once(':') {
        let label = lhs.trim();
        let value = rhs.trim().parse::<f64>().ok()?;
        if !value.is_finite() || label.is_empty() {
            return None;
        }
        return Some(MemoryMetricPoint {
            label: label.to_owned(),
            value,
            note: None,
        });
    }
    let mut tokens = line.split_whitespace();
    let label = tokens.next()?;
    let value = tokens.next()?.parse::<f64>().ok()?;
    if !value.is_finite() {
        return None;
    }
    let rest: Vec<&str> = tokens.collect();
    let note = if rest.is_empty() {
        None
    } else {
        Some(rest.join(" "))
    };
    Some(MemoryMetricPoint {
        label: label.to_owned(),
        value,
        note,
    })
}

/// Scan all Markdown files inside `$FLEET_HOME/memory/` and collect embedded ```` ```metric ```` charts.
pub fn collect_memory_charts(memory_dir: &Path) -> Result<Vec<MemoryMetricChart>> {
    let files = list_memory_files(memory_dir)?;
    let mut charts = Vec::new();
    for file in files {
        if let Ok(content) = read_memory_file(memory_dir, &file.path) {
            charts.extend(parse_metric_blocks(&file.path, &content));
        }
    }
    Ok(charts)
}

/// Load `MEMORY.md` + today's & yesterday's daily logs for fresh concierge sessions.
#[must_use]
pub fn load_concierge_memory_context(memory_dir: &Path) -> String {
    const MAX_SECTION_CHARS: usize = 4_000;
    let today = Local::now().date_naive();
    let yesterday = today - Duration::days(1);

    let candidates = [
        ("Curated Long-Term Memory (`MEMORY.md`)", "MEMORY.md".to_owned()),
        (
            "Today's Daily Log",
            format!("{}.md", today.format("%Y-%m-%d")),
        ),
        (
            "Yesterday's Daily Log",
            format!("{}.md", yesterday.format("%Y-%m-%d")),
        ),
    ];

    let mut sections = Vec::new();
    for (title, rel) in candidates {
        if let Ok(content) = read_memory_file(memory_dir, &rel) {
            let trimmed = content.trim();
            if !trimmed.is_empty() {
                let clipped: String = trimmed.chars().take(MAX_SECTION_CHARS).collect();
                sections.push(format!("### {title} ({rel})\n{clipped}"));
            }
        }
    }

    sections.join("\n\n")
}

/// Load optional workspace-specific Markdown memory (`memory/workspaces/<name>.md`).
#[must_use]
pub fn load_workspace_memory(memory_dir: &Path, workspace: &str) -> Option<String> {
    let target = MemoryTarget::Workspace(workspace.to_owned());
    let rel = target.relative_path().ok()?;
    let raw = read_memory_file(memory_dir, &rel).ok()?;
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        None
    } else {
        Some(trimmed.chars().take(4_000).collect())
    }
}

/// Load optional per-job Markdown memory (`memory/jobs/<name>.md`).
#[must_use]
pub fn load_job_memory(memory_dir: &Path, job_name: &str) -> Option<String> {
    let target = MemoryTarget::Job(job_name.to_owned());
    let rel = target.relative_path().ok()?;
    let raw = read_memory_file(memory_dir, &rel).ok()?;
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        None
    } else {
        Some(trimmed.chars().take(4_000).collect())
    }
}

/// One-time idempotent migration from legacy SQLite `job_state` KV rows into `memory/jobs/<job>.md`.
pub fn migrate_legacy_kv_state_to_files(
    db: &crate::db::Database,
    memory_dir: &Path,
) -> Result<usize> {
    let rows = db.drain_legacy_job_state()?;
    let count = rows.len();
    for (job_name, key, value) in rows {
        let target = MemoryTarget::Job(job_name);
        if target.relative_path().is_ok() {
            let _ = append_memory_note(memory_dir, &target, &format!("{key}: {value}"));
        }
    }
    Ok(count)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rejects_path_traversal_and_reads_writes_memory() {
        let dir = tempfile::tempdir().unwrap();
        assert!(resolve_safe_memory_path(dir.path(), "../secrets.toml").is_err());
        assert!(resolve_safe_memory_path(dir.path(), "/etc/passwd").is_err());
        assert!(resolve_safe_memory_path(dir.path(), "other/file.md").is_err());

        let (rel, _) = append_memory_note(
            dir.path(),
            &MemoryTarget::LongTerm,
            "Prefer flat Swiss transit styling",
        )
        .unwrap();
        assert_eq!(rel, "MEMORY.md");

        let (ws_rel, _) = append_memory_note(
            dir.path(),
            &MemoryTarget::Workspace("fleet".to_owned()),
            "Uses rusqlite with bundled FTS5",
        )
        .unwrap();
        assert_eq!(ws_rel, "workspaces/fleet.md");

        let ctx = load_concierge_memory_context(dir.path());
        assert!(ctx.contains("Prefer flat Swiss transit styling"));
        assert_eq!(
            load_workspace_memory(dir.path(), "fleet")
                .as_deref()
                .map(|s| s.contains("rusqlite")),
            Some(true)
        );
    }

    #[test]
    fn appends_and_parses_metric_blocks_in_markdown_memory() {
        let dir = tempfile::tempdir().unwrap();
        let (rel1, _) = append_metric_sample(
            dir.path(),
            "perf-audit",
            "checkout_p95",
            284.0,
            Some("ms"),
        )
        .unwrap();
        assert_eq!(rel1, "metrics/perf-audit-checkout-p95.md");

        let (rel2, body) = append_metric_sample(
            dir.path(),
            "perf-audit",
            "checkout_p95",
            212.5,
            Some("ms"),
        )
        .unwrap();
        assert_eq!(rel1, rel2);

        let charts = parse_metric_blocks(&rel2, &body);
        assert_eq!(charts.len(), 1);
        assert_eq!(charts[0].title, "perf-audit · checkout_p95");
        assert_eq!(charts[0].unit.as_deref(), Some("ms"));
        assert_eq!(charts[0].points.len(), 2);
        assert!((charts[0].points[1].value - 212.5).abs() < f64::EPSILON);

        let custom = "# Notes\n\n```metric title=\"Bundle Size\" unit=\"KB\" target=\"180\"\n2026-12-06, 210\n2026-12-07, 194, tree-shake\n2026-12-08, 176\n```\n";
        write_memory_file(dir.path(), "MEMORY.md", custom).unwrap();
        let all = collect_memory_charts(dir.path()).unwrap();
        assert_eq!(all.len(), 2);
        let bundle = all.iter().find(|c| c.title == "Bundle Size").unwrap();
        assert_eq!(bundle.target, Some(180.0));
        assert_eq!(bundle.points[1].note.as_deref(), Some("tree-shake"));
    }
}
