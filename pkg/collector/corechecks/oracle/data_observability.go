// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build oracle

package oracle

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DataDog/go-sqllexer"
	"github.com/godror/godror"
	"github.com/robfig/cron/v3"
	"github.com/sijms/go-ora/v2/network"
	"go.yaml.in/yaml/v3"

	doqueryactions "github.com/DataDog/datadog-agent/comp/dataobs/queryactions/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/oracle/common"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/oracle/config"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const dataObservabilityCronStartupLookback = 300 * time.Second

const dataObservabilityMaxResultRows = 10_000

// Keep this aligned with the do-query-results forwarder batch content limit.
const dataObservabilityMaxResultBytes = 20_000_000

var errDataObservabilityResultTooLarge = fmt.Errorf("encoded monitor result exceeds %d bytes", dataObservabilityMaxResultBytes)

var dataObservabilitySQLWord = regexp.MustCompile(`^\pL[\pL\pN_$#]*`)

const dataObservabilityCurrentContainerQuery = `SELECT sys_context('USERENV', 'CON_NAME') FROM dual`

const dataObservabilityContainersQuery = `SELECT name FROM v$containers
WHERE open_mode IN ('READ WRITE', 'READ ONLY') AND NVL(restricted, 'NO') = 'NO'`

type dataObservabilityQueryResult struct {
	Status   string   `json:"status"`
	Columns  []string `json:"columns"`
	Rows     [][]any  `json:"rows"`
	RowCount int      `json:"row_count"`
	Duration float64  `json:"duration_s"`
	Error    *string  `json:"error"`

	startedAt   time.Time
	columnTypes []*sql.ColumnType
	rowsSize    int
	encodingErr error
}

func (r *dataObservabilityQueryResult) setError(err error) {
	r.Status = "error"
	r.Columns = []string{}
	r.Rows = [][]any{}
	r.RowCount = 0
	r.rowsSize = 0
	r.encodingErr = nil
	message := err.Error()
	r.Error = &message
}

type dataObservabilityEvent struct {
	Timestamp             int64                                          `json:"timestamp"`
	ConfigID              string                                         `json:"config_id"`
	DBType                string                                         `json:"db_type"`
	DBHost                string                                         `json:"db_host"`
	DBPort                int                                            `json:"db_port"`
	DBName                string                                         `json:"db_name"`
	MonitorID             int64                                          `json:"monitor_id"`
	Query                 string                                         `json:"query"`
	Entity                any                                            `json:"entity"`
	CustomSQLSelectFields *config.DataObservabilityCustomSQLSelectFields `json:"custom_sql_select_fields"`
	dataObservabilityQueryResult
}

type dataObservabilityScheduledQuery struct {
	configID        string
	remoteCtx       context.Context
	query           config.DataObservabilityQuery
	schedule        cron.Schedule
	cronInitialized bool
	nextTick        time.Time
	lastExecution   time.Time
	pendingRetry    *dataObservabilityDueQuery
}

type dataObservabilityDueQuery struct {
	scheduledQuery *dataObservabilityScheduledQuery
	scheduledTime  time.Time
}

func newDataObservabilityScheduledQueries(queries []config.DataObservabilityQuery) []*dataObservabilityScheduledQuery {
	var scheduled []*dataObservabilityScheduledQuery
	for _, query := range queries {
		entry := &dataObservabilityScheduledQuery{query: query}
		if query.Schedule != "" {
			schedule, err := cron.ParseStandard(query.Schedule)
			if err != nil {
				log.Warnf("Skipping DO query monitor_id=%d: invalid cron schedule %q: %v", query.MonitorID, query.Schedule, err)
				continue
			}
			entry.schedule = schedule
		}
		scheduled = append(scheduled, entry)
	}
	return scheduled
}

