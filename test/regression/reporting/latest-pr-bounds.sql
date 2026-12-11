WITH events AS (
    SELECT * FROM dd.ci_tests(
        columns => ARRAY[
            '@smp.pr_number', '@smp.experiment', '@test.name', '@smp.check_kind', '@smp.outcome',
            '@smp.parent_pipeline_id', '@smp.ci_job_id', '@smp.analysis_end', '@smp.job_id',
            '@smp.bounds.unit', '@smp.bounds.series', '@smp.bounds.lower_bound', '@smp.bounds.upper_bound',
            '@smp.bounds.lowest_replicate_peak', '@smp.bounds.highest_replicate_peak',
            '@smp.bounds.lowest_replicate_minimum', '@smp.bounds.highest_replicate_minimum',
            '@smp.bounds.pass_count', '@smp.bounds.total_count'
        ],
        event_type => 'test',
        filter => '@test.service:datadog-agent-smp-experiment-health @smp.report_kind:experiment_health @smp.report_version:2 @smp.context:pr -@test.name:"analysis::statistical_stability"'
    ) AS (
        pr_number VARCHAR, experiment VARCHAR, test_name VARCHAR, check_kind VARCHAR, outcome VARCHAR,
        parent_pipeline VARCHAR, ci_job VARCHAR, ended VARCHAR, smp_job_id VARCHAR,
        source_unit VARCHAR, source_series VARCHAR, lower_bound VARCHAR, upper_bound VARCHAR,
        lowest_peak VARCHAR, highest_peak VARCHAR, lowest_minimum VARCHAR, highest_minimum VARCHAR,
        pass_count VARCHAR, total_count VARCHAR
    )
), ranked AS (
    SELECT *, RANK() OVER (
        PARTITION BY pr_number, experiment
        ORDER BY CAST(parent_pipeline AS BIGINT) DESC, CAST(ci_job AS BIGINT) DESC,
            CAST(ended AS BIGINT) DESC, smp_job_id DESC
    ) AS run_rank
    FROM events
)
SELECT DISTINCT pr_number, experiment, test_name, outcome, source_series, source_unit,
    TO_TIMESTAMP(CAST(ended AS BIGINT)) AS analysis_time,
    CASE WHEN source_unit = 'bytes' THEN 'MiB' ELSE source_unit END AS unit,
    CASE WHEN CAST(total_count AS BIGINT) > 0
        AND CAST(pass_count AS BIGINT) BETWEEN 0 AND CAST(total_count AS BIGINT)
        THEN CAST(total_count AS BIGINT) - CAST(pass_count AS BIGINT) END AS failed_replicas,
    CAST(total_count AS BIGINT) AS total_replicas,
    CAST(lower_bound AS DOUBLE) / CASE WHEN source_unit = 'bytes' THEN 1048576 ELSE 1 END AS configured_lower_limit,
    CAST(upper_bound AS DOUBLE) / CASE WHEN source_unit = 'bytes' THEN 1048576 ELSE 1 END AS configured_upper_limit,
    CAST(lowest_peak AS DOUBLE) / CASE WHEN source_unit = 'bytes' THEN 1048576 ELSE 1 END AS lowest_replicate_peak,
    CAST(highest_peak AS DOUBLE) / CASE WHEN source_unit = 'bytes' THEN 1048576 ELSE 1 END AS highest_replicate_peak,
    CAST(lowest_minimum AS DOUBLE) / CASE WHEN source_unit = 'bytes' THEN 1048576 ELSE 1 END AS lowest_replicate_minimum,
    CAST(highest_minimum AS DOUBLE) / CASE WHEN source_unit = 'bytes' THEN 1048576 ELSE 1 END AS highest_replicate_minimum
FROM ranked
WHERE run_rank = 1 AND check_kind = 'bounds'
