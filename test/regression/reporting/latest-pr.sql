WITH events AS (
    SELECT
        pr_number, experiment, check_kind, check_name, outcome,
        CAST(parent_pipeline AS BIGINT) AS parent_pipeline_id,
        CAST(ci_job AS BIGINT) AS ci_job_id,
        CAST(ended AS BIGINT) AS analysis_end,
        smp_job_id
    FROM dd.ci_tests(
        columns => ARRAY[
            '@smp.pr_number', '@smp.experiment', '@smp.check_kind',
            '@smp.check_name', '@smp.outcome', '@smp.parent_pipeline_id',
            '@smp.ci_job_id', '@smp.analysis_end', '@smp.job_id'
        ],
        event_type => 'test',
        filter => '@test.service:datadog-agent-smp-experiment-health @smp.report_kind:experiment_health @smp.report_version:2 @smp.context:pr -@test.name:"analysis::statistical_stability"'
    ) AS (
        pr_number VARCHAR, experiment VARCHAR, check_kind VARCHAR,
        check_name VARCHAR, outcome VARCHAR, parent_pipeline VARCHAR,
        ci_job VARCHAR, ended VARCHAR, smp_job_id VARCHAR
    )
),
ranked AS (
    SELECT *, RANK() OVER (
        PARTITION BY pr_number, experiment
        ORDER BY parent_pipeline_id DESC, ci_job_id DESC, analysis_end DESC, smp_job_id DESC
    ) AS run_rank
    FROM events
)
SELECT DISTINCT pr_number, experiment, check_kind, check_name, outcome,
    parent_pipeline_id, ci_job_id, analysis_end, smp_job_id
FROM ranked
WHERE run_rank = 1
