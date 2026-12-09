use axum::Json;
use axum::http::StatusCode;
use axum::response::{IntoResponse, Response};
use fleet_api::ErrorResponse;
use fleet_core::error::FleetError;

/// HTTP error wrapper mapping typed [`FleetError`] variants to accurate status codes.
#[derive(Debug)]
pub struct ApiError(pub FleetError);

impl From<FleetError> for ApiError {
    fn from(value: FleetError) -> Self {
        Self(value)
    }
}

impl IntoResponse for ApiError {
    fn into_response(self) -> Response {
        let (status, code) = match &self.0 {
            FleetError::NotFound { .. } => (StatusCode::NOT_FOUND, "not_found"),
            FleetError::Conflict(_) => (StatusCode::CONFLICT, "conflict"),
            FleetError::Cancelled(_) => (StatusCode::CONFLICT, "cancelled"),
            FleetError::InvalidTransition { .. } => (StatusCode::CONFLICT, "invalid_transition"),
            FleetError::InvalidInput(_) => (StatusCode::UNPROCESSABLE_ENTITY, "invalid_input"),
            FleetError::Unauthorized(_) => (StatusCode::UNAUTHORIZED, "unauthorized"),
            FleetError::Forbidden(_) => (StatusCode::FORBIDDEN, "forbidden"),
            FleetError::Config(_) => (StatusCode::BAD_REQUEST, "config_error"),
            FleetError::Harness(_)
            | FleetError::Workspace(_)
            | FleetError::Store(_)
            | FleetError::Io { .. }
            | FleetError::Internal(_) => (StatusCode::INTERNAL_SERVER_ERROR, "internal_error"),
        };

        let body = ErrorResponse {
            error: self.0.to_string(),
            code: code.to_owned(),
        };
        (status, Json(body)).into_response()
    }
}

pub type ApiResult<T> = std::result::Result<T, ApiError>;
