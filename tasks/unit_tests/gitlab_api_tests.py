import copy
import os
import unittest
from collections import OrderedDict
from unittest.mock import MagicMock, patch
from urllib.parse import parse_qs, urlparse

import gitlab
import requests
import yaml
from invoke import MockContext, Result
from invoke.exceptions import Exit

from tasks.libs.ciproviders.gitlab_api import (
    BASE_URL,
    GitlabCIDiff,
    MultiGitlabCIDiff,
    ReferenceTag,
    _fetch_project_include_raw,
    _NoRedirectAdapter,
    clean_gitlab_ci_configuration,
    expand_matrix_jobs,
    filter_gitlab_ci_configuration,
    find_buildimages,
    get_all_gitlab_ci_configurations,
    get_gitlab_token,
    gitlab_configuration_is_modified,
    read_includes,
    resolve_gitlab_ci_configuration,
    retrieve_all_paths,
    test_gitlab_configuration,
    update_gitlab_config,
    update_image_tag,
)
from tasks.libs.linter.gitlab_exceptions import SingleGitlabLintFailure


@patch("tasks.libs.ciproviders.gitlab_api.get_gitlab_repo")
class TestChildLintContext(unittest.TestCase):
    child = ".gitlab/childs/post-validation.yml"
    child_paths = (child, f"./{child}", child.replace("/", "\\"), ".gitlab//childs/./post-validation.yml")

    def configure_lint(self, get_repo):
        def lint(request):
            config = yaml.safe_load(request['content'])
            variables = config.get('variables', {})
            valid = variables.get('CI_PIPELINE_SOURCE') == 'parent_pipeline'
            return MagicMock(
                valid=valid,
                errors=[] if valid else ['The pipeline did not run'],
                warnings=[],
                merged_yaml=yaml.safe_dump(config),
            )

        create = get_repo.return_value.ci_lint.create
        create.side_effect = lint
        return create

    @patch("tasks.libs.ciproviders.gitlab_api.read_includes")
    def test_generation_simulates_child_without_leaking_identity(self, read, get_repo):
        config = {'job': {'script': ['exit 0']}}
        read.return_value = config
        create = self.configure_lint(get_repo)
        for child in self.child_paths:
            with self.subTest(entry_point=child):
                result = get_all_gitlab_ci_configurations(MockContext(), child, postprocess_options=False)
                variables = yaml.safe_load(create.call_args.args[0]['content'])['variables']
                self.assertEqual(variables['CI_PIPELINE_SOURCE'], 'parent_pipeline')
                self.assertEqual(variables['POST_VALIDATION_PARENT_ID'], '1')
                self.assertEqual(result[child], config)
                self.assertNotIn('variables', config)

    @patch("tasks.libs.ciproviders.gitlab_api.read_includes")
    def test_resolution_restores_runtime_variable_definitions(self, read, get_repo):
        config = {
            'job': {'script': ['exit 0']},
            'variables': {
                'POST_VALIDATION_PARENT_ID': '$PARENT_ID',
                'CI_PIPELINE_SOURCE': '$SOURCE',
                'OTHER': 'value',
            },
        }
        read.return_value = config
        self.configure_lint(get_repo)
        self.assertEqual(resolve_gitlab_ci_configuration(MockContext(), self.child), config)

    def test_config_check_applies_context_and_honors_explicit_override(self, get_repo):
        config = {'job': {'script': ['exit 0']}}
        create = self.configure_lint(get_repo)
        for child in self.child_paths:
            with self.subTest(entry_point=child):
                test_gitlab_configuration(child, config, context={'POST_VALIDATION_PARENT_ID': '42'})
                variables = yaml.safe_load(create.call_args.args[0]['content'])['variables']
                self.assertEqual(variables['CI_PIPELINE_SOURCE'], 'parent_pipeline')
                self.assertEqual(variables['POST_VALIDATION_PARENT_ID'], '42')
                self.assertNotIn('variables', config)
                with self.assertRaises(SingleGitlabLintFailure):
                    test_gitlab_configuration(child, config, context={'CI_PIPELINE_SOURCE': 'push'})

    @patch("tasks.libs.ciproviders.gitlab_api.read_includes")
    def test_other_entrypoints_and_invalid_configs_still_fail(self, read, get_repo):
        read.return_value = {'job': {'script': ['exit 0']}}
        create = self.configure_lint(get_repo)
        with self.assertRaisesRegex(RuntimeError, 'pipeline did not run'):
            resolve_gitlab_ci_configuration(MockContext(), '.gitlab/other.yml')
        self.assertNotIn('variables', yaml.safe_load(create.call_args.args[0]['content']))
        create.side_effect = None
        create.return_value = MagicMock(valid=False, errors=['invalid child'], warnings=[])
        with self.assertRaisesRegex(RuntimeError, 'invalid child'):
            resolve_gitlab_ci_configuration(MockContext(), self.child)
        with self.assertRaises(SingleGitlabLintFailure) as raised:
            test_gitlab_configuration(self.child, read.return_value)
        self.assertIn('invalid child', raised.exception.details)


class TestReadIncludes(unittest.TestCase):
    @patch("tasks.libs.ciproviders.gitlab_api.read_content")
    def test_merged_variables_preserve_defaults_and_later_overrides(self, read):
        configs = {
            "defaults.yml": {"variables": {"GIT_DEPTH": 1, "GIT_STRATEGY": "fetch"}},
            "overrides.yml": {"variables": {"GIT_DEPTH": 2}},
            "pipeline.yml": {"variables": {"GIT_DEPTH": 3, "OTHER": "value"}},
        }
        read.side_effect = lambda _, path, **kwargs: configs[path]
        includes = []
        config = read_includes(
            MockContext(),
            ["defaults.yml", "overrides.yml", "pipeline.yml"],
            includes,
            return_config=True,
        )
        self.assertEqual(config["variables"], {"GIT_DEPTH": 3, "GIT_STRATEGY": "fetch", "OTHER": "value"})
        self.assertEqual(includes, list(configs.values()))
        self.assertEqual(configs["defaults.yml"]["variables"], {"GIT_DEPTH": 1, "GIT_STRATEGY": "fetch"})
        self.assertEqual(configs["overrides.yml"]["variables"], {"GIT_DEPTH": 2})

    @patch("tasks.libs.ciproviders.gitlab_api.read_content")
    def test_merged_job_overrides_do_not_mutate_cached_configs(self, read):
        # read_content hands out the same dict objects on every call, like a cache: merging a
        # job override must not leak the override keys into them, nor change later merge results.
        configs = {
            "template.yml": {
                "my_job": {"script": "echo hello", "image": "ci-image", "variables": {"TEMPLATE_VAR": "keep"}}
            },
            "override.yml": {"my_job": {"stage": "test", "variables": {"OVERRIDE_VAR": "new"}}},
        }
        read.side_effect = lambda _, path, **kwargs: configs[path]
        expected = {
            "my_job": {
                "script": "echo hello",
                "image": "ci-image",
                "stage": "test",
                "variables": {"TEMPLATE_VAR": "keep", "OVERRIDE_VAR": "new"},
            }
        }
        for _ in range(2):
            self.assertEqual(
                read_includes(MockContext(), ["template.yml", "override.yml"], return_config=True), expected
            )
        self.assertEqual(
            configs["template.yml"]["my_job"],
            {"script": "echo hello", "image": "ci-image", "variables": {"TEMPLATE_VAR": "keep"}},
        )
        self.assertEqual(configs["override.yml"]["my_job"], {"stage": "test", "variables": {"OVERRIDE_VAR": "new"}})

    def test_with_includes(self):
        includes = []
        read_includes(MockContext(), "tasks/unit_tests/testdata/in.yml", includes)
        self.assertEqual(len(includes), 4)

    def test_without_includes(self):
        includes = []
        read_includes(MockContext(), "tasks/unit_tests/testdata/b.yml", includes)
        self.assertEqual(len(includes), 1)


