import functools
import os
import re
import unittest
from pprint import pformat
from unittest import mock

from invoke.context import MockContext
from invoke.exceptions import Exit, UnexpectedExit
from invoke.runners import Result

from tasks import omnibus
from tasks.libs.common.omnibus import _get_environment_for_cache, install_dir_for_project


class MockContextRaising(MockContext):
    """A more realistic `MockContext` which raises UnexpectedExit under the right circumstances."""

    def run(self, *args, **kwargs):
        result = super().run(*args, **kwargs)
        if not (result or kwargs.get("warn")):
            raise UnexpectedExit(result)
        return result


def _run_calls_to_string(mock_calls):
    """Transform a list of calls into a newline-separated string.

    This is aimed at making it easy to make relatively complex assertions on a sequence
    of `run` commands by using just regular expressions.
    """
    commands_run = (call.args[0] for call in mock_calls)
    return '\n'.join(commands_run)


@mock.patch.dict(
    'os.environ',
    {
        'OMNIBUS_GIT_CACHE_DIR': 'omnibus-git-cache',
        'CI_JOB_NAME_SLUG': 'slug',
        'CI_COMMIT_REF_NAME': '',
        'CI_PROJECT_DIR': '',
        'CI_PIPELINE_ID': '',
        'S3_OMNIBUS_GIT_CACHE_BUCKET': 'omnibus-cache',
    },
    clear=True,
)
class TestOmnibusCache(unittest.TestCase):
    def setUp(self):
        self.mock_ctx = MockContextRaising(run={})

    @staticmethod
    def _for_each_platform(test_func):
        @functools.wraps(test_func)
        def wrapper(self, *args, **kwargs):
            for platform, get_dd_api_key_env in {
                "darwin": {"AGENT_API_KEY_ORG2": "agent-api-key"},
                "linux": {"AGENT_API_KEY_ORG2": "agent-api-key", "POD_NAMESPACE": "pod-ns"},
                "win32": {"AGENT_API_KEY_ORG2": "api-key"},
            }.items():
                with (
                    self.subTest(platform=platform),
                    mock.patch("sys.platform", platform),
                    mock.patch.dict(os.environ, get_dd_api_key_env),
                ):
                    self.setUp()  # because `unittest` doesn't offer a subtest setup hook yet
                    test_func(self, *args, **kwargs)

        return wrapper

    def _set_up_default_command_mocks(self):
        # This should allow to postpone the setting up of these broadly catching patterns
        # after the ones specific for a test have been set up.
        patterns = [
            (r'bundle .*', Result()),
            (r'git describe --tags .*', Result('6.0.0-beta.0-1-g4f19118')),
            (r'git .*', Result()),
            (r'aws(\.exe)? s3 .*', Result()),
            (r'go mod .*', Result()),
            (r'go run .*compress_schema\.go .*', Result()),
            (r'grep .*', Result()),
            (r'aws(\.exe)? ssm .*', Result()),
            (r'vault kv get .*', Result()),
            (r'tools/ci/read_ci_secret\.sh .*', Result()),
            (r'powershell\.exe .* -File tools\\ci\\read_ci_secret\.ps1 .*', Result()),
        ]
        for pattern, result in patterns:
            self.mock_ctx.set_result_for('run', re.compile(pattern), result)

    def assertRunLines(self, *line_patterns):
        """Assert the given line patterns appear in the given order in `msg`."""
        commands = _run_calls_to_string(self.mock_ctx.run.mock_calls)
        # Match patterns independently to avoid pitfalls of regex merging while enabling precise mismatch reporting
        unmatched_patterns = []
        pos = 0
        for pattern in line_patterns:
            match = re.search(pattern, commands[pos:], re.MULTILINE)
            if match:
                pos += match.end()
            else:
                unmatched_patterns.append(pattern)
        if unmatched_patterns:
            self.fail(f"""Failed to match patterns in order:
{pformat(unmatched_patterns)}
... among commands:
{pformat(commands)}
""")

    @_for_each_platform
    def test_successful_cache_hit(self):
        self.mock_ctx.set_result_for(
            'run',
            re.compile(r'git (.* )?tag -l'),
            Result('foo-1234'),
        )
        self._set_up_default_command_mocks()
        omnibus.build(self.mock_ctx)

        # Assert main actions were taken in the expected order
        self.assertRunLines(
            # We copied the cache from remote cache
            r'aws(\.exe)? s3 cp (\S* )?s3://omnibus-cache/\w+/slug \S+/omnibus-git-cache-bundle',
            # We cloned the repo
            r'git clone --mirror /\S+/omnibus-git-cache-bundle omnibus-git-cache/opt/datadog-agent',
            # We listed the tags to get current cache state
            r'git -C omnibus-git-cache/opt/datadog-agent tag -l',
            # We ran omnibus
            r'bundle exec omnibus(\.bat)? build agent',
        )

        # By the way the mocks are set up, we expect the `cache state` to not have changed and thus the cache
        # shouldn't have been bundled and uploaded
        commands = _run_calls_to_string(self.mock_ctx.run.mock_calls)
        lines = [
            r'git -C omnibus-git-cache/opt/datadog-agent bundle create /\S+/omnibus-git-cache-bundle --tags',
            r'aws(\.exe)? s3 cp (\S* )?/\S+/omnibus-git-cache-bundle s3://omnibus-cache/\w+/slug',
        ]
        for line in lines:
            self.assertIsNone(re.search(line, commands))

    @_for_each_platform
    def test_cache_miss(self):
        self.mock_ctx.set_result_for(
            'run',
            re.compile(r'aws(\.exe)? s3 cp (\S* )?s3://omnibus-cache/\S* /\S+/omnibus-git-cache-bundle'),
            Result(exited=1),
        )
        self.mock_ctx.set_result_for(
            'run',
            re.compile(r'git (.* )?tag -l'),
            Result('foo-1234'),
        )
        self._set_up_default_command_mocks()
        with mock.patch('requests.post') as post_mock:
            omnibus.build(self.mock_ctx)

        commands = _run_calls_to_string(self.mock_ctx.run.mock_calls)
        commands_before_build = commands.split('bundle exec omnibus')[0]

        # Assert we did NOT clone nor list tags before the omnibus build
        lines = [
            r'git clone --mirror /\S+/omnibus-git-cache-bundle omnibus-git-cache/opt/datadog-agent',
            r'git -C omnibus-git-cache/opt/datadog-agent tag -l',
        ]
        for line in lines:
            self.assertIsNone(re.search(line, commands_before_build))
        # Assert we sent a cache miss event
        assert post_mock.mock_calls
        self.assertIn("events", post_mock.mock_calls[0].args[0])
        self.assertIn("omnibus cache miss", str(post_mock.mock_calls[0].kwargs['json']))
        # Assert we bundled and uploaded the cache (should always happen on cache misses)
        self.assertRunLines(
            # We ran omnibus
            r'bundle exec omnibus(\.bat)? build agent',
            # And we created and uploaded the new cache
            r'git -C omnibus-git-cache/opt/datadog-agent bundle create /\S+/omnibus-git-cache-bundle --tags',
            r'aws(\.exe)? s3 cp (\S* )?/\S+/omnibus-git-cache-bundle s3://omnibus-cache/\w+/slug',
        )

    @_for_each_platform
    def test_cache_hit_with_corruption(self):
        # Case where we get a bundle from S3 but git finds it to be corrupted

        # Fail to clone
        self.mock_ctx.set_result_for(
            'run',
            re.compile(r'git clone (\S* )?/\S+/omnibus-git-cache-bundle.*'),
            Result('fatal: remote did not send all necessary objects', exited=1),
        )
        self._set_up_default_command_mocks()

        omnibus.build(self.mock_ctx)

        # We're satisfied if we ran the build despite that failure
        self.assertRunLines(r'bundle exec omnibus(\.bat)? build agent')

    @_for_each_platform
    def test_cache_is_disabled_by_unsetting_env_var(self):
        self._set_up_default_command_mocks()

        with mock.patch.dict("os.environ") as env:
            del env["OMNIBUS_GIT_CACHE_DIR"]
            omnibus.build(self.mock_ctx)

        # We ran the build but no command related to the cache
        self.assertRunLines(r'bundle exec omnibus(\.bat)? build agent')
        commands = _run_calls_to_string(self.mock_ctx.run.mock_calls)
        self.assertNotIn('omnibus-git-cache', commands)

    @_for_each_platform
    def test_mutated_cache(self):
        self.mock_ctx.set_result_for(
            'run',
            re.compile(r'git (.* )?tag -l'),
            [Result('foo-1'), Result('foo-2')],
        )
        self._set_up_default_command_mocks()
        with mock.patch('requests.post') as post_mock:
            omnibus.build(self.mock_ctx)

        # Assert we sent a cache mutation event
        assert post_mock.mock_calls
        self.assertIn("events", post_mock.mock_calls[0].args[0])
        self.assertIn("omnibus cache mutated", str(post_mock.mock_calls[0].kwargs['json']))
        # Assert we bundled and uploaded the cache (should always happen on cache misses)
        self.assertRunLines(
            # We copied the cache from remote cache
            r'aws(\.exe)? s3 cp (\S* )?s3://omnibus-cache/\w+/slug \S+/omnibus-git-cache-bundle',
            # We cloned the repo
            r'git clone --mirror /\S+/omnibus-git-cache-bundle omnibus-git-cache/opt/datadog-agent',
            # We listed the tags to get current cache state
            r'git -C omnibus-git-cache/opt/datadog-agent tag -l',
            # We ran omnibus
            r'bundle exec omnibus(\.bat)? build agent',
        )

    def test_host_distribution_does_not_alter_cache_key_but_reaches_build_env(self):
        self.mock_ctx.set_result_for('run', re.compile(r'git (.* )?tag -l'), Result('foo-1234'))
        self._set_up_default_command_mocks()
        cache_key_envs = []

        def record_cache_key(ctx, env):
            cache_key_envs.append(dict(env))
            return 'test-cache-key'

        with (
            mock.patch('sys.platform', 'linux'),
            mock.patch.dict(os.environ, {'AGENT_API_KEY_ORG2': 'agent-api-key', 'POD_NAMESPACE': 'pod-ns'}),
            mock.patch('tasks.omnibus.omnibus_compute_cache_key', side_effect=record_cache_key),
        ):
            omnibus.build(self.mock_ctx, host_distribution='suse')

        self.assertEqual(len(cache_key_envs), 1)
        self.assertNotIn('OMNIBUS_HOST_DISTRIBUTION', cache_key_envs[0])
        build_calls = [c for c in self.mock_ctx.run.mock_calls if 'bundle exec omnibus build agent' in c.args[0]]
        self.assertEqual(len(build_calls), 1)
        self.assertIn('host_distribution:suse', build_calls[0].args[0])
        self.assertEqual(build_calls[0].kwargs['env'].get('OMNIBUS_HOST_DISTRIBUTION'), 'suse')


