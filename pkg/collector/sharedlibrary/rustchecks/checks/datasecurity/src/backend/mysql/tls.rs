// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use anyhow::{Result, bail};
use mysql_async::SslOpts;

use crate::config::{Connection, SslMode};

/// TLS options for the connection's `ssl` mode.
// shortcut: no TLS yet, modes that ask for it fail the sub task; add TLS before release.
pub(super) fn ssl_opts(conn: &Connection) -> Result<Option<SslOpts>> {
    match conn.ssl {
        SslMode::Disable | SslMode::Allow => Ok(None),
        mode => bail!("TLS not supported for mysql (ssl: {mode:?})"),
    }
}

#[cfg(test)]
mod tests {
    use std::path::PathBuf;

    use super::*;

    /// `ssl_root_cert` of a test connection.
    #[derive(Clone, Copy, Debug)]
    enum Root {
        Unset,
        Empty,
        /// A file name like any other.
        System,
        /// [`root_file`].
        File,
    }

    #[derive(Debug, PartialEq)]
    enum Outcome {
        NoTls,
        Fails(String),
    }

    /// A root certificate file that isn't PEM: `ssl_opts` only checks that it exists.
    fn root_file() -> PathBuf {
        std::env::temp_dir().join("datasecurity-mysql-root.crt")
    }

    fn outcome(ssl: SslMode, root: Root, ssl_cert: Option<&str>) -> Outcome {
        let conn = Connection {
            ssl,
            ssl_root_cert: match root {
                Root::Unset => None,
                Root::Empty => Some(String::new()),
                Root::System => Some("system".to_string()),
                Root::File => Some(root_file().to_str().unwrap().to_string()),
            },
            ssl_cert: ssl_cert.map(str::to_string),
            ..Default::default()
        };
        match ssl_opts(&conn) {
            Ok(None) => Outcome::NoTls,
            Ok(Some(opts)) => panic!("unexpected TLS options {opts:?}"),
            Err(err) => Outcome::Fails(err.to_string()),
        }
    }

    fn not_supported(mode: SslMode) -> Outcome {
        Outcome::Fails(format!("TLS not supported for mysql (ssl: {mode:?})"))
    }

    #[test]
    fn ssl_opts_matrix() {
        use Root::{Empty, File, System, Unset};
        use SslMode::{Allow, Disable, Prefer, Require, VerifyCa, VerifyFull};

        std::fs::write(root_file(), "not parsed here").unwrap();
        let rows = [
            (Disable, Unset, Outcome::NoTls),
            (Disable, Empty, Outcome::NoTls),
            (Disable, System, Outcome::NoTls),
            (Disable, File, Outcome::NoTls),
            // Also a missing or unknown `ssl`.
            (Allow, Unset, Outcome::NoTls),
            (Allow, Empty, Outcome::NoTls),
            (Allow, System, Outcome::NoTls),
            (Allow, File, Outcome::NoTls),
            (Prefer, Unset, not_supported(Prefer)),
            (Prefer, Empty, not_supported(Prefer)),
            (Prefer, System, not_supported(Prefer)),
            (Prefer, File, not_supported(Prefer)),
            (Require, Unset, not_supported(Require)),
            (Require, Empty, not_supported(Require)),
            (Require, System, not_supported(Require)),
            (Require, File, not_supported(Require)),
            (VerifyCa, Unset, not_supported(VerifyCa)),
            (VerifyCa, Empty, not_supported(VerifyCa)),
            (VerifyCa, System, not_supported(VerifyCa)),
            (VerifyCa, File, not_supported(VerifyCa)),
            (VerifyFull, Unset, not_supported(VerifyFull)),
            (VerifyFull, Empty, not_supported(VerifyFull)),
            (VerifyFull, System, not_supported(VerifyFull)),
            (VerifyFull, File, not_supported(VerifyFull)),
        ];
        for (ssl, root, want) in rows {
            assert_eq!(outcome(ssl, root, None), want, "{ssl:?} {root:?}");
        }
    }

    #[test]
    fn ssl_cert_without_ssl_key() {
        // The second row also has a missing root certificate file.
        for (ssl, root) in [
            (SslMode::Require, Root::Unset),
            (SslMode::VerifyCa, Root::System),
        ] {
            assert_eq!(
                outcome(ssl, root, Some("client.crt")),
                not_supported(ssl),
                "{ssl:?} {root:?}"
            );
        }
    }
}
