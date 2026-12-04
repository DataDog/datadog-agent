"""Synthetic reports and expected CI decisions for report previews."""

from copy import deepcopy
from dataclasses import dataclass


@dataclass
class Case:
    name: str
    description: str
    report: dict
    decision: dict
    contains: tuple[str, ...] = ()


def check(passed=True):
    return {
        "name": "memory_limit",
        "series": "memory_usage",
        "unit": "bytes",
        "lower_bound": None,
        "upper_bound": 104857600,
        "pass_count": 10 if passed else 9,
        "total_count": 10,
        "min_observed": 83886080,
        "max_observed": 94371840 if passed else 125829120,
    }


def goal(delta=1.0, significant=False, improvement=False, runtime_erratic=False):
    return {
        "goal": "memory_usage",
        "trial_count": 10,
        "max_trial_count": 10,
        "result": {
            "percent_change": delta,
            "confidence_interval": {"lower": delta - 2, "upper": delta + 2},
            "confidence_percent": 90,
            "is_significant_change": significant,
            "is_improvement": improvement,
            "is_erratic": runtime_erratic,
        },
    }


def experiment(name="quality_gate_example", *, bounds=None, optimization=None, erratic=False):
    return {
        "name": name,
        "erratic": erratic,
        "bounds_checks": bounds or [],
        "quantile_checks": [],
        "optimization_goal": optimization,
    }


def failure(name, replicate_type="non_profiling", dead=True):
    return {
        "experiment": name,
        "variant": "comparison",
        "replicate_type": replicate_type,
        "failure": {"kind": "oom_killed"},
        "is_dead": dead,
        "replicates": [{"replicate_index": 0, "count": 8 if dead else 1}],
    }


