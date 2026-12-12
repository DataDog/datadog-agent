// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package datasecurity schedules one-off Data Security checks triggered via Remote Configuration.
package datasecurity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	"github.com/DataDog/datadog-agent/pkg/config/remote/data"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	yaml "go.yaml.in/yaml/v3"
)

// TODO(dsec-215): mutualize code principles with datastreams/kafka_actions.go.

const (
	// dataSecurityCheckName is the Rust shared-library check scheduled on a scan task.
	dataSecurityCheckName = "datasecurity"

	postgresIntegrationName = "postgres"
	postgresPlatform        = "postgres"
	// defaultPostgresPort is used when the matched instance omits the port.
	defaultPostgresPort = 5432

	mysqlIntegrationName = "mysql"
	mysqlPlatform        = "mysql"
	// defaultMySQLPort is used when the matched instance omits the port.
	defaultMySQLPort = 3306

	// ssl modes kept as is when `data_security.enforce_ssl` is set; weaker ones are elevated to sslRequire.
	// The datasecurity check takes the same modes for both engines.
	sslRequire    = "require"
	sslVerifyCA   = "verify-ca"
	sslVerifyFull = "verify-full"
	// rcSubscriptionRetryInterval is how often we re-check for a supported integration.
	rcSubscriptionRetryInterval = 10 * time.Second
)

// platform is a database platform the provider schedules sub tasks for: the DBM integration
// it resolves connections from, and how it builds the check connection from a matched instance.
type platform struct {
	integration     string
	buildConnection func(instance map[string]any, e entity, enforceSSL bool) (connection, error)
}

// platforms is keyed by entity.platform.
var platforms = map[string]platform{
	postgresPlatform: {integration: postgresIntegrationName, buildConnection: buildPostgresConnection},
	mysqlPlatform:    {integration: mysqlIntegrationName, buildConnection: buildMySQLConnection},
}

// hasSupportedIntegration reports whether an integration of any supported platform is configured.
func hasSupportedIntegration(ac autodiscovery.Component) bool {
	for _, config := range ac.GetAllConfigs() {
		for _, p := range platforms {
			if config.Name == p.integration {
				return true
			}
		}
	}
	return false
}

// controller schedules one-off datasecurity checks from Data Security DB scan task RC updates.
type controller struct {
	ac            autodiscovery.Component
	rcclient      rcclient.Component
	configChanges chan integration.ConfigChanges
	closeMutex    sync.RWMutex
	closed        bool

	// scheduledByPath holds the config scheduled per RC path: at most one task per path.
	scheduledByPath map[string]integration.Config

	// enforceSSL elevates weak postgres ssl modes to require (`data_security.enforce_ssl`).
	enforceSSL bool
}

// NewController creates a Data Security controller. Only call it when both `data_security.enabled`
// and `shared_library_check.enabled` are set (see configUtils.IsDataSecurityEnabled).
// enforceSSL is the value of `data_security.enforce_ssl`.
func NewController(ac autodiscovery.Component, rcclient rcclient.Component, enforceSSL bool) types.ConfigProvider {
	c := &controller{
		ac:         ac,
		rcclient:   rcclient,
		enforceSSL: enforceSSL,
		// TODO(dsec-198): include backpressure to avoid blocking indefinitely
		configChanges:   make(chan integration.ConfigChanges, 10),
		scheduledByPath: make(map[string]integration.Config),
	}
	// Send an empty initial sync so Autodiscovery's config poller unblocks startup; real configs
	// are streamed later as scan tasks arrive over RC.
	c.configChanges <- integration.ConfigChanges{}
	// Subscribe immediately when a supported integration is already configured; otherwise
	// poll until one appears.
	if !c.subscribeIfReady() {
		go c.manageSubscriptionToRC()
	}
	return c
}

// subscribeIfReady subscribes to the Data Security RC product once a supported integration is
// configured. It reports whether the subscription happened.
func (c *controller) subscribeIfReady() bool {
	if !hasSupportedIntegration(c.ac) {
		return false
	}
	c.rcclient.Subscribe(data.ProductDataSecurityDBScanTasks, c.update)
	return true
}

// manageSubscriptionToRC polls until a supported integration is configured, then subscribes to RC.
// TODO(dsec-198): change here to connect to RC in an event-driven fashion rather than polling
func (c *controller) manageSubscriptionToRC() {
	ticker := time.NewTicker(rcSubscriptionRetryInterval)
	defer ticker.Stop()
	for range ticker.C {
		c.closeMutex.RLock()
		if c.closed {
			c.closeMutex.RUnlock()
			return
		}
		c.closeMutex.RUnlock()
		if c.subscribeIfReady() {
			return
		}
	}
}

