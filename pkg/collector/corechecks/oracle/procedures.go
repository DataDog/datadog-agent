// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build oracle

package oracle

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/oracle/common"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const maxProcedureMetadataLookups = 20
const maxProcedureSourceBytes = 32000

type procedureKey struct {
	ContainerID  int64
	ObjectID     uint64
	SubprogramID uint64
}

type procedureMetadata struct {
	Name      string
	Signature string
}

func procedureKeyForSample(sample OracleActivityRowDB) procedureKey {
	key := procedureKey{ContainerID: sample.ConID}
	if sample.PLSQLEntryObjectID != nil {
		key.ObjectID = *sample.PLSQLEntryObjectID
	}
	if sample.PLSQLEntrySubprogramID != nil {
		key.SubprogramID = *sample.PLSQLEntrySubprogramID
	}
	return key
}

func activityQueryWithProcedureContext(query string, multitenant bool) string {
	container := "0"
	if multitenant {
		container = "NVL(p.con_id, 0)"
	}
	return fmt.Sprintf(`SELECT a.*, %s con_id, p.sql_exec_id, p.prev_exec_id,
        p.plsql_entry_object_id, p.plsql_entry_subprogram_id,
        p.plsql_object_id, p.plsql_subprogram_id, p.fixed_table_sequence,
        sq.program_id sql_program_id, sq.program_line# sql_program_line
    FROM (%s) a
    LEFT JOIN v$session p ON p.sid = a.sid AND p.serial# = a.serial#
        AND (p.sql_id = a.sql_id OR (p.sql_id IS NULL AND a.sql_id IS NULL))
    LEFT JOIN v$sql sq ON sq.sql_id = p.sql_id AND sq.child_number = p.sql_child_number %s`, container, query, procedureContainerJoin(multitenant))
}

func procedureContainerJoin(multitenant bool) string {
	if multitenant {
		return "AND sq.con_id = p.con_id"
	}
	return ""
}

func (c *Check) collectProcedureMetadata(samples []OracleActivityRowDB) map[procedureKey]procedureMetadata {
	result := make(map[procedureKey]procedureMetadata)
	if c.procedureMetadataCache == nil {
		c.procedureMetadataCache = newCache(5)
	}
	// Bound both memory and database work when applications generate many PL/SQL objects.
	if c.procedureMetadataCache.ItemCount() > 10000 {
		c.procedureMetadataCache.Flush()
	}
	ctx, cancel := context.WithTimeout(context.Background(), min(2*time.Second, c.config.QueryTimeoutDuration()))
	defer cancel()
	lookups := 0
	for _, sample := range samples {
		key := procedureKeyForSample(sample)
		if key.ObjectID == 0 {
			continue
		}
		if _, found := result[key]; found {
			continue
		}
		cacheKey := fmt.Sprintf("%d:%d:%d", key.ContainerID, key.ObjectID, key.SubprogramID)
		if cached, found := c.procedureMetadataCache.Get(cacheKey); found {
			result[key] = cached.(procedureMetadata)
			continue
		}
		metadata := procedureMetadata{Name: fmt.Sprintf("%s.OBJECT#%d.SUBPROGRAM#%d", quoteProcedureIdentifier(sample.PdbName.String), key.ObjectID, key.SubprogramID)}
		metadata.Signature = common.GetQuerySignature("oracle procedure " + c.dbInstanceIdentifier + ":" + c.cdbName + ":" + metadata.Name)
		result[key] = metadata
		if lookups >= maxProcedureMetadataLookups || ctx.Err() != nil {
			continue
		}
		lookups++
		resolved, err := c.getProcedureMetadata(ctx, key, sample.PdbName.String)
		if resolved.Name != "" {
			metadata = resolved
		}
		retention := 5 * time.Minute
		if err != nil {
			// Old installations may lack dictionary access; samples still retain numeric IDs.
			log.Debugf("%s procedure metadata unavailable: %s", c.logPrompt, err)
			retention = time.Minute
		}
		c.procedureMetadataCache.Set(cacheKey, metadata, retention)
		result[key] = metadata
	}
	return result
}

const procedureObjectQuery = `SELECT /* DD_PROCEDURE */ owner, object_name, object_type
    FROM dba_objects WHERE object_id = :object_id`

const procedureSubprogramQuery = `SELECT /* DD_PROCEDURE */ procedure_name
    FROM all_procedures WHERE object_id = :object_id AND subprogram_id = :subprogram_id`

const procedureSourceQuery = `SELECT /* DD_PROCEDURE */ text FROM all_source
    WHERE owner = :owner AND name = :name AND type = :type
    ORDER BY line`

