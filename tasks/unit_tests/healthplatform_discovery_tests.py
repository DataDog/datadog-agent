import contextlib
import copy
import io
import json
import tempfile
import unittest
from pathlib import Path, PureWindowsPath
from unittest.mock import patch

from invoke import Context
from invoke.exceptions import Exit

from tasks.healthplatform import classify
from tasks.libs.healthplatform.discovery import (
    DiscoveryError,
    SourceIndex,
    _identities,
    _source_files,
    classify_repository,
    discover,
    parse_sources,
)

ROOT = Path(__file__).resolve().parents[2]


class TestRepositoryDiscovery(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.files = parse_sources(ROOT, _source_files(ROOT))
        cls.records = discover(SourceIndex(cls.files))
        cls.by_type = {r["identity"]["type"]: r for r in cls.records if r["identity"]["type"]}

    def query(self, **kwargs):
        with patch("tasks.libs.healthplatform.discovery.parse_sources", return_value=self.files):
            return classify_repository(ROOT, **kwargs)

    def test_docker_is_scheduler_health_check_with_full_runner_chain(self):
        record = self.by_type["docker_socket_permission"]
        self.assertEqual(record["mechanism"], "health_check")
        self.assertEqual(record["triggers"], ["scheduler"])
        symbols = {e["symbol"] for e in record["evidence"]}
        self.assertTrue(
            {
                "NewComponent",
                "Registry.RegisterModule",
                "Bundle",
                "Module",
                "newModules",
                "Provides",
                "bootstrapBuiltInHealthChecks",
                "scheduler.Schedule",
                "scheduler.tick",
                "runner.Run",
                "runner.toProto",
                "healthPlatformImpl.ReportIssue",
            }
            <= symbols
        )
        self.assertTrue(any(c["expression"] == "linux || windows" for c in record["build_constraints"]))
        self.assertTrue(record["identity"]["scope"])
        self.assertTrue(record["paths"][0]["resolution"])
        self.assertTrue(
            any(
                e["file"] == "comp/healthplatform/issueregistry/impl/registry.go" and e["symbol"] == "NewComponent"
                for e in record["evidence"]
            )
        )

    def test_shared_docker_check_preserves_second_identity(self):
        record = self.by_type["docker_socket_unavailable"]
        self.assertEqual(record["mechanism"], "health_check")
        self.assertEqual(record["identity"]["name"], "Docker Socket Unavailable")
        self.assertTrue(
            any(e["symbol"] == "DockerSocketUnavailableIssue.BuildIssue" for e in record["paths"][0]["payload_builder"])
        )
        self.assertFalse(
            any(e["symbol"] == "DockerPermissionIssue.BuildIssue" for e in record["paths"][0]["payload_builder"])
        )

    def test_admission_module_with_nil_callbacks_is_component_timer(self):
        record = self.by_type["admission_controller_unreachable"]
        self.assertEqual(record["mechanism"], "component_invoke")
        self.assertEqual(record["triggers"], ["component_event_timer"])
        self.assertTrue(any(e["symbol"] == "Probe.Run" for e in record["evidence"]))
        keys = {key for p in record["paths"] for gate in p["config_gates"] for key in gate["keys"]}
        self.assertIn("admission_controller.probe.enabled", keys)
        self.assertIn("health_platform.enabled", keys)
        self.assertTrue(any("kubeapiserver" in c["expression"] for c in record["build_constraints"]))

    def test_no_module_direct_reporter_and_default_package_alias(self):
        record = self.by_type["autodiscovery_template_resolution_error"]
        self.assertEqual(record["mechanism"], "component_invoke")
        self.assertTrue(
            any(e["symbol"] == "ADTemplateIssue.BuildIssue" for p in record["paths"] for e in p["payload_builder"])
        )
        self.assertTrue(any(e["file"] == "comp/core/autodiscovery/impl/configmgr.go" for e in record["evidence"]))

    def test_gpu_path_returns_distinct_collector_issues_and_injection(self):
        result = self.query(path="pkg/collector/corechecks/gpu/gpu.go")
        self.assertEqual(result["status"], "ambiguous")
        self.assertEqual(
            {r["identity"]["type"] for r in result["candidates"]},
            {"gpu_environment_issue", "gpu_system-probe_data_unavailable", "gpu_dra_cdi_specs_unavailable"},
        )
        for record in result["candidates"]:
            self.assertEqual(record["mechanism"], "component_invoke")
            self.assertEqual(record["triggers"], ["collector_exec"])
            self.assertTrue({"Check.SetIssueReporter", "NewCheckWrapper"} <= {e["symbol"] for e in record["evidence"]})

    def test_dogstatsd_dynamic_library_selection_returns_competing_identities(self):
        result = self.query(path="comp/aggregator/dogstatsdclientdropdetector/impl")
        self.assertEqual(len(result["candidates"]), 3)
        self.assertTrue(all(r["mechanism"] == "component_invoke" for r in result["candidates"]))
        self.assertTrue(all(r["triggers"] == ["component_event_timer", "startup"] for r in result["candidates"]))
        for record in result["candidates"]:
            for path in record["paths"]:
                reporters = {e["symbol"] for e in path["report"]}
                expected = "startup" if "component.reportRestoredIssue" in reporters else "component_event_timer"
                self.assertEqual(path["trigger"], expected)

    def test_gpu_identity_fields_do_not_reference_sibling_constants(self):
        expected = {
            "gpu_environment_issue": "Check.syncNvmlHealthIssue",
            "gpu_system-probe_data_unavailable": "Check.syncSysprobeDataHealthIssue",
            "gpu_dra_cdi_specs_unavailable": "Check.syncDRACDIHealthIssue",
        }
        for identity, reporter in expected.items():
            record = self.by_type[identity]
            self.assertEqual({e["symbol"] for p in record["paths"] for e in p["report"]}, {reporter})
            own_predicates = [e for p in record["paths"] for e in p["detection"] if e["symbol"] in expected.values()]
            self.assertTrue(own_predicates)
            self.assertTrue(all(e["symbol"] == reporter for e in own_predicates))
            self.assertTrue(all(s["evidence"]["symbol"] == reporter for s in record["identity"]["scope"]))

    def test_package_keys_are_platform_independent(self):
        files = [f for f in self.files if f["file"].startswith("comp/healthplatform/issues/docker/")]
        with patch("tasks.libs.healthplatform.discovery.Path", PureWindowsPath):
            identities = _identities(SourceIndex(copy.deepcopy(files)))
        self.assertEqual({key[1] for key in identities}, {"docker_socket_permission", "docker_socket_unavailable"})

    def test_noop_callback_does_not_claim_any_named_identity(self):
        files = [f for f in self.files if f["file"] != "comp/healthplatform/issues/docker/check.go"]
        records = discover(SourceIndex(copy.deepcopy(files)))
        docker = [r for r in records if r["identity"]["package"] == "comp/healthplatform/issues/docker"]
        self.assertTrue(all(r["mechanism"] == "unknown" for r in docker))
        self.assertTrue(all(not r["paths"] for r in docker if r["identity"]["name"]))
        self.assertTrue(any(r["identity"]["name"] is None and r["paths"] for r in docker))

    def test_shared_check_predicates_and_scopes_follow_each_emission(self):
        for suffix, included, excluded in (
            ("permission", "permissionSockets", "unavailableSockets"),
            ("unavailable", "unavailableSockets", "permissionSockets"),
        ):
            record = self.by_type["docker_socket_" + suffix]
            predicates = [e.get("expression", "") for p in record["paths"] for e in p["detection"]]
            self.assertIn(f"len({included}) > 0", predicates)
            self.assertNotIn(f"len({excluded}) > 0", predicates)
            scopes = [s["expression"] for s in record["identity"]["scope"]]
            expected = "PermissionIssueID" if suffix == "permission" else "SocketUnavailableIssueID"
            forbidden = "SocketUnavailableIssueID" if suffix == "permission" else "PermissionIssueID"
            self.assertTrue(any(expected in scope for scope in scopes))
            self.assertFalse(any(forbidden in scope for scope in scopes))

    def test_resolution_is_bound_to_identity_and_runner_lifecycle(self):
        dra = self.by_type["gpu_dra_cdi_specs_unavailable"]
        symbols = {e["symbol"] for p in dra["paths"] for e in p["resolution"]}
        self.assertIn("Check.resolveIssuesByName", symbols)
        self.assertNotIn("Check.resolveNvmlIssues", symbols)
        self.assertNotIn("Check.syncSysprobeDataHealthIssue", symbols)
        sysprobe = self.by_type["gpu_system-probe_data_unavailable"]
        source = (ROOT / "pkg/collector/corechecks/gpu/gpu.go").read_text().splitlines()
        recovery = next(i for i, line in enumerate(source, 1) if "ResolveIssue(currentID)" in line)
        self.assertIn(
            ("Check.syncSysprobeDataHealthIssue", recovery),
            {(e["symbol"], e["line"]) for p in sysprobe["paths"] for e in p["resolution"]},
        )
        periodic = self.by_type["docker_socket_permission"]
        self.assertTrue(
            all(e["file"].endswith("scheduler/impl/scheduler.go") for p in periodic["paths"] for e in p["resolution"])
        )
        startup = self.by_type["invalid_config"]
        self.assertTrue(
            all(e["file"] == "comp/healthplatform/bundle.go" for p in startup["paths"] for e in p["resolution"])
        )

    def test_unrelated_configuration_is_not_reported_as_a_gate(self):
        python = next(r for r in self.records if "python_cgo" in r["transports"])
        keys = {key for p in python["paths"] for gate in p["config_gates"] for key in gate["keys"]}
        self.assertEqual(keys, {"health_platform.enabled"})
        admission = self.by_type["admission_controller_unreachable"]
        keys = {key for p in admission["paths"] for gate in p["config_gates"] for key in gate["keys"]}
        self.assertNotIn("run_path", keys)
        self.assertFalse(any("certificate" in key for key in keys))

    def test_absent_identity_does_not_match_none_and_root_path_selects_all(self):
        self.assertEqual(self.query(issue="none")["status"], "unknown")
        self.assertEqual(self.query(issue="None")["candidates"], [])
        result = self.query(path=".")
        self.assertEqual(result["status"], "ambiguous")
        self.assertEqual(len(result["candidates"]), len(self.records))

    def test_startup_closure_and_config_gate(self):
        record = self.by_type["invalid_config"]
        self.assertEqual(record["mechanism"], "health_check")
        self.assertEqual(record["triggers"], ["startup"])
        self.assertTrue(
            any(
                "health_platform.invalidconfig_check.enabled" in g["keys"]
                for p in record["paths"]
                for g in p["config_gates"]
            )
        )
        conditional = self.by_type["read-only_filesystem_error"]
        self.assertEqual(conditional["mechanism"], "health_check")
        self.assertTrue(
            any(
                "Conditional fx group registration" in text and "!env.IsContainerized()" in text
                for text in conditional["unresolved"]
            )
        )
        guards = [
            (field, e.get("expression"))
            for p in conditional["paths"]
            for field in ("detection", "registration")
            for e in p[field]
        ]
        self.assertIn(("registration", "!env.IsContainerized()"), guards)
        self.assertNotIn(("detection", "!env.IsContainerized()"), guards)

    def test_config_builders_assign_identity_after_shared_payload_construction(self):
        for package, issue_type, builder in (
            ('invalidconfig', 'invalid_config', 'InvalidConfigIssue.BuildIssue'),
            ('invalidsysprobeconfig', 'invalid_system-probe_config', 'InvalidSysprobeConfigIssue.BuildIssue'),
        ):
            with self.subTest(package=package):
                result = self.query(path=f'comp/healthplatform/issues/{package}/issue.go')
                self.assertEqual(result['status'], 'matched')
                self.assertEqual([r['identity']['type'] for r in result['candidates']], [issue_type])
                record = result['candidates'][0]
                self.assertEqual(record['mechanism'], 'health_check')
                self.assertTrue(any(e['symbol'] == builder for p in record['paths'] for e in p['payload_builder']))

    def test_config_checks_do_not_infer_an_identity_from_empty_slice_allocations(self):
        for package, issue_type in (
            ('invalidconfig', 'invalid_config'),
            ('invalidsysprobeconfig', 'invalid_system-probe_config'),
        ):
            with self.subTest(package=package):
                result = self.query(path=f'comp/healthplatform/issues/{package}/check.go')
                self.assertEqual(result['status'], 'matched')
                self.assertEqual([r['identity']['type'] for r in result['candidates']], [issue_type])
                self.assertFalse(
                    any(
                        'make([]runnerdef.IssueReport' in text for r in result['candidates'] for text in r['unresolved']
                    )
                )

    def test_python_transport_has_bridge_evidence_without_guessing_producer(self):
        result = self.query(path="pkg/collector/python/datadog_agent.go")
        record = result["candidates"][0]
        self.assertEqual(record["mechanism"], "unknown")
        self.assertEqual(record["transports"], ["python_cgo"])
        self.assertEqual(record["triggers"], ["external"])
        self.assertIsNone(record["identity"]["type"])
        self.assertTrue(any(e["file"].startswith("rtloader/") for e in record["evidence"]))
        self.assertTrue(any(e["file"] == "pkg/collector/python/init.go" for e in record["evidence"]))

    def test_grpc_transport_does_not_claim_remote_detection(self):
        result = self.query(path="comp/api/grpcserver/impl-agent/server.go")
        record = result["candidates"][0]
        self.assertEqual(record["mechanism"], "unknown")
        self.assertEqual(record["transports"], ["remote_grpc"])
        self.assertEqual(record["paths"][0]["detection"], [])
        self.assertTrue(record["paths"][0]["report"])

    def test_exact_identity_substring_and_missing_queries(self):
        self.assertEqual(self.query(issue="docker_socket_permission")["status"], "matched")
        self.assertEqual(self.query(issue="Docker Socket")["status"], "ambiguous")
        self.assertEqual(self.query(issue="nothing-matches-this-identity")["status"], "unknown")
        self.assertEqual(
            self.query(issue="docker_socket_permission", path="pkg/collector/corechecks/gpu/gpu.go")["status"],
            "unknown",
        )

    def test_versioned_json_stdout_is_pure(self):
        result = self.query(issue="docker_socket_permission")
        output = io.StringIO()
        with patch("tasks.healthplatform.classify_repository", return_value=result), contextlib.redirect_stdout(output):
            classify.body(Context(), issue="docker_socket_permission", format="json")
        decoded = json.loads(output.getvalue())
        self.assertEqual(decoded["schema_version"], 1)
        self.assertFalse(decoded["build"]["constraints_evaluated"])
        self.assertEqual(decoded["build"]["mode"], "all_source_variants")
        for record in decoded["candidates"]:
            for evidence in record["evidence"]:
                self.assertEqual(evidence["reference"], f"{evidence['file']}:{evidence['symbol']}:{evidence['line']}")


FIXTURE = '''//go:build linux
package renamed
import (
    hp "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
    run "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
    payload "github.com/DataDog/agent-payload/v5/healthplatform"
)
const IssueName = "Fixture Issue"
const IssueType = "fixture_issue"
const IssueID = "fixture-issue"
const identityAlias = IssueName
const OtherIssueName = "Other Issue"
const OtherIssueType = "other_issue"
const OtherIssueID = "other-issue"
type Template struct{}
func NewTemplate() *Template { return &Template{} }
func (t *Template) BuildIssue() *payload.Issue {
    return &payload.Issue{IssueName: identityAlias, IssueType: IssueType}
}
func build() *payload.Issue { return NewTemplate().BuildIssue() }
func Report(h hp.Component) {
    issue := build()
    issue.Id = IssueID + ":instance"
    emit := h.ReportIssue
    emit(issue)
}
func Detect() ([]run.IssueReport, error) {
    return []run.IssueReport{{IssueName: IssueName, IssueID: IssueID}}, nil
}
func RunNow(r run.Component) { callback := Detect; r.Run("fixture", callback) }
func Dynamic(h hp.Component, builder func() *payload.Issue) {
    _ = IssueName
    h.ReportIssue(builder())
}
func Forward(h hp.Component, issue *payload.Issue) { h.ReportIssue(issue) }
func Indirect(h hp.Component) { Forward(h, build()) }
type Unrelated struct{}
func (u *Unrelated) ReportIssue(any) {}
func UnrelatedReport(u *Unrelated) { u.ReportIssue(OtherIssueName) }
// h.ReportIssue(&payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType})
'''


class TestSyntaxDiscovery(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="healthplatform-fixture-")
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.directory = self.root / "comp/healthplatform/issues/different-directory-name"
        self.directory.mkdir(parents=True)

    def parse(self, content):
        path = self.directory / "issue.go"
        path.write_text(content, encoding="utf-8")
        return SourceIndex(parse_sources(self.root, [path]))

    def test_aliases_helpers_direct_runner_and_mixed_mechanisms(self):
        records = discover(self.parse(FIXTURE))
        record = next(r for r in records if r["identity"]["type"] == "fixture_issue")
        self.assertEqual(record["mechanism"], "mixed")
        self.assertEqual({p["mechanism"] for p in record["paths"]}, {"health_check", "component_invoke"})
        reports = {e["symbol"] for p in record["paths"] for e in p["report"]}
        self.assertEqual(reports, {"Report", "RunNow", "Forward"})
        self.assertTrue(
            any(e["symbol"] == "Template.BuildIssue" for p in record["paths"] for e in p["payload_builder"])
        )

    def test_unrelated_method_and_comments_do_not_create_reporting_paths(self):
        records = discover(self.parse(FIXTURE))
        other = next(r for r in records if r["identity"]["type"] == "other_issue")
        self.assertEqual(other["mechanism"], "unknown")
        self.assertEqual(other["paths"], [])
        self.assertFalse(
            any(e["symbol"] == "UnrelatedReport" for r in records for p in r["paths"] for e in p["report"])
        )

    def test_dynamic_builder_dispatch_is_explicitly_unknown(self):
        records = discover(self.parse(FIXTURE))
        dynamic = next(r for r in records if any(e["symbol"] == "Dynamic" for p in r["paths"] for e in p["report"]))
        self.assertEqual(dynamic["mechanism"], "unknown")
        self.assertIsNone(dynamic["identity"]["name"])
        self.assertTrue(any("dispatch" in text for text in dynamic["unresolved"]))

    def test_unknown_builtin_callback_does_not_guess(self):
        source = (
            FIXTURE
            + '''
type Module struct { callback run.HealthCheckFunc }
func (m *Module) BuiltInPeriodicHealthCheck() *run.BuiltInPeriodicHealthCheck {
    return &run.BuiltInPeriodicHealthCheck{BuiltInHealthCheck: run.BuiltInHealthCheck{Fn: m.callback}}
}
'''
        )
        records = discover(self.parse(source))
        record = next(r for r in records if r["identity"]["type"] == "other_issue")
        self.assertEqual(record["mechanism"], "unknown")
        self.assertEqual(record["paths"], [])
        self.assertTrue(
            any(
                "callback dispatch" in text
                for r in records
                if r["identity"]["type"] is None
                for text in r["unresolved"]
            )
        )

    def test_builtin_requires_fx_group_registration_and_bundle_wiring(self):
        source = '''package renamed
import (
    compdef "github.com/DataDog/datadog-agent/comp/def"
    issues "github.com/DataDog/datadog-agent/comp/healthplatform/issues"
    run "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
    fx "github.com/DataDog/datadog-agent/pkg/util/fxutil"
)
const IssueName = "Fixture Issue"
const IssueType = "fixture_issue"
const IssueID = "fixture-issue"
type issueModule struct{}
type otherModule struct{}
type Provides struct {
    compdef.Out
    Module issues.Module `group:"healthplatform_issue"`
}
func Module() fx.Module { return fx.Component(fx.ProvideComponentConstructor(newModule)) }
func newModule() Provides { return provideModule() }
func provideModule() Provides { return Provides{Module: &issueModule{}} }
func (m *issueModule) BuiltInStartupHealthCheck() *run.BuiltInHealthCheck {
    return &run.BuiltInHealthCheck{Source: "fixture", Fn: Detect}
}
func Detect() ([]run.IssueReport, error) {
    return []run.IssueReport{{IssueName: IssueName, IssueID: IssueID}}, nil
}
'''
        bundle = '''package healthplatform
import (
    registered "github.com/DataDog/datadog-agent/comp/healthplatform/issues/different-directory-name"
    "github.com/DataDog/datadog-agent/pkg/util/fxutil"
)
func Bundle() fxutil.BundleOptions { return fxutil.Bundle(registered.Module()) }
'''
        for label, module_source, bundle_source, expected in (
            ('registered', source, bundle, 'health_check'),
            ('untagged', source.replace('`group:"healthplatform_issue"`', ''), bundle, 'unknown'),
            ('wrong group', source.replace('group:"healthplatform_issue"', 'group:"other"'), bundle, 'unknown'),
            ('unwired', source, bundle.replace('registered.Module()', ''), 'unknown'),
            ('blank import', source, bundle.replace('registered "', '_ "'), 'unknown'),
            ('wrong module type', source.replace('&issueModule{}', '&otherModule{}'), bundle, 'unknown'),
        ):
            with self.subTest(label=label):
                module_path = self.directory / 'module.go'
                module_path.write_text(module_source, encoding='utf-8')
                bundle_path = self.root / 'comp/healthplatform/bundle.go'
                bundle_path.write_text(bundle_source, encoding='utf-8')
                records = discover(SourceIndex(parse_sources(self.root, [module_path, bundle_path])))
                record = next(r for r in records if r['identity']['type'] == 'fixture_issue')
                self.assertEqual(record['mechanism'], expected)
                message = (
                    'Built-in callback found, but fx group registration and bundle wiring were not both established'
                )
                self.assertEqual(message in record['unresolved'], expected == 'unknown')
                if expected == 'health_check':
                    symbols = {e['symbol'] for p in record['paths'] for e in p['registration']}
                    self.assertTrue({'Module', 'newModule', 'provideModule', 'Provides'} <= symbols)

    def test_distinct_calls_in_one_function_keep_distinct_mechanisms(self):
        source = (
            FIXTURE
            + '''
func Both(h hp.Component, r run.Component) {
    h.ReportIssue(&payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType, Id: OtherIssueID})
    r.Run("fixture", Detect)
}
'''
        )
        records = discover(self.parse(source))
        calls = {
            r["identity"]["type"]: [p for p in r["paths"] if any(e["symbol"] == "Both" for e in p["report"])]
            for r in records
            if r["identity"]["type"]
        }
        self.assertTrue(calls["fixture_issue"])
        self.assertTrue(calls["other_issue"])
        self.assertTrue(all(p["mechanism"] == "health_check" and len(p["report"]) == 1 for p in calls["fixture_issue"]))
        self.assertTrue(
            all(p["mechanism"] == "component_invoke" and len(p["report"]) == 1 for p in calls["other_issue"])
        )

    def test_builder_logging_and_field_labels_are_not_identity_evidence(self):
        source = (
            FIXTURE
            + '''
func OtherBuilder() *payload.Issue {
    _ = IssueName
    return &payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType}
}
func ReportOther(h hp.Component) { h.ReportIssue(OtherBuilder()) }
'''
        )
        records = discover(self.parse(source))
        for record in records:
            if record["identity"]["type"] == "fixture_issue":
                self.assertFalse(any(e["symbol"] == "ReportOther" for p in record["paths"] for e in p["report"]))
            if record["identity"]["type"] == "other_issue":
                self.assertEqual({e["symbol"] for p in record["paths"] for e in p["report"]}, {"ReportOther"})

    def test_shared_payload_without_initial_identity_keeps_later_field_assignments(self):
        for initializer in ('payload.Issue{}', 'payload.Issue{Title: "configuration error"}'):
            with self.subTest(initializer=initializer):
                source = (
                    FIXTURE
                    + f'''
func BuildShared() *payload.Issue {{ return &{initializer} }}
func BuildOther() *payload.Issue {{
    issue := BuildShared()
    issue.IssueName = OtherIssueName
    issue.IssueType = OtherIssueType
    return issue
}}
func ReportOther(h hp.Component) {{ h.ReportIssue(BuildOther()) }}
'''
                )
                records = discover(self.parse(source))
                matching = [
                    r for r in records if any(e['symbol'] == 'ReportOther' for p in r['paths'] for e in p['report'])
                ]
                self.assertEqual([r['identity']['type'] for r in matching], ['other_issue'])
                self.assertEqual(matching[0]['mechanism'], 'component_invoke')
                builders = {e['symbol'] for p in matching[0]['paths'] for e in p['payload_builder']}
                self.assertTrue({'BuildShared', 'BuildOther'} <= builders)

    def test_runner_payload_identity_can_be_assigned_after_construction(self):
        source = FIXTURE.replace(
            'return []run.IssueReport{{IssueName: IssueName, IssueID: IssueID}}, nil',
            '''report := run.IssueReport{}
    report.IssueName = IssueName
    report.IssueID = IssueID
    return []run.IssueReport{report}, nil''',
        )
        records = discover(self.parse(source))
        matching = [r for r in records if any(e['symbol'] == 'RunNow' for p in r['paths'] for e in p['report'])]
        self.assertEqual([r['identity']['type'] for r in matching], ['fixture_issue'])
        self.assertEqual(matching[0]['mechanism'], 'mixed')

    def test_slice_allocation_only_ignores_known_zero_length(self):
        for length, capacity, expected in (
            ('0', '', {'fixture_issue'}),
            ('0', ', len(violations)', {'fixture_issue'}),
            ('1', ', len(violations)', {'fixture_issue', None}),
            ('len(violations)', '', {'fixture_issue', None}),
        ):
            with self.subTest(length=length, capacity=capacity):
                source = FIXTURE.replace(
                    'return []run.IssueReport{{IssueName: IssueName, IssueID: IssueID}}, nil',
                    f'''violations := []string{{"violation"}}
    reports := make([]run.IssueReport, {length}{capacity})
    for range violations {{
        reports = append(reports, run.IssueReport{{IssueName: IssueName, IssueID: IssueID}})
    }}
    return reports, nil''',
                )
                records = discover(self.parse(source))
                matching = [r for r in records if any(e['symbol'] == 'RunNow' for p in r['paths'] for e in p['report'])]
                self.assertEqual({r['identity']['type'] for r in matching}, expected)

    def test_only_the_guarding_config_read_is_a_gate(self):
        source = (
            FIXTURE.replace(
                'hp "github.com/DataDog',
                'cfg "github.com/DataDog/datadog-agent/comp/core/config"\n    hp "github.com/DataDog',
                1,
            )
            + '''
func Gated(h hp.Component, config cfg.Component) {
    _ = config.GetBool("unrelated.setting")
    if !config.GetBool("feature.enabled") { return }
    h.ReportIssue(build())
}
'''
        )
        records = discover(self.parse(source))
        gated = [p for r in records for p in r["paths"] if any(e["symbol"] == "Gated" for e in p["report"])]
        self.assertTrue(gated)
        self.assertEqual(
            {key for p in gated for gate in p["config_gates"] for key in gate["keys"]}, {"feature.enabled"}
        )

    def test_parser_failure_is_not_a_successful_empty_result(self):
        with self.assertRaisesRegex(DiscoveryError, "parser failed"):
            self.parse("package fixture\nfunc broken(")

    def test_gate_polarity_belongs_to_full_boolean_expression(self):
        source = (
            FIXTURE.replace(
                'hp "github.com/DataDog',
                'cfg "github.com/DataDog/datadog-agent/comp/core/config"\n    hp "github.com/DataDog',
                1,
            )
            + '''
func Guard(h hp.Component, config cfg.Component) {
    if !config.GetBool("enabled") || config.GetBool("disabled") { return }
    h.ReportIssue(build())
}
'''
        )
        records = discover(self.parse(source))
        gates = [
            g
            for r in records
            for p in r['paths']
            if any(e['symbol'] == 'Guard' for e in p['report'])
            for g in p['config_gates']
        ]
        self.assertEqual({key for g in gates for key in g['keys']}, {'enabled', 'disabled'})
        for gate in gates:
            self.assertEqual(gate['expression'], '!config.GetBool("enabled") || config.GetBool("disabled")')
            self.assertFalse(gate['polarity'])
            self.assertEqual(gate['evidence']['expression'], gate['expression'])
            self.assertIn(gate['getter'], {'config.GetBool("enabled")', 'config.GetBool("disabled")'})

    def test_latest_payload_definition_kills_overwritten_identity(self):
        source = (
            FIXTURE
            + '''
func Overwrite(h hp.Component) {
    issue := &payload.Issue{IssueName: IssueName, IssueType: IssueType}
    issue.Id = IssueID
    issue = &payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType, Id: OtherIssueID}
    h.ReportIssue(issue)
}
func OverwriteParameter(h hp.Component, issue *payload.Issue) {
    issue = &payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType}
    h.ReportIssue(issue)
}
func CallOverwriteParameter(h hp.Component) { OverwriteParameter(h, build()) }
'''
        )
        records = discover(self.parse(source))
        for symbol in ('Overwrite', 'OverwriteParameter'):
            matching = [r for r in records if any(e['symbol'] == symbol for p in r['paths'] for e in p['report'])]
            self.assertEqual({r['identity']['type'] for r in matching}, {'other_issue'})
        other = next(r for r in records if r['identity']['type'] == 'other_issue')
        self.assertFalse(any(s['expression'] == 'IssueID' for s in other['identity']['scope']))

    def test_dynamic_payload_alternative_remains_visible(self):
        source = (
            FIXTURE
            + '''
func Alternative(h hp.Component, choose bool, f func() *payload.Issue) {
    var issue *payload.Issue
    if choose { issue = f() } else {
        issue = &payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType}
    }
    h.ReportIssue(issue)
}
'''
        )
        records = discover(self.parse(source))
        matching = [r for r in records if any(e['symbol'] == 'Alternative' for p in r['paths'] for e in p['report'])]
        self.assertEqual({r['identity']['type'] for r in matching}, {'other_issue', None})
        for record in matching:
            self.assertTrue(any('f()' in text and ':Alternative:' in text for text in record['unresolved']))
            self.assertTrue(
                any(e.get('expression') == 'f()' and e['symbol'] == 'Alternative' for e in record['evidence'])
            )

    def test_enclosing_block_overwrites_dominate_nested_reports(self):
        source = (
            FIXTURE
            + '''
func NestedOverwrite(h hp.Component, ok bool) {
    issue := build()
    issue.Id = IssueID
    issue = &payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType, Id: OtherIssueID}
    if ok { h.ReportIssue(issue) }
}
func NestedFields(h hp.Component, ok bool) {
    issue := build()
    issue.IssueName = OtherIssueName
    issue.IssueType = OtherIssueType
    issue.Id = OtherIssueID
    if ok { h.ReportIssue(issue) }
}
'''
        )
        records = discover(self.parse(source))
        for symbol in ('NestedOverwrite', 'NestedFields'):
            with self.subTest(symbol=symbol):
                matching = [r for r in records if any(e['symbol'] == symbol for p in r['paths'] for e in p['report'])]
                self.assertEqual({r['identity']['type'] for r in matching}, {'other_issue'})
                self.assertFalse(any(s['expression'] == 'IssueID' for r in matching for s in r['identity']['scope']))

    def test_conditional_write_preserves_incoming_parameter_and_global(self):
        source = (
            FIXTURE
            + '''
func MaybeReplace(h hp.Component, issue *payload.Issue, replace bool) {
    if replace { issue = &payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType} }
    h.ReportIssue(issue)
}
func CallMaybe(h hp.Component, unknown func() *payload.Issue, replace bool) {
    MaybeReplace(h, unknown(), replace)
}
var packageIssue = build()
func MaybeGlobal(h hp.Component, replace bool) {
    if replace { packageIssue = &payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType} }
    h.ReportIssue(packageIssue)
}
'''
        )
        records = discover(self.parse(source))
        for symbol, identities in (
            ('MaybeReplace', {'other_issue', None}),
            ('MaybeGlobal', {'other_issue', 'fixture_issue'}),
        ):
            with self.subTest(symbol=symbol):
                matching = [r for r in records if any(e['symbol'] == symbol for p in r['paths'] for e in p['report'])]
                self.assertEqual({r['identity']['type'] for r in matching}, identities)
                if symbol == 'MaybeReplace':
                    for record in matching:
                        self.assertTrue(
                            any('unknown()' in text and ':CallMaybe:' in text for text in record['unresolved'])
                        )
                        self.assertTrue(any(e.get('expression') == 'unknown()' for e in record['evidence']))

    def test_conditional_identity_writes_and_shadowed_locals_are_conservative(self):
        source = (
            FIXTURE
            + '''
func ConditionalFields(h hp.Component, choose bool) {
    issue := build()
    if choose { issue.IssueName = OtherIssueName; issue.IssueType = OtherIssueType }
    h.ReportIssue(issue)
}
func Shadow(h hp.Component, choose bool) {
    issue := build()
    if choose { issue := &payload.Issue{IssueName: OtherIssueName, IssueType: OtherIssueType}; _ = issue }
    h.ReportIssue(issue)
}
'''
        )
        records = discover(self.parse(source))
        conditional = [
            r for r in records if any(e['symbol'] == 'ConditionalFields' for p in r['paths'] for e in p['report'])
        ]
        self.assertTrue(conditional)
        self.assertTrue(all(r['mechanism'] == 'unknown' for r in conditional))
        self.assertTrue(any('reaching' in text for r in conditional for text in r['unresolved']))
        shadow = [r for r in records if any(e['symbol'] == 'Shadow' for p in r['paths'] for e in p['report'])]
        self.assertEqual({r['identity']['type'] for r in shadow}, {'fixture_issue'})

    def test_invalid_root_and_paths_fail_closed(self):
        with self.assertRaisesRegex(DiscoveryError, "repository root"):
            classify_repository(self.root, issue="fixture")
        with self.assertRaisesRegex(DiscoveryError, "inside the repository"):
            classify_repository(ROOT, path="../outside")
        with self.assertRaisesRegex(DiscoveryError, "Provide an issue"):
            classify_repository(ROOT)

    def test_cli_invalid_options_fail_before_discovery(self):
        for options in ({"format": "yaml", "issue": "fixture"}, {"format": "json"}):
            with self.subTest(options=options), self.assertRaises(Exit):
                classify.body(Context(), **options)
