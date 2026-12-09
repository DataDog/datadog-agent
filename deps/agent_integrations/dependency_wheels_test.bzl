"""Tests for duplicate shared library detection in integration dependency wheels."""

load("@bazel_skylib//lib:unittest.bzl", "asserts", "unittest")
load(":dependency_wheels.bzl", "filter_excluded_wheels", "find_duplicate_libs", "parse_record")

def _entry(path, digest = "sha256=same", size = 42):
    return struct(path = path, digest = digest, size = size)

def _parse_record_handles_csv_quoting_impl(ctx):
    env = unittest.begin(ctx)

    record = "\n".join([
        "pkg/plain.so,sha256=plain,1",
        "\"pkg/quoted.so\",\"sha256=quoted\",\"2\"",
        "\"pkg/with,comma.so\",sha256=comma,3",
        "\"pkg/with\"\"quote.so\",sha256=quote,4",
        "\"pkg/with\nnew\"\"line.so\",sha256=newline,7",
        "pkg/tests/skipped.so,sha256=tests,5",
        "pkg-1.0.data/scripts/skipped,sha256=data,6",
        "pkg-1.0.dist-info/RECORD,,",
        "",
    ])

    asserts.equals(
        env,
        [
            _entry("pkg/plain.so", digest = "sha256=plain", size = 1),
            _entry("pkg/quoted.so", digest = "sha256=quoted", size = 2),
            _entry("pkg/with,comma.so", digest = "sha256=comma", size = 3),
            _entry("pkg/with\"quote.so", digest = "sha256=quote", size = 4),
            _entry("pkg/with\nnew\"line.so", digest = "sha256=newline", size = 7),
        ],
        parse_record(record, "pkg-1.0.data"),
    )

    return unittest.end(env)

_parse_record_handles_csv_quoting_test = unittest.make(_parse_record_handles_csv_quoting_impl)

def _find_duplicate_libs_keeps_shortest_path_impl(ctx):
    env = unittest.begin(ctx)

    asserts.equals(
        env,
        {
            "site-packages/confluent_kafka.libs/libcrypto.so.3": "../aerospike.libs/libcrypto.so.3",
            "site-packages/cryptography.libs/libcrypto.so.3": "../aerospike.libs/libcrypto.so.3",
            "site-packages/gssapi.libs/libz.so.1": "../krb5.libs/libz.so.1",
        },
        find_duplicate_libs([
            _entry("site-packages/cryptography.libs/libcrypto.so.3"),
            _entry("site-packages/aerospike.libs/libcrypto.so.3"),
            _entry("site-packages/confluent_kafka.libs/libcrypto.so.3"),
            _entry("site-packages/krb5.libs/libz.so.1", digest = "sha256=z"),
            _entry("site-packages/gssapi.libs/libz.so.1", digest = "sha256=z"),
        ]),
    )

    return unittest.end(env)

_find_duplicate_libs_keeps_shortest_path_test = unittest.make(_find_duplicate_libs_keeps_shortest_path_impl)

def _find_duplicate_libs_computes_relative_targets_impl(ctx):
    env = unittest.begin(ctx)

    asserts.equals(
        env,
        {
            "lib/a/b/c/libfoo.so": "../../../libfoo.so",
            "lib/x/libfoo.so": "../libfoo.so",
            "lib/x/yy/zz/libbar.so": "../../../q.libs/libbar.so",
        },
        find_duplicate_libs([
            _entry("lib/libfoo.so"),
            _entry("lib/x/libfoo.so"),
            _entry("lib/a/b/c/libfoo.so"),
            _entry("lib/q.libs/libbar.so", digest = "sha256=bar"),
            _entry("lib/x/yy/zz/libbar.so", digest = "sha256=bar"),
        ]),
    )

    return unittest.end(env)

_find_duplicate_libs_computes_relative_targets_test = unittest.make(_find_duplicate_libs_computes_relative_targets_impl)

def _find_duplicate_libs_matches_library_names_impl(ctx):
    env = unittest.begin(ctx)

    libs = [
        "libfoo.a",
        "foo.bundle",
        "foo.dll",
        "libfoo.dylib",
        "foo.pyd",
        "libfoo.so",
        "libfoo.so.3",
        "libfoo.so.3.0.1",
        "libfoo.so.3.so.1",
    ]
    not_libs = [
        "foo.py",
        "libfoo.so.txt",
        "libfoo.so.3.txt",
        "libfoo.so.x",
        "libfoo.so.",
        "libfoo.sox",
        "libfoo.so.3..1",
    ]
    for name in libs + not_libs:
        duplicates = find_duplicate_libs([_entry("a/" + name), _entry("bb/" + name)])
        asserts.equals(
            env,
            {"bb/" + name: "../a/" + name} if name in libs else {},
            duplicates,
            "unexpected result for {}".format(name),
        )

    return unittest.end(env)

_find_duplicate_libs_matches_library_names_test = unittest.make(_find_duplicate_libs_matches_library_names_impl)

def _find_duplicate_libs_ignores_unique_and_empty_files_impl(ctx):
    env = unittest.begin(ctx)

    asserts.equals(
        env,
        {},
        find_duplicate_libs([
            _entry("a/libempty.so", size = 0),
            _entry("bb/libempty.so", size = 0),
            _entry("a/libdigest.so", digest = "sha256=1"),
            _entry("bb/libdigest.so", digest = "sha256=2"),
            _entry("a/libsize.so", size = 1),
            _entry("bb/libsize.so", size = 2),
            _entry("a/libunique.so"),
        ]),
    )

    return unittest.end(env)

_find_duplicate_libs_ignores_unique_and_empty_files_test = unittest.make(_find_duplicate_libs_ignores_unique_and_empty_files_impl)

def _filter_excluded_wheels_normalizes_pep503_impl(ctx):
    env = unittest.begin(ctx)

    wheels = [
        struct(name = "cryptography"),
        struct(name = "My_Pkg.Name"),
        struct(name = "other-pkg"),
    ]

    asserts.equals(
        env,
        wheels,
        filter_excluded_wheels(wheels, []),
    )
    asserts.equals(
        env,
        [struct(name = "other-pkg")],
        filter_excluded_wheels(wheels, ["Cryptography", "my--pkg__name"]),
    )

    return unittest.end(env)

_filter_excluded_wheels_normalizes_pep503_test = unittest.make(_filter_excluded_wheels_normalizes_pep503_impl)

def dependency_wheels_test_suite(name):
    unittest.suite(
        name,
        _parse_record_handles_csv_quoting_test,
        _find_duplicate_libs_keeps_shortest_path_test,
        _find_duplicate_libs_computes_relative_targets_test,
        _find_duplicate_libs_matches_library_names_test,
        _find_duplicate_libs_ignores_unique_and_empty_files_test,
        _filter_excluded_wheels_normalizes_pep503_test,
    )
