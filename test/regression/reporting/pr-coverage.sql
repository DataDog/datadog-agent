WITH events AS (
    SELECT pr_number, experiment
    FROM dd.ci_tests(
        columns => ARRAY['@smp.pr_number', '@smp.experiment'],
        event_type => 'test',
        filter => '@test.service:datadog-agent-smp-experiment-health @smp.report_kind:experiment_health @smp.report_version:2 @smp.context:pr -@test.name:"analysis::statistical_stability"'
    ) AS (pr_number VARCHAR, experiment VARCHAR)
    WHERE pr_number IS NOT NULL AND experiment IS NOT NULL
), experiment_counts AS (
    SELECT experiment, COUNT(DISTINCT pr_number) AS prs_with_experiment
    FROM events
    GROUP BY experiment
), totals AS (
    SELECT COUNT(DISTINCT pr_number) AS reported_prs
    FROM events
)
SELECT experiment, prs_with_experiment, reported_prs,
    100.0 * prs_with_experiment / reported_prs AS coverage_percent
FROM experiment_counts JOIN totals ON 1 = 1
WHERE reported_prs > 0
