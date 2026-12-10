//! Pure subsystem health state machines and `ops` check-in watchdog backoff logic.
//! Performs zero I/O so every transition and backoff schedule is unit-tested.

use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};

use crate::error::{FleetError, Result};

pub const DEFAULT_WATCHDOG_MAX_SILENCE_SECS: u64 = 50_400; // 14 hours
pub const DEFAULT_WATCHDOG_BASE_BACKOFF_SECS: u64 = 1_800; // 30 minutes
pub const DEFAULT_WATCHDOG_MAX_BACKOFF_SECS: u64 = 86_400; // 24 hours
pub const MAX_WATCHDOG_BACKOFF_SECS: u64 = 365 * 86_400; // 1 year cap for safe chrono arithmetic
pub const MAX_DURATION_SECS: u64 = 100 * 365 * 86_400; // 100 years, safely within chrono bounds

/// Explicit state machine for the Telegram bridge subsystem.
///
/// Tracks inbound polling (`poll_error`) and outbound delivery (`delivery_error`) independently so
/// successful `getUpdates` polling cannot clear an unresolved outbound `sendMessage` failure.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum TelegramHealthState {
    #[default]
    Disabled,
    Connected {
        last_poll_ok_at: Option<DateTime<Utc>>,
        failed_deliveries: u64,
    },
    Degraded {
        last_poll_ok_at: Option<DateTime<Utc>>,
        last_error: String,
        consecutive_errors: u32,
        failed_deliveries: u64,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        poll_error: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        delivery_error: Option<String>,
    },
}

impl TelegramHealthState {
    /// Construct a degraded state when Telegram is enabled in config but failed to initialize.
    #[must_use]
    pub fn init_failed(error: impl Into<String>) -> Self {
        let err = error.into();
        Self::Degraded {
            last_poll_ok_at: None,
            last_error: err.clone(),
            consecutive_errors: 1,
            failed_deliveries: 0,
            poll_error: Some(err.clone()),
            delivery_error: Some(err),
        }
    }

    #[must_use]
    pub const fn is_degraded(&self) -> bool {
        matches!(self, Self::Degraded { .. })
    }

    #[must_use]
    pub const fn failed_deliveries(&self) -> u64 {
        match self {
            Self::Disabled => 0,
            Self::Connected {
                failed_deliveries, ..
            }
            | Self::Degraded {
                failed_deliveries, ..
            } => *failed_deliveries,
        }
    }

    /// Record a successful Telegram long-poll cycle.
    ///
    /// Clears any inbound polling error, but keeps the subsystem `Degraded` if an outbound
    /// delivery failure has not yet recovered.
    pub fn record_poll_ok(&mut self, now: DateTime<Utc>) {
        if let Self::Degraded {
            consecutive_errors,
            failed_deliveries,
            delivery_error: Some(deliv_err),
            ..
        } = self
        {
            let deliv_err = deliv_err.clone();
            let failed = *failed_deliveries;
            let errors = (*consecutive_errors).max(1);
            *self = Self::Degraded {
                last_poll_ok_at: Some(now),
                last_error: deliv_err.clone(),
                consecutive_errors: errors,
                failed_deliveries: failed,
                poll_error: None,
                delivery_error: Some(deliv_err),
            };
        } else {
            let failed = self.failed_deliveries();
            *self = Self::Connected {
                last_poll_ok_at: Some(now),
                failed_deliveries: failed,
            };
        }
    }

    /// Record a Telegram long-poll failure.
    pub fn record_poll_error(&mut self, error: String) {
        let (last_ok, prev_errors, failed, delivery_error) = match self {
            Self::Disabled => (None, 0, 0, None),
            Self::Connected {
                last_poll_ok_at,
                failed_deliveries,
            } => (*last_poll_ok_at, 0, *failed_deliveries, None),
            Self::Degraded {
                last_poll_ok_at,
                consecutive_errors,
                failed_deliveries,
                delivery_error,
                ..
            } => (
                *last_poll_ok_at,
                *consecutive_errors,
                *failed_deliveries,
                delivery_error.clone(),
            ),
        };
        *self = Self::Degraded {
            last_poll_ok_at: last_ok,
            last_error: error.clone(),
            consecutive_errors: prev_errors.saturating_add(1),
            failed_deliveries: failed,
            poll_error: Some(error),
            delivery_error,
        };
    }

