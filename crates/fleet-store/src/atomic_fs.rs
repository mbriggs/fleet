use std::fs::OpenOptions;
use std::io::{Read, Write};
use std::path::{Path, PathBuf};

use fleet_core::error::{FleetError, Result};
use tempfile::Builder;

/// File permission mode applied at file creation before atomic rename on Unix.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FileVisibility {
    Default,
    OwnerOnly,
}

/// Ensure a directory exists with `0700` permissions on Unix (used for `$FLEET_HOME` and sockets).
/// Refuses symlinks so attackers cannot redirect Fleet directories elsewhere.
pub fn ensure_owner_dir(path: &Path) -> Result<()> {
    #[cfg(unix)]
    {
        use std::os::unix::fs::{DirBuilderExt, PermissionsExt};
        if let Ok(meta) = std::fs::symlink_metadata(path) {
            if meta.file_type().is_symlink() {
                return Err(FleetError::Forbidden(format!(
                    "refusing to use symlinked directory {}",
                    path.display()
                )));
            }
            if !meta.is_dir() {
                return Err(FleetError::InvalidInput(format!(
                    "expected directory at {}",
                    path.display()
                )));
            }
        } else {
            std::fs::DirBuilder::new()
                .recursive(true)
                .mode(0o700)
                .create(path)
                .map_err(|e| FleetError::io(format!("creating {}", path.display()), e))?;
        }
        std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o700))
            .map_err(|e| FleetError::io(format!("chmod 0700 {}", path.display()), e))?;
    }
    #[cfg(not(unix))]
    {
        std::fs::create_dir_all(path)
            .map_err(|e| FleetError::io(format!("creating {}", path.display()), e))?;
    }
    Ok(())
}

/// Verify no path component under `root` along `rel` is a symlink, and return `root.join(rel)`.
pub fn ensure_no_symlink_components(root: &Path, rel: &Path) -> Result<PathBuf> {
    let mut cur = root.to_path_buf();
    for comp in rel.components() {
        cur.push(comp);
        if let Ok(meta) = std::fs::symlink_metadata(&cur)
            && meta.file_type().is_symlink()
        {
            return Err(FleetError::Forbidden(format!(
                "refusing to follow symlink at {}",
                cur.display()
            )));
        }
    }
    Ok(cur)
}

/// Open a regular file without following symlinks and read at most `max_bytes` as UTF-8.
/// Returns `Ok(None)` when the path does not exist.
pub fn read_file_no_symlink(path: &Path, max_bytes: usize) -> Result<Option<String>> {
    let Some(buf) = read_bytes_no_symlink(path, max_bytes)? else {
        return Ok(None);
    };
    let text = String::from_utf8(buf).map_err(|_| {
        FleetError::InvalidInput(format!("file {} is not valid UTF-8", path.display()))
    })?;
    Ok(Some(text))
}

pub(crate) fn read_bytes_no_symlink(path: &Path, max_bytes: usize) -> Result<Option<Vec<u8>>> {
    let mut opts = OpenOptions::new();
    opts.read(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.custom_flags(libc::O_NOFOLLOW);
    }

    let file = match opts.open(path) {
        Ok(f) => f,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        #[cfg(unix)]
        Err(e) if e.raw_os_error() == Some(libc::ELOOP) => {
            return Err(FleetError::Forbidden(format!(
                "refusing to follow symlink {}",
                path.display()
            )));
        }
        Err(e) => {
            return Err(FleetError::io(format!("reading {}", path.display()), e));
        }
    };

    let meta = file
        .metadata()
        .map_err(|e| FleetError::io(format!("stat {}", path.display()), e))?;
    if !meta.is_file() {
        return Err(FleetError::Forbidden(format!(
            "refusing to read non-regular file {}",
            path.display()
        )));
    }
    let limit = u64::try_from(max_bytes).unwrap_or(u64::MAX);
    if meta.len() > limit {
        return Err(FleetError::InvalidInput(format!(
            "file {} exceeds maximum size of {max_bytes} bytes",
            path.display()
        )));
    }

    let mut buf = Vec::new();
    file.take(limit.saturating_add(1))
        .read_to_end(&mut buf)
        .map_err(|e| FleetError::io(format!("reading {}", path.display()), e))?;
    if buf.len() > max_bytes {
        return Err(FleetError::InvalidInput(format!(
            "file {} exceeds maximum size of {max_bytes} bytes",
            path.display()
        )));
    }

    Ok(Some(buf))
}