// String returns the provider name.
func (c *controller) String() string {
	return names.DataSecurity
}

// GetConfigErrors returns errors from the last update, shown in `agent status`.
func (c *controller) GetConfigErrors() map[string]types.ErrorMsgSet {
	return map[string]types.ErrorMsgSet{}
}

// Stream sends configuration updates until the context is cancelled.
func (c *controller) Stream(ctx context.Context) <-chan integration.ConfigChanges {
	go func() {
		<-ctx.Done()
		c.closeMutex.Lock()
		defer c.closeMutex.Unlock()
		if c.closed {
			return
		}
		c.closed = true
		close(c.configChanges)
	}()
	return c.configChanges
}

// update translates each RC scan task into a datasecurity check instance and schedules it.
func (c *controller) update(updates map[string]state.RawConfig, applyStateCallback func(string, state.ApplyStatus)) {
	changes := integration.ConfigChanges{}

	// RC delivers the full set of active tasks: a path we scheduled but no longer receive was deleted.
	for path, prev := range c.scheduledByPath {
		if _, ok := updates[path]; !ok {
			changes.Unschedule = append(changes.Unschedule, prev)
			delete(c.scheduledByPath, path)
		}
	}

	for path, rawConfig := range updates {
		var payload scanTaskPayload
		if err := json.Unmarshal(rawConfig.Config, &payload); err != nil {
			// TODO(dsec-214): send sds-results to report task failure
			log.Errorf("failed to decode Data Security scan task from remote-config: %v", err)
			applyStateCallback(path, state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()})
			continue
		}

		// TODO(dsec-197): validate data security scan task payload if needed before building the check instance
		instance, failed, err := c.buildCheckInstance(payload)
		if err != nil {
			// TODO(dsec-214): send sds-results to report task failure
			log.Warnf("failed to build datasecurity instance for scan task %s: %v", path, err)
			applyStateCallback(path, state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()})
			continue
		}

		newCfg := integration.Config{
			Name:      dataSecurityCheckName,
			Source:    c.String(),
			Instances: []integration.Data{integration.Data(instance)},
		}
		// Unschedule any config already scheduled for this path to avoid cumulating stale configs.
		if prev, ok := c.scheduledByPath[path]; ok {
			changes.Unschedule = append(changes.Unschedule, prev)
		}
		changes.Schedule = append(changes.Schedule, newCfg)
		c.scheduledByPath[path] = newCfg

		status := state.ApplyStatus{State: state.ApplyStateAcknowledged}
		if len(failed) > 0 {
			// Scheduled with the sub tasks that built, but not fully applied.
			// TODO(dsec-214): send sds-results to report sub task failures
			status = state.ApplyStatus{State: state.ApplyStateError, Error: failed.Error()}
			log.Warnf("scan task %s scheduled without some sub tasks: %v", path, failed)
		}
		applyStateCallback(path, status)
	}

	if len(changes.Schedule) == 0 && len(changes.Unschedule) == 0 {
		return
	}

	c.closeMutex.RLock()
	defer c.closeMutex.RUnlock()
	if c.closed {
		return
	}
	c.configChanges <- changes
}

// buildCheckInstance resolves the local connection for every sub task and marshals the
// datasecurity check instance. Sub tasks whose connection cannot be resolved are returned in failed
// rather than aborting the build; it errors only if no sub task can run.
func (c *controller) buildCheckInstance(payload scanTaskPayload) (instance []byte, failed failedSubTasks, err error) {
	inst := checkInstance{
		// min_collection_interval: 0 runs the check once.
		MinCollectionInterval: 0,
		TaskID:                payload.TaskID,
		ScanningRules:         payload.ScanningRules,
		ScanData:              make([]checkSubTask, 0, len(payload.ScanData)),
	}

	for i := range payload.ScanData {
		st := payload.ScanData[i]
		conn, connErr := c.resolveConnection(st.Entity)
		if connErr != nil {
			failed = append(failed, subTaskFailure{SubTaskID: st.SubTaskID, Err: connErr})
			continue
		}

		inst.ScanData = append(inst.ScanData, checkSubTask{
			subTask:    st,
			Connection: conn,
		})
	}

	if len(inst.ScanData) == 0 && len(failed) > 0 {
		return nil, failed, failed
	}

	instance, err = inst.toYAML()
	return instance, failed, err
}