class TestOmnibusRunTask(unittest.TestCase):
    def setUp(self):
        self.mock_ctx = MockContextRaising(run={})
        self.mock_ctx.set_result_for('run', re.compile(r'bundle exec omnibus build agent .*'), Result())

    def test_formats_overrides_as_single_hash_option(self):
        caller_env = {}
        omnibus.omnibus_run_task(
            self.mock_ctx,
            task="build",
            target_project="agent",
            base_dir="/opt/dd/omnibus",
            env=caller_env,
            host_distribution="ubuntu",
            cache_dir="/var/cache/dd/omnibus/cache",
        )

        command = self.mock_ctx.run.mock_calls[0].args[0]
        self.assertIn(
            "--override=base_dir:/opt/dd/omnibus cache_dir:/var/cache/dd/omnibus/cache host_distribution:ubuntu",
            command,
        )
        self.assertEqual(command.count("--override="), 1)
        self.assertEqual(self.mock_ctx.run.mock_calls[0].kwargs["env"].get("OMNIBUS_HOST_DISTRIBUTION"), "ubuntu")
        self.assertNotIn("OMNIBUS_HOST_DISTRIBUTION", caller_env)


class TestOmnibusEnvPassthrough(unittest.TestCase):
    def test_omnibus_base_dir_is_not_forwarded_to_regular_builds(self):
        with mock.patch('tasks.omnibus.warnings.warn') as mock_warn:
            env = omnibus._passthrough_env_for_os({'OMNIBUS_BASE_DIR': '/var/cache/dd/omnibus'}, 'linux')

        self.assertNotIn('OMNIBUS_BASE_DIR', env)
        mock_warn.assert_not_called()

    def test_ci_commit_sha_is_forwarded_for_all_platforms(self):
        sha = '0123456789abcdef0123456789abcdef01234567'
        for platform in ('linux', 'darwin', 'win32'):
            with self.subTest(platform=platform):
                env = omnibus._passthrough_env_for_os({'CI_COMMIT_SHA': sha}, platform)
                self.assertEqual(env.get('CI_COMMIT_SHA'), sha)

    def test_ci_commit_sha_is_excluded_from_cache_environment(self):
        env_a = {'CI_COMMIT_SHA': 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'PACKAGE_ARCH': 'amd64'}
        env_b = {'CI_COMMIT_SHA': 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 'PACKAGE_ARCH': 'amd64'}
        self.assertNotIn('CI_COMMIT_SHA', _get_environment_for_cache(env_a))
        self.assertEqual(_get_environment_for_cache(env_a), _get_environment_for_cache(env_b))