class TestProjectIncludes(unittest.TestCase):
    ref = 'a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0'
    nested_ref = 'b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1'

    def setUp(self):
        _fetch_project_include_raw.cache_clear()

    def serve(self, gitlab_cls, files):
        """Serves `files`, a dict of (project, ref, file_path) to yaml content. Unknown keys raise 404."""
        calls = []

        def make_client(*args, **kwargs):
            client = MagicMock()

            def get_project(project_name, lazy=False):
                # python-gitlab issues an extra GET for the project itself unless it is created lazily
                assert lazy, 'project includes must be fetched lazily'
                proj = MagicMock()

                def raw(file_path, ref):
                    calls.append((project_name, ref, file_path))
                    key = (project_name, ref, file_path)
                    if key in files:
                        content = files[key]
                        return content.encode('utf-8') if isinstance(content, str) else content
                    raise gitlab.exceptions.GitlabGetError(f'404 Not Found: {key}', response_code=404)

                proj.files.raw.side_effect = raw
                return proj

            client.projects.get.side_effect = get_project
            return client

        gitlab_cls.side_effect = make_client
        return calls

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_single_file_include_from_datadog_project(self, gitlab_cls):
        calls = self.serve(
            gitlab_cls,
            {
                (
                    'DataDog/benchmarking-platform-tools',
                    self.ref,
                    'templates/build.yml',
                ): 'included_job:\n  script: echo hello\n'
            },
        )
        config = read_includes(
            MockContext(),
            [{'project': 'DataDog/benchmarking-platform-tools', 'ref': self.ref, 'file': 'templates/build.yml'}],
            return_config=True,
            git_ref='main',  # a pinned include is immutable, git_ref must be ignored
        )
        self.assertEqual(config, {'included_job': {'script': 'echo hello'}})
        self.assertEqual(calls, [('DataDog/benchmarking-platform-tools', self.ref, 'templates/build.yml')])
        gitlab_cls.assert_called_once_with(BASE_URL, job_token='job-token', retry_transient_errors=True)

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_caches_repeated_project_include_fetches(self, gitlab_cls):
        calls = self.serve(
            gitlab_cls,
            {
                (
                    'DataDog/benchmarking-platform-tools',
                    self.ref,
                    'templates/build.yml',
                ): 'included_job: {script: echo}\n'
            },
        )
        include = [{'project': 'DataDog/benchmarking-platform-tools', 'ref': self.ref, 'file': 'templates/build.yml'}]
        read_includes(MockContext(), include, return_config=True)
        read_includes(MockContext(), include, return_config=True)
        self.assertEqual(len(calls), 1)

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_file_list_include_from_ddoghq_project(self, gitlab_cls):
        project = 'ddoghq/images'
        files = {
            (project, self.ref, 'a.yml'): 'first_job:\n  script: echo first\n',
            (project, self.ref, 'sub/b.yaml'): 'second_job:\n  script: echo second\n',
        }
        calls = self.serve(gitlab_cls, files)
        config = read_includes(
            MockContext(), [{'project': project, 'ref': self.ref, 'file': ['a.yml', 'sub/b.yaml']}], return_config=True
        )
        self.assertEqual(set(config), {'first_job', 'second_job'})
        self.assertEqual(sorted(calls), sorted(files))

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_missing_file_defaults_to_gitlab_ci_yml(self, gitlab_cls):
        self.serve(gitlab_cls, {('DataDog/agent', self.ref, '.gitlab-ci.yml'): 'default_file_job: {script: echo}\n'})
        config = read_includes(MockContext(), [{'project': 'DataDog/agent', 'ref': self.ref}], return_config=True)
        self.assertEqual(config, {'default_file_job': {'script': 'echo'}})

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_local_and_project_includes_in_the_same_list(self, gitlab_cls):
        self.serve(gitlab_cls, {('DataDog/agent', self.ref, 'a.yml'): 'remote_job: {script: echo}\n'})
        config = read_includes(
            MockContext(),
            [
                {'local': 'tasks/unit_tests/testdata/b.yml'},
                {'project': 'DataDog/agent', 'ref': self.ref, 'file': 'a.yml'},
            ],
            return_config=True,
        )
        self.assertEqual(config['variables'], {'toto': 'foo', 'bar': 'baz'})
        self.assertEqual(config['remote_job'], {'script': 'echo'})

    @patch('tasks.libs.ciproviders.gitlab_api.read_content')
    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_local_file_overriding_project_include_job_keeps_template_keys(self, gitlab_cls, read_content):
        # Reproduces .gitlab/test/benchmarks/benchmarks.yml including build-ci-images.template.yml:
        # the local file overrides only part of the template job, and GitLab deep-merges both so
        # the merged job keeps the template keys it does not redefine (script, image, id_tokens,
        # artifacts) and the template variables (e.g. KUBERNETES_MEMORY_REQUEST).
        project = 'DataDog/benchmarking-platform-tools'
        template = yaml.safe_dump(
            {
                'build-benchmark-ci-images': {
                    'stage': 'build_images',
                    'image': 'registry.ddbuild.io/ci/datadog-agent-buildimages/linux$CI_IMAGE_LINUX_SUFFIX:$CI_IMAGE_LINUX',
                    'tags': ['arch:amd64'],
                    'id_tokens': {'BENCH_S3_ROLE': 'bencher-s3-role'},
                    'variables': {'KUBERNETES_MEMORY_REQUEST': 4, 'KUBERNETES_CPU_REQUEST': 1},
                    'artifacts': {'paths': ['artifacts/']},
                    'script': ['docker login', 'docker buildx build --push .'],
                }
            }
        )
        self.serve(gitlab_cls, {(project, self.ref, 'build-ci-images.template.yml'): template})
        benchmarks = {
            'include': [{'project': project, 'ref': self.ref, 'file': 'build-ci-images.template.yml'}],
            'build-benchmark-ci-images': {
                'stage': 'benchmarks',
                'rules': [{'if': '$CI_PIPELINE_SOURCE == "schedule"'}, {'when': 'manual'}],
                'tags': ['team:apm-k8s-tweaked-metal-datadog-agent', 'specific:true'],
                'variables': {'KUBERNETES_MEMORY_REQUEST': 8, 'GIT_DEPTH': 0},
            },
        }
        read_content.side_effect = lambda _, path, **kwargs: copy.deepcopy(benchmarks)
        expected = {
            'stage': 'benchmarks',
            'image': 'registry.ddbuild.io/ci/datadog-agent-buildimages/linux$CI_IMAGE_LINUX_SUFFIX:$CI_IMAGE_LINUX',
            'tags': ['team:apm-k8s-tweaked-metal-datadog-agent', 'specific:true'],
            'id_tokens': {'BENCH_S3_ROLE': 'bencher-s3-role'},
            'variables': {'KUBERNETES_MEMORY_REQUEST': 8, 'KUBERNETES_CPU_REQUEST': 1, 'GIT_DEPTH': 0},
            'artifacts': {'paths': ['artifacts/']},
            'script': ['docker login', 'docker buildx build --push .'],
            'rules': [{'if': '$CI_PIPELINE_SOURCE == "schedule"'}, {'when': 'manual'}],
        }
        # The raw project include is cached between calls, the merged result must be stable.
        for _ in range(2):
            config = read_includes(MockContext(), 'benchmarks.yml', return_config=True)
            self.assertEqual(config, {'build-benchmark-ci-images': expected})

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_local_include_inside_project_file_resolves_to_same_project(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        self.serve(
            gitlab_cls,
            {
                (project, self.ref, 'outer.yml'): 'include:\n  - local: inner.yml\n  - other_inner.yml\n',
                (project, self.ref, 'inner.yml'): 'local_dict_job: {script: echo}\n',
                (project, self.ref, 'other_inner.yml'): 'local_string_job: {script: echo}\n',
            },
        )
        config = read_includes(
            MockContext(), [{'project': project, 'ref': self.ref, 'file': 'outer.yml'}], return_config=True
        )
        self.assertEqual(set(config), {'local_dict_job', 'local_string_job'})

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_nested_project_includes(self, gitlab_cls):
        calls = self.serve(
            gitlab_cls,
            {
                ('DataDog/benchmarking-platform-tools', self.ref, 'outer.yml'): (
                    f'include:\n  - project: DataDog/other-project\n    ref: {self.nested_ref}\n    file: nested.yml\n'
                ),
            },
        )
        with self.assertRaisesRegex(ValueError, 'Nested project includes are disallowed for now'):
            read_includes(
                MockContext(),
                [{'project': 'DataDog/benchmarking-platform-tools', 'ref': self.ref, 'file': 'outer.yml'}],
            )
        self.assertEqual(len(calls), 1)

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_cycle_across_project_files_raises(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        self.serve(
            gitlab_cls,
            {
                (project, self.ref, 'a.yml'): 'include:\n  - local: b.yml\n',
                (project, self.ref, 'b.yml'): 'include:\n  - local: a.yml\n',
            },
        )
        with self.assertRaisesRegex(ValueError, 'Circular include detected'):
            read_includes(MockContext(), [{'project': project, 'ref': self.ref, 'file': 'a.yml'}])

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_project_file_including_itself_raises(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        self.serve(
            gitlab_cls,
            {(project, self.ref, 'self.yml'): 'include:\n  - local: self.yml\n'},
        )
        with self.assertRaisesRegex(ValueError, 'Circular include detected'):
            read_includes(MockContext(), [{'project': project, 'ref': self.ref, 'file': 'self.yml'}])

    def test_local_file_cycle_raises(self):
        with self.assertRaisesRegex(ValueError, 'Circular include detected'):
            read_includes(MockContext(), 'tasks/unit_tests/testdata/include_cycle_a.yml')

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_add_file_path_tags_pinned_project(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        self.serve(gitlab_cls, {(project, self.ref, 'templates/build.yml'): 'remote_job: {script: echo}\n'})
        includes = []
        read_includes(
            MockContext(),
            [{'project': project, 'ref': self.ref, 'file': 'templates/build.yml'}],
            includes,
            add_file_path=True,
        )
        self.assertEqual(includes[0]['remote_job']['_file_path'], f'{project}@{self.ref}:templates/build.yml')

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_http_errors_are_raised(self, gitlab_cls):
        self.serve(gitlab_cls, {})  # Every lookup answers 404
        with self.assertRaises(gitlab.exceptions.GitlabGetError):
            read_includes(MockContext(), [{'project': 'DataDog/agent', 'ref': self.ref, 'file': 'missing.yml'}])

    @patch('requests.adapters.HTTPAdapter.send')
    def test_project_include_fetch_rejects_redirects(self, parent_send):
        # A redirect of the raw file endpoint must be refused, not followed: following
        # it would send the client token to whatever host the redirect points at.
        redirect = requests.Response()
        redirect.status_code = 302
        redirect.headers['Location'] = 'https://not-gitlab.example.com/steal'
        parent_send.return_value = redirect

        request = requests.Request(
            'GET', f'{BASE_URL}/api/v4/projects/DataDog%2Fagent/repository/files/a.yml/raw'
        ).prepare()
        adapter = _NoRedirectAdapter()

        with self.assertRaises(ValueError) as ctx:
            adapter.send(request)
        self.assertIn('not-gitlab.example.com', str(ctx.exception))

        # Non-redirect responses are returned untouched.
        plain = requests.Response()
        plain.status_code = 200
        parent_send.return_value = plain
        self.assertIs(adapter.send(request), plain)

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_project_include_client_mounts_no_redirect_adapter(self, gitlab_cls):
        # The client used to fetch project includes must never follow redirects, see
        # test_project_include_fetch_rejects_redirects.
        client = MagicMock()
        gitlab_cls.side_effect = lambda *args, **kwargs: client

        _fetch_project_include_raw('DataDog/agent', self.ref, 'a.yml')

        mounts = {call.args[0]: call.args[1] for call in client.session.mount.call_args_list}
        self.assertEqual(set(mounts), {'https://', 'http://'})
        for adapter in mounts.values():
            self.assertIsInstance(adapter, _NoRedirectAdapter)

    @patch('tasks.libs.ciproviders.gitlab_api.get_gitlab_api')
    @patch.dict(os.environ, {}, clear=True)
    def test_get_gitlab_api_used_outside_ci_with_target_project(self, get_gitlab_api_mock):
        self.serve(get_gitlab_api_mock, {('DataDog/agent', self.ref, 'a.yml'): 'private_job: {script: echo}\n'})
        config = read_includes(
            MockContext(), [{'project': 'DataDog/agent', 'ref': self.ref, 'file': 'a.yml'}], return_config=True
        )
        self.assertEqual(config, {'private_job': {'script': 'echo'}})
        get_gitlab_api_mock.assert_called_once_with(repo='DataDog/agent')

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_projects_outside_allowed_namespaces(self, gitlab_cls):
        for project in (
            'foo/bar',
            'datadog/agent',
            'DataDog',
            'DataDog/agent/',
            'https://gitlab.com/DataDog/agent',
            'gitlab.com/DataDog/agent',
            'DataDog/../agent',
            'DataDog//agent',
            'DataDog/./agent',
        ):
            with self.subTest(project=project):
                with self.assertRaisesRegex(ValueError, "'project' must be a string under the DataDog or ddoghq"):
                    read_includes(MockContext(), [{'project': project, 'ref': self.ref, 'file': 'a.yml'}])
        gitlab_cls.assert_not_called()

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_unpinned_refs(self, gitlab_cls):
        for ref in ('main', 'v1.2.3', 'a1b2c3d4', 'e' * 41, 'z' * 40, 123):
            with self.subTest(ref=ref):
                with self.assertRaisesRegex(ValueError, "'ref' must be pinned"):
                    read_includes(MockContext(), [{'project': 'DataDog/agent', 'ref': ref, 'file': 'a.yml'}])

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_missing_ref(self, gitlab_cls):
        with self.assertRaisesRegex(ValueError, "'ref' must be pinned"):
            read_includes(MockContext(), [{'project': 'DataDog/agent', 'file': 'a.yml'}])
        gitlab_cls.assert_not_called()

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_unsafe_files(self, gitlab_cls):
        for file in (
            '/absolute/path.yml',
            'a/../b.yml',
            'a//b.yml',
            'a/./b.yml',
            'a.json',
            '',
            'a\\b.yml',
            None,
            [],
            42,
        ):
            with self.subTest(file=file):
                with self.assertRaisesRegex(ValueError, "'file'"):
                    read_includes(MockContext(), [{'project': 'DataDog/agent', 'ref': self.ref, 'file': file}])
        gitlab_cls.assert_not_called()

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_one_bad_file_in_a_list(self, gitlab_cls):
        self.serve(gitlab_cls, {('DataDog/agent', self.ref, 'ok.yml'): 'ok_job: {script: echo}\n'})
        with self.assertRaisesRegex(ValueError, "'file' entries must be relative"):
            read_includes(
                MockContext(), [{'project': 'DataDog/agent', 'ref': self.ref, 'file': ['ok.yml', '../bad.yml']}]
            )

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_resolves_single_mapping_local_include_inside_project_file(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        self.serve(
            gitlab_cls,
            {
                (
                    project,
                    self.ref,
                    'outer.yml',
                ): 'include:\n  local: templates/common.yml\nouter_job: {script: echo outer}\n',
                (project, self.ref, 'templates/common.yml'): 'common_job: {script: echo common}\n',
            },
        )
        config = read_includes(
            MockContext(),
            [{'project': project, 'ref': self.ref, 'file': 'outer.yml'}],
            return_config=True,
            add_file_path=True,
        )
        self.assertIn('common_job', config)
        self.assertIn('outer_job', config)
        self.assertEqual(config['common_job']['_file_path'], f'{project}@{self.ref}:templates/common.yml')

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_single_mapping_nested_project_include(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        calls = self.serve(
            gitlab_cls,
            {
                (project, self.ref, 'outer.yml'): (
                    f'include:\n  project: DataDog/other-project\n  ref: {self.nested_ref}\n  file: nested.yml\n'
                ),
            },
        )
        with self.assertRaisesRegex(ValueError, 'Nested project includes are disallowed for now'):
            read_includes(MockContext(), [{'project': project, 'ref': self.ref, 'file': 'outer.yml'}])
        self.assertEqual(len(calls), 1)

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_resolves_scalar_string_include_inside_project_file(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        self.serve(
            gitlab_cls,
            {
                (project, self.ref, 'outer.yml'): 'include: templates/common.yml\nouter_job: {script: echo outer}\n',
                (project, self.ref, 'templates/common.yml'): 'common_job: {script: echo common}\n',
            },
        )
        config = read_includes(
            MockContext(),
            [{'project': project, 'ref': self.ref, 'file': 'outer.yml'}],
            return_config=True,
            add_file_path=True,
        )
        self.assertIn('common_job', config)
        self.assertIn('outer_job', config)
        self.assertEqual(config['common_job']['_file_path'], f'{project}@{self.ref}:templates/common.yml')

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_unsafe_scalar_string_include_inside_project_file(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        self.serve(gitlab_cls, {(project, self.ref, 'outer.yml'): 'include: ../escape.yml\n'})
        with self.assertRaisesRegex(ValueError, 'must be relative .yml or .yaml paths without wildcards'):
            read_includes(MockContext(), [{'project': project, 'ref': self.ref, 'file': 'outer.yml'}])

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_unsafe_nested_local_includes(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        for local in ('tpl/*.yml', 'tpl/**.yml', '../escape.yml', '/absolute.yml', 'not-yaml.txt'):
            with self.subTest(local=local):
                _fetch_project_include_raw.cache_clear()
                self.serve(gitlab_cls, {(project, self.ref, 'outer.yml'): f'include:\n  - local: {local}\n'})
                with self.assertRaisesRegex(ValueError, 'must be relative .yml or .yaml paths without wildcards'):
                    read_includes(MockContext(), [{'project': project, 'ref': self.ref, 'file': 'outer.yml'}])

    @patch('tasks.libs.ciproviders.gitlab_api.gitlab.Gitlab')
    @patch.dict(os.environ, {'CI_JOB_TOKEN': 'job-token'}, clear=True)
    def test_rejects_unsafe_nested_project_includes(self, gitlab_cls):
        project = 'DataDog/benchmarking-platform-tools'
        for nested in (
            {'project': 'evil/corp', 'ref': self.ref, 'file': 'a.yml'},
            {'project': 'DataDog/other', 'ref': 'main', 'file': 'a.yml'},
            {'remote': f'{BASE_URL}/evil.yml'},
        ):
            with self.subTest(nested=nested):
                _fetch_project_include_raw.cache_clear()
                self.serve(
                    gitlab_cls,
                    {
                        (project, self.ref, 'outer.yml'): 'include:\n  - '
                        + yaml.safe_dump(nested).replace('\n', '\n    ')
                    },
                )
                with self.assertRaisesRegex(ValueError, 'Invalid include'):
                    read_includes(MockContext(), [{'project': project, 'ref': self.ref, 'file': 'outer.yml'}])


class TestGitlabCiConfig(unittest.TestCase):
    def test_filter(self):
        yml = {
            '.wrapper': {'before_script': 'echo "start"'},
            'job1': {'script': 'echo "hello"'},
            'job2': {'script': 'echo "world"'},
        }
        expected_yml = {
            'job1': {'script': 'echo "hello"'},
            'job2': {'script': 'echo "world"'},
        }

        res = filter_gitlab_ci_configuration(yml)

        self.assertDictEqual(res, expected_yml)

    def test_filter_job(self):
        yml = {
            '.wrapper': {'before_script': 'echo "start"'},
            'job1': {'script': 'echo "hello"'},
            'job2': {'script': 'echo "world"'},
        }
        expected_yml = {
            'job1': {'script': 'echo "hello"'},
        }

        res = filter_gitlab_ci_configuration(yml, jobs='job1')

        self.assertDictEqual(res, expected_yml)

    def test_clean_nop(self):
        yml = {
            'job': {'script': ['echo hello']},
        }
        expected_yml = {
            'job': {'script': ['echo hello']},
        }
        res = clean_gitlab_ci_configuration(yml)

        self.assertDictEqual(res, expected_yml)

    def test_clean_flatten_nest1(self):
        yml = {
            'job': {
                'script': [
                    [
                        'echo hello',
                        'echo world',
                    ],
                    'echo "!"',
                ]
            },
        }
        expected_yml = {
            'job': {
                'script': [
                    'echo hello',
                    'echo world',
                    'echo "!"',
                ]
            },
        }
        res = clean_gitlab_ci_configuration(yml)

        self.assertDictEqual(res, expected_yml)

    def test_clean_flatten_nest2(self):
        yml = {
            'job': {
                'script': [
                    [
                        [['echo i am nested']],
                        'echo hello',
                        'echo world',
                    ],
                    'echo "!"',
                ]
            },
        }
        expected_yml = {
            'job': {
                'script': [
                    'echo i am nested',
                    'echo hello',
                    'echo world',
                    'echo "!"',
                ]
            },
        }
        res = clean_gitlab_ci_configuration(yml)

        self.assertDictEqual(res, expected_yml)

    def test_clean_extends(self):
        yml = {
            'job': {'extends': '.mywrapper', 'script': ['echo hello']},
        }
        expected_yml = {
            'job': {'script': ['echo hello']},
        }
        res = clean_gitlab_ci_configuration(yml)

        self.assertDictEqual(res, expected_yml)


class TestGitlabCiDiff(unittest.TestCase):
    def test_make_diff(self):
        before = {
            'job1': {
                'script': [
                    'echo "hello"',
                    'echo "hello?"',
                    'echo "hello!"',
                ]
            },
            'job2': {
                'script': 'echo "world"',
            },
            'job3': {
                'script': 'echo "!"',
            },
            'job4': {
                'script': 'echo "?"',
            },
        }
        after = {
            'job1': {
                'script': [
                    'echo "hello"',
                    'echo "bonjour?"',
                    'echo "hello!"',
                ]
            },
            'job2_renamed': {
                'script': 'echo "world"',
            },
            'job3': {
                'script': 'echo "!"',
            },
            'job5': {
                'script': 'echo "???"',
            },
        }
        diff = GitlabCIDiff.from_contents(before, after)
        self.assertSetEqual(diff.modified, {'job1'})
        self.assertSetEqual(set(diff.modified_diffs.keys()), {'job1'})
        self.assertSetEqual(diff.removed, {'job4'})
        self.assertSetEqual(diff.added, {'job5'})
        self.assertSetEqual(diff.renamed, {('job2', 'job2_renamed')})

    def test_serialization(self):
        before = {
            'job1': {
                'script': [
                    'echo "hello"',
                    'echo "hello?"',
                    'echo "hello!"',
                ]
            },
            'job2': {
                'script': 'echo "world"',
            },
            'job3': {
                'script': 'echo "!"',
            },
            'job4': {
                'script': 'echo "?"',
            },
        }
        after = {
            'job1': {
                'script': [
                    'echo "hello"',
                    'echo "bonjour?"',
                    'echo "hello!"',
                ]
            },
            'job2_renamed': {
                'script': 'echo "world"',
            },
            'job3': {
                'script': 'echo "!"',
            },
            'job5': {
                'script': 'echo "???"',
            },
        }
        diff = MultiGitlabCIDiff.from_contents({'file': before}, {'file': after})
        dict_diff = diff.to_dict()
        diff_from_dict = MultiGitlabCIDiff.from_dict(dict_diff)

        self.assertDictEqual(diff_from_dict.before, diff.before)


class TestRetrieveAllPaths(unittest.TestCase):
    def test_all_configs(self):
        yml = {
            'stark': {'changes': ['eddard', 'catelyn', 'robb']},
            'lannister': [
                ['tywin', {'cersei': ['joffrey', 'myrcella', {'tommen': {'changes': ['casterly_rock']}}]}],
                'jaime',
                {'tyrion': {'changes': {'paths': ['hand_of_the_king']}}},
            ],
            'targaeryen': [{'daenerys': {'changes': {'compare_to': 'dragons'}}}],
        }
        paths = list(retrieve_all_paths(yml))

        expected_paths = [
            'eddard',
            'catelyn',
            'robb',
            'casterly_rock',
            'hand_of_the_king',
        ]
        self.assertListEqual(paths, expected_paths)


class TestExpandMatrixJobs(unittest.TestCase):
    def test_single(self):
        yml = {
            'job': {
                'script': 'echo hello',
                'parallel': {
                    'matrix': [
                        {
                            'VAR1': 'a',
                        },
                        {
                            'VAR1': 'b',
                        },
                    ]
                },
            }
        }
        expected_yml = {
            'job: [a]': {'script': 'echo hello', 'variables': {'VAR1': 'a'}},
            'job: [b]': {'script': 'echo hello', 'variables': {'VAR1': 'b'}},
        }

        res = expand_matrix_jobs(yml)

        self.assertDictEqual(res, expected_yml)

    def test_single2(self):
        yml = {
            'job': {
                'script': 'echo hello',
                'parallel': {
                    'matrix': [
                        # Used OrderedDict to ensure order is preserved and the name is deterministic
                        OrderedDict(
                            [
                                ('VAR1', 'a'),
                                ('VAR2', 'b'),
                            ]
                        ),
                        OrderedDict(
                            [
                                ('VAR1', 'c'),
                                ('VAR2', 'd'),
                            ]
                        ),
                    ]
                },
            }
        }
        expected_yml = {
            'job: [a, b]': {'script': 'echo hello', 'variables': {'VAR1': 'a', 'VAR2': 'b'}},
            'job: [c, d]': {'script': 'echo hello', 'variables': {'VAR1': 'c', 'VAR2': 'd'}},
        }

        res = expand_matrix_jobs(yml)

        self.assertDictEqual(res, expected_yml)

    def test_multiple(self):
        yml = {
            'job': {
                'script': 'echo hello',
                'parallel': {
                    'matrix': [
                        OrderedDict(
                            [
                                ('VAR1', ['a', 'b']),
                                ('VAR2', 'x'),
                            ]
                        )
                    ]
                },
            }
        }
        expected_yml = {
            'job: [a, x]': {'script': 'echo hello', 'variables': {'VAR1': 'a', 'VAR2': 'x'}},
            'job: [b, x]': {'script': 'echo hello', 'variables': {'VAR1': 'b', 'VAR2': 'x'}},
        }

        res = expand_matrix_jobs(yml)

        self.assertDictEqual(res, expected_yml)

    def test_multiple2(self):
        yml = {
            'job': {
                'script': 'echo hello',
                'parallel': {
                    'matrix': [
                        OrderedDict(
                            [
                                ('VAR1', ['a', 'b']),
                                ('VAR2', ['x', 'y']),
                            ]
                        )
                    ]
                },
            }
        }
        expected_yml = {
            'job: [a, x]': {'script': 'echo hello', 'variables': {'VAR1': 'a', 'VAR2': 'x'}},
            'job: [b, x]': {'script': 'echo hello', 'variables': {'VAR1': 'b', 'VAR2': 'x'}},
            'job: [a, y]': {'script': 'echo hello', 'variables': {'VAR1': 'a', 'VAR2': 'y'}},
            'job: [b, y]': {'script': 'echo hello', 'variables': {'VAR1': 'b', 'VAR2': 'y'}},
        }

        res = expand_matrix_jobs(yml)

        self.assertDictEqual(res, expected_yml)

    def test_many(self):
        yml = {
            'job': {
                'script': 'echo hello',
                'parallel': {
                    'matrix': [
                        OrderedDict(
                            [
                                ('VAR1', ['a', 'b']),
                                ('VAR2', ['x', 'y']),
                            ]
                        ),
                        OrderedDict(
                            [
                                ('VAR1', ['alpha', 'beta']),
                                ('VAR2', ['x', 'y']),
                            ]
                        ),
                    ]
                },
            }
        }
        expected_yml = {
            'job: [a, x]': {'script': 'echo hello', 'variables': {'VAR1': 'a', 'VAR2': 'x'}},
            'job: [b, x]': {'script': 'echo hello', 'variables': {'VAR1': 'b', 'VAR2': 'x'}},
            'job: [a, y]': {'script': 'echo hello', 'variables': {'VAR1': 'a', 'VAR2': 'y'}},
            'job: [b, y]': {'script': 'echo hello', 'variables': {'VAR1': 'b', 'VAR2': 'y'}},
            'job: [alpha, x]': {'script': 'echo hello', 'variables': {'VAR1': 'alpha', 'VAR2': 'x'}},
            'job: [beta, x]': {'script': 'echo hello', 'variables': {'VAR1': 'beta', 'VAR2': 'x'}},
            'job: [alpha, y]': {'script': 'echo hello', 'variables': {'VAR1': 'alpha', 'VAR2': 'y'}},
            'job: [beta, y]': {'script': 'echo hello', 'variables': {'VAR1': 'beta', 'VAR2': 'y'}},
        }

        res = expand_matrix_jobs(yml)

        self.assertDictEqual(res, expected_yml)


class TestGitlabConfigurationIsModified(unittest.TestCase):
    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_needs_one_line(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/needs_one_line.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..e9a74219ba 100644\n--- a/{file}\n+++ b/{file}\n@@ -4,7 +4,7 @@\n \n .linux_tests:\n   stage: source_test\n-  needs: ["go_deps", "go_tools_deps"]\n+  needs: ["go_deps", "go_tools_deps", "new"]\n   rules:\n     - !reference [.except_disable_unit_tests]\n     - !reference [.fast_on_dev_branch_only]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertTrue(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_reference_one_line(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/needs_one_line.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..e9a74219ba 100644\n--- a/{file}\n+++ b/{file}\n@@ -4,7 +4,7 @@\n \n .linux_tests:\n   stage: source_test\n  needs: ["go_deps", "go_tools_deps"]\n   rules:\n+     - !reference [.adding_new_reference]\n     - !reference [.except_disable_unit_tests]\n     - !reference [.fast_on_dev_branch_only]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertTrue(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_needs_removed(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/needs_one_line.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..e9a74219ba 100644\n--- a/{file}\n+++ b/{file}\n@@ -4,6 +4,6 @@\n \n .linux_tests:\n   stage: source_test\n-  needs: ["go_deps", "go_tools_deps"]\n   rules:\n     - !reference [.except_disable_unit_tests]\n     - !reference [.fast_on_dev_branch_only]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertFalse(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_artifacts_modified_and_needs_above(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/needs_one_line.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..e9a74219ba 100644\n--- a/{file}\n+++ b/{file}\n@@ -12,6 +12,6 @@\n \n  artifacts:\n    expire_in: 2 years\n-    when: always\n+    when: never\n    paths:\n      - none-shall-pass.txt'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertFalse(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_needs_multiple_lines(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/needs_several_lines.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..e9a74219ba 100644\n--- a/{file}\n+++ b/{file}\n@@ -6,7 +6,7 @@\n \n    - go_tools_deps\n    - go_go_dancer\n    - go_go_ackman\n+    - go_nagai\n   rules:\n     - !reference [.except_disable_unit_tests]\n     - !reference [.fast_on_dev_branch_only]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertTrue(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_not_a_needs_multiple_lines(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/no_needs_several_lines.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..e9a74219ba 100644\n--- a/{file}\n+++ b/{file}\n@@ -6,7 +6,7 @@\n \n    - go_tools_deps\n    - go_go_dancer\n    - go_go_ackman\n+    - go_nagai\n   rules:\n     - !reference [.except_disable_unit_tests]\n     - !reference [.fast_on_dev_branch_only]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertFalse(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_new_reference(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/needs_one_line.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..5e43218090 100644\n--- a/{file}\n+++ b/{file}\n@@ -1,4 +1,11 @@\n ---\n+.rtloader_tests:\n+  stage: source_test\n+  noods: ["go_deps"]\n+  before_script:\n+    - source /root/.bashrc && conda activate $CONDA_ENV\n+  script: ["# Skipping go tests"]\n+\n nerd_tests\n   stage: source_test\n   needs: ["go_deps"]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertFalse(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_new_reference_with_needs(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/needs_one_line.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..5e43218090 100644\n--- a/{file}\n+++ b/{file}\n@@ -1,4 +1,11 @@\n ---\n+.rtloader_tests:\n+  stage: source_test\n+  needs: ["go_deps"]\n+  before_script:\n+    - source /root/.bashrc && conda activate $CONDA_ENV\n+  script: ["# Skipping go tests"]\n+\n nerd_tests\n   stage: source_test\n   needs: ["go_deps"]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertTrue(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_new_reference_with_dependencies(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/needs_one_line.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..5e43218090 100644\n--- a/{file}\n+++ b/{file}\n@@ -1,4 +1,11 @@\n ---\n+.rtloader_tests:\n+  stage: source_test\n+  dependencies: ["go_deps"]\n+  before_script:\n+    - source /root/.bashrc && conda activate $CONDA_ENV\n+  script: ["# Skipping go tests"]\n+\n nerd_tests\n   stage: source_test\n   needs: ["go_deps"]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertTrue(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_new_job(self):
        file = "tasks/unit_tests/testdata/yaml_configurations/needs_one_line.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..5e43218090 100644\n--- a/{file}\n+++ b/{file}\n@@ -1,4 +1,11 @@\n ---\n+rtloader_tests:\n+  stage: source_test\n+  noods: ["go_deps"]\n+  before_script:\n+    - source /root/.bashrc && conda activate $CONDA_ENV\n+  script: ["# Skipping go tests"]\n+\n nerd_tests\n   stage: source_test\n   needs: ["go_deps"]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertTrue(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_ignored_file(self):
        file = "tasks/unit_tests/testdata/d.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..5e43218090 100644\n--- a/{file}\n+++ b/{file}\n@@ -1,4 +1,11 @@\n ---\n+rtloader_tests:\n+  stage: source_test\n+  needs: ["go_deps"]\n+  before_script:\n+    - source /root/.bashrc && conda activate $CONDA_ENV\n+  script: ["# Skipping go tests"]\n+\n nerd_tests\n   stage: source_test\n   needs: ["go_deps"]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertFalse(gitlab_configuration_is_modified(c))

    @patch("tasks.libs.ciproviders.gitlab_api.get_current_branch", new=MagicMock(return_value="main"))
    def test_two_modified_files(self):
        file = "tasks/unit_tests/testdata/d.yml"
        yaml = "tasks/unit_tests/testdata/yaml_configurations/needs_one_line.yml"
        diff = f'diff --git a/{file} b/{file}\nindex 561eb1a201..5e43218090 100644\n--- a/{file}\n+++ b/{file}\n@@ -1,4 +1,11 @@\n ---\n+rtloader_tests:\n+  stage: source_test\n+  needs: ["go_deps"]\n+  before_script:\n+    - source /root/.bashrc && conda activate $CONDA_ENV\n+  script: ["# Skipping go tests"]\n+\n nerd_tests\n   stage: source_test\n   needs: ["go_deps"]\ndiff --git a/{yaml} b/{yaml}\nindex 561eb1a201..5e43218090 100644\n--- a/{yaml}\n+++ b/{yaml}\n@@ -1,4 +1,11 @@\n ---\n+rtloader_tests:\n+  stage: source_test\n+  noods: ["go_deps"]\n+  before_script:\n+    - source /root/.bashrc && conda activate $CONDA_ENV\n+  script: ["# Skipping go tests"]\n+\n nerd_tests\n   stage: source_test\n   needs: ["go_deps"]'
        c = MockContext(run={"git diff HEAD^1..HEAD": Result(diff)})
        self.assertTrue(gitlab_configuration_is_modified(c))


class TestFilterVariables(unittest.TestCase):
    def test_no_images(self):
        variables = {
            'CI_IMAGE_AGENT': 'tintin',
            'CI_IMAGE_AGENT_SUFFIX': '',
            'CI_IMAGE_AGENT_WIN': 'milou',
            'CI_IMAGE_AGENT_WIN_SUFFIX': '',
            'OTHER_VARIABLE_SUFFIX': '',
            'OTHER_VARIABLE': 'lampion',
        }
        self.assertEqual(list(find_buildimages(variables)), ['CI_IMAGE_AGENT'])

    def test_no_windows(self):
        variables = {
            'CI_IMAGE_AGENT': 'tintin',
            'CI_IMAGE_AGENT_SUFFIX': '',
            'CI_IMAGE_AGENT_WIN': 'milou',
            'CI_IMAGE_AGENT_WIN_SUFFIX': '',
            'OTHER_VARIABLE_SUFFIX': '',
            'OTHER_VARIABLE': 'lampion',
        }
        self.assertEqual(list(find_buildimages(variables, windows=True)), ['CI_IMAGE_AGENT', 'CI_IMAGE_AGENT_WIN'])

    def test_one_image(self):
        variables = {
            'DATADOG_AGENT_BUILDIMAGES_SUFFIX': '',
            'DATADOG_AGENT_BUILDIMAGES': 'haddock',
            'CI_IMAGE_AGENT': 'tintin',
            'CI_IMAGE_AGENT_SUFFIX': '',
            'CI_IMAGE_OWNER': 'tournesol',
            'CI_IMAGE_OWNER_SUFFIX': '',
            'OTHER_VARIABLE_SUFFIX': '',
            'OTHER_VARIABLE': 'lampion',
        }
        self.assertEqual(list(find_buildimages(variables, "agent", "CI_IMAGE")), ['CI_IMAGE_AGENT'])
        self.assertEqual(list(find_buildimages(variables, "AGENT", "CI_IMAGE")), ['CI_IMAGE_AGENT'])

    def test_multi_match(self):
        variables = {
            'DATADOG_AGENT_BUILDIMAGES_SUFFIX': '',
            'DATADOG_AGENT_BUILDIMAGES': 'haddock',
            'CI_IMAGE_AGENT': 'tintin',
            'CI_IMAGE_AGENT_SUFFIX': '',
            'CI_IMAGE_AGENT_42': 'tournesol',
            'CI_IMAGE_AGENT_42_SUFFIX': '',
        }
        self.assertEqual(
            list(find_buildimages(variables, "agent", "CI_IMAGE")), ['CI_IMAGE_AGENT', 'CI_IMAGE_AGENT_42']
        )
        self.assertEqual(
            list(find_buildimages(variables, "AGENT", "CI_IMAGE")), ['CI_IMAGE_AGENT', 'CI_IMAGE_AGENT_42']
        )

    def test_all_images(self):
        variables = {
            'DATADOG_AGENT_BUILDIMAGES_SUFFIX': '',
            'DATADOG_AGENT_BUILDIMAGES': 'haddock',
            'CI_IMAGE_AGENT': 'tintin',
            'CI_IMAGE_AGENT_SUFFIX': '',
            'CI_IMAGE_AGENT_42': 'tournesol',
            'CI_IMAGE_AGENT_42_SUFFIX': '',
            'CI_IMAGE_OWNER': 'tapioca',
            'CI_IMAGE_OWNER_SUFFIX': '',
        }
        self.assertEqual(
            list(find_buildimages(variables, "", "CI_IMAGE")), ['CI_IMAGE_AGENT', 'CI_IMAGE_AGENT_42', 'CI_IMAGE_OWNER']
        )
        self.assertEqual(
            list(find_buildimages(variables, "", "CI_IMAGE")), ['CI_IMAGE_AGENT', 'CI_IMAGE_AGENT_42', 'CI_IMAGE_OWNER']
        )


class TestModifyContent(unittest.TestCase):
    gitlab_ci = None

    def setUp(self) -> None:
        with open("tasks/unit_tests/testdata/variables.yml") as gl:
            self.gitlab_ci = gl.readlines()
        return super().setUp()

    def test_all_buildimages(self):
        prefix = 'DATADOG_AGENT_'
        images = [
            'DATADOG_AGENT_BUILDIMAGES',
            'DATADOG_AGENT_WINBUILDIMAGES',
            'DATADOG_AGENT_ARMBUILDIMAGES',
            'DATADOG_AGENT_SYSPROBE_BUILDIMAGES',
            'DATADOG_AGENT_BTF_GEN_BUILDIMAGES',
        ]
        modified = update_image_tag(self.gitlab_ci, "1mageV3rsi0n", images)
        yaml.SafeLoader.add_constructor(ReferenceTag.yaml_tag, ReferenceTag.from_yaml)
        config = yaml.safe_load("".join(modified))
        self.assertEqual(
            0, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "_test_only")
        )
        self.assertEqual(
            0, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "1mageV3rsi0n")
        )

    def test_one_buildimage(self):
        prefix = 'DATADOG_AGENT_'
        images = ['DATADOG_AGENT_BTF_GEN_BUILDIMAGES']
        modified = update_image_tag(self.gitlab_ci, "1mageV3rsi0n", images)
        yaml.SafeLoader.add_constructor(ReferenceTag.yaml_tag, ReferenceTag.from_yaml)
        config = yaml.safe_load("".join(modified))
        self.assertEqual(
            0, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "_test_only")
        )
        self.assertEqual(
            0, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "1mageV3rsi0n")
        )

    def test_one_image(self):
        prefix = "CI_IMAGE_"
        images = ['CI_IMAGE_DEB_X64']
        modified = update_image_tag(self.gitlab_ci, "1mageV3rsi0n", images)
        yaml.SafeLoader.add_constructor(ReferenceTag.yaml_tag, ReferenceTag.from_yaml)
        config = yaml.safe_load("".join(modified))
        self.assertEqual(
            1, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "_test_only")
        )
        self.assertEqual(
            1, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "1mageV3rsi0n")
        )

    def test_several_images(self):
        prefix = "CI_IMAGE_"
        images = ['CI_IMAGE_DEB_X64', 'CI_IMAGE_RPM_ARMHF']
        modified = update_image_tag(self.gitlab_ci, "1mageV3rsi0n", images)
        yaml.SafeLoader.add_constructor(ReferenceTag.yaml_tag, ReferenceTag.from_yaml)
        config = yaml.safe_load("".join(modified))
        self.assertEqual(
            2, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "_test_only")
        )
        self.assertEqual(
            2, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "1mageV3rsi0n")
        )

    def test_multimatch(self):
        prefix = "CI_IMAGE_"
        images = ['X64']
        modified = update_image_tag(self.gitlab_ci, "1mageV3rsi0n", images)
        yaml.SafeLoader.add_constructor(ReferenceTag.yaml_tag, ReferenceTag.from_yaml)
        config = yaml.safe_load("".join(modified))
        self.assertEqual(
            6, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "_test_only")
        )
        self.assertEqual(
            6, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "1mageV3rsi0n")
        )

    def test_update_no_test(self):
        prefix = "CI_IMAGE_"
        images = [
            'GITLAB_AGENT_DEPLOY',
            'CI_IMAGE_BTF_GEN',
            'DEB',
            'DD_AGENT_TESTING',
            'DOCKER',
            'GLIBC',
            'SYSTEM_PROBE',
            'RPM',
            'WIN',
        ]
        modified = update_image_tag(self.gitlab_ci, "1mageV3rsi0n", images, test=False)
        yaml.SafeLoader.add_constructor(ReferenceTag.yaml_tag, ReferenceTag.from_yaml)
        config = yaml.safe_load("".join(modified))
        self.assertEqual(
            0, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "_test_only")
        )
        self.assertEqual(
            14, sum(1 for k, v in config["variables"].items() if k.startswith(prefix) and v == "1mageV3rsi0n")
        )


class TestUpdateGitlabConfig(unittest.TestCase):
    def test_old_images(self):
        self.assertEqual(
            len(
                update_gitlab_config(
                    "tasks/unit_tests/testdata/variables.yml",
                    tag="gru",
                    images="",
                    test=False,
                    update=False,
                    windows=True,
                )
            ),
            14,
        )

    def test_multi_update(self):
        self.assertEqual(
            len(
                update_gitlab_config(
                    "tasks/unit_tests/testdata/variables.yml", tag="gru", images="deb,rpm", test=False, update=False
                )
            ),
            6,
        )


class TestGetGitlabToken(unittest.TestCase):
    def _mock_bti_call(self, mock_session_cls):
        """Wires a fake `requests.Session` and returns the mock `.get` call for inspection."""
        mock_response = MagicMock(ok=True)
        mock_response.json.return_value = {'token': 'fake-token'}
        mock_session = mock_session_cls.return_value
        mock_session.get.return_value = mock_response
        return mock_session.get

    @patch.dict('os.environ', {'GITLAB_TOKEN': 'legacy-token'})
    @patch('tasks.libs.ciproviders.gitlab_api.running_in_ci', return_value=True)
    @patch('tasks.libs.ciproviders.gitlab_api.requests.Session')
    @patch('tasks.libs.ciproviders.gitlab_api.datadog_infra_token', return_value='Bearer faketoken')
    @patch('tasks.libs.ciproviders.gitlab_api.is_enabled', return_value=False)
    def test_ci_does_not_depend_on_feature_flag(
        self, mock_is_enabled, mock_infra_token, mock_session_cls, _mock_running_in_ci
    ):
        mock_get = self._mock_bti_call(mock_session_cls)
        ctx = MagicMock()

        self.assertEqual(get_gitlab_token(ctx), 'fake-token')

        mock_is_enabled.assert_not_called()
        ctx.run.assert_not_called()
        mock_infra_token.assert_called_once_with(ctx, audience='sdm')
        mock_get.assert_called_once()

    @patch('tasks.libs.ciproviders.gitlab_api.running_in_ci', return_value=True)
    @patch('tasks.libs.ciproviders.gitlab_api.requests.Session')
    @patch('tasks.libs.ciproviders.gitlab_api.datadog_infra_token', return_value='Bearer faketoken')
    def test_ci_token_request_failure_does_not_fall_back(
        self, _mock_infra_token, mock_session_cls, _mock_running_in_ci
    ):
        self._mock_bti_call(mock_session_cls)
        response = mock_session_cls.return_value.get.return_value
        response.ok = False
        response.status_code = 403
        response.text = 'Forbidden'
        ctx = MagicMock()

        with self.assertRaisesRegex(RuntimeError, 'Failed to retrieve Gitlab token, request failed with code 403'):
            get_gitlab_token(ctx)

        ctx.run.assert_not_called()

    @patch.dict('os.environ', {'GITLAB_TOKEN': 'local-token'})
    @patch('tasks.libs.ciproviders.gitlab_api.running_in_ci', return_value=False)
    @patch('tasks.libs.ciproviders.gitlab_api.is_enabled', return_value=False)
    @patch('tasks.libs.ciproviders.gitlab_api.requests.Session')
    def test_local_token_override_is_preserved(self, mock_session_cls, _mock_is_enabled, _mock_running_in_ci):
        self.assertEqual(get_gitlab_token(MockContext()), 'local-token')
        mock_session_cls.assert_not_called()

    @patch('tasks.libs.ciproviders.gitlab_api.requests.Session')
    @patch('tasks.libs.ciproviders.gitlab_api.datadog_infra_token', return_value='Bearer faketoken')
    @patch('tasks.libs.ciproviders.gitlab_api.is_enabled', return_value=True)
    def test_default_repo(self, _mock_is_enabled, _mock_infra_token, mock_session_cls):
        mock_get = self._mock_bti_call(mock_session_cls)

        get_gitlab_token(MockContext())

        query = parse_qs(urlparse(mock_get.call_args.args[0]).query)
        self.assertEqual(query['owner'], ['DataDog'])
        self.assertEqual(query['repository'], ['datadog-agent'])

    @patch('tasks.libs.ciproviders.gitlab_api.requests.Session')
    @patch('tasks.libs.ciproviders.gitlab_api.datadog_infra_token', return_value='Bearer faketoken')
    @patch('tasks.libs.ciproviders.gitlab_api.is_enabled', return_value=True)
    def test_cross_org_repo(self, _mock_is_enabled, _mock_infra_token, mock_session_cls):
        mock_get = self._mock_bti_call(mock_session_cls)

        get_gitlab_token(MockContext(), repo='ddoghq/images')

        query = parse_qs(urlparse(mock_get.call_args.args[0]).query)
        self.assertEqual(query['owner'], ['ddoghq'])
        self.assertEqual(query['repository'], ['images'])

    @patch('tasks.libs.ciproviders.gitlab_api.requests.Session')
    @patch('tasks.libs.ciproviders.gitlab_api.datadog_infra_token', return_value='Bearer faketoken')
    @patch('tasks.libs.ciproviders.gitlab_api.is_enabled', return_value=True)
    def test_datadog_org_repo(self, _mock_is_enabled, _mock_infra_token, mock_session_cls):
        mock_get = self._mock_bti_call(mock_session_cls)

        get_gitlab_token(MockContext(), repo='DataDog/codescanning')

        query = parse_qs(urlparse(mock_get.call_args.args[0]).query)
        self.assertEqual(query['owner'], ['DataDog'])
        self.assertEqual(query['repository'], ['codescanning'])

    @patch('tasks.libs.ciproviders.gitlab_api.is_enabled', return_value=True)
    def test_bare_repo_name_raises(self, _mock_is_enabled):
        with self.assertRaises(Exit):
            get_gitlab_token(MockContext(), repo='images')
