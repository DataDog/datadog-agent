// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build oracle

package oracle

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

type procedureCursorKey struct {
	ContainerID  int
	SQLID        string
	ChildAddress string
	LastLoadTime string
	ProgramID    uint64
}

type procedureCursorMetric struct {
	StatementMetricsKeyDB
	StatementMetricsMonotonicCountDB
	ProgramID    uint64 `db:"PROGRAM_ID"`
	ChildAddress string `db:"CHILD_ADDRESS"`
	LastLoadTime string `db:"LAST_LOAD_TIME"`
}

func (r procedureCursorMetric) cursorKey() procedureCursorKey {
	return procedureCursorKey{r.ConID, r.SQLID, r.ChildAddress, r.LastLoadTime, r.ProgramID}
}

func (r procedureCursorMetric) statementKey() StatementMetricsKeyDB {
	key := r.StatementMetricsKeyDB
	key.PDBName = strings.TrimSpace(key.PDBName)
	if key.ForceMatchingSignature == "0" {
		key.ForceMatchingSignature = ""
	}
	if key.ForceMatchingSignature != "" {
		key.SQLID = ""
	}
	return key
}

func (r procedureCursorMetric) originKey() procedureKey {
	return procedureKey{ContainerID: int64(r.ConID), ObjectID: r.ProgramID}
}

type procedureMetricDelta struct {
	Origin   procedureKey
	Counters OracleRowMonotonicCount
}

func procedureCursorMetricsQuery(multitenant bool) string {
	container, pdb, from := "0", "' '", "v$sql s"
	if multitenant {
		container, pdb, from = "s.con_id", "NVL(c.name, ' ')", "v$sql s LEFT JOIN v$containers c ON s.con_id = c.con_id"
	}
	// ROWNUM also supports Oracle 11; an overflow disables attribution for this interval.
	return fmt.Sprintf(`SELECT * FROM (SELECT /* DD_PROCEDURE_METRICS */
 %s con_id, %s pdb_name, s.sql_id, s.plan_hash_value,
 TO_CHAR(NVL(s.force_matching_signature, 0)) force_matching_signature,
 s.program_id, RAWTOHEX(s.child_address) child_address, s.last_load_time,
 s.parse_calls parse_calls,
 s.disk_reads disk_reads,
 s.direct_writes direct_writes,
 0 direct_reads,
 s.buffer_gets buffer_gets,
 s.rows_processed rows_processed,
 s.serializable_aborts serializable_aborts,
 s.fetches fetches,
 s.executions executions,
 s.end_of_fetch_count end_of_fetch_count,
 s.loads loads,
 s.invalidations invalidations,
 s.px_servers_executions px_servers_executions,
 s.cpu_time cpu_time,
 s.elapsed_time elapsed_time,
 s.application_wait_time application_wait_time,
 s.concurrency_wait_time concurrency_wait_time,
 s.cluster_wait_time cluster_wait_time,
 s.user_io_wait_time user_io_wait_time,
 s.plsql_exec_time plsql_exec_time,
 s.java_exec_time java_exec_time,
 s.sorts sorts,
 s.io_cell_offload_eligible_bytes io_cell_offload_eligible_bytes,
 s.io_cell_uncompressed_bytes io_cell_uncompressed_bytes,
 s.io_cell_offload_returned_bytes io_cell_offload_returned_bytes,
 s.io_interconnect_bytes io_interconnect_bytes,
 s.physical_read_requests physical_read_requests,
 s.physical_read_bytes physical_read_bytes,
 s.physical_write_requests physical_write_requests,
 s.physical_write_bytes physical_write_bytes,
 0 obsolete_count,
 0 avoided_executions
 FROM %s WHERE s.program_id > 0 AND s.last_active_time > SYSDATE - :seconds/86400
 ORDER BY s.last_active_time DESC) WHERE ROWNUM <= :limit`, container, pdb, from)
}

