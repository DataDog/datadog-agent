import contextlib
import io
import shutil
import tempfile
import textwrap
import unittest
from pathlib import Path

from invoke import MockContext
from invoke.exceptions import Exit

from tasks import linter
from tasks.libs.linter.e2e_ci_run_regex import group_branches, split_test_pattern

FIXTURE_TESTS = Path(__file__).parent / "testdata" / "e2e_ci_run_regex" / "tests"

GITLAB_CI = """\
include:
  - local: .gitlab/e2e/**.yml
variables:
  GLOBAL_RUN: TestFleetConfig$
"""

TEMPLATES = """\
.new_e2e_template:
  script:
    - dda inv -- -e new-e2e-tests.run --targets $TARGETS ${EXTRA_PARAMS}
.fleet_template:
  extends: .new_e2e_template
  variables:
    TARGETS: ./tests/fleet
.windows_template:
  extends: .new_e2e_template
  variables:
    TARGETS: ./tests/installer/windows
"""


class TestE2ECIRunRegexTask(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.root)
        shutil.copytree(FIXTURE_TESTS, self.root / "test" / "new-e2e" / "tests")
        (self.root / ".gitlab" / "e2e").mkdir(parents=True)
        (self.root / ".gitlab-ci.yml").write_text(GITLAB_CI)
        (self.root / ".gitlab" / "e2e" / "templates.yml").write_text(TEMPLATES)
        self.allowlist = self.root / "allowlist.yml"
        self.allowlist.write_text("")

    def write_jobs(self, jobs: str):
        (self.root / ".gitlab" / "e2e" / "jobs.yml").write_text(textwrap.dedent(jobs))

    def run_task(self) -> tuple[bool, str]:
        output = io.StringIO()
        with contextlib.redirect_stdout(output), contextlib.redirect_stderr(output):
            try:
                linter.e2e_ci_run_regex(MockContext(), root=str(self.root), allowlist=str(self.allowlist))
            except Exit as error:
                return False, output.getvalue() + str(error.message or "")
        return True, output.getvalue()

    def assert_passes(self) -> str:
        passed, output = self.run_task()
        self.assertTrue(passed, output)
        return output

    def assert_fails(self, *expected: str) -> str:
        passed, output = self.run_task()
        self.assertFalse(passed, output)
        for text in expected:
            self.assertIn(text, output)
        return output

    def test_accepts_filters_that_select_tests(self):
        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              parallel:
                matrix:
                  - EXTRA_PARAMS: --run "TestFleetConfig$"
                  - EXTRA_PARAMS: --run "TestFleetConfig$/.+/(TestConfig|TestConfigFailureCrash)$"
                  - EXTRA_PARAMS: --run "TestFleetConfig$" --skip "TestFleetConfig$/.+/(TestConfig|TestConfigFailureCrash)$"
                  - EXTRA_PARAMS: --run=TestBackendUnit
            windows:
              extends: .windows_template
              parallel:
                matrix:
                  - EXTRA_PARAMS: --run "TestAPMInjectInstalls$/TestExperiment$"
                  - EXTRA_PARAMS: --run "TestAgentUpgrades$/TestUpgradeMSI$|TestAgentKeepRights$/TestUpgradeMSI$"
                  - EXTRA_PARAMS: --run "TestAgentKeepRights$/TestKeepRightsSurvivesFleetUpgrade$"
            unix:
              extends: .new_e2e_template
              variables:
                TARGETS: ./tests/installer/unix
              parallel:
                matrix:
                  - EXTRA_PARAMS: --run "TestPackages/agent_"
                  - EXTRA_PARAMS: --run "TestPackages/apm_inject_"
            out-of-scope:
              extends: .new_e2e_template
              variables:
                TARGETS: ./tests/windows/install-test
                EXTRA_PARAMS: --run "TestDoesNotExist$UNDEFINED"
            """)
        output = self.assert_passes()
        self.assertIn("Checked 9 --run/--skip filters", output)
        self.assertNotIn("warning", output)

    def test_rejects_suite_match_without_method_match(self):
        self.write_jobs("""
            windows:
              extends: .windows_template
              parallel:
                matrix:
                  - EXTRA_PARAMS: --run "TestAPMInjectInstalls$/TestExperiment$"
                  - EXTRA_PARAMS: --run "TestAPMInjectInstall/TestInstallUninstallAPMInjectPackage$"
            """)
        output = self.assert_fails(
            "windows: --run 'TestAPMInjectInstall/TestInstallUninstallAPMInjectPackage$' matches no test"
        )
        self.assertNotIn("TestExperiment", output)

    def test_rejects_skip_that_matches_nothing(self):
        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              variables:
                EXTRA_PARAMS: --run "TestFleetConfig$" --skip "TestFleetConfig$/.+/TestConfigRenamed$"
            """)
        self.assert_fails("fleet-config: --skip 'TestFleetConfig$/.+/TestConfigRenamed$' matches no test")

    def test_rejects_stale_branch_inside_a_group(self):
        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              variables:
                EXTRA_PARAMS: --run "TestFleetConfig$/.+/(TestConfig|TestConfigManagedByProcmgr)$"
            """)
        self.assert_fails("has a branch 'TestConfigManagedByProcmgr$' that matches no test")

    def test_rejects_platform_segment_that_does_not_match_every_platform(self):
        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              variables:
                EXTRA_PARAMS: --run "TestFleetConfig$/ubuntu/TestConfig$"
            """)
        self.assert_fails("--run 'TestFleetConfig$/ubuntu/TestConfig$' matches no test")

    def test_rejects_dynamic_subtest_prefix_that_matches_no_suite(self):
        self.write_jobs("""
            unix:
              extends: .new_e2e_template
              variables:
                TARGETS: ./tests/installer/unix
                EXTRA_PARAMS: --run "TestPackages/agnet_"
            """)
        self.assert_fails("--run 'TestPackages/agnet_' matches no test")

    def test_rejects_filter_below_subtests_it_cannot_derive(self):
        self.write_jobs("""
            windows:
              extends: .windows_template
              variables:
                EXTRA_PARAMS: --run "TestAgentUnresolvedSuite$/TestUpgradeMSI$"
            """)
        self.assert_fails("cannot be verified: the subtests of TestAgentUnresolvedSuite are computed at runtime")

    def test_checks_a_shared_filter_against_each_matrix_targets(self):
        self.write_jobs("""
            mixed-targets:
              extends: .new_e2e_template
              variables:
                EXTRA_PARAMS: --run "TestFleetConfig$"
              parallel:
                matrix:
                  - TARGETS: ./tests/fleet
                  - TARGETS: ./tests/installer/windows
            """)
        self.assert_fails("mixed-targets: --run 'TestFleetConfig$' matches no test")

    def test_rejects_unresolved_variable(self):
        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              variables:
                EXTRA_PARAMS: --run "$FLEET_TEST$"
            """)
        self.assert_fails("job 'fleet-config': $FLEET_TEST cannot be resolved from the job variables or its matrix")

    def test_expands_matrix_variable_indirection(self):
        self.write_jobs("""
            .windows_installer:
              extends: .windows_template
              variables:
                EXTRA_PARAMS: --run "$WINDOWS_TEST$"
            .windows_installer_tests:
              parallel:
                matrix:
                  - WINDOWS_TEST: TestAPMInjectInstalls$/TestStopExperiment
                  - WINDOWS_TEST: ${SUITE}/TestUpgradeMSI
                    SUITE: [TestAgentUpgrades$, TestAgentKeepRights$, TestAgentRemoved$]
            windows:
              extends:
                - .windows_installer
                - .windows_installer_tests
            fleet:
              extends: .fleet_template
              variables:
                EXTRA_PARAMS: --run "$GLOBAL_RUN" --run "$$TestFleetConfig"
            """)
        output = self.assert_fails(
            "windows: --run 'TestAgentRemoved$/TestUpgradeMSI$' matches no test",
            "fleet: --run '$TestFleetConfig' matches no test",
        )
        self.assertNotIn("TestAgentUpgrades$/TestUpgradeMSI$' matches", output)
        self.assertNotIn("TestAgentKeepRights$/TestUpgradeMSI$' matches", output)
        self.assertNotIn("'TestFleetConfig$' matches", output)
        self.assertIn("Checked 6 --run/--skip filters", output)

    def test_resolves_references_in_variables(self):
        self.write_jobs("""
            .shared:
              variables:
                EXTRA_PARAMS: --run "TestAPMInjectInstalls$/TestMissing$"
            windows:
              extends: .windows_template
              variables:
                EXTRA_PARAMS: !reference [.shared, variables, EXTRA_PARAMS]
            """)
        self.assert_fails("windows: --run 'TestAPMInjectInstalls$/TestMissing$' matches no test")

    def test_warns_when_selected_tests_skip_unconditionally(self):
        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              parallel:
                matrix:
                  - EXTRA_PARAMS: --run "TestFleetConfig$/.+/TestConfigSkipped$"
                  - EXTRA_PARAMS: --run "TestFleetConfig$/.+/TestConfigConditionalSkip$"
            windows:
              extends: .windows_template
              variables:
                EXTRA_PARAMS: --run "TestAgentKeepRights$/TestDowngradeWithMissingInstallSource$"
            """)
        output = self.assert_passes()
        self.assertIn(
            "warning: fleet-config: --run 'TestFleetConfig$/.+/TestConfigSkipped$' only selects tests that skip "
            "unconditionally: TestFleetConfig/<platform>/TestConfigSkipped",
            output,
        )
        self.assertIn("TestAgentKeepRights/TestDowngradeWithMissingInstallSource", output)
        self.assertNotIn("TestConfigConditionalSkip", output)

    def test_allowlist_accepts_listed_mismatch_and_rejects_stale_entries(self):
        self.write_jobs("""
            windows:
              extends: .windows_template
              variables:
                EXTRA_PARAMS: --run "TestAPMInjectInstall/TestInstallUninstallAPMInjectPackage$"
            """)
        listed = """\
            - job: windows
              filter: --run
              pattern: TestAPMInjectInstall/TestInstallUninstallAPMInjectPackage$
              finding: CI-1
            """
        self.allowlist.write_text(textwrap.dedent(listed))
        output = self.assert_passes()
        self.assertIn(
            "allowlisted: windows: --run 'TestAPMInjectInstall/TestInstallUninstallAPMInjectPackage$'", output
        )

        stale = """\
            - job: windows
              filter: --run
              pattern: TestAPMInjectInstalls$/TestExperiment$
              finding: CI-1
            """
        self.allowlist.write_text(textwrap.dedent(listed) + textwrap.dedent(stale))
        self.assert_fails(
            "stale allowlist entry (CI-1): windows: --run 'TestAPMInjectInstalls$/TestExperiment$' no longer mismatches"
        )

    def test_rejects_invalid_allowlist(self):
        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              variables:
                EXTRA_PARAMS: --run "TestFleetConfig$"
            """)
        self.allowlist.write_text("- job: fleet-config\n  filter: --run\n")
        self.assert_fails("must have exactly the fields")
        self.allowlist.unlink()
        self.assert_fails("cannot read the allowlist")

    def test_fails_closed_on_invalid_inputs(self):
        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              variables:
                EXTRA_PARAMS: --run "TestFleetConfig$"
            """)
        self.assert_passes()

        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              variables:
                EXTRA_PARAMS: --run "TestFleetConfig[$"
            """)
        self.assert_fails("invalid regex")

        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              variables:
                EXTRA_PARAMS: --run
            """)
        self.assert_fails("--run has no value")

        self.write_jobs("""
            fleet-config:
              extends: .missing_template
            """)
        self.assert_fails("extends unknown job '.missing_template'")

        self.write_jobs("""
            fleet-config:
              extends: .new_e2e_template
              variables:
                TARGETS: ./tests/fleet/renamed
            """)
        self.assert_fails("TARGETS './tests/fleet/renamed' does not exist")

        self.write_jobs("""
            fleet-config:
              extends: .fleet_template
              parallel:
                matrix: TestFleetConfig
            """)
        self.assert_fails("invalid `parallel` section")

        self.write_jobs("fleet-config: [unterminated\n")
        self.assert_fails("cannot read the GitLab CI configuration")

        self.write_jobs("""
            other:
              extends: .new_e2e_template
              variables:
                TARGETS: ./tests/containers
            """)
        self.assert_fails("no CI job has TARGETS under ./tests/fleet or ./tests/installer")

        (self.root / ".gitlab-ci.yml").unlink()
        self.assert_fails(".gitlab-ci.yml not found")


