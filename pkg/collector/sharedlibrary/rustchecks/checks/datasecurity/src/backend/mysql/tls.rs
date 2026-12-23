// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use std::path::{Path, PathBuf};

use anyhow::{Context, Result, bail};
use mysql_async::{ClientIdentity, SslOpts};
use openssl::pkcs12::Pkcs12;
use openssl::pkey::PKey;
use openssl::stack::Stack;
use openssl::x509::X509;
use openssl::x509::store::X509StoreBuilder;

use crate::config::{Connection, SslMode};

/// TLS options for the connection's `ssl` mode, or `None` for `disable`.
pub(super) fn ssl_opts(conn: &Connection) -> Result<Option<SslOpts>> {
    let ssl = match conn.ssl {
        SslMode::Disable => return Ok(None),
        // Also a missing or unknown `ssl`, which reads as `allow`.
        SslMode::Allow | SslMode::Prefer => {
            bail!("invalid mysql ssl mode: use disable, require, verify-ca or verify-full")
        }
        ssl => ssl,
    };
    let root = conn.ssl_root_cert.as_deref().unwrap_or_default();
    let check_hostname = ssl == SslMode::VerifyFull;
    let opts = SslOpts::default().with_client_identity(client_identity(conn)?);
    let has_root_file = !root.is_empty()
        && Path::new(root)
            .try_exists()
            .with_context(|| format!("inspecting root certificate file {root}"))?;
    let opts = if ssl == SslMode::Require && !has_root_file {
        // Encrypted, not verified.
        opts.with_danger_accept_invalid_certs(true)
    } else {
        let roots = if has_root_file {
            PathBuf::from(root).into()
        } else if root.is_empty() {
            default_roots()?.into()
        } else {
            bail!("root certificate file {root} does not exist")
        };
        opts.with_root_certs(vec![roots])
            .with_disable_built_in_roots(true)
    };
    Ok(Some(
        opts.with_danger_skip_domain_validation(!check_hostname),
    ))
}

/// The certificates in OpenSSL's default CA file, as PEM.
fn default_roots() -> Result<Vec<u8>> {
    let mut store = X509StoreBuilder::new().context("creating a CA store")?;
    store
        .set_default_paths()
        .context("loading OpenSSL's default CA paths")?;
    let mut pem = Vec::new();
    for cert in store.build().all_certificates() {
        pem.extend(cert.to_pem().context("encoding a default CA certificate")?);
    }
    if pem.is_empty() {
        bail!("no CA certificate in OpenSSL's default CA file");
    }
    Ok(pem)
}

