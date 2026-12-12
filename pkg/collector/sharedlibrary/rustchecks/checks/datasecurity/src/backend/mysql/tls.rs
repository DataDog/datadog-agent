// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use std::fs::OpenOptions;
use std::io::Write;
use std::os::unix::fs::OpenOptionsExt;
use std::path::PathBuf;

use anyhow::{Context, Result, bail};
use mysql::{ClientIdentity, SslOpts};
use openssl::pkcs12::Pkcs12;
use openssl::pkey::PKey;
use openssl::stack::Stack;
use openssl::x509::X509;

use crate::config::{Connection, SslMode};

/// The `ssl_root_cert` value selecting the system CA store, like libpq's `sslrootcert=system`.
const SYSTEM_ROOT_CERT: &str = "system";

/// TLS options for the connection's `ssl` mode, or `None` for `disable`, and the guard of the
/// client identity file.
///
/// System CAs: native-tls adds `ssl_root_cert` to the system CA store instead of replacing it, so
/// `verify-ca` and `verify-full` with a root certificate file also accept server certificates
/// issued by a system CA. The mysql crate builds the TLS connector itself and can't disable the
/// built-in roots; the postgres engine builds its OpenSSL connector and doesn't have this. This
/// is the only place where the scan trusts more than the mysql integration.
///
/// The PEM client certificate and key are converted to PKCS#12, the only format the crate takes.
pub(super) fn ssl_opts(conn: &Connection) -> Result<(Option<SslOpts>, Option<RemoveOnDrop>)> {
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
        return Ok((None, None));
    }
    let root_cert = ssl_root_cert
        .filter(|_| !system)
        .map(PathBuf::from)
        .filter(|path| path.exists());
    // Dropped on the early returns below, which deletes the file.
    let (identity, identity_file) = client_identity(conn)?.unzip();
    let opts = SslOpts::default().with_client_identity(identity);
    let opts = match (conn.ssl, root_cert) {
        (SslMode::Allow | SslMode::Prefer, _) | (SslMode::Require, None) => opts
            .with_danger_accept_invalid_certs(true)
            .with_danger_skip_domain_validation(true),
        (SslMode::Require | SslMode::VerifyCa, Some(path)) => opts
            .with_root_cert_path(Some(path))
            .with_danger_skip_domain_validation(true),
        (SslMode::VerifyFull, Some(path)) => opts.with_root_cert_path(Some(path)),
        (SslMode::VerifyCa, None) if system => opts.with_danger_skip_domain_validation(true),
        (SslMode::VerifyFull, None) if system => opts,
        _ => bail!(
            "root certificate file {} does not exist: set ssl_root_cert (`system` for the \
             system CA store with verify-ca or verify-full) or use another ssl mode",
            ssl_root_cert.unwrap_or("(unset)")
        ),
    };
    Ok((Some(opts), identity_file))
}

/// The PEM `ssl_cert` chain and `ssl_key` as a PKCS#12 file in the temp directory, readable by the
/// Agent only and encrypted with a random password, with the guard that deletes the file.
fn client_identity(conn: &Connection) -> Result<Option<(ClientIdentity, RemoveOnDrop)>> {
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
    let pkey = match conn.ssl_password.as_deref() {
        Some(pass) => PKey::private_key_from_pem_passphrase(&pem, pass.as_bytes()),
        None => PKey::private_key_from_pem(&pem),
    }
    .with_context(|| format!("parsing ssl_key {key}"))?;

    let mut random = [0; 24];
    openssl::rand::rand_bytes(&mut random)?;
    let random: String = random.iter().map(|b| format!("{b:02x}")).collect();
    let (password, name) = random.split_at(32);
    let der = Pkcs12::builder()
        .pkey(&pkey)
        .cert(&leaf)
        .ca(ca)
        .build2(password)
        .context("building the client identity")?
        .to_der()?;
    let path = std::env::temp_dir().join(format!("datasecurity-mysql-{name}.p12"));
    let mut file = OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .open(&path)
        .with_context(|| format!("creating the client identity file {}", path.display()))?;
    let identity_file = RemoveOnDrop(path.clone());
    file.write_all(&der)
        .with_context(|| format!("writing the client identity to {}", path.display()))?;
    Ok(Some((
        ClientIdentity::new(path).with_password(password.to_string()),
        identity_file,
    )))
}

/// Deletes the file when dropped.
pub(super) struct RemoveOnDrop(PathBuf);

impl Drop for RemoveOnDrop {
    fn drop(&mut self) {
        let _ = std::fs::remove_file(&self.0);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// TLS settings of `ssl_opts`: root certificate, accept invalid certificates, skip the host
    /// name check.
    fn tls(ssl: SslMode, ssl_root_cert: Option<&str>) -> Option<(Option<PathBuf>, bool, bool)> {
        let conn = Connection {
            ssl,
            ssl_root_cert: ssl_root_cert.map(str::to_string),
            ..Default::default()
        };
        ssl_opts(&conn).unwrap().0.map(|opts| {
            (
                opts.root_cert_path().map(PathBuf::from),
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
        use std::os::unix::fs::PermissionsExt;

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
        let (opts, identity_file) = ssl_opts(&conn).unwrap();
        let opts = opts.unwrap();
        let identity = opts.client_identity().unwrap();
        let path = identity.pkcs12_path().to_path_buf();
        let file = std::fs::metadata(&path).unwrap();
        assert_eq!(file.permissions().mode() & 0o777, 0o600);
        let pkcs12 = Pkcs12::from_der(&std::fs::read(&path).unwrap())
            .unwrap()
            .parse2(identity.password().unwrap())
            .unwrap();
        assert_eq!(
            pkcs12.cert.unwrap().to_der().unwrap(),
            cert.to_der().unwrap()
        );
        assert!(pkcs12.pkey.unwrap().public_eq(&pkey));
        drop(identity_file);
        assert!(!path.exists());

        // A verifying mode with a missing root certificate fails after the identity file is
        // written, and still deletes it.
        let identity_files = || {
            std::fs::read_dir(std::env::temp_dir())
                .unwrap()
                .flatten()
                .filter(|entry| {
                    let name = entry.file_name();
                    let name = name.to_string_lossy();
                    name.starts_with("datasecurity-mysql-") && name.ends_with(".p12")
                })
                .count()
        };
        let before = identity_files();
        for ssl in [SslMode::VerifyCa, SslMode::VerifyFull] {
            let conn = Connection {
                ssl,
                ssl_root_cert: Some("/nonexistent/root.crt".to_string()),
                ssl_cert: conn.ssl_cert.clone(),
                ssl_key: conn.ssl_key.clone(),
                ssl_password: conn.ssl_password.clone(),
                ..Default::default()
            };
            assert!(ssl_opts(&conn).is_err(), "{ssl:?}");
            assert_eq!(identity_files(), before, "{ssl:?}");
        }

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
        std::fs::remove_file(cert_path).unwrap();
        std::fs::remove_file(key_path).unwrap();
    }
}
