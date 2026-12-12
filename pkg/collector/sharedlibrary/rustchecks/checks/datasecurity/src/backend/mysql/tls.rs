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
    use super::*;

    #[test]
    fn ssl_modes_without_tls_only() {
        let connection = |ssl| Connection {
            ssl,
            ..Default::default()
        };
        for mode in [SslMode::Disable, SslMode::Allow] {
            assert!(ssl_opts(&connection(mode)).unwrap().is_none(), "{mode:?}");
        }
        for mode in [
            SslMode::Prefer,
            SslMode::Require,
            SslMode::VerifyCa,
            SslMode::VerifyFull,
        ] {
            assert!(ssl_opts(&connection(mode)).is_err(), "{mode:?}");
        }
    }
}