class TestInstallDirForProject(unittest.TestCase):
    def test_install_dir_for_project(self):
        with mock.patch("tasks.libs.common.omnibus.platform.system", return_value="Linux"):
            self.assertEqual(install_dir_for_project("agent"), "/opt/datadog-agent")
            self.assertEqual(install_dir_for_project("ddot"), "/opt/datadog-agent")
            self.assertEqual(install_dir_for_project("dogstatsd"), "/opt/datadog-dogstatsd")
            self.assertEqual(install_dir_for_project("eudm"), "/opt/datadog-agent-eudm")
            self.assertEqual(install_dir_for_project("installer"), "/opt/datadog-installer")
        with self.assertRaises(NotImplementedError):
            install_dir_for_project("iot-agent")
        with self.assertRaises(NotImplementedError):
            install_dir_for_project("not-a-real-project")

    def test_install_dir_for_project_on_windows(self):
        with mock.patch("tasks.libs.common.omnibus.platform.system", return_value="Windows"):
            self.assertEqual(install_dir_for_project("agent"), "C:/opt/datadog-agent")
            self.assertEqual(install_dir_for_project("ddot"), "C:/opt/datadog-agent")
            self.assertEqual(install_dir_for_project("dogstatsd"), "C:/opt/datadog-dogstatsd")
            self.assertEqual(install_dir_for_project("eudm"), "C:/opt/datadog-agent-eudm")
            self.assertEqual(install_dir_for_project("installer"), "C:/opt/datadog-installer")

    def test_install_dir_for_project_for_platform_overrides_host_platform(self):
        with mock.patch("tasks.libs.common.omnibus.platform.system", return_value="Linux"):
            self.assertEqual(install_dir_for_project("agent", for_platform="windows"), "C:/opt/datadog-agent")
        with mock.patch("tasks.libs.common.omnibus.platform.system", return_value="Windows"):
            self.assertEqual(install_dir_for_project("agent", for_platform="linux"), "/opt/datadog-agent")