def cases():
    report = {
        "$schema": "tag:datadoghq.dev,2026-09-10:single-machine-performance/schemas/report/v1",
        "job": {
            "id": "00000000-0000-4000-8000-000000000001",
            "baseline_sha": "a" * 40,
            "comparison_sha": "b" * 40,
            "metrics_query_start": 1700000000,
            "metrics_query_end": 1700000600,
            "tolerances": {"p_value": 0.1, "effect_size": 0.05, "coefficient_of_variation_limit": 0.1},
        },
        "experiments": [],
        "analysis_errors": [],
        "failed_replicates": [],
    }
    result = []

    def add(name, description, experiments, *, job="passed", regressions="passed", bounds="passed", contains=()):
        data = deepcopy(report)
        data["experiments"] = deepcopy(experiments)
        case = Case(
            name, description, data, {"job": job, "regressions": regressions, "all_bounds_checks": bounds}, contains
        )
        result.append(case)
        return data

    gate = experiment(bounds=[check()])
    add("passing-gates", "All quality-gate bounds checks pass. No comparative analysis runs.", [gate])
    add(
        "failed-gate",
        "One comparison replicate exceeds a quality-gate bound.",
        [experiment(bounds=[check(False)])],
        job="failed",
        bounds="failed",
        contains=("9/10",),
    )
    add(
        "no-gates",
        "A suite has comparative analysis but no quality gates.",
        [experiment("example_cpu", optimization=goal())],
    )
    add("empty-suite", "A report contains no experiments.", [])
    add(
        "regression",
        "A significant regression does not fail Agent CI.",
        [gate, experiment("example_cpu", optimization=goal(20, True))],
        regressions="failed",
        contains=("+20.00",),
    )
    add(
        "improvement",
        "A significant improvement appears with passing gates.",
        [gate, experiment("example_cpu", optimization=goal(-20, True, True))],
        contains=("-20.00",),
    )
    add(
        "neutral",
        "Comparative analysis finds no significant change.",
        [gate, experiment("example_cpu", optimization=goal())],
        contains=("+1.00",),
    )
    add(
        "muted-regression",
        "The configuration excludes an erratic experiment from regression detection.",
        [gate, experiment("example_cpu", optimization=goal(20, True), erratic=True)],
        contains=("(ignored)",),
    )
    add(
        "runtime-erratic",
        "Runtime dispersion does not exclude a significant regression.",
        [gate, experiment("example_cpu", optimization=goal(20, True, runtime_erratic=True))],
        regressions="failed",
        contains=("(erratic)",),
    )
    add(
        "other-failed-bound",
        "A failed bound outside quality gates does not fail Agent CI.",
        [gate, experiment("example_memory", bounds=[check(False)])],
        bounds="failed",
        contains=("9/10",),
    )
    missing = goal()
    missing["goal"] = None
    missing["result"] = None
    add(
        "missing-gate-analysis",
        "Missing comparative analysis for a quality gate fails Agent CI.",
        [experiment(optimization=missing)],
        job="failed",
        regressions="failed",
        contains=("missing",),
    )
    add(
        "missing-other-analysis",
        "Missing analysis outside quality gates does not fail Agent CI.",
        [gate, experiment("example_cpu", optimization=missing)],
        regressions="failed",
        contains=("Missing",),
    )
    data = add(
        "dead-gate",
        "A target crash leaves required quality-gate analysis unavailable.",
        [experiment(optimization=missing)],
        job="failed",
        regressions="failed",
        contains=("target crashes",),
    )
    data["failed_replicates"] = [failure("quality_gate_example")]
    data = add(
        "retried-target",
        "A target crash recovers and analysis succeeds.",
        [experiment(optimization=goal())],
        contains=("Retried target crashes",),
    )
    data["failed_replicates"] = [failure("quality_gate_example", dead=False)]
    data = add(
        "replicate-failures",
        "Dead and retried target and profiling failures appear together.",
        [experiment("example_cpu", optimization=missing)],
        regressions="failed",
        contains=("ddprof", "internal_profiling"),
    )
    data["failed_replicates"] = [
        failure("example_cpu", kind, dead)
        for kind in ("non_profiling", "ddprof", "internal_profiling")
        for dead in (True, False)
    ]
    data = add(
        "analysis-error",
        "An analysis error outside quality gates remains diagnostic.",
        [gate, experiment("example_cpu")],
        contains=("Synthetic analysis error",),
    )
    data["analysis_errors"] = [
        {
            "experiment": "example_cpu",
            "check_name": "memory_limit",
            "analysis_type": "quantile_bounds",
            "message": "Synthetic analysis error",
        }
    ]
    quantiles = experiment("example_latency", bounds=[check()])
    quantiles["quantile_checks"] = [
        {
            "bounds_check_name": "memory_limit",
            "series": "memory_usage",
            "unit": "bytes",
            "quantile": 0.99,
            "value": 94371840,
            "confidence_interval": None,
            "analysis_method": "harrell_davis",
        }
    ]
    add(
        "quantiles",
        "A passing bound and a quantile measurement share one check name.",
        [gate, quantiles],
        contains=("info",),
    )
    mixed = [
        experiment(bounds=[check(False)], optimization=missing),
        experiment("example_cpu", optimization=goal(20, True)),
        experiment("example_memory", bounds=[check(False)]),
    ]
    add(
        "mixed-failures",
        "A blocking failure, regression, and non-blocking bound appear together.",
        mixed,
        job="failed",
        regressions="failed",
        bounds="failed",
        contains=("+20.00", "9/10"),
    )
    throughput = []
    for delta in (-5, -7, -10, -30):
        exp = experiment(f"example_throughput_{abs(delta)}", optimization=goal(delta, True))
        exp["optimization_goal"]["goal"] = "ingress_throughput"
        throughput.append(exp)
    add(
        "throughput-regressions",
        "Four throughput drops include the largest drop after the first three results.",
        [gate, *throughput],
        regressions="failed",
        contains=("-5.00", "-7.00", "-10.00", "-30.00"),
    )
    add(
        "many-results",
        "Many long experiment names exercise table width and report length.",
        [
            experiment(f"example_long_experiment_name_for_report_layout_{i:02d}", bounds=[check()], optimization=goal())
            for i in range(20)
        ],
    )
    return result
