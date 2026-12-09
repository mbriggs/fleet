use tokio::process::Command;

/// Best-effort macOS Notification Center banner via `osascript`.
pub async fn send_notification(title: &str, body: &str) {
    #[cfg(target_os = "macos")]
    {
        let escaped_title = escape_applescript(title);
        let escaped_body = escape_applescript(body);
        let script =
            format!("display notification \"{escaped_body}\" with title \"{escaped_title}\"");
        let _ = Command::new("/usr/bin/osascript")
            .args(["-e", &script])
            .output()
            .await;
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = (title, body);
    }
}

#[cfg(target_os = "macos")]
fn escape_applescript(input: &str) -> String {
    input
        .replace('\\', "\\\\")
        .replace('"', "\\\"")
        .replace('\n', " ")
}
