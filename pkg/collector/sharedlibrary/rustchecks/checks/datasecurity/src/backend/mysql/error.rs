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
}

impl fmt::Display for MysqlError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Server { code, sqlstate } => write!(
                f,
                "mysql server error: ERROR {code} ({sqlstate}) - {}",
                describe(*code)
            ),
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
            Error::IoError(err)
                if matches!(
                    err.kind(),
                    io::ErrorKind::TimedOut | io::ErrorKind::WouldBlock
                ) =>
            {
                ClientError::Timeout
            }
            Error::IoError(_) | Error::DriverError(DriverError::CouldNotConnect(_)) => {
                ClientError::Connection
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
            | Error::CodecError(_)
            | Error::FromValueError(_)
            | Error::FromRowError(_) => ClientError::Protocol,
            Error::DriverError(_) | Error::UrlError(_) => ClientError::Config,
        };
        Self::Client(kind)
    }
}

impl ClientError {
    fn describe(self) -> &'static str {
        match self {
            Self::Connection => "connection failure",
            Self::Timeout => "timeout waiting for server",
            Self::Protocol => "protocol error",
            Self::Config => "invalid connection settings",
        }
    }
}

/// Server error codes: https://dev.mysql.com/doc/mysql-errors/8.4/en/server-error-reference.html
fn describe(code: u16) -> &'static str {
    match code {
        // 1969 is MariaDB's `max_statement_time` error.
        3024 | 1969 => "query canceled (statement timeout)",
        1205 => "lock wait timeout exceeded",
        1045 => "authentication failed (check username and password)",
        1044 | 1142 | 1143 | 1227 => "permission denied, the user lacks the required privileges",
        1049 => "database does not exist",
        1146 => "table does not exist",
        1054 => "column does not exist",
        1064 => "invalid query (syntax error)",
        1792 => "write attempted in a read-only transaction",
        1040 | 1203 => "insufficient resources (e.g. too many connections)",
        _ => "please investigate using the error code",
    }
}
