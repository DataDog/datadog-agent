// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use std::path::PathBuf;

use anyhow::{Context, Result, bail};
use mysql_async::{ClientIdentity, SslOpts};
use openssl::pkcs12::Pkcs12;
use openssl::pkey::PKey;
use openssl::stack::Stack;
use openssl::x509::X509;

use crate::config::{Connection, SslMode};

/// The `ssl_root_cert` value selecting the system CA store, like libpq's `sslrootcert=system`.
const SYSTEM_ROOT_CERT: &str = "system";

/// TLS options for the connection's `ssl` mode, or `None` for `disable`.
///
/// With a root certificate file, it is the only trusted CA: the system CA store is disabled.
/// The PEM client certificate and key are converted to an in-memory PKCS#12 archive, the only
/// format the crate takes.
pub(super) fn ssl_opts(conn: &Connection) -> Result<Option<SslOpts>> {
    let ssl_root_cert = conn
        .ssl_root_cert
        .as_deref()
        .filter(|path| !path.is_empty());
    let system = ssl_root_cert == Some(SYSTEM_ROOT_CERT);
    if system && !matches!(conn.ssl, SslMode::VerifyCa | SslMode::VerifyFull) {
        bail!(
            "ssl_root_cert `system` requires ssl `verify-ca` or `verify-full`, as weaker modes \
             are insecure"
        );
    }
    if conn.ssl == SslMode::Disable {
        return Ok(None);
    }
    let root_cert = ssl_root_cert
        .filter(|_| !system)
        .map(PathBuf::from)
        .filter(|path| path.exists());
    let opts = SslOpts::default().with_client_identity(client_identity(conn)?);
    let only_root = |opts: SslOpts, path: PathBuf| {
        opts.with_root_certs(vec![path.into()])
            .with_disable_built_in_roots(true)
    };
    let opts = match (conn.ssl, root_cert) {
        (SslMode::Allow | SslMode::Prefer, _) | (SslMode::Require, None) => opts
            .with_danger_accept_invalid_certs(true)
            .with_danger_skip_domain_validation(true),
        (SslMode::Require | SslMode::VerifyCa, Some(path)) => {
            only_root(opts, path).with_danger_skip_domain_validation(true)
        }
        (SslMode::VerifyFull, Some(path)) => only_root(opts, path),
        (SslMode::VerifyCa, None) if system => opts.with_danger_skip_domain_validation(true),
        (SslMode::VerifyFull, None) if system => opts,
        _ => bail!(
            "root certificate file {} does not exist: set ssl_root_cert (`system` for the \
             system CA store with verify-ca or verify-full) or use another ssl mode",
            ssl_root_cert.unwrap_or("(unset)")
        ),
    };
    Ok(Some(opts))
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

    /// TLS settings of `ssl_opts`: only trusted root certificate (`None` when the system CA store
    /// is trusted), accept invalid certificates, skip the host name check.
    fn tls(ssl: SslMode, ssl_root_cert: Option<&str>) -> Option<(Option<PathBuf>, bool, bool)> {
        let conn = Connection {
            ssl,
            ssl_root_cert: ssl_root_cert.map(str::to_string),
            ..Default::default()
        };
        ssl_opts(&conn).unwrap().map(|opts| {
            let root = match opts.root_certs() {
                [] => None,
                [cert] => {
                    let path = PathBuf::from(ssl_root_cert.unwrap());
                    assert!(same(cert, path.clone().into()));
                    Some(path)
                }
                other => panic!("unexpected root certificates {other:?}"),
            };
            // A root certificate file replaces the system CA store.
            assert_eq!(opts.disable_built_in_roots(), root.is_some());
            (
                root,
                opts.accept_invalid_certs(),
                opts.skip_domain_validation(),
            )
        })
    }

    #[test]
    fn ssl_modes_map_to_tls_options() {
        let root = std::env::temp_dir().join("datasecurity-mysql-root.crt");
        std::fs::write(&root, "not parsed here").unwrap();
        let root_str = root.to_str().unwrap();
        let missing = "/nonexistent/root.crt";

        assert_eq!(tls(SslMode::Disable, Some(root_str)), None);
        for mode in [SslMode::Allow, SslMode::Prefer] {
            assert_eq!(
                tls(mode, Some(root_str)),
                Some((None, true, true)),
                "{mode:?}"
            );
        }
        assert_eq!(tls(SslMode::Require, None), Some((None, true, true)));
        assert_eq!(
            tls(SslMode::Require, Some(missing)),
            Some((None, true, true))
        );
        for mode in [SslMode::Require, SslMode::VerifyCa] {
            assert_eq!(
                tls(mode, Some(root_str)),
                Some((Some(root.clone()), false, true)),
                "{mode:?}"
            );
        }
        assert_eq!(
            tls(SslMode::VerifyFull, Some(root_str)),
            Some((Some(root.clone()), false, false))
        );
        assert_eq!(
            tls(SslMode::VerifyCa, Some("system")),
            Some((None, false, true))
        );
        assert_eq!(
            tls(SslMode::VerifyFull, Some("system")),
            Some((None, false, false))
        );
    }

    #[test]
    fn ssl_settings_refused() {
        let refused = |ssl, ssl_root_cert: Option<&str>, ssl_cert: Option<&str>| {
            let conn = Connection {
                ssl,
                ssl_root_cert: ssl_root_cert.map(str::to_string),
                ssl_cert: ssl_cert.map(str::to_string),
                ..Default::default()
            };
            ssl_opts(&conn).err().unwrap().to_string()
        };
        // Verifying modes need a root certificate.
        for mode in [SslMode::VerifyCa, SslMode::VerifyFull] {
            assert!(
                refused(mode, Some("/nonexistent/root.crt"), None)
                    .starts_with("root certificate file /nonexistent/root.crt does not exist"),
                "{mode:?}"
            );
        }
        for mode in [
            SslMode::Disable,
            SslMode::Allow,
            SslMode::Prefer,
            SslMode::Require,
        ] {
            assert_eq!(
                refused(mode, Some("system"), None),
                "ssl_root_cert `system` requires ssl `verify-ca` or `verify-full`, as weaker \
                 modes are insecure",
                "{mode:?}"
            );
        }
        assert_eq!(
            refused(SslMode::Require, None, Some("client.crt")),
            "ssl_cert and ssl_key must be set together"
        );
    }

    #[test]
    fn client_certificate_becomes_a_pkcs12_identity() {
        use openssl::asn1::Asn1Time;
        use openssl::rsa::Rsa;
        use openssl::symm::Cipher;

        let pkey = PKey::from_rsa(Rsa::generate(2048).unwrap()).unwrap();
        let mut cert = X509::builder().unwrap();
        cert.set_pubkey(&pkey).unwrap();
        cert.set_not_before(&Asn1Time::days_from_now(0).unwrap())
            .unwrap();
        cert.set_not_after(&Asn1Time::days_from_now(1).unwrap())
            .unwrap();
        cert.sign(&pkey, openssl::hash::MessageDigest::sha256())
            .unwrap();
        let cert = cert.build();
        let dir = std::env::temp_dir();
        let cert_path = dir.join("datasecurity-mysql-client.crt");
        let key_path = dir.join("datasecurity-mysql-client.key");
        std::fs::write(&cert_path, cert.to_pem().unwrap()).unwrap();
        // An encrypted key, as with the integration's `ssl.password`.
        let key_pem = pkey
            .private_key_to_pem_pkcs8_passphrase(Cipher::aes_256_cbc(), b"secret")
            .unwrap();
        std::fs::write(&key_path, key_pem).unwrap();

        let conn = Connection {
            ssl: SslMode::Require,
            ssl_cert: Some(cert_path.to_str().unwrap().to_string()),
            ssl_key: Some(key_path.to_str().unwrap().to_string()),
            ssl_password: Some("secret".to_string()),
            ..Default::default()
        };
        let opts = ssl_opts(&conn).unwrap().unwrap();
        let identity = opts.client_identity().unwrap();
        let archive = identity.pkcs12_archive();
        let der = tokio::runtime::Builder::new_current_thread()
            .build()
            .unwrap()
            .block_on(archive.read())
            .unwrap()
            .into_owned();
        // In memory: nothing is written to disk.
        assert!(same(&archive, der.as_slice().into()));
        let pkcs12 = Pkcs12::from_der(&der)
            .unwrap()
            .parse2(identity.password().unwrap_or_default())
            .unwrap();
        assert_eq!(
            pkcs12.cert.unwrap().to_der().unwrap(),
            cert.to_der().unwrap()
        );
        assert!(pkcs12.pkey.unwrap().public_eq(&pkey));

        // A wrong key password fails the sub task.
        let conn = Connection {
            ssl_password: Some("wrong".to_string()),
            ..conn
        };
        assert!(
            ssl_opts(&conn)
                .err()
                .unwrap()
                .to_string()
                .starts_with("parsing ssl_key ")
        );

        // An encrypted key without a password fails the sub task, without prompting.
        let no_password = || Connection {
            ssl: SslMode::Require,
            ssl_cert: conn.ssl_cert.clone(),
            ssl_key: conn.ssl_key.clone(),
            ..Default::default()
        };
        assert_eq!(
            ssl_opts(&no_password()).err().unwrap().to_string(),
            format!(
                "parsing ssl_key {} (an encrypted key requires ssl.password)",
                key_path.display()
            )
        );
        // An unencrypted key needs no password.
        std::fs::write(&key_path, pkey.private_key_to_pem_pkcs8().unwrap()).unwrap();
        let opts = ssl_opts(&no_password()).unwrap().unwrap();
        assert!(opts.client_identity().is_some());
        std::fs::remove_file(cert_path).unwrap();
        std::fs::remove_file(key_path).unwrap();
    }
}