func (c *Check) getProcedureMetadata(ctx context.Context, key procedureKey, pdb string) (procedureMetadata, error) {
	var metadata procedureMetadata
	conn, err := c.db.Connx(ctx)
	if err != nil {
		return metadata, err
	}
	defer conn.Close()
	if c.multitenant {
		var currentID int64
		if err := conn.QueryRowxContext(ctx, "SELECT TO_NUMBER(SYS_CONTEXT('USERENV', 'CON_ID')) FROM dual").Scan(&currentID); err != nil {
			return metadata, err
		}
		if currentID != key.ContainerID {
			if pdb == "" {
				return metadata, fmt.Errorf("container name missing for procedure in container %d", key.ContainerID)
			}
			// A changed session must never return to the check's shared connection pool,
			// including when cancellation prevents a restore operation.
			defer func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }()
			if _, err := conn.ExecContext(ctx, schemaSwitchContainerSQL(pdb)); err != nil {
				return metadata, err
			}
			if err := conn.QueryRowxContext(ctx, "SELECT TO_NUMBER(SYS_CONTEXT('USERENV', 'CON_ID')) FROM dual").Scan(&currentID); err != nil {
				return metadata, err
			}
			if currentID != key.ContainerID {
				return metadata, fmt.Errorf("procedure container changed: expected %d, got %d", key.ContainerID, currentID)
			}
		}
	}
	var owner, name, objectType string
	if err := conn.QueryRowxContext(ctx, procedureObjectQuery, key.ObjectID).Scan(&owner, &name, &objectType); err != nil {
		return metadata, err
	}
	metadata.Name = quoteProcedureIdentifier(owner) + "." + quoteProcedureIdentifier(name)
	if key.SubprogramID != 0 && (objectType == "PACKAGE" || objectType == "PACKAGE BODY" || objectType == "TYPE" || objectType == "TYPE BODY") {
		var subprogram sql.NullString
		err := conn.QueryRowxContext(ctx, procedureSubprogramQuery, key.ObjectID, key.SubprogramID).Scan(&subprogram)
		if err != nil || !subprogram.Valid {
			err = conn.QueryRowxContext(ctx, strings.Replace(procedureSubprogramQuery, "all_procedures", "dba_procedures", 1), key.ObjectID, key.SubprogramID).Scan(&subprogram)
		}
		if err == nil && subprogram.Valid {
			metadata.Name += "." + quoteProcedureIdentifier(subprogram.String)
		} else {
			metadata.Name += fmt.Sprintf(".#%d", key.SubprogramID)
		}
	}
	metadata.Signature = common.GetQuerySignature(fmt.Sprintf("oracle procedure %s:%s:%s:%s:%d", c.dbInstanceIdentifier, c.cdbName, pdb, metadata.Name, key.SubprogramID))
	if objectType == "PACKAGE" || objectType == "TYPE" {
		objectType += " BODY"
	}
	for _, query := range []string{procedureSourceQuery, strings.Replace(procedureSourceQuery, "all_source", "dba_source", 1)} {
		rows, err := conn.QueryxContext(ctx, query, owner, name, objectType)
		if err != nil {
			continue
		}
		var source strings.Builder
		complete := true
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil || source.Len()+len(line) > maxProcedureSourceBytes {
				complete = false
				break
			}
			source.WriteString(line)
		}
		err = rows.Err()
		_ = rows.Close()
		if !complete || err != nil {
			return metadata, nil
		}
		if source.Len() > 0 {
			if signature := c.sendProcedureSource(metadata, pdb, source.String(), key.SubprogramID); signature != "" {
				metadata.Signature = signature
			}
			break
		}
	}
	return metadata, nil
}

func quoteProcedureIdentifier(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

func (c *Check) sendProcedureSource(metadata procedureMetadata, pdb, source string, subprogramID uint64) string {
	statement, err := c.GetObfuscatedStatement(c.LazyInitObfuscator(), source)
	if err != nil || statement.Statement == "" {
		return ""
	}
	metadata.Signature = common.GetQuerySignature(fmt.Sprintf("oracle procedure %s:%d %s", metadata.Name, subprogramID, statement.Statement))
	payload := FQTPayload{
		Timestamp: float64(c.clock.Now().UnixMilli()), Host: c.dbHostname,
		DatabaseInstance: c.dbInstanceIdentifier, AgentVersion: c.agentVersion,
		Source: common.IntegrationName, Tags: c.tagsString, DBMType: "fqt",
		FQTDB: FQTDB{Instance: pdb, QuerySignature: metadata.Signature,
			ProcedureName: metadata.Name, ProcedureSignature: metadata.Signature,
			Statement:     statement.Statement,
			FQTDBMetadata: FQTDBMetadata{Tables: statement.Tables, Commands: statement.Commands}},
		FQTDBOracle: FQTDBOracle{CDBName: c.cdbName},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sender, err := c.GetSender()
	if err == nil {
		sender.EventPlatformEvent(encoded, "dbm-samples")
	}

	return metadata.Signature
}