// resolveConnection builds the scan connection from the local instance of the entity's
// platform integration matching the entity's host.
func (c *controller) resolveConnection(e entity) (connection, error) {
	p, ok := platforms[e.Platform]
	if !ok {
		return connection{}, fmt.Errorf("unsupported platform %q", e.Platform)
	}
	for _, cfg := range c.ac.GetAllConfigs() {
		if cfg.Name != p.integration {
			continue
		}
		for _, instanceData := range cfg.Instances {
			var instance map[string]any
			if err := yaml.Unmarshal(instanceData, &instance); err != nil {
				log.Warnf("skipping %s instance: failed to unmarshal: %v", p.integration, err)
				continue
			}
			if matchesHost(instance, e.DatabaseHostName) {
				return p.buildConnection(instance, e, c.enforceSSL)
			}
		}
	}
	log.Warnf("no %s integration found with host=%q", p.integration, e.DatabaseHostName)
	return connection{}, fmt.Errorf("%s integration with host=%q not found", p.integration, e.DatabaseHostName)
}

// matchesHost reports whether an integration instance targets the given host: an exact match
// or the "host:port" form some backends send.
func matchesHost(instance map[string]any, targetHost string) bool {
	host := instanceString(instance, "host")
	if host == targetHost {
		return true
	}
	if port, ok := instancePort(instance); ok {
		return fmt.Sprintf("%s:%d", host, port) == targetHost
	}
	return false
}

// buildPostgresConnection copies credentials from the matched instance and targets the entity's database.
func buildPostgresConnection(instance map[string]any, e entity, enforceSSL bool) (connection, error) {
	port, ok := instancePort(instance)
	if !ok {
		port = defaultPostgresPort
	}
	host := instanceString(instance, "host")
	sslMode, err := postgresSSLMode(instance, host, enforceSSL)
	if err != nil {
		return connection{}, err
	}
	return connection{
		Host:        host,
		Port:        port,
		DBName:      e.Database,
		Username:    instanceString(instance, "username"),
		Password:    instanceString(instance, "password"),
		SSLMode:     sslMode,
		SSLRootCert: instanceString(instance, "ssl_root_cert"),
		SSLCert:     instanceString(instance, "ssl_cert"),
		SSLKey:      instanceString(instance, "ssl_key"),
		SSLPassword: instanceString(instance, "ssl_password"),
	}, nil
}

// postgresSSLMode returns the ssl mode to scan with. When enforcing, anything weaker than
// `require` (including unset or invalid) is elevated to it, and Unix sockets (no TLS) are rejected.
func postgresSSLMode(instance map[string]any, host string, enforceSSL bool) (string, error) {
	// An invalid `ssl` is forwarded as is: like the postgres integration, the Rust check falls back to `allow`.
	mode := instanceString(instance, "ssl")
	if !enforceSSL {
		return mode, nil
	}
	if strings.HasPrefix(host, "/") {
		return "", fmt.Errorf("postgres host %q is a Unix socket, which cannot be encrypted (data_security.enforce_ssl is set)", host)
	}
	switch mode {
	case sslRequire, sslVerifyCA, sslVerifyFull:
		return mode, nil
	}
	log.Infof("data_security.enforce_ssl enabled: elevating postgres ssl mode %q to %q for host %q", mode, sslRequire, host)
	return sslRequire, nil
}

// buildMySQLConnection copies credentials from the matched mysql instance and targets the entity's
// database. The check connects over TCP only, so the instance needs a host.
func buildMySQLConnection(instance map[string]any, e entity, enforceSSL bool) (connection, error) {
	host := instanceString(instance, "host")
	if host == "" {
		return connection{}, errors.New("mysql instance has no host: the scan connects over TCP only")
	}
	port, ok := instancePort(instance)
	if !ok {
		port = defaultMySQLPort
	}
	conn := connection{
		Host:     host,
		Port:     port,
		DBName:   e.Database,
		Username: instanceString(instance, "username"),
		Password: instanceString(instance, "password"),
	}
	// The mysql integration still accepts the legacy user/pass keys.
	if conn.Username == "" {
		conn.Username = instanceString(instance, "user")
	}
	if conn.Password == "" {
		conn.Password = instanceString(instance, "pass")
	}
	if err := setMySQLSSL(&conn, instance, enforceSSL); err != nil {
		return connection{}, fmt.Errorf("mysql host %q: %w", host, err)
	}
	return conn, nil
}