func getDueDataObservabilityQueries(queries []*dataObservabilityScheduledQuery, now time.Time) []dataObservabilityDueQuery {
	var due []dataObservabilityDueQuery
	for _, entry := range queries {
		var scheduled time.Time
		if entry.schedule != nil {
			// Python includes a tick exactly at poll time by adding one millisecond.
			cronNow := now.UTC().Add(time.Millisecond)
			firstPoll := !entry.cronInitialized
			if firstPoll {
				// Next is exclusive, but the startup lookback's lower bound is inclusive.
				entry.nextTick = entry.schedule.Next(cronNow.Add(-dataObservabilityCronStartupLookback).Add(-time.Nanosecond))
				entry.cronInitialized = true
			}
			for !entry.nextTick.IsZero() && !entry.nextTick.After(cronNow) {
				if firstPoll && entry.nextTick.Equal(cronNow) {
					break
				}
				scheduled = entry.nextTick
				entry.nextTick = entry.schedule.Next(entry.nextTick)
			}
		} else {
			interval := time.Duration(entry.query.IntervalSeconds) * time.Second
			if entry.lastExecution.IsZero() {
				if entry.pendingRetry == nil {
					scheduled = now
				}
			} else if now.Sub(entry.lastExecution) >= interval {
				scheduled = entry.lastExecution.Add(interval)
			}
		}
		if !scheduled.IsZero() {
			due = append(due, dataObservabilityDueQuery{scheduledQuery: entry, scheduledTime: scheduled})
		} else if entry.pendingRetry != nil {
			due = append(due, *entry.pendingRetry)
		}
		entry.pendingRetry = nil
	}
	return due
}

func (due dataObservabilityDueQuery) complete(now time.Time) {
	if due.scheduledQuery.schedule == nil {
		due.scheduledQuery.lastExecution = now
	}
}

func (due dataObservabilityDueQuery) retry() {
	due.scheduledQuery.pendingRetry = &due
}

func (c *Check) dataObservabilityQueryPlans() []doqueryactions.OracleQueryPlan {
	return doqueryactions.OracleQueryPlans(c.dataObservabilityConfigDigest, c.dataObservabilityInstanceDigest)
}

func (c *Check) dataObservabilityDueQueries(plans []doqueryactions.OracleQueryPlan, now time.Time) []dataObservabilityDueQuery {
	if !slices.EqualFunc(plans, c.dataObservabilityRemotePlans, func(a, b doqueryactions.OracleQueryPlan) bool {
		return a.Context == b.Context
	}) {
		previousTimeout := c.dataObservabilitySocketQueryTimeout()
		next := make(map[context.Context][]*dataObservabilityScheduledQuery, len(plans))
		for _, plan := range plans {
			entries, exists := c.dataObservabilityRemoteQueries[plan.Context]
			if !exists {
				var queries []config.DataObservabilityQuery
				if err := yaml.Unmarshal([]byte(plan.QueriesYAML), &queries); err != nil {
					log.Warnf("Unable to decode Oracle query actions for config %q: %v", plan.ConfigID, err)
					continue
				}
				entries = newDataObservabilityScheduledQueries(queries)
				for _, entry := range entries {
					entry.configID = plan.ConfigID
					entry.remoteCtx = plan.Context
				}
			}
			next[plan.Context] = entries
		}
		c.dataObservabilityRemotePlans = plans
		c.dataObservabilityRemoteQueries = next
		if c.dataObservabilityDB != nil && c.dataObservabilitySocketQueryTimeout() > previousTimeout {
			c.closeDataObservabilityConnection()
		}
	}

	if len(plans) == 0 {
		return getDueDataObservabilityQueries(c.dataObservabilityQueries, now)
	}
	var due []dataObservabilityDueQuery
	for _, plan := range plans {
		due = append(due, getDueDataObservabilityQueries(c.dataObservabilityRemoteQueries[plan.Context], now)...)
	}
	return due
}

func (c *Check) dataObservabilityQueryCurrent(entry *dataObservabilityScheduledQuery) bool {
	if entry.remoteCtx != nil {
		return entry.remoteCtx.Err() == nil
	}
	return len(c.dataObservabilityQueryPlans()) == 0
}