/// The PEM `ssl_cert` chain and `ssl_key` as an in-memory PKCS#12 archive.
fn client_identity(conn: &Connection) -> Result<Option<ClientIdentity>> {
    let (cert, key) = match (&conn.ssl_cert, &conn.ssl_key) {
        (Some(cert), Some(key)) => (cert, key),
        (None, None) => return Ok(None),
        _ => bail!("ssl_cert and ssl_key must be set together"),
    };
    let pem = std::fs::read(cert).with_context(|| format!("reading ssl_cert {cert}"))?;
    let mut chain = X509::stack_from_pem(&pem)
        .with_context(|| format!("parsing ssl_cert {cert}"))?
        .into_iter();
    let leaf = chain
        .next()
        .with_context(|| format!("no certificate in ssl_cert {cert}"))?;
    let mut ca = Stack::new()?;
    for c in chain {
        ca.push(c)?;
    }
    let pem = std::fs::read(key).with_context(|| format!("reading ssl_key {key}"))?;
    // Always pass a passphrase: without one, OpenSSL prompts on the terminal for an encrypted key.
    let pkey = match conn.ssl_password.as_deref() {
        Some(pass) => PKey::private_key_from_pem_passphrase(&pem, pass.as_bytes())
            .with_context(|| format!("parsing ssl_key {key}"))?,
        None => PKey::private_key_from_pem_passphrase(&pem, b"").with_context(|| {
            format!("parsing ssl_key {key} (an encrypted key requires ssl.password)")
        })?,
    };
    // The archive never leaves the process, so it has no password.
    let der = Pkcs12::builder()
        .pkey(&pkey)
        .cert(&leaf)
        .ca(ca)
        .build2("")
        .context("building the client identity")?
        .to_der()?;
    Ok(Some(ClientIdentity::new(der.into())))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// `a == b`, with `b` converted to the type of `a` (the crate doesn't export `PathOrBuf`).
    fn same<T: PartialEq>(a: &T, b: T) -> bool {
        *a == b
    }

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
        Tls {
            roots: Roots,
            disable_built_in_roots: bool,
            accept_invalid_certs: bool,
            skip_domain_validation: bool,
        },
    }

    /// `root_certs` of the TLS options.
    #[derive(Debug, PartialEq)]
    enum Roots {
        None,
        /// Only [`root_file`].
        File,
        /// Only [`default_roots`].
        Defaults,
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
            Ok(Some(opts)) => Outcome::Tls {
                roots: match opts.root_certs() {
                    [] => Roots::None,
                    [cert] if same(cert, root_file().into()) => Roots::File,
                    [cert] if same(cert, default_roots().unwrap().into()) => Roots::Defaults,
                    other => panic!("unexpected root certificates {other:?}"),
                },
                disable_built_in_roots: opts.disable_built_in_roots(),
                accept_invalid_certs: opts.accept_invalid_certs(),
                skip_domain_validation: opts.skip_domain_validation(),
            },
            Err(err) => Outcome::Fails(err.to_string()),
        }
    }

    fn fails(err: &str) -> Outcome {
        Outcome::Fails(err.to_string())
    }

    /// Encrypted, not verified.
    fn unverified() -> Outcome {
        Outcome::Tls {
            roots: Roots::None,
            disable_built_in_roots: false,
            accept_invalid_certs: true,
            skip_domain_validation: true,
        }
    }

    /// Verified against only [`root_file`].
    fn file(check_hostname: bool) -> Outcome {
        Outcome::Tls {
            roots: Roots::File,
            disable_built_in_roots: true,
            accept_invalid_certs: false,
            skip_domain_validation: !check_hostname,
        }
    }

    /// Verified against only [`default_roots`], or its error.
    fn defaults(check_hostname: bool) -> Outcome {
        match default_roots() {
            Ok(_) => Outcome::Tls {
                roots: Roots::Defaults,
                disable_built_in_roots: true,
                accept_invalid_certs: false,
                skip_domain_validation: !check_hostname,
            },
            Err(err) => fails(&err.to_string()),
        }
    }

    const INVALID_MODE: &str =
        "invalid mysql ssl mode: use disable, require, verify-ca or verify-full";
    const NO_SYSTEM_FILE: &str = "root certificate file system does not exist";
    const NO_SSL_KEY: &str = "ssl_cert and ssl_key must be set together";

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
            (Allow, Unset, fails(INVALID_MODE)),
            (Allow, Empty, fails(INVALID_MODE)),
            (Allow, System, fails(INVALID_MODE)),
            (Allow, File, fails(INVALID_MODE)),
            (Prefer, Unset, fails(INVALID_MODE)),
            (Prefer, Empty, fails(INVALID_MODE)),
            (Prefer, System, fails(INVALID_MODE)),
            (Prefer, File, fails(INVALID_MODE)),
            (Require, Unset, unverified()),
            (Require, Empty, unverified()),
            (Require, System, unverified()),
            (Require, File, file(false)),
            (VerifyCa, Unset, defaults(false)),
            (VerifyCa, Empty, defaults(false)),
            (VerifyCa, System, fails(NO_SYSTEM_FILE)),
            (VerifyCa, File, file(false)),
            (VerifyFull, Unset, defaults(true)),
            (VerifyFull, Empty, defaults(true)),
            (VerifyFull, System, fails(NO_SYSTEM_FILE)),
            (VerifyFull, File, file(true)),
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
                fails(NO_SSL_KEY),
                "{ssl:?} {root:?}"
            );
        }
    }
}