// setMySQLSSL translates the mysql integration's `ssl` mapping (ca, cert, key, check_hostname,
// verify_mode) to the check's ssl mode and files. Without a mapping, or with an empty one (no TLS
// for the integration either), the mode is left unset (the check tries TLS and falls back to
// plaintext); with one, TLS is required, and a `ca` also verifies the server certificate, and its
// host name unless check_hostname is false. verify_mode overrides whether the certificate is
// verified, as in pymysql. When enforcing, an unset mode is elevated to require.
func setMySQLSSL(conn *connection, instance map[string]any, enforceSSL bool) error {
	ssl, isMapping := instance["ssl"].(map[string]any)
	if isMapping && len(ssl) > 0 {
		conn.SSLMode = sslRequire
		ca := instanceString(ssl, "ca")
		// pymysql checks the host name only with a CA file.
		checkHostname := ca != ""
		if value, ok := ssl["check_hostname"].(bool); ok && !value {
			checkHostname = false
		}
		if ca != "" {
			conn.SSLRootCert = ca
			conn.SSLMode = sslVerifyFull
			if !checkHostname {
				conn.SSLMode = sslVerifyCA
				// The check can't drop the system roots: native-tls only adds the CA to them.
				log.Warnf("mysql host %q: ssl ca with check_hostname false is scanned as verify-ca, which also trusts the system CA store, unlike the mysql integration", conn.Host)
			}
		}
		// The client certificate and key, in PEM; the key may be encrypted with `password`.
		conn.SSLCert = instanceString(ssl, "cert")
		conn.SSLKey = instanceString(ssl, "key")
		conn.SSLPassword = instanceString(ssl, "password")
		switch verify, ok := mysqlVerifyMode(ssl["verify_mode"]); {
		case !ok:
		case verify && ca == "":
			// Verify against the system CAs; without a CA file pymysql doesn't check the host name.
			conn.SSLRootCert = "system"
			conn.SSLMode = sslVerifyCA
		case !verify && checkHostname:
			// pymysql raises ValueError: no verification with a host name check.
			return errors.New("ssl verify_mode disables certificate verification, which requires check_hostname false")
		case !verify:
			conn.SSLRootCert = ""
			conn.SSLMode = sslRequire
		}
		// The integration passes these to pymysql; the check has no equivalent.
		for _, key := range []string{"capath"} {
			if _, ok := ssl[key]; ok {
				log.Warnf("mysql host %q: ssl option %q is not supported by the data security scan and is ignored", conn.Host, key)
			}
		}
	}
	if _, ok := instance["defaults_file"]; ok {
		log.Warnf("mysql host %q: defaults_file is not supported by the data security scan, its settings (ssl-* included) are ignored", conn.Host)
	}
	if enforceSSL && conn.SSLMode == "" {
		log.Infof("data_security.enforce_ssl enabled: requiring TLS for mysql host %q", conn.Host)
		conn.SSLMode = sslRequire
	}
	return nil
}

// mysqlVerifyMode parses the integration's ssl verify_mode as pymysql does: whether the server
// certificate is verified, and false for ok when the value is absent or unknown, in which case
// verification follows the CA file.
func mysqlVerifyMode(value any) (verify bool, ok bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case string:
		switch strings.ToLower(v) {
		case "required", "optional", "1", "true", "yes":
			return true, true
		case "none", "0", "false", "no":
			return false, true
		}
	}
	return false, false
}

func instanceString(instance map[string]any, key string) string {
	value, _ := instance[key].(string)
	return value
}

// instancePort returns the instance port, handling the numeric types YAML/JSON can produce
// (int, int64, float64).
func instancePort(instance map[string]any) (int, bool) {
	switch v := instance["port"].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	}
	return 0, false
}

// failedSubTasks lists the sub tasks that could not be built, in scan task order.
type failedSubTasks []subTaskFailure

type subTaskFailure struct {
	SubTaskID string
	Err       error
}

func (f failedSubTasks) Error() string {
	parts := make([]string, 0, len(f))
	for _, sf := range f {
		parts = append(parts, fmt.Sprintf("failed to build sub task %q: %v", sf.SubTaskID, sf.Err))
	}
	return strings.Join(parts, "; ")
}