class TestOmnibusRejectsIot(unittest.TestCase):
    def test_build_rejects_iot_flavor(self):
        ctx = MockContextRaising(run={})
        with mock.patch("tasks.omnibus.deps") as mock_deps:
            with self.assertRaises(Exit) as cm:
                omnibus.build(ctx, flavor="iot")
        self.assertEqual(cm.exception.code, 1)
        self.assertIn("//packages/iot", str(cm.exception))
        mock_deps.assert_not_called()

    def test_build_rejects_iot_target_project(self):
        ctx = MockContextRaising(run={})
        with mock.patch("tasks.omnibus.deps") as mock_deps:
            with self.assertRaises(Exit) as cm:
                omnibus.build(ctx, target_project="iot-agent")
        self.assertEqual(cm.exception.code, 1)
        self.assertIn("//packages/iot", str(cm.exception))
        mock_deps.assert_not_called()

    def test_manifest_rejects_iot_flavor(self):
        ctx = MockContextRaising(run={})
        with mock.patch("tasks.omnibus.bundle_install_omnibus") as mock_bundle:
            with self.assertRaises(Exit) as cm:
                omnibus.manifest(ctx, flavor="iot")
        self.assertEqual(cm.exception.code, 1)
        self.assertIn("//packages/iot", str(cm.exception))
        mock_bundle.assert_not_called()


