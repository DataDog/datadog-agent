// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build oracle

package oracle

import (
	"context"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/oracle/common"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/jmoiron/sqlx"
	go_ora "github.com/sijms/go-ora/v2"
)

func buildGoOraURL(c *Check, socketTimeout string) string {
	connectionOptions := map[string]string{"TIMEOUT": socketTimeout}
	if c.config.Schemas.Enabled {
		connectionOptions["PREFETCH_ROWS"] = "100"
	}
	if c.config.Protocol == "TCPS" {
		connectionOptions["SSL"] = "TRUE"
		if c.config.Wallet != "" {
			connectionOptions["WALLET"] = c.config.Wallet
		}
	}
	return go_ora.BuildUrl(c.config.Server, c.config.Port, c.config.ServiceName, c.config.Username, c.config.Password, connectionOptions)
}

func (c *Check) connectionString(socketTimeout string) (string, string) {
	var connStr string
	var oracleDriver string
	if c.config.TnsAlias != "" {
		connStr = fmt.Sprintf(`user="%s" password="%s" connectString="%s"`, c.config.Username, c.config.Password, c.config.TnsAlias)
		oracleDriver = common.Godror
	} else {
		if c.config.InstanceConfig.OracleClient {
			oracleDriver = common.Godror
			protocolString := ""
			walletString := ""
			if c.config.Protocol == "TCPS" {
				protocolString = "tcps://"
				if c.config.Wallet != "" {
					walletString = "?wallet_location=" + c.config.Wallet
				}
			}
			connStr = fmt.Sprintf(`user="%s" password="%s" connectString="%s%s:%d/%s%s"`, c.config.Username, c.config.Password, protocolString, c.config.Server, c.config.Port, c.config.ServiceName, walletString)
		} else {
			oracleDriver = "oracle"
			connStr = buildGoOraURL(c, socketTimeout)

			// Workaround for named binds, see https://github.com/jmoiron/sqlx/issues/854#issuecomment-1504070464
			sqlx.BindDriver("oracle", sqlx.NAMED)
		}
	}
	return oracleDriver, connStr
}

func openOraclePool(oracleDriver, connStr string) (*sqlx.DB, error) {
	if oracleDriver == common.GoOra {
		return openGoOraPool(connStr)
	}
	return sqlx.Open(oracleDriver, connStr)
}

// Connect establishes a connection to an Oracle instance and returns an open connection to the database.
func (c *Check) Connect() (*sqlx.DB, error) {
	oracleDriver, connStr := c.connectionString(c.config.SocketTimeoutString())
	c.driver = oracleDriver

	log.Infof("%s driver: %s", c.logPrompt, oracleDriver)

	db, err := openOraclePool(oracleDriver, connStr)
	if err != nil {
		closeDatabase(c, db)
		return nil, fmt.Errorf("failed to connect to oracle instance: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.config.QueryTimeoutDuration())
	err = db.PingContext(ctx)
	err = operationError(ctx, err)
	cancel()
	if err != nil {
		closeDatabase(c, db)
		return nil, fmt.Errorf("failed to ping oracle instance: %w", err)
	}

	db.SetMaxOpenConns(MAX_OPEN_CONNECTIONS)

	if c.config.AgentSQLTrace.Enabled {
		db.SetMaxOpenConns(1)
		if err := c.enableSessionTrace(context.Background(), db); err != nil {
			closeDatabase(c, db)
			return nil, err
		}
		if c.config.AgentSQLTrace.TracedRuns == 0 {
			c.config.AgentSQLTrace.TracedRuns = DEFAULT_SQL_TRACED_RUNS
		}
	}

	return db, nil
}

func (c *Check) enableSessionTrace(ctx context.Context, db sqlx.ExecerContext) error {
	err := execWithDeadline(ctx, c, db, "ALTER SESSION SET tracefile_identifier='DDAGENT'")
	if err != nil {
		if shouldReconnect(err) {
			return err
		}
		log.Warnf("%s failed to set tracefile_identifier: %v", c.logPrompt, err)
	}

	// Work around go-ora's PL/SQL bool binding issue.
	binds := assertBool(c.config.AgentSQLTrace.Binds)
	waits := assertBool(c.config.AgentSQLTrace.Waits)
	setEventsStatement := fmt.Sprintf("BEGIN dbms_monitor.session_trace_enable (binds => %t, waits => %t); END;", binds, waits)
	log.Tracef("%s trace statement: %s", c.logPrompt, setEventsStatement)
	err = execWithDeadline(ctx, c, db, setEventsStatement)
	if err != nil {
		if shouldReconnect(err) {
			return err
		}
		log.Errorf("%s failed to set SQL trace: %v", c.logPrompt, err)
	}
	return nil
}

func closeDatabase(c *Check, db *sqlx.DB) {
	if db != nil {
		if err := db.Close(); err != nil {
			log.Warnf("%s failed to close oracle connection: %s", c.logPrompt, err.Error())
		}
	}
}
