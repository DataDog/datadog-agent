// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use std::{fmt, io};

use mysql::{DriverError, Error};

/// A mysql error without its free-form text: server messages can echo the query or its values.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MysqlError {
    Server { code: u16, sqlstate: String },
    Client(ClientError),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ClientError {
    Connection,
    Timeout,
    Protocol,
    Config,
    Tls,
}

impl fmt::Display for MysqlError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Server { code, sqlstate } => {
                write!(f, "mysql server error: ERROR {code} ({sqlstate})")?;
                match code {
                    1044 | 1142 | 1143 | 1227 => f.write_str(" - permission denied"),
                    1045 => f.write_str(" - authentication failed"),
                    _ => Ok(()),
                }
            }
            Self::Client(kind) => write!(f, "mysql client error: {}", kind.describe()),
        }
    }
}

// No `source()`: must not chain back to the original error.
impl std::error::Error for MysqlError {}

impl From<Error> for MysqlError {
    fn from(err: Error) -> Self {
        let kind = match err {
            Error::MySqlError(err) => {
                return Self::Server {
                    code: err.code,
                    sqlstate: err.state,
                };
            }
            Error::IoError(err) => io_error(&err),
            // The codec wraps socket errors; its other errors are protocol errors.
            Error::CodecError(err) => match std::error::Error::source(&err)
                .and_then(|source| source.downcast_ref::<io::Error>())
            {
                Some(err) => io_error(err),
                None => ClientError::Protocol,
            },
            Error::DriverError(DriverError::CouldNotConnect(_)) => ClientError::Connection,
            Error::TlsError(_) | Error::DriverError(DriverError::TlsNotSupported) => {
                ClientError::Tls
            }
            Error::DriverError(DriverError::ConnectTimeout | DriverError::Timeout) => {
                ClientError::Timeout
            }
            Error::DriverError(
                DriverError::UnsupportedProtocol(_)
                | DriverError::PacketOutOfSync
                | DriverError::PacketTooLarge
                | DriverError::Protocol41NotSet
                | DriverError::UnexpectedPacket
                | DriverError::CouldNotParseVersion
                | DriverError::InvalidParsecSalt,
            )
            | Error::FromValueError(_)
            | Error::FromRowError(_) => ClientError::Protocol,
            Error::DriverError(_) | Error::UrlError(_) => ClientError::Config,
        };
        Self::Client(kind)
    }
}

fn io_error(err: &io::Error) -> ClientError {
    match err.kind() {
        io::ErrorKind::TimedOut | io::ErrorKind::WouldBlock => ClientError::Timeout,
        _ => ClientError::Connection,
    }
}

impl ClientError {
    fn describe(self) -> &'static str {
        match self {
            Self::Connection => "connection failure",
            Self::Timeout => "timeout waiting for server",
            Self::Protocol => "protocol error",
            Self::Config => "invalid connection settings",
            Self::Tls => "TLS failure (handshake, certificate, or no TLS on the server)",
        }
    }
}

#[cfg(test)]
mod tests {
    use mysql::MySqlError;

    use super::*;

    fn server_error(code: u16, state: &str) -> String {
        MysqlError::from(Error::MySqlError(MySqlError {
            code,
            state: state.to_string(),
            message: "free-form text".to_string(),
        }))
        .to_string()
    }

    fn client_error(err: Error) -> String {
        MysqlError::from(err).to_string()
    }

    fn io(kind: io::ErrorKind) -> io::Error {
        io::Error::new(kind, "free-form text")
    }

    #[test]
    fn server_errors_name_only_permission_and_authentication() {
        assert_eq!(
            server_error(1142, "42000"),
            "mysql server error: ERROR 1142 (42000) - permission denied"
        );
        assert_eq!(
            server_error(1045, "28000"),
            "mysql server error: ERROR 1045 (28000) - authentication failed"
        );
        assert_eq!(
            server_error(1792, "25006"),
            "mysql server error: ERROR 1792 (25006)"
        );
    }

    #[test]
    fn client_errors_keep_only_the_kind() {
        let cases = [
            (
                Error::IoError(io(io::ErrorKind::TimedOut)),
                "timeout waiting for server",
            ),
            (
                Error::CodecError(io(io::ErrorKind::TimedOut).into()),
                "timeout waiting for server",
            ),
            (
                Error::CodecError(io(io::ErrorKind::ConnectionReset).into()),
                "connection failure",
            ),
            (
                Error::DriverError(DriverError::PacketOutOfSync),
                "protocol error",
            ),
            (
                Error::DriverError(DriverError::CleartextPluginDisabled),
                "invalid connection settings",
            ),
            (
                Error::DriverError(DriverError::TlsNotSupported),
                "TLS failure (handshake, certificate, or no TLS on the server)",
            ),
        ];
        for (err, kind) in cases {
            assert_eq!(client_error(err), format!("mysql client error: {kind}"));
        }
    }
}