class TestOmnibusInstall(unittest.TestCase):
    def setUp(self):
        self.mock_ctx = MockContextRaising(run={})

    def test_success(self):
        self.mock_ctx.set_result_for('run', 'bundle install', Result())
        omnibus.bundle_install_omnibus(self.mock_ctx)
        self.assertEqual(len(self.mock_ctx.run.mock_calls), 1)

    def test_ffi_yajl_build_flags(self):
        self.mock_ctx.set_result_for('run', 'bundle install', Result())
        omnibus.bundle_install_omnibus(self.mock_ctx, env={'FOO': 'bar'})
        env = self.mock_ctx.run.mock_calls[0].kwargs['env']
        self.assertEqual(env['FOO'], 'bar')
        self.assertEqual(env['BUNDLE_BUILD__FFI___YAJL'], '--with-cflags=-std=gnu11')

    def test_failure(self):
        self.mock_ctx.set_result_for('run', 'bundle install', Result(exited=1))
        with self.assertRaises(UnexpectedExit):
            omnibus.bundle_install_omnibus(self.mock_ctx)
        self.assertEqual(len(self.mock_ctx.run.mock_calls), 1)

    def test_transient(self):
        self.mock_ctx = MockContextRaising(run=[Result(exited=1, stderr='Net::HTTPNotFound: something'), Result()])
        omnibus.bundle_install_omnibus(self.mock_ctx)
        self.assertEqual(len(self.mock_ctx.run.mock_calls), 2)

    def test_transient_repeated(self):
        self.mock_ctx.set_result_for('run', 'bundle install', Result(exited=1, stderr='Net::HTTPNotFound: something'))
        max_try = 2
        with self.assertRaises(Exit):
            omnibus.bundle_install_omnibus(self.mock_ctx)
        self.assertEqual(len(self.mock_ctx.run.mock_calls), max_try)


regex_match_otool = re.compile(r"otool -l some/file > .*")
regex_match_rpath = re.compile(r'cat .* \| grep -A 2 "RPATH"')
regex_match_lcload = re.compile(r'cat .* \| grep -A 2 "LC_LOAD_DYLIB"')
regex_match_lcid = re.compile(r'cat .* \| grep -A 2 "LC_ID_DYLIB"')