func (c *Check) collectProcedureMetricDeltas(statements []StatementMetricsDB, lookback int64) (map[StatementMetricsKeyDB][]procedureMetricDelta, map[procedureKey]procedureMetadata) {
	result := make(map[StatementMetricsKeyDB][]procedureMetricDelta)
	if enabled := c.config.QueryMetrics.CollectProcedureContext; enabled != nil && !*enabled {
		c.procedureCursorMetricsPrevious = nil
		return result, nil
	}
	var snapshot []procedureCursorMetric
	limit := min(c.config.QueryMetrics.DBRowsLimit, 10000)
	if limit <= 0 {
		c.procedureCursorMetricsPrevious = nil
		return result, nil
	}
	if c.db == nil {
		c.procedureCursorMetricsPrevious = nil
		return result, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), min(2*time.Second, c.config.QueryTimeoutDuration()))
	defer cancel()
	if err := c.db.SelectContext(ctx, &snapshot, procedureCursorMetricsQuery(c.multitenant), lookback, limit+1); err != nil || len(snapshot) > limit {
		c.procedureCursorMetricsPrevious = nil
		log.Debugf("%s procedure metric cursor snapshot unavailable or exceeds limit: %v", c.logPrompt, err)
		return result, nil
	}
	selected := make(map[StatementMetricsKeyDB]bool, len(statements))
	for _, r := range statements {
		key := r.StatementMetricsKeyDB
		if key.ForceMatchingSignature != "" {
			key.SQLID = ""
		}
		selected[key] = true
	}
	current := make(map[procedureCursorKey]procedureCursorMetric, len(snapshot))
	var samples []OracleActivityRowDB
	for _, r := range snapshot {
		key := r.cursorKey()
		// A reused address/load identity or duplicate cursor must not assign counters twice.
		if _, duplicate := current[key]; duplicate {
			c.procedureCursorMetricsPrevious = nil
			return map[StatementMetricsKeyDB][]procedureMetricDelta{}, nil
		}
		current[key] = r
		previous, found := c.procedureCursorMetricsPrevious[key]
		if !found || previous.statementKey() != r.statementKey() || !selected[r.statementKey()] {
			continue
		}
		delta, ok := subtractProcedureCounters(OracleRowMonotonicCount(r.StatementMetricsMonotonicCountDB), OracleRowMonotonicCount(previous.StatementMetricsMonotonicCountDB))
		if !ok || !hasProcedureCounters(delta) {
			continue
		}
		origin := r.originKey()
		result[r.statementKey()] = append(result[r.statementKey()], procedureMetricDelta{origin, delta})
		id := r.ProgramID
		samples = append(samples, OracleActivityRowDB{ConID: int64(r.ConID), PdbName: sql.NullString{String: r.PDBName, Valid: r.PDBName != ""}, PLSQLEntryObjectID: &id})
	}
	c.procedureCursorMetricsPrevious = current
	return result, c.collectProcedureMetadata(samples)
}

func partitionProcedureMetrics(row OracleRow, key StatementMetricsKeyDB, deltas map[StatementMetricsKeyDB][]procedureMetricDelta, metadata map[procedureKey]procedureMetadata) []OracleRow {
	var result []OracleRow
	for _, delta := range deltas[key] {
		remaining, ok := subtractProcedureCounters(row.OracleRowMonotonicCount, delta.Counters)
		if !ok {
			continue
		}
		origin, found := metadata[delta.Origin]
		if !found {
			continue
		}
		tagged := row
		tagged.OracleRowMonotonicCount = delta.Counters
		tagged.OracleRowGauge = OracleRowGauge{}
		tagged.SQLProgramName, tagged.SQLProgramSignature = origin.Name, origin.Signature
		tagged.SQLProgramID = strconv.FormatUint(delta.Origin.ObjectID, 10)
		result = append(result, tagged)
		row.OracleRowMonotonicCount = remaining
	}
	// Unmatched counters and aggregate-only gauges retain their existing unfiltered totals.
	return append(result, row)
}

func procedureCounterValues(row *OracleRowMonotonicCount) [32]*float64 {
	return [32]*float64{&row.ParseCalls, &row.DiskReads, &row.DirectWrites, &row.DirectReads, &row.BufferGets, &row.RowsProcessed, &row.SerializableAborts, &row.Fetches, &row.Executions, &row.EndOfFetchCount, &row.Loads, &row.Invalidations, &row.PxServersExecutions, &row.CPUTime, &row.ElapsedTime, &row.ApplicationWaitTime, &row.ConcurrencyWaitTime, &row.ClusterWaitTime, &row.UserIOWaitTime, &row.PLSQLExecTime, &row.JavaExecTime, &row.Sorts, &row.IOCellOffloadEligibleBytes, &row.IOCellUncompressedBytes, &row.IOCellOffloadReturnedBytes, &row.IOInterconnectBytes, &row.PhysicalReadRequests, &row.PhysicalReadBytes, &row.PhysicalWriteRequests, &row.PhysicalWriteBytes, &row.ObsoleteCount, &row.AvoidedExecutions}
}

func subtractProcedureCounters(total, part OracleRowMonotonicCount) (OracleRowMonotonicCount, bool) {
	values, subtract := procedureCounterValues(&total), procedureCounterValues(&part)
	for i, value := range values {
		if !(*subtract[i] >= 0 && *subtract[i] <= *value) {
			return OracleRowMonotonicCount{}, false
		}
	}
	for i, value := range values {
		*value -= *subtract[i]
	}
	return total, true
}

func hasProcedureCounters(row OracleRowMonotonicCount) bool {
	for _, value := range procedureCounterValues(&row) {
		if *value != 0 {
			return true
		}
	}
	return false
}