    /// Record a successful outbound Telegram delivery, clearing any outbound delivery error.
    pub fn record_delivery_ok(&mut self) {
        if let Self::Degraded {
            last_poll_ok_at,
            consecutive_errors,
            failed_deliveries,
            poll_error,
            ..
        } = self
        {
            let last_ok = *last_poll_ok_at;
            let failed = *failed_deliveries;
            if let Some(p_err) = poll_error.clone() {
                let errors = (*consecutive_errors).max(1);
                *self = Self::Degraded {
                    last_poll_ok_at: last_ok,
                    last_error: p_err.clone(),
                    consecutive_errors: errors,
                    failed_deliveries: failed,
                    poll_error: Some(p_err),
                    delivery_error: None,
                };
            } else {
                *self = Self::Connected {
                    last_poll_ok_at: last_ok,
                    failed_deliveries: failed,
                };
            }
        }
    }

    /// Record an outbound delivery failure (escalating to `Degraded`).
    pub fn record_delivery_failure(&mut self, error: String) {
        let (last_ok, prev_errors, failed, poll_error) = match self {
            Self::Disabled => (None, 0, 0, None),
            Self::Connected {
                last_poll_ok_at,
                failed_deliveries,
            } => (*last_poll_ok_at, 0, *failed_deliveries, None),
            Self::Degraded {
                last_poll_ok_at,
                consecutive_errors,
                failed_deliveries,
                poll_error,
                ..
            } => (
                *last_poll_ok_at,
                *consecutive_errors,
                *failed_deliveries,
                poll_error.clone(),
            ),
        };
        *self = Self::Degraded {
            last_poll_ok_at: last_ok,
            last_error: error.clone(),
            consecutive_errors: prev_errors.saturating_add(1),
            failed_deliveries: failed.saturating_add(1),
            poll_error,
            delivery_error: Some(error),
        };
    }
}

/// Live scheduler liveness snapshot.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SchedulerHealth {
    pub last_tick_at: Option<DateTime<Utc>>,
    pub tick_errors: u64,
    pub last_error: Option<String>,
}

/// Persisted exponential-backoff state for the deterministic `ops` check-in watchdog.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct OpsWatchdogState {
    pub consecutive_alerts: u32,
    pub last_alert_at: Option<DateTime<Utc>>,
    pub next_alert_at: Option<DateTime<Utc>>,
    pub last_reason: Option<String>,
    pub last_ok_at: Option<DateTime<Utc>>,
    pub updated_at: DateTime<Utc>,
}

impl Default for OpsWatchdogState {
    fn default() -> Self {
        Self {
            consecutive_alerts: 0,
            last_alert_at: None,
            next_alert_at: None,
            last_reason: None,
            last_ok_at: None,
            updated_at: Utc::now(),
        }
    }
}

/// Compute exponential backoff delay in seconds for alert number `consecutive_alerts` (1-indexed).
///
/// Alert 1 -> `base_secs`, alert 2 -> `2 * base_secs`, alert 3 -> `4 * base_secs`, ...,
/// clamped to `max_secs` (and to `MAX_WATCHDOG_BACKOFF_SECS` for safe timestamp arithmetic).
#[must_use]
pub fn watchdog_backoff_secs(consecutive_alerts: u32, base_secs: u64, max_secs: u64) -> u64 {
    let base = base_secs.clamp(1, MAX_WATCHDOG_BACKOFF_SECS);
    let cap = max_secs.clamp(base, MAX_WATCHDOG_BACKOFF_SECS);
    let shift = consecutive_alerts.saturating_sub(1).min(30);
    let mult = 1u64.checked_shl(shift).unwrap_or(u64::MAX);
    base.saturating_mul(mult).min(cap)
}

/// Parse an optional RFC 3339 timestamp string into UTC.
pub fn parse_optional_rfc3339(raw: Option<&str>) -> Result<Option<DateTime<Utc>>> {
    raw.map(|s| {
        DateTime::parse_from_rfc3339(s)
            .map(|dt| dt.with_timezone(&Utc))
            .map_err(|e| FleetError::InvalidInput(format!("invalid RFC3339 timestamp '{s}': {e}")))
    })
    .transpose()
}

