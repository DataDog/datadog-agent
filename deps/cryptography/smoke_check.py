"""Runtime checks executed inside Agent's CPython with the Bazel-built cryptography wheel."""

import os
import sys

import cryptography
from cryptography.exceptions import InternalError, UnsupportedAlgorithm
from cryptography.hazmat.bindings._rust import openssl as rust_openssl
from cryptography.hazmat.bindings.openssl.binding import Binding
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.ciphers.aead import AESGCM


def main() -> None:
    expected_version = os.environ["EXPECTED_CRYPTOGRAPHY_VERSION"]
    expected_openssl = os.environ["EXPECTED_OPENSSL_VERSION"]
    expect_fips = os.environ["EXPECT_FIPS"] == "1"

    assert (
        cryptography.__version__ == expected_version
    ), f"expected cryptography {expected_version}, got {cryptography.__version__}"

    version_text = rust_openssl.openssl_version_text()
    assert expected_openssl in version_text, f"expected OpenSSL {expected_openssl} in {version_text!r}"

    # Touch the CFFI _openssl binding to verify PyInit__openssl and _cffi_backend work.
    binding = Binding()
    assert binding.lib.OpenSSL_version_num() == rust_openssl.openssl_version()

    fips_enabled = rust_openssl.is_fips_enabled()
    assert (
        fips_enabled == expect_fips
    ), f"expected is_fips_enabled() == {expect_fips}, got {fips_enabled} (OpenSSL: {version_text})"

    # Exercise SHA-256, AES-GCM, and ECDSA sign/verify.
    digest = hashes.Hash(hashes.SHA256())
    digest.update(b"datadog-agent")
    assert len(digest.finalize()) == 32

    key = AESGCM.generate_key(bit_length=256)
    aesgcm = AESGCM(key)
    nonce = bytes(12)
    ct = aesgcm.encrypt(nonce, b"hello", b"aad")
    assert aesgcm.decrypt(nonce, ct, b"aad") == b"hello"

    priv = ec.generate_private_key(ec.SECP256R1())
    sig = priv.sign(b"payload", ec.ECDSA(hashes.SHA256()))
    priv.public_key().verify(sig, b"payload", ec.ECDSA(hashes.SHA256()))

    if expect_fips:
        try:
            md5 = hashes.Hash(hashes.MD5())
            md5.update(b"not-allowed-in-fips")
            md5.finalize()
        except (UnsupportedAlgorithm, ValueError):
            pass
        except InternalError as exc:
            assert "unsupported" in str(exc).lower(), f"unexpected InternalError for MD5 in FIPS mode: {exc}"
        else:
            raise AssertionError("MD5 unexpectedly succeeded in FIPS mode")

    print(f"OK: cryptography={cryptography.__version__} " f"openssl={version_text!r} fips={fips_enabled}")


if __name__ == "__main__":
    sys.exit(main())