func (c *Check) collectDataObservability(ctx context.Context) error {
	dueQueries := c.dataObservabilityDueQueries(c.dataObservabilityQueryPlans(), c.clock.Now())
	if len(dueQueries) == 0 {
		return nil
	}
	c.dataObservabilityWorkerMu.Lock()
	emit := c.dataObservabilityEmitter
	c.dataObservabilityWorkerMu.Unlock()
	slices.SortStableFunc(dueQueries, func(a, b dataObservabilityDueQuery) int {
		if order := cmp.Compare(a.scheduledQuery.query.DBName, b.scheduledQuery.query.DBName); order != 0 {
			return order
		}
		return cmp.Compare(a.scheduledQuery.query.QueryTimeout, b.scheduledQuery.query.QueryTimeout)
	})
	var containers map[string]string
	for i, due := range dueQueries {
		if !c.dataObservabilityQueryCurrent(due.scheduledQuery) {
			continue
		}
		if containers == nil || c.dataObservabilityConn == nil {
			err := c.connectDataObservability(ctx)
			if err == nil {
				containers, err = c.dataObservabilityContainers(ctx)
			}
			if err != nil {
				c.closeDataObservabilityConnection()
				for _, pending := range dueQueries[i:] {
					pending.retry()
				}
				return err
			}
		}
		if !c.dataObservabilityQueryCurrent(due.scheduledQuery) {
			continue
		}
		query := due.scheduledQuery.query
		planCtx := due.scheduledQuery.remoteCtx
		runCtx := ctx
		var cancel context.CancelFunc
		var stop func() bool
		if planCtx != nil {
			runCtx, cancel = context.WithCancel(ctx)
			stop = context.AfterFunc(planCtx, cancel)
			if planCtx.Err() != nil {
				cancel()
			}
		}
		result, err := c.executeDataObservabilityQuery(runCtx, query, containers[query.DBName])
		if cancel != nil {
			stop()
			cancel()
			if ctx.Err() == nil && planCtx.Err() != nil {
				c.closeDataObservabilityConnection()
				continue
			}
		}
		if ctx.Err() != nil || shouldReconnect(err) || errors.Is(err, sql.ErrConnDone) {
			c.closeDataObservabilityConnection()
			if ctx.Err() != nil || !isDataObservabilityQueryFailure(err) {
				for _, pending := range dueQueries[i:] {
					pending.retry()
				}
				return errors.Join(ctx.Err(), err)
			}
		}
		due.complete(c.clock.Now())
		if err != nil {
			log.Warnf("Query failed for monitor_id=%d (%.3fs): %v | SQL: %s", query.MonitorID, result.Duration, err, query.Query)
		}
		if emit != nil && c.dataObservabilityQueryCurrent(due.scheduledQuery) {
			emit(due, result)
		}
	}
	return nil
}

func isDataObservabilityQueryFailure(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var code int
	var goOraErr *network.OracleError
	var godrorErr interface{ Code() int }
	switch {
	case errors.As(err, &goOraErr):
		code = goOraErr.ErrCode
	case errors.As(err, &godrorErr):
		code = godrorErr.Code()
		if code == 12161 {
			// ODPI-C marks a partial read as a call timeout with DPI-1067.
			timeout, ok := godrorErr.(interface{ Message() string })
			return ok && strings.HasPrefix(timeout.Message(), "DPI-1067:")
		}
	}
	// Cursor exhaustion, a canceled statement and an OCI call timeout end this monitor's execution.
	return code == 1000 || code == 1013 || code == 3156
}

func (c *Check) dataObservabilitySocketQueryTimeout() time.Duration {
	timeout := c.config.QueryTimeoutDuration()
	for _, entry := range c.dataObservabilityQueries {
		timeout = max(timeout, entry.query.QueryTimeoutDuration())
	}
	for _, entries := range c.dataObservabilityRemoteQueries {
		for _, entry := range entries {
			timeout = max(timeout, entry.query.QueryTimeoutDuration())
		}
	}
	return timeout
}