fn prepare_temp_file(
    path: &Path,
    bytes: &[u8],
    visibility: FileVisibility,
) -> Result<tempfile::NamedTempFile> {
    if let Ok(meta) = std::fs::symlink_metadata(path)
        && meta.file_type().is_symlink()
    {
        return Err(FleetError::Forbidden(format!(
            "refusing to overwrite symlink {}",
            path.display()
        )));
    }

    let parent = path.parent().ok_or_else(|| {
        FleetError::InvalidInput(format!("path '{}' has no parent directory", path.display()))
    })?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::DirBuilderExt;
        if let Ok(meta) = std::fs::symlink_metadata(parent) {
            if meta.file_type().is_symlink() {
                return Err(FleetError::Forbidden(format!(
                    "refusing to write under symlinked parent {}",
                    parent.display()
                )));
            }
        } else {
            std::fs::DirBuilder::new()
                .recursive(true)
                .mode(0o700)
                .create(parent)
                .map_err(|e| FleetError::io(format!("creating {}", parent.display()), e))?;
        }
    }
    #[cfg(not(unix))]
    {
        std::fs::create_dir_all(parent)
            .map_err(|e| FleetError::io(format!("creating {}", parent.display()), e))?;
    }

    let file_name = path
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("fleet-file");
    let mut tmp = Builder::new()
        .prefix(&format!(".{file_name}.tmp."))
        .tempfile_in(parent)
        .map_err(|e| FleetError::io(format!("creating temp file in {}", parent.display()), e))?;

    // Explicitly enforce owner-only permissions on Unix (tempfile already uses 0600,
    // and we never widen Fleet state files to world-readable 0644).
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = visibility;
        tmp.as_file()
            .set_permissions(std::fs::Permissions::from_mode(0o600))
            .map_err(|e| FleetError::io(format!("chmod 0600 {}", path.display()), e))?;
    }
    #[cfg(not(unix))]
    {
        let _ = visibility;
    }

    tmp.write_all(bytes)
        .and_then(|()| tmp.flush())
        .map_err(|e| FleetError::io(format!("writing temp file for {}", path.display()), e))?;

    Ok(tmp)
}

/// Write `bytes` to a sibling temp file with permissions applied before atomic persist.
pub fn atomic_write_sync(path: &Path, bytes: &[u8], visibility: FileVisibility) -> Result<()> {
    let tmp = prepare_temp_file(path, bytes, visibility)?;
    tmp.persist(path)
        .map_err(|e| FleetError::io(format!("persisting {}", path.display()), e.error))?;
    Ok(())
}

/// Atomically create `path` only if it does not already exist (`persist_noclobber`).
/// Returns `Ok(true)` if newly created, `Ok(false)` if `path` already existed.
pub fn atomic_write_noclobber_sync(
    path: &Path,
    bytes: &[u8],
    visibility: FileVisibility,
) -> Result<bool> {
    let tmp = prepare_temp_file(path, bytes, visibility)?;
    match tmp.persist_noclobber(path) {
        Ok(_) => Ok(true),
        Err(e) if e.error.kind() == std::io::ErrorKind::AlreadyExists => Ok(false),
        Err(e) => Err(FleetError::io(
            format!("persisting {}", path.display()),
            e.error,
        )),
    }
}

/// Async wrapper offloading [`atomic_write_sync`] to a blocking thread.
pub async fn atomic_write(path: &Path, bytes: Vec<u8>, visibility: FileVisibility) -> Result<()> {
    let target = path.to_path_buf();
    tokio::task::spawn_blocking(move || atomic_write_sync(&target, &bytes, visibility))
        .await
        .map_err(|e| FleetError::Internal(format!("blocking write task failed: {e}")))?
}
