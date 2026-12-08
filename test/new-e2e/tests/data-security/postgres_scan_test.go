// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	pgcomp "github.com/DataDog/datadog-agent/test/e2e-framework/components/integration/postgres"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
)

// accountRow columns must not change. Omit balance (rewritten by
// test/e2e-framework/components/integration/postgres/postgres-workload.sh)
// and created_at.
type accountRow struct {
	ID    int64
	Owner string
}

// postgresScanEnv is a host Agent plus a Dockerized PostgreSQL workload on the same VM.
type postgresScanEnv struct {
	RemoteHost *components.RemoteHost
	Agent      *components.RemoteHostAgent
	FakeIntake *components.FakeIntake
	Docker     *components.RemoteHostDocker
}

type postgresScanSuite struct {
	e2e.BaseSuite[postgresScanEnv]
}

func TestPostgresScanFixtures(t *testing.T) {
	assertScanFixtures(t, postgresEngine)
}

func TestDataSecurityPostgresScan(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &postgresScanSuite{}, e2e.WithPulumiProvisioner(
		postgresScanProvisioner(agentparams.WithIntegration("datasecurity.d", postgresEngine.checkConfig())), nil))
}

func (s *postgresScanSuite) TestPackagedCheckLoadsAndEmitsSDSResult() {
	before := s.fetchAccounts()
	require.NotEmpty(s.T(), before, "accounts should be seeded before the scan")
	runScanScenarios(s, postgresEngine)
	s.assertAccountsUnchanged(before)
}

func (s *postgresScanSuite) scanTargets() (*components.RemoteHostAgent, *components.FakeIntake) {
	return s.Env().Agent, s.Env().FakeIntake
}

// assertAccountsUnchanged queries Postgres on the host (not via SDS) so a
// mutation that ran and then failed later still fails the test.
func (s *postgresScanSuite) assertAccountsUnchanged(before []accountRow) {
	after := s.fetchAccounts()
	require.Equal(s.T(), before, after, "accounts rows changed; a scan query mutated the table")
}

func (s *postgresScanSuite) fetchAccounts() []accountRow {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := s.openPostgres(ctx)
	require.NoError(s.T(), err)
	defer conn.Close(context.Background())

	rows, err := conn.Query(ctx, `SELECT id, owner FROM accounts ORDER BY id`)
	require.NoError(s.T(), err)
	defer rows.Close()

	var out []accountRow
	for rows.Next() {
		var row accountRow
		err := rows.Scan(&row.ID, &row.Owner)
		require.NoError(s.T(), err)
		out = append(out, row)
	}
	require.NoError(s.T(), rows.Err())
	return out
}

func (s *postgresScanSuite) openPostgres(ctx context.Context) (*pgx.Conn, error) {
	dsn := fmt.Sprintf(
		"postgres://postgres:postgres_admin_pw@127.0.0.1:%d/%s?sslmode=disable",
		pgcomp.MonitorPort,
		pgcomp.MonitorDBName,
	)
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	// Reach Postgres on the VM loopback through the SSH session.
	cfg.DialFunc = func(_ context.Context, _, _ string) (net.Conn, error) {
		return s.Env().RemoteHost.DialPort(uint16(pgcomp.MonitorPort))
	}
	return pgx.ConnectConfig(ctx, cfg)
}