class TestRpathEdit(unittest.TestCase):
    def setUp(self):
        self.mock_ctx = MockContextRaising(run={})
        # Sample otool output for rpaths LC_RPATH and LC_LOAD
        self.otool_rpaths = """
        cmd LC_RPATH
        cmdsize 48
        path some/path/embedded/lib (offset 12)
        """
        self.otool_lc_loads = """
        cmd LC_LOAD_DYLIB
        cmdsize 56
        name some/path/somelib.dylib (offset 24)
        time stamp 2 Thu Jan  1 01:00:02 1970
        current version 1.0.0
        compatibility version 1.0.0
        """

    def test_rpath_edit_linux(self):
        self.mock_ctx.set_result_for(
            'run',
            r"find some/path -type f -exec file --mime-type \{\} \+",
            Result("some/file:application/x-executable"),
        )
        self.mock_ctx.set_result_for(
            'run', 'objdump -x some/file | grep "RPATH"', Result("some/path/result/binary/path")
        )
        self.mock_ctx.set_result_for(
            'run', 'patchelf --force-rpath --set-rpath \\$ORIGIN/other/path/embedded/lib some/file', Result()
        )
        omnibus.rpath_edit(self.mock_ctx, "some/path", "some/other/path")
        call_list = self.mock_ctx.run.mock_calls
        assert mock.call('find some/path -type f -exec file --mime-type \\{\\} \\+', hide=True) in call_list
        assert mock.call('objdump -x some/file | grep "RPATH"', warn=True, hide=True) in call_list
        assert mock.call('patchelf --force-rpath --set-rpath \\$ORIGIN/other/path/embedded/lib some/file') in call_list

    def test_rpath_edit_preserves_installer_only(self):
        self.mock_ctx.set_result_for(
            'run',
            r"find some/path -type f -exec file --mime-type \{\} \+",
            Result("some/installer:application/x-executable\nsome/file:application/x-executable"),
        )
        self.mock_ctx.set_result_for('run', 'objdump -x some/file | grep "RPATH"', Result("some/path/embedded/lib"))
        self.mock_ctx.set_result_for(
            'run', 'patchelf --force-rpath --set-rpath \\$ORIGIN/other/path/embedded/lib some/file', Result()
        )

        omnibus.rpath_edit(self.mock_ctx, "some/path", "some/other/path", preserve_rpath="some/installer")

        assert self.mock_ctx.run.mock_calls == [
            mock.call('find some/path -type f -exec file --mime-type \\{\\} \\+', hide=True),
            mock.call('objdump -x some/file | grep "RPATH"', warn=True, hide=True),
            mock.call('patchelf --force-rpath --set-rpath \\$ORIGIN/other/path/embedded/lib some/file'),
        ]

    def test_rpath_edit_linux_preserves_origin_wheel_rpaths(self):
        self.mock_ctx.set_result_for(
            'run',
            r"find some/path -type f -exec file --mime-type \{\} \+",
            Result("some/file:application/x-sharedlib"),
        )
        self.mock_ctx.set_result_for(
            'run',
            'objdump -x some/file | grep "RPATH"',
            Result("  RPATH                $ORIGIN:$ORIGIN/../confluent_kafka.libs:some/path/embedded/lib\n"),
        )
        self.mock_ctx.set_result_for(
            'run',
            'patchelf --force-rpath --set-rpath \\$ORIGIN:\\$ORIGIN/../confluent_kafka.libs:\\$ORIGIN/other/path/embedded/lib some/file',
            Result(),
        )
        omnibus.rpath_edit(self.mock_ctx, "some/path", "some/other/path")
        assert (
            mock.call(
                'patchelf --force-rpath --set-rpath \\$ORIGIN:\\$ORIGIN/../confluent_kafka.libs:\\$ORIGIN/other/path/embedded/lib some/file'
            )
            in self.mock_ctx.run.mock_calls
        )

    def test_rpath_edit_macos(self):
        self.mock_ctx.set_result_for(
            'run',
            r"find some/path -type f -exec file --mime-type \{\} \+",
            Result("some/file:application/x-mach-binary"),
        )
        self.mock_ctx.set_result_for('run', regex_match_otool, Result())
        self.mock_ctx.set_result_for('run', regex_match_rpath, Result(self.otool_rpaths))
        self.mock_ctx.set_result_for('run', regex_match_lcload, Result(self.otool_lc_loads))
        self.mock_ctx.set_result_for('run', regex_match_lcid, Result(self.otool_lc_loads))
        self.mock_ctx.set_result_for(
            'run',
            'install_name_tool -rpath some/path/embedded/lib @loader_path/other/path/embedded/lib some/file',
            Result(),
        )
        self.mock_ctx.set_result_for('run', 'install_name_tool -id some/path/somelib.dylib some/file', Result())
        self.mock_ctx.set_result_for(
            'run', 'install_name_tool -change some/path/somelib.dylib some/path/somelib.dylib some/file', Result()
        )
        self.mock_ctx.set_result_for('run', 'codesign --sign - --force some/file', Result())
        omnibus.rpath_edit(self.mock_ctx, "some/path", "some/other/path", "macos")
        call_list = self.mock_ctx.run.mock_calls
        assert mock.call('find some/path -type f -exec file --mime-type \\{\\} \\+', hide=True) in call_list
        assert mock.call('install_name_tool -id some/path/somelib.dylib some/file') in call_list
        assert (
            mock.call('install_name_tool -change some/path/somelib.dylib some/path/somelib.dylib some/file')
            in call_list
        )
        assert (
            mock.call(
                'install_name_tool -rpath some/path/embedded/lib @loader_path/other/path/embedded/lib some/file',
                warn=True,
                hide=True,
            )
            in call_list
        )
        assert mock.call('codesign --sign - --force some/file') in call_list
        # We can't assert regex based temporary name in calls, hence we're checking that we get the correct total number of calls
        assert len(call_list) == 9


