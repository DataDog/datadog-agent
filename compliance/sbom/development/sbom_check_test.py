import json
import os
import tempfile
import unittest

from compliance.sbom.development import sbom_check

_SPDX_YAML = """\
SPDXID: SPDXRef-DOCUMENT
packages:
- SPDXID: SPDXRef-dep-0
  externalRefs:
  - referenceCategory: PACKAGE-MANAGER
    referenceLocator: pkg:generic/zlib@1.3.2?download_url=https:%2F%2Fzlib.net%2Fzlib-1.3.2.tar.gz
    referenceType: purl
- SPDXID: SPDXRef-dep-1
  externalRefs:
  - referenceLocator: pkg:generic/python3@3.13.18
- SPDXID: SPDXRef-dep-2
  externalRefs:
  - referenceLocator: pkg:golang/golang.org/x/sys@v0.40.0
- SPDXID: SPDXRef-dep-3
  externalRefs:
  - referenceLocator: pkg:golang/k8s.io/kubernetes@v1.33.0#pkg/kubelet/types
- SPDXID: SPDXRef-dep-4
  externalRefs:
  - referenceLocator: pkg:cargo/serde_yaml@0.9.34%2Bdeprecated
- SPDXID: SPDXRef-dep-5
  externalRefs:
  - referenceLocator: pkg:maven/com.datadoghq/jmxfetch@0.52.0
- SPDXID: SPDXRef-dep-6
  externalRefs:
  - referenceLocator: pkg:golang/github.com/godror/godror@v0.49.0
- SPDXID: SPDXRef-dep-7
  externalRefs:
  - referenceLocator: pkg:cargo/saluki-core@0.1.0
- SPDXID: SPDXRef-dep-8
  externalRefs:
  - referenceLocator: pkg:generic/msodbcsql18@18.3.3.1-1
"""

_EXPECTED = {
    # godror is a Go module with cgo: its C code is covered by its Go purl.
    "c": [
        "+http_archive+zlib",
        "+_repo_rules+cpython",
        "rules_cc+",
        "llvm++llvm+llvm-project",
        "gazelle++go_deps+com_github_godror_godror",
        "+http_archive+msodbcsql18_arm64",
    ],
    "go": [
        "gazelle++go_deps+org_golang_x_sys",
        "gazelle++go_deps+io_k8s_kubernetes",
        "gazelle++go_deps+com_github_godror_godror",
    ],
    "rust": [
        "rules_rs++crate+crates__serde_yaml-0.9.34-deprecated|serde_yaml",
        "rules_rs++crate+crates__github.com_DataDog_saluki_bae45899|saluki_core",
    ],
}


class SbomCheckTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.spdx = self._write("sbom.yml", _SPDX_YAML)
        self.aliases = self._write("aliases.json", json.dumps({"python3": "cpython"}))

    def _write(self, name, content):
        path = os.path.join(self.dir, name)
        with open(path, "w") as f:
            f.write(content)
        return path

    def _run(self, expected, spdx=None):
        exp = self._write("expected.json", json.dumps(expected))
        return sbom_check.main(["--spdx", spdx or self.spdx, "--expected", exp, "--c_aliases", self.aliases])

    def test_apparent_name(self):
        self.assertEqual(sbom_check.apparent_name("+http_archive+openssl"), "openssl")
        self.assertEqual(sbom_check.apparent_name("@@gazelle++go_deps+org_golang_x_sys"), "org_golang_x_sys")
        self.assertEqual(sbom_check.apparent_name("zlib+"), "zlib")
        self.assertEqual(
            sbom_check.apparent_name("rules_rs++crate+crates__serde_yaml-0.9.34+deprecated"),
            "crates__serde_yaml-0.9.34+deprecated",
        )

    def test_parse_purl(self):
        self.assertEqual(
            sbom_check.parse_purl("pkg:golang/k8s.io/client-go@v0.27.0#tools/leaderelection"),
            ("golang", "k8s.io/client-go", "v0.27.0"),
        )
        self.assertEqual(
            sbom_check.parse_purl("pkg:cargo/serde_yaml@0.9.34%2Bdeprecated"),
            ("cargo", "serde_yaml", "0.9.34+deprecated"),
        )

    def test_is_git_crate_repo(self):
        self.assertTrue(sbom_check._is_git_crate_repo("rules_rs++crate+crates__github.com_DataDog_saluki_bae45899"))
        self.assertFalse(sbom_check._is_git_crate_repo("rules_rs++crate+crates__base64-0.22.1"))

    def test_go_repo_name(self):
        self.assertEqual(sbom_check.go_repo_name("github.com/aws/aws-sdk-go-v2"), "com_github_aws_aws_sdk_go_v2")
        self.assertEqual(sbom_check.go_repo_name("k8s.io/client-go"), "io_k8s_client_go")

    def test_complete_sbom_passes(self):
        # Toolchain C repos (rules_cc, llvm) are not expected in the SBOM.
        self.assertEqual(self._run(_EXPECTED), 0)

    def test_missing_component_fails(self):
        for lang, repo in (
            ("c", "+http_archive+libxml2"),
            ("go", "gazelle++go_deps+com_github_google_uuid"),
            ("rust", "rules_rs++crate+crates__anyhow-1.0.105|anyhow"),
            ("rust", "rules_rs++crate+crates__github.com_DataDog_saluki_bae45899|saluki_io"),
        ):
            with self.subTest(lang=lang):
                expected = {k: list(v) for k, v in _EXPECTED.items()}
                expected[lang].append(repo)
                self.assertEqual(self._run(expected), 1)

    def test_git_crates_are_not_extra(self):
        exp = self._write("expected.json", json.dumps(_EXPECTED))
        with open(exp) as f:
            graph = sbom_check.graph_keys(json.load(f))
        report = sbom_check.compare(sbom_check.sbom_keys(sbom_check.read_purls(self.spdx), {}), graph)
        self.assertEqual(report["rust"]["missing"], [])
        self.assertEqual(report["rust"]["extra"], [])

    def test_no_purls_is_an_error(self):
        empty = self._write("empty.yml", "SPDXID: SPDXRef-DOCUMENT\npackages: []\n")
        self.assertEqual(self._run(_EXPECTED, spdx=empty), 2)

    def test_json_input(self):
        doc = {"packages": [{"externalRefs": [{"referenceType": "purl", "referenceLocator": "pkg:generic/zlib@1"}]}]}
        spdx = self._write("sbom.json", json.dumps(doc))
        self.assertEqual(sbom_check.read_purls(spdx), ["pkg:generic/zlib@1"])


if __name__ == "__main__":
    unittest.main()
