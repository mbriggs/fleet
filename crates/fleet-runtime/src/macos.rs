use std::time::Duration;

use fleet_core::ids::clip_chars;
use tokio::process::Command;

const OSASCRIPT_TIMEOUT: Duration = Duration::from_secs(5);
const MAX_TITLE_CHARS: usize = 100;
const MAX_BODY_CHARS: usize = 256;

/// Send a native macOS Notification Center banner (best effort, CR/LF/quote-escaped, bounded).
pub async fn send_notification(title: &str, body: &str) {
    if !cfg!(target_os = "macos") {
        return;
    }
    let clipped_title = clip_chars(title, MAX_TITLE_CHARS);
    let clipped_body = clip_chars(body, MAX_BODY_CHARS);
    let script = format!(
        "display notification \"{}\" with title \"{}\"",
        escape_applescript(&clipped_body),
        escape_applescript(&clipped_title),
    );
    let mut cmd = Command::new("/usr/bin/osascript");
    cmd.kill_on_drop(true).args(["-e", &script]);
    match tokio::time::timeout(OSASCRIPT_TIMEOUT, cmd.output()).await {
        Ok(Ok(out)) if !out.status.success() => {
            tracing::debug!(
                stderr = %String::from_utf8_lossy(&out.stderr).trim(),
                "osascript notification returned non-zero"
            );
        }
        Ok(Err(err)) => tracing::debug!(error = %err, "osascript notification failed"),
        Err(_) => tracing::debug!("osascript notification timed out"),
        Ok(Ok(_)) => {}
    }
}

fn escape_applescript(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    for ch in input.chars() {
        match ch {
            '\\' => out.push_str("\\\\"),
            '"' => out.push_str("\\\""),
            '\r' | '\n' => out.push(' '),
            c if c.is_control() => {}
            c => out.push(c),
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn escapes_cr_lf_and_quotes() {
        assert_eq!(escape_applescript("a\"b\\c\r\nd"), "a\\\"b\\\\c  d");
    }
}