func (c *Check) connectDataObservability(ctx context.Context) error {
	if c.dataObservabilityConn != nil {
		pingCtx, cancel := context.WithTimeout(ctx, c.config.QueryTimeoutDuration())
		err := operationError(pingCtx, c.dataObservabilityConn.PingContext(pingCtx))
		cancel()
		if err == nil {
			return nil
		}
		c.closeDataObservabilityConnection()
		if ctx.Err() != nil || (!shouldReconnect(err) && !errors.Is(err, sql.ErrConnDone)) {
			return fmt.Errorf("ping data observability connection: %w", err)
		}
	}
	if c.dataObservabilityDB == nil {
		timeout := c.dataObservabilitySocketQueryTimeout()
		timeoutSeconds := int64((timeout-1)/time.Second) + 1
		socketTimeout := min(2*timeoutSeconds, math.MaxInt64/int64(time.Second))
		db, err := openOraclePool(c.connectionString(strconv.FormatInt(socketTimeout, 10)))
		if err != nil {
			return fmt.Errorf("open data observability connection: %w", err)
		}
		db.SetMaxOpenConns(1)
		c.dataObservabilityDB = db
	}
	acquireCtx, cancel := context.WithTimeout(ctx, c.config.QueryTimeoutDuration())
	defer cancel()
	conn, err := c.dataObservabilityDB.Connx(acquireCtx)
	if err != nil {
		c.closeDataObservabilityConnection()
		return fmt.Errorf("acquire data observability connection: %w", err)
	}
	c.dataObservabilityConn = conn
	if err := conn.PingContext(acquireCtx); err != nil {
		c.closeDataObservabilityConnection()
		return fmt.Errorf("ping data observability connection: %w", err)
	}
	if err := conn.GetContext(acquireCtx, &c.dataObservabilityInitialContainer, dataObservabilityCurrentContainerQuery); err != nil {
		c.closeDataObservabilityConnection()
		return fmt.Errorf("identify data observability container: %w", err)
	}
	c.dataObservabilityActiveContainer = c.dataObservabilityInitialContainer
	return nil
}

func (c *Check) closeDataObservabilityConnection() {
	if c.dataObservabilityConn != nil {
		if err := c.dataObservabilityConn.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
			log.Warnf("%s failed to close data observability session: %v", c.logPrompt, err)
		}
		c.dataObservabilityConn = nil
	}
	closeDatabase(c, c.dataObservabilityDB)
	c.dataObservabilityDB = nil
	c.dataObservabilityInitialContainer = ""
	c.dataObservabilityActiveContainer = ""
}

func (c *Check) switchDataObservabilityContainer(ctx context.Context, container string) error {
	if container == c.dataObservabilityActiveContainer {
		return nil
	}
	if _, err := c.dataObservabilityConn.ExecContext(ctx, schemaSwitchContainerSQL(container)); err != nil {
		c.dataObservabilityActiveContainer = ""
		return err
	}
	c.dataObservabilityActiveContainer = container
	return nil
}