class TestGoRunSemantics(unittest.TestCase):
    def test_split_test_pattern(self):
        self.assertEqual(split_test_pattern("TestA$"), [["TestA$"]])
        self.assertEqual(split_test_pattern("TestA$/.+/TestB$"), [["TestA$", ".+", "TestB$"]])
        self.assertEqual(split_test_pattern("TestA|TestB/C"), [["TestA"], ["TestB", "C"]])
        self.assertEqual(split_test_pattern("TestA/(B|C/D)$"), [["TestA", "(B|C/D)$"]])
        self.assertEqual(split_test_pattern("TestA/[/|]x"), [["TestA", "[/|]x"]])
        self.assertEqual(split_test_pattern(r"TestA\/B"), [[r"TestA\/B"]])

    def test_group_branches(self):
        self.assertEqual(group_branches("(TestA|TestB)$"), ["TestA$", "TestB$"])
        self.assertEqual(group_branches("^(TestA|(TestB|TestC))"), ["^TestA", "^(TestB|TestC)"])
        self.assertEqual(group_branches("(TestA)|(TestB)"), ["(TestA)|(TestB)"])
        self.assertEqual(group_branches("(TestA)(TestB|TestC)"), ["(TestA)(TestB|TestC)"])
        self.assertEqual(group_branches("TestA$"), ["TestA$"])


if __name__ == "__main__":
    unittest.main()