/// Parse a compact human duration (`30s`, `15m`, `12h`, `2d`) into positive seconds.
pub fn parse_duration_secs(raw: &str) -> Result<u64> {
    let trimmed = raw.trim();
    let Some(unit_ch) = trimmed.chars().next_back() else {
        return Err(FleetError::InvalidInput(format!(
            "invalid duration '{raw}' (expected e.g. 30s, 15m, 12h, 2d)"
        )));
    };
    let num_str = &trimmed[..trimmed.len() - unit_ch.len_utf8()];
    if num_str.is_empty() {
        return Err(FleetError::InvalidInput(format!(
            "invalid duration '{raw}' (expected e.g. 30s, 15m, 12h, 2d)"
        )));
    }
    let value: u64 = num_str.parse().map_err(|_| {
        FleetError::InvalidInput(format!(
            "invalid duration '{raw}' (expected e.g. 30s, 15m, 12h, 2d)"
        ))
    })?;
    let mult: u64 = match unit_ch {
        's' | 'S' => 1,
        'm' | 'M' => 60,
        'h' | 'H' => 3_600,
        'd' | 'D' => 86_400,
        _ => {
            return Err(FleetError::InvalidInput(format!(
                "invalid duration unit in '{raw}' (use s, m, h, or d)"
            )));
        }
    };
    let secs = value
        .checked_mul(mult)
        .ok_or_else(|| FleetError::InvalidInput(format!("duration '{raw}' is too large")))?;
    if secs == 0 {
        return Err(FleetError::InvalidInput(format!(
            "duration '{raw}' must be greater than zero"
        )));
    }
    if secs > MAX_DURATION_SECS {
        return Err(FleetError::InvalidInput(format!(
            "duration '{raw}' exceeds maximum supported range"
        )));
    }
    Ok(secs)
}

#[cfg(test)]
mod tests {
    use chrono::Duration;

    use super::*;

    #[test]
    fn watchdog_backoff_doubles_and_caps() {
        assert_eq!(watchdog_backoff_secs(1, 1_800, 86_400), 1_800);
        assert_eq!(watchdog_backoff_secs(2, 1_800, 86_400), 3_600);
        assert_eq!(watchdog_backoff_secs(3, 1_800, 86_400), 7_200);
        assert_eq!(watchdog_backoff_secs(7, 1_800, 86_400), 86_400);
        assert_eq!(watchdog_backoff_secs(20, 1_800, 86_400), 86_400);
        assert_eq!(
            watchdog_backoff_secs(1, u64::MAX, u64::MAX),
            MAX_WATCHDOG_BACKOFF_SECS
        );
    }

    #[test]
    fn telegram_health_tracks_poll_and_delivery_independently() {
        let now = Utc::now();
        let mut st = TelegramHealthState::Disabled;
        assert!(!st.is_degraded());
        assert_eq!(st.failed_deliveries(), 0);

        st.record_poll_ok(now);
        assert!(!st.is_degraded());

        // Poll-only error clears on next poll ok.
        st.record_poll_error("network timeout".to_owned());
        assert!(st.is_degraded());
        st.record_poll_ok(now + Duration::seconds(5));
        assert!(!st.is_degraded());

        // Outbound delivery error does NOT clear on poll ok; requires delivery ok.
        st.record_delivery_failure("403 bot blocked".to_owned());
        assert!(st.is_degraded());
        assert_eq!(st.failed_deliveries(), 1);
        st.record_poll_ok(now + Duration::seconds(10));
        assert!(st.is_degraded());
        assert_eq!(st.failed_deliveries(), 1);

        st.record_delivery_ok();
        assert!(!st.is_degraded());
        assert_eq!(st.failed_deliveries(), 1);

        // Both failing: delivery ok leaves poll error degraded until poll ok arrives.
        st.record_poll_error("poll 502".to_owned());
        st.record_delivery_failure("send 502".to_owned());
        st.record_delivery_ok();
        assert!(st.is_degraded());
        st.record_poll_ok(now + Duration::seconds(20));
        assert!(!st.is_degraded());
    }

    #[test]
    fn durations_parse_safely_on_valid_multibyte_and_overflow_inputs() {
        assert_eq!(parse_duration_secs("30s").unwrap(), 30);
        assert_eq!(parse_duration_secs("15m").unwrap(), 900);
        assert_eq!(parse_duration_secs("12h").unwrap(), 43_200);
        assert_eq!(parse_duration_secs("2d").unwrap(), 172_800);
        assert!(parse_duration_secs("").is_err());
        assert!(parse_duration_secs("s").is_err());
        assert!(parse_duration_secs("0h").is_err());
        assert!(parse_duration_secs("12x").is_err());
        assert!(parse_duration_secs("1µ").is_err());
        assert!(parse_duration_secs("10小时").is_err());
        assert!(parse_duration_secs("18446744073709551615s").is_err());
        assert!(parse_duration_secs("9999999999999999d").is_err());
    }
}