func (c *Check) dataObservabilityContainers(ctx context.Context) (map[string]string, error) {
	containers := make(map[string]string)
	initialContainer := c.dataObservabilityInitialContainer
	if !c.multitenant || c.connectedToPdb {
		containers[c.getFullPDBName(initialContainer)] = initialContainer
		return containers, nil
	}
	queryCtx, cancel := context.WithTimeout(ctx, c.config.QueryTimeoutDuration())
	defer cancel()
	if err := c.switchDataObservabilityContainer(queryCtx, initialContainer); err != nil {
		return nil, fmt.Errorf("restore data observability container: %w", err)
	}
	rows, err := c.dataObservabilityConn.QueryxContext(queryCtx, dataObservabilityContainersQuery)
	if err != nil {
		return nil, fmt.Errorf("discover data observability containers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		containers[c.getFullPDBName(name)] = name
	}
	return containers, rows.Err()
}

func isDataObservabilitySelect(query string) bool {
	lexer := sqllexer.New(query, sqllexer.WithDBMS(sqllexer.DBMSOracle))
	var withClause bool
	for {
		token := lexer.Scan()
		switch token.Type {
		case sqllexer.SPACE, sqllexer.COMMENT, sqllexer.MULTILINE_COMMENT:
			continue
		case sqllexer.EOF, sqllexer.ERROR:
			return false
		}
		if token.Value == "(" && !withClause {
			continue
		}
		word := dataObservabilitySQLWord.FindString(token.Value)
		if withClause {
			return !strings.EqualFold(word, "FUNCTION") && !strings.EqualFold(word, "PROCEDURE")
		}
		switch strings.ToUpper(word) {
		case "SELECT":
			return true
		case "WITH":
			// The lexer can include an adjacent quoted CTE name in this token.
			if strings.HasPrefix(token.Value[len(word):], `"`) {
				return true
			}
			withClause = true
		default:
			return false
		}
	}
}

func (c *Check) executeDataObservabilityQuery(ctx context.Context, query config.DataObservabilityQuery, container string) (result dataObservabilityQueryResult, err error) {
	start := c.clock.Now()
	result.startedAt = start
	result.Columns = []string{}
	result.Rows = [][]any{}
	queryCtx, cancel := context.WithTimeout(ctx, query.QueryTimeoutDuration())
	defer cancel()
	defer func() {
		err = errors.Join(err, queryCtx.Err())
		result.Duration = c.clock.Since(start).Seconds()
		if err != nil {
			result.setError(err)
		} else {
			result.Status = "success"
			result.RowCount = len(result.Rows)
		}
	}()
	if err := queryCtx.Err(); err != nil {
		return result, err
	}
	if container == "" || c.cdbName == "" {
		return result, fmt.Errorf("database %q is not reachable from this Oracle integration", query.DBName)
	}
	if !isDataObservabilitySelect(query.Query) {
		return result, errors.New("only SELECT statements are supported")
	}
	if c.multitenant && !c.connectedToPdb {
		if err := c.switchDataObservabilityContainer(queryCtx, container); err != nil {
			return result, fmt.Errorf("select container %q: %w", container, err)
		}
	}
	var options []any
	var driverConn godror.Conn
	if c.dataObservabilityDB.DriverName() == common.Godror {
		driverConn, err = godror.DriverConn(queryCtx, c.dataObservabilityConn)
		if err != nil {
			return result, err
		}
		// String fetching makes NULL and empty CLOBs indistinguishable.
		options = append(options, godror.LobAsReader())
	}
	rows, err := c.dataObservabilityConn.QueryxContext(queryCtx, query.Query, options...)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	result.Columns, err = rows.Columns()
	if err != nil {
		return result, err
	}
	if len(result.Columns) == 0 {
		return result, errors.New("Query returned no result set — only SELECT statements are supported")
	}
	result.columnTypes, err = rows.ColumnTypes()
	if err != nil {
		return result, err
	}
	// The drivers can create cursor or object handles for these columns while fetching rows.
	for _, column := range result.columnTypes {
		switch typ := column.DatabaseTypeName(); typ {
		case "OBJECT", "SYS_REFCURSOR", "REFCURSOR":
			return result, fmt.Errorf("unsupported Oracle result column %q of type %s", column.Name(), typ)
		}
	}
	remaining := dataObservabilityMaxResultBytes - (4 + len(result.Columns) - 1) // Rows and columns array brackets and column separators.
	for _, column := range result.Columns {
		remaining -= dataObservabilityJSONStringSize(column)
	}
	if remaining < 0 {
		return result, errDataObservabilityResultTooLarge
	}
	if driverConn != nil {
		// godror stops watching for cancellation after the statement executes.
		stop := watchDataObservabilityFetch(queryCtx, driverConn.Break)
		defer stop()
	}
	for len(result.Rows) < dataObservabilityMaxResultRows && rows.Next() {
		if err := queryCtx.Err(); err != nil {
			return result, err
		}
		values, err := rows.SliceScan()
		if err != nil {
			return result, err
		}
		rowSize := 2 + len(values) - 1 // Row brackets and column separators.
		if len(result.Rows) > 0 {
			rowSize++
		}
		for i, value := range values {
			if rowSize > remaining {
				return result, errDataObservabilityResultTooLarge
			}
			if lob, ok := value.(*godror.Lob); ok {
				// Hold the driver connection so cancellation cannot close the rows
				// and free their LOB locator while OCI is reading it.
				var readErr error
				err = godror.Raw(queryCtx, c.dataObservabilityConn, func(godror.Conn) error {
					value, readErr = readDataObservabilityLob(queryCtx, lob, remaining-rowSize)
					return nil
				})
				err = errors.Join(err, readErr)
				if err != nil {
					return result, err
				}
				values[i] = value
			}
			valueSize, err := dataObservabilityJSONValueSize(value, result.columnTypes[i].DatabaseTypeName())
			if err != nil {
				result.encodingErr = err
				result.Rows = [][]any{}
				return result, rows.Err()
			}
			rowSize += valueSize
		}
		if rowSize > remaining {
			return result, errDataObservabilityResultTooLarge
		}
		remaining -= rowSize
		result.rowsSize += rowSize
		result.Rows = append(result.Rows, values)
	}
	return result, rows.Err()
}

type dataObservabilityLobReader struct {
	ctx context.Context
	io.Reader
}

func (r dataObservabilityLobReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func watchDataObservabilityFetch(ctx context.Context, interrupt func() error) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = interrupt()
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func readDataObservabilityLob(ctx context.Context, lob *godror.Lob, maxBytes int) (any, error) {
	if lob == nil || lob.Reader == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// EMPTY_CLOB() and EMPTY_BLOB() have a length, but OCI can reject
	// godror's request for their chunk size with ORA-22275.
	size, err := lob.Size()
	if err != nil && !errors.Is(err, godror.ErrCLOB) {
		return nil, err
	}
	if size == 0 {
		if lob.IsClob {
			return "", nil
		}
		return []byte{}, nil
	}
	if size > int64(maxBytes) {
		return nil, errDataObservabilityResultTooLarge
	}
	// godror borrows the locator from the row, which releases it on close.
	data, err := io.ReadAll(io.LimitReader(dataObservabilityLobReader{ctx: ctx, Reader: lob}, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, errDataObservabilityResultTooLarge
	}
	if lob.IsClob {
		return string(data), nil
	}
	return data, nil
}

func (c *Check) newDataObservabilityEmitter() (func(dataObservabilityDueQuery, dataObservabilityQueryResult), func(), error) {
	sender, err := c.GetSender()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize data observability sender: %w", err)
	}
	var baseTags []string
	for _, tag := range c.tags {
		if !strings.HasPrefix(tag, "dd.internal") {
			baseTags = append(baseTags, tag)
		}
	}
	localConfigID := c.config.DataObservability.ConfigID
	hostname, port, runClock := c.dbHostname, c.config.Port, c.clock
	emitResult := func(due dataObservabilityDueQuery, result dataObservabilityQueryResult) {
		query := due.scheduledQuery.query
		configID := due.scheduledQuery.configID
		if configID == "" {
			configID = localConfigID
		}
		var entity any = map[string]any{}
		if query.Entity != nil {
			entity = query.Entity
		}
		event := dataObservabilityEvent{
			Timestamp: runClock.Now().UnixMilli(), ConfigID: configID,
			DBType: "oracle", DBHost: hostname, DBPort: port,
			DBName: query.DBName, MonitorID: query.MonitorID, Query: query.Query,
			Entity: entity, CustomSQLSelectFields: query.CustomSQLSelectFields,
			dataObservabilityQueryResult: result,
		}
		payload, err := event.marshal()
		if errors.Is(err, errDataObservabilityResultTooLarge) && result.Status != "error" {
			log.Warnf("Query failed for monitor_id=%d (%.3fs): %v | SQL: %s", query.MonitorID, result.Duration, err, query.Query)
			result.setError(err)
			event.dataObservabilityQueryResult = result
			payload, err = event.marshal()
		}

		tags := slices.Clone(baseTags)
		if configID != "" {
			tags = append(tags, "config_id:"+configID)
		}
		tags = append(tags, "db_type:oracle", fmt.Sprintf("monitor_id:%d", query.MonitorID))
		sender.Gauge("dd.oracle.data_observability.query_execution_time", result.Duration, hostname, slices.Clone(tags))
		sender.Count("dd.oracle.data_observability.query_executions", 1, hostname, append(slices.Clone(tags), "status:"+result.Status))
		mode := "interval"
		if due.scheduledQuery.schedule != nil {
			mode = "cron"
		}
		lateness := max(0, result.startedAt.Sub(due.scheduledTime).Seconds())
		sender.Gauge("dd.oracle.data_observability.query_fire_lateness_seconds", lateness, hostname, append(slices.Clone(tags), "mode:"+mode))

		if err != nil {
			log.Warnf("Failed to emit metrics/event for monitor_id=%d: %v", query.MonitorID, err)
			excClass := reflect.TypeOf(err)
			if excClass.Kind() == reflect.Pointer {
				excClass = excClass.Elem()
			}
			sender.Count("dd.oracle.data_observability.emit_failures", 1, hostname, append(tags, "exc_class:"+excClass.Name()))
			return
		}
		log.Debugf("Query result for monitor_id=%d: status=%s row_count=%d", query.MonitorID, result.Status, result.RowCount)
		sender.EventPlatformEvent(payload, "do-query-results")
	}
	emitBatchFailure := func() {
		sender.Count("dd.oracle.async_job.error", 1, hostname, append(slices.Clone(baseTags), "job:data-observability"))
	}
	return emitResult, emitBatchFailure, nil
}

func (e dataObservabilityEvent) marshal() ([]byte, error) {
	if e.encodingErr != nil {
		return nil, e.encodingErr
	}
	if len(e.Query)+len(e.ConfigID)+len(e.DBHost)+len(e.DBName) > dataObservabilityMaxResultBytes-e.rowsSize {
		return nil, errDataObservabilityResultTooLarge
	}
	envelope := e
	if len(e.Rows) > 0 {
		envelope.Rows = [][]any{}
	}
	payload, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	if e.rowsSize > dataObservabilityMaxResultBytes-len(payload) {
		return nil, errDataObservabilityResultTooLarge
	}
	if len(e.Rows) == 0 {
		return payload, nil
	}

	rows := make([][]any, len(e.Rows))
	for i, row := range e.Rows {
		rows[i] = make([]any, len(row))
		for j, value := range row {
			var databaseType string
			if j < len(e.columnTypes) {
				databaseType = e.columnTypes[j].DatabaseTypeName()
			}
			normalized, err := normalizeDataObservabilityValue(value, databaseType)
			if err != nil {
				return nil, err
			}
			rows[i][j] = normalized
		}
	}
	e.Rows = rows
	payload, err = json.Marshal(e)
	if len(payload) > dataObservabilityMaxResultBytes {
		return nil, errDataObservabilityResultTooLarge
	}
	return payload, err
}

func dataObservabilityJSONValueSize(value any, databaseType string) (int, error) {
	if v, ok := value.([]byte); ok && len(v) > dataObservabilityMaxResultBytes {
		return len(v), nil
	}
	normalized, err := normalizeDataObservabilityValue(value, databaseType)
	if err != nil {
		return 0, err
	}
	if v, ok := normalized.(string); ok {
		return dataObservabilityJSONStringSize(v), nil
	}
	encoded, err := json.Marshal(normalized)
	return len(encoded), err
}

func dataObservabilityJSONStringSize(value string) int {
	size := len(value) + 2
	if size > dataObservabilityMaxResultBytes {
		return size
	}
	for i := 0; i < len(value); {
		b := value[i]
		if b < utf8.RuneSelf {
			switch b {
			case '\\', '"', '\b', '\f', '\n', '\r', '\t':
				size++
			default:
				if b < ' ' || b == '<' || b == '>' || b == '&' {
					size += 5
				}
			}
			i++
			continue
		}
		char, width := utf8.DecodeRuneInString(value[i:])
		switch {
		case width == 1:
			size += 5
		case char == '\u2028' || char == '\u2029':
			size += 3
		}
		i += width
	}
	return size
}

func normalizeDataObservabilityValue(value any, databaseType string) (any, error) {
	switch v := value.(type) {
	case nil, bool, int64, uint64:
		return v, nil
	case string:
		if databaseType == "NUMBER" {
			if v == "" {
				return nil, nil
			}
			number, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return nil, err
			}
			switch {
			case strings.HasPrefix(v, "."):
				v = "0" + v
			case strings.HasPrefix(v, "-."):
				v = "-0" + v[1:]
			case strings.HasPrefix(v, "+."):
				v = "0" + v[1:]
			}
			if json.Valid([]byte(v)) {
				return json.Number(v), nil
			}
			return normalizeDataObservabilityValue(number, "")
		}
		if v == "" {
			switch databaseType {
			case "VARCHAR2", "NVARCHAR2", "CHAR", "NCHAR", "LONG", "XMLTYPE":
				return nil, nil
			}
		}
		return v, nil
	case godror.Number:
		return normalizeDataObservabilityValue(string(v), "NUMBER")
	case float64:
		// The Python integrations use orjson, which encodes non-finite floats as null.
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, nil
		}
		return v, nil
	case float32:
		return normalizeDataObservabilityValue(float64(v), databaseType)
	case []byte:
		if !utf8.Valid(v) {
			return nil, &json.UnsupportedValueError{Value: reflect.ValueOf(v), Str: "invalid UTF-8"}
		}
		return string(v), nil
	case time.Time:
		layout := "2006-01-02T15:04:05"
		if v.Nanosecond()/1000 != 0 {
			layout += ".000000"
		}
		switch databaseType {
		case "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITH LOCAL TIME ZONE", "TimeStampTZ_DTY", "TimeStampTZ", "TimeStampLTZ_DTY", "TimeStampeLTZ":
			layout += "-07:00"
		}
		return v.Format(layout), nil
	default:
		return nil, &json.UnsupportedTypeError{Type: reflect.TypeOf(value)}
	}
}