class TestBuildRepackagedAgent(unittest.TestCase):
    def test_package_parsing(self):
        # Sample Packages file content
        packages_content = """
Package: datadog-agent
Version: 1:7.67.0~devel.git.113.2750233.pipeline.63430585-1
Architecture: amd64
Filename: pool/d/da/datadog-agent_7.67.0~devel.git.113.2750233.pipeline.63430585-1_amd64.deb
SHA256: abc123def456
Description: Datadog Monitoring Agent
 The Datadog Monitoring Agent is a lightweight process that monitors system
 processes and services, and sends information back to your Datadog account.

Package: datadog-iot-agent
Version: 1:7.67.0~devel.git.113.2750233.pipeline.63430585-1
Architecture: amd64
Filename: pool/o/ot/other-package_1.0.0_amd64.deb
SHA256: 789ghi
Description: Datadog IoT Agent
 The Datadog IoT Agent is a lightweight process that monitors system
 processes and services, and sends information back to your Datadog account.

Package: datadog-agent
Version: 1:7.67.0~devel.git.113.2750233.pipeline.63448947-1
Architecture: amd64
Filename: pool/d/da/datadog-agent_7.67.0~devel.git.113.2750233.pipeline.63448947-1_amd64.deb
SHA256: def456abc789
Description: Datadog Monitoring Agent
 This is the datadog-agent package with the highest pipeline ID

Package: datadog-agent
Version: 1:7.0.0~alpha.1-1
Architecture: amd64
Filename: pool/d/da/datadog-agent_7.0.0~alpha.1-1_amd64.deb
SHA256: f8eb7c99c10c0362490f32c3bf3815193f5cf0778c2b074a208c838d09ef3181
Description: Datadog Monitoring Agent
 This package doesn't have a pipeline ID
"""
        mock_ctx = MockContextRaising(run={})
        # Set up patterns for commands that are known to run
        patterns = [
            (r'bundle .*', Result()),
            (r'git describe --tags .*', Result('7.67.0-beta.0-1-g4f19118')),
            (r'git .*', Result()),
            (r'aws s3 .*', Result()),
            (r'dpkg --print-architecture', Result('amd64')),
        ]
        for pattern, result in patterns:
            mock_ctx.set_result_for('run', re.compile(pattern), result)

        with (
            mock.patch('os.path.exists', return_value=False),
            mock.patch('tasks.omnibus.omnibus_run_task') as mock_run_task,
            mock.patch('requests.get') as mock_get,
        ):
            # Set up the mock response to return the packages content
            mock_response = mock.MagicMock()
            mock_response.__enter__.return_value.iter_lines.return_value = packages_content.splitlines()
            mock_get.return_value = mock_response

            omnibus.build_repackaged_agent(mock_ctx)

            # Verify that the URL we requested matches the architecture we set
            mock_get.assert_called_once_with(
                'https://apt.datad0g.com/dists/nightly/7/binary-amd64/Packages', stream=True, timeout=10
            )

            # Verify omnibus_run_task was called with the correct environment variables
            mock_run_task.assert_called_once()
            _, kwargs = mock_run_task.call_args
            env = kwargs['env']
            self.assertEqual(
                env['OMNIBUS_REPACKAGE_SOURCE_URL'],
                'https://apt.datad0g.com/pool/d/da/datadog-agent_7.67.0~devel.git.113.2750233.pipeline.63448947-1_amd64.deb',
            )
            self.assertEqual(env['OMNIBUS_REPACKAGE_SOURCE_SHA256'], 'def456abc789')

    def test_repackaged_agent_uses_omnibus_path_overrides(self):
        packages_content = """
Package: datadog-agent
Version: 1:7.67.0~devel.git.113.2750233.pipeline.63448947-1
Architecture: amd64
Filename: pool/d/da/datadog-agent_7.67.0~devel.git.113.2750233.pipeline.63448947-1_amd64.deb
SHA256: def456abc789
Description: Datadog Monitoring Agent
"""
        mock_ctx = MockContextRaising(run={})
        mock_ctx.set_result_for('run', re.compile(r'dpkg --print-architecture'), Result('amd64'))

        with (
            mock.patch.dict(
                os.environ,
                {
                    'OMNIBUS_BASE_DIR': '/var/cache/dd/omnibus',
                    'OMNIBUS_CACHE_DIR': '/var/cache/dd/omnibus/cache',
                },
                clear=True,
            ),
            mock.patch('os.path.exists', return_value=False),
            mock.patch('tasks.omnibus.get_omnibus_env', return_value={}),
            mock.patch('tasks.omnibus.bundle_install_omnibus'),
            mock.patch('tasks.omnibus.omnibus_run_task') as mock_run_task,
            mock.patch('requests.get') as mock_get,
        ):
            mock_response = mock.MagicMock()
            mock_response.__enter__.return_value.iter_lines.return_value = packages_content.splitlines()
            mock_get.return_value = mock_response

            omnibus.build_repackaged_agent(mock_ctx)

        _, kwargs = mock_run_task.call_args
        self.assertEqual(kwargs['base_dir'], '/var/cache/dd/omnibus')
        self.assertEqual(kwargs['cache_dir'], '/var/cache/dd/omnibus/cache')
        self.assertEqual(kwargs['env']['OMNIBUS_BASE_DIR'], '/var/cache/dd/omnibus')
