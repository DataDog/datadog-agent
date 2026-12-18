// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertClean(t *testing.T, contents, cleanContents string) {
	cleaned, err := ScrubBytes([]byte(contents))
	assert.NoError(t, err)
	cleanedString := string(cleaned)

	assert.Equal(t, strings.TrimSpace(cleanContents), strings.TrimSpace(cleanedString))
}

func TestConfigStripApiKey(t *testing.T) {
	assertClean(t,
		`api_key: aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb`,
		`api_key: "****************************bbbb"`)
	assertClean(t,
		`api_key: AAAAAAAAAAAAAAAAAAAAAAAAAAAABBBB`,
		`api_key: "****************************BBBB"`)
	assertClean(t,
		`api_key: "aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb"`,
		`api_key: "****************************bbbb"`)
	assertClean(t,
		`api_key: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb'`,
		`api_key: '****************************bbbb'`)
	assertClean(t,
		`api_key: |
			aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb`,
		`api_key: |
			****************************bbbb`)
	assertClean(t,
		`api_key: >
			aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb`,
		`api_key: >
			****************************bbbb`)
	assertClean(t,
		`   api_key:   'aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb'   `,
		`   api_key:   '****************************bbbb'   `)
	assertClean(t,
		`
		additional_endpoints:
			"https://app.datadoghq.com":
			- aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb,
			- bbbbbbbbbbbbbbbbbbbbbbbbbbbbaaaa,
			"https://dog.datadoghq.com":
			- aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb,
			- bbbbbbbbbbbbbbbbbbbbbbbbbbbbaaaa`,
		`
		additional_endpoints:
			"https://app.datadoghq.com":
			- "****************************bbbb",
			- "****************************aaaa",
			"https://dog.datadoghq.com":
			- "****************************bbbb",
			- "****************************aaaa"`)
	// make sure we don't strip container ids
	assertClean(t,
		`container_id: "b32bd6f9b73ba7ccb64953a04b82b48e29dfafab65fd57ca01d3b94a0e024885"`,
		`container_id: "b32bd6f9b73ba7ccb64953a04b82b48e29dfafab65fd57ca01d3b94a0e024885"`)
}

func TestConfigAppKey(t *testing.T) {
	assertClean(t,
		`app_key: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb`,
		`app_key: "************************************bbbb"`)
	assertClean(t,
		`app_key: AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABBBB`,
		`app_key: "************************************BBBB"`)
	assertClean(t,
		`app_key: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb"`,
		`app_key: "************************************bbbb"`)
	assertClean(t,
		`app_key: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb'`,
		`app_key: '************************************bbbb'`)
	assertClean(t,
		`app_key: |
			aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb`,
		`app_key: |
			************************************bbbb`)
	assertClean(t,
		`app_key: >
			aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb`,
		`app_key: >
			************************************bbbb`)
	assertClean(t,
		`   app_key:   'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb'   `,
		`   app_key:   '************************************bbbb'   `)
}

func TestConfigPrefixedAppKey(t *testing.T) {
	// Identifiable app key format: ddapp_<random28><checksum6> (40 chars total)
	// Last 4 chars of the checksum are preserved in output
	assertClean(t,
		`ddapp_aaaaaaaaaaaaaaaaaaaaaaaaaaaa_Abcde`,
		`************************************bcde`)
	assertClean(t,
		`app_key: ddapp_aaaaaaaaaaaaaaaaaaaaaaaaaaaa_Abcde`,
		`app_key: ************************************bcde`)
	assertClean(t,
		`config with ddapp_AAAAAAAAAAAAAAAAAAAAAAAAAAAA_aBCDE in the middle`,
		`config with ************************************BCDE in the middle`)
	assertClean(t,
		`api_key: ddapp_7qvWg9fxH76ym3f9gfnrs3EeFoc04bjmf4`, // Generated randomly to look valid
		`api_key: ************************************jmf4`)
	assertClean(t,
		`api_key: ddapp_7qvWg9fxH76ym3f9gfnrs3EeFo_04bjmf4`, // Generated randomly to look valid
		`api_key: ************************************jmf4`)
}

func TestConfigRCAppKey(t *testing.T) {
	assertClean(t,
		`key: "DDRCM_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABCDE"`,
		`key: "***********************************ABCDE"`)
}

func TestConfigStripURLPassword(t *testing.T) {
	assertClean(t,
		`proxy: random_url_key: http://user:password@host:port`,
		`proxy: random_url_key: http://user:********@host:port`)
	assertClean(t,
		`random_url_key http://user:password@host:port`,
		`random_url_key http://user:********@host:port`)
	assertClean(t,
		`random_url_key: http://user:password@host:port`,
		`random_url_key: http://user:********@host:port`)
	assertClean(t,
		`random_url_key: http://user:p@ssw0r)@host:port`,
		`random_url_key: http://user:********@host:port`)
	assertClean(t,
		`random_url_key: http://user:🔑🔒🔐🔓@host:port`,
		`random_url_key: http://user:********@host:port`)
	assertClean(t,
		`random_url_key: http://user:password@host`,
		`random_url_key: http://user:********@host`)
	assertClean(t,
		`random_url_key: protocol://user:p@ssw0r)@host:port`,
		`random_url_key: protocol://user:********@host:port`)
	assertClean(t,
		`random_url_key: "http://user:password@host:port"`,
		`random_url_key: "http://user:********@host:port"`)
	assertClean(t,
		`random_url_key: 'http://user:password@host:port'`,
		`random_url_key: 'http://user:********@host:port'`)
	assertClean(t,
		`random_domain_key: 'user:password@host:port'`,
		`random_domain_key: 'user:********@host:port'`)
	assertClean(t,
		`random_url_key: |
			http://user:password@host:port`,
		`random_url_key: |
			http://user:********@host:port`)
	assertClean(t,
		`random_url_key: >
			http://user:password@host:port`,
		`random_url_key: >
			http://user:********@host:port`)
	assertClean(t,
		`   random_url_key:   'http://user:password@host:port'   `,
		`   random_url_key:   'http://user:********@host:port'   `)
	assertClean(t,
		`   random_url_key:   'mongodb+s.r-v://user:password@host:port'   `,
		`   random_url_key:   'mongodb+s.r-v://user:********@host:port'   `)
	assertClean(t,
		`   random_url_key:   'mongodb+srv://user:pass-with-hyphen@abc.example.com/database'   `,
		`   random_url_key:   'mongodb+srv://user:********@abc.example.com/database'   `)
	assertClean(t,
		`   random_url_key:   'http://user-with-hyphen:pass-with-hyphen@abc.example.com/database'   `,
		`   random_url_key:   'http://user-with-hyphen:********@abc.example.com/database'   `)
	assertClean(t,
		`   random_url_key:   'http://user-with-hyphen:pass@abc.example.com/database'   `,
		`   random_url_key:   'http://user-with-hyphen:********@abc.example.com/database'   `)

	assertClean(t,
		`flushing serie: {"metric":"kubeproxy","tags":["image_id":"foobar/foobaz@sha256:e8dabc7d398d25ecc8a3e33e3153e988e79952f8783b81663feb299ca2d0abdd"]}`,
		`flushing serie: {"metric":"kubeproxy","tags":["image_id":"foobar/foobaz@sha256:e8dabc7d398d25ecc8a3e33e3153e988e79952f8783b81663feb299ca2d0abdd"]}`)

	assertClean(t,
		`"simple.metric:44|g|@1.00000"`,
		`"simple.metric:44|g|@1.00000"`)
}

func TestTextStripApiKey(t *testing.T) {
	assertClean(t,
		`Error status code 500 : http://dog.tld/api?key=3290abeefc68e1bbe852a25252bad88c`,
		`Error status code 500 : http://dog.tld/api?key=****************************d88c`)
	assertClean(t,
		`hintedAPIKeyReplacer : http://dog.tld/api_key=InvalidLength12345abbbb`,
		`hintedAPIKeyReplacer : http://dog.tld/api_key=****************************bbbb`)
	assertClean(t,
		`hintedAPIKeyReplacer : http://dog.tld/apikey=InvalidLength12345abbbb`,
		`hintedAPIKeyReplacer : http://dog.tld/apikey=****************************bbbb`)
	assertClean(t,
		`apiKeyReplacer: https://agent-http-intake.logs.datadoghq.com/v1/input/aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb`,
		`apiKeyReplacer: https://agent-http-intake.logs.datadoghq.com/v1/input/****************************bbbb`)
}

func TestTextStripAppKey(t *testing.T) {
	assertClean(t,
		`hintedAPPKeyReplacer : http://dog.tld/app_key=InvalidLength12345abbbb`,
		`hintedAPPKeyReplacer : http://dog.tld/app_key=************************************bbbb`)
	assertClean(t,
		`hintedAPPKeyReplacer : http://dog.tld/appkey=InvalidLength12345abbbb`,
		`hintedAPPKeyReplacer : http://dog.tld/appkey=************************************bbbb`)
	assertClean(t,
		`hintedAPPKeyReplacer : http://dog.tld/application_key=InvalidLength12345abbbb`,
		`hintedAPPKeyReplacer : http://dog.tld/application_key=************************************bbbb`)
	assertClean(t,
		`appKeyReplacer: http://dog.tld/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb`,
		`appKeyReplacer: http://dog.tld/************************************bbbb`)
}

func TestTextStripURLPassword(t *testing.T) {
	assertClean(t,
		`Connection dropped : ftp://user:password@host:port`,
		`Connection dropped : ftp://user:********@host:port`)
}

func TestTextStripLogPassword(t *testing.T) {
	testcases := []struct {
		name string
		log  string
		want string
	}{
		{
			name: "logged uppercase (eg. Password=)",
			log:  `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: Username=userme Password=$AeVtn8*gbyaf!hnUHx^L."`,
			want: `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: Username=userme Password=********"`,
		},
		{
			name: "logged lowercase (eg. password=)",
			log:  `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: username=userme password=$AeVtn8*gbyaf!hnUHx^L."`,
			want: `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: username=userme password=********"`,
		},
		{
			name: "logged with whitespace (eg. password =)",
			log:  `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: username = userme password = $AeVtn8*gbyaf!hnUHx^L."`,
			want: `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: username = userme password = ********"`,
		},
		{
			name: "logged as json (eg. \"Password\":)",
			log:  `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: {"username": "userme",  "password": "$AeVtn8*gbyaf!hnUHx^L."}"`,
			want: `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: {"username": "userme",  "password": "********"}"`,
		},
		{
			name: "logged as json with single quotes (eg. 'password':)",
			log:  `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: {'username': 'userme',  'password': '$AeVtn8*gbyaf!hnUHx^L.'}`,
			want: `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: {'username': 'userme',  'password': '********'}`,
		},
		{
			name: "single-quoted key with equals (eg. 'password'=)",
			log:  `2024-07-02 10:40:18 EDT | CORE | ERROR | Error: 'password'=MyS3cr3t!Pass user='admin'`,
			want: `2024-07-02 10:40:18 EDT | CORE | ERROR | Error: 'password'=******** user='admin'`,
		},
		{
			name: "single-quoted pwd key (eg. 'pwd':)",
			log:  `Connection config: {'host': 'localhost', 'pwd': 'Secr3t@123', 'port': 5432}`,
			want: `Connection config: {'host': 'localhost', 'pwd': '********', 'port': 5432}`,
		},
		{
			name: "single-quoted pswd key (eg. 'pswd'=)",
			log:  `Auth failed: 'pswd'=P@ssw0rd123`,
			want: `Auth failed: 'pswd'=********`,
		},
		{
			name: "logged PSWD (eg. PSWD=)",
			log:  `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: USER=userme PSWD=$AeVtn8*gbyaf!hnUHx^L."`,
			want: `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: USER=userme PSWD=********"`,
		},
		{
			name: "already scrubbed log (eg. password=********)",
			log:  `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: username=userme password=********"`,
			want: `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect: username=userme password=********"`,
		},
		{
			name: "already scrubbed YAML (eg. password: ********)",
			log: `dd_url: https://app.datadoghq.com
api_key: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
proxy: http://user:password@host:port
password: foo`,
			want: `dd_url: https://app.datadoghq.com
api_key: "****************************aaaa"
proxy: http://user:********@host:port
password: "********"`,
		},
		{
			name: "real log test 1",
			log:  `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect to SQL Server, see https://docs.datadoghq.com/database_monitoring/setup_sql_server/troubleshooting#common-driver-issues for more details on how to debug this issue. TCP-connection(OK), Exception: OperationalError(com_error(-2147352567, 'Exception occurred.', (0, 'ADODB.Connection', 'Provider cannot be found. It may not be properly installed.', 'C:\\\\Windows\\\\HELP\\\\ADOIRAMG.CHM', 1240655, -2146824582), None), 'Error opening connection to \"ConnectRetryCount=2;Provider=MSOLEDBSQL;Data Source=fwurgdae532sk1,1433;Initial Catalog=master;User ID=sqlsqlsql;Password=Si5123$#!@as\\\\rrrrg;\"')\ncode=common-driver-issues connection_host=fwurgdae532sk1,1433 connector=adodbapi database=master driver=None host=fwurgdae532sk1,1433", "traceback": "Traceback (most recent call last):\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\base\\checks\\base.py\", line 1210, in run\n    initialization()\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\sqlserver.py\", line 238, in set_resolved_hostname\n    self.load_static_information()\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\sqlserver.py\", line 277, in load_static_information\n    with self.connection.open_managed_default_connection():\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\contextlib.py\", line 137, in __enter__\n    return next(self.gen)\n           ^^^^^^^^^^^^^^\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\connection.py\", line 227, in open_managed_default_connection\n    with self._open_managed_db_connections(self.DEFAULT_DB_KEY, key_prefix=key_prefix):\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\contextlib.py\", line 137, in __enter__\n    return next(self.gen)\n           ^^^^^^^^^^^^^^\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\connection.py\", line 232, in _open_managed_db_connections\n    self.open_db_connections(db_key, db_name, key_prefix=key_prefix)\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\connection.py\", line 315, in open_db_connections\n    raise_from(SQLConnectionError(check_err_message), None)\n  File \"<string>\", line 3, in raise_from\ndatadog_checks.sqlserver.connection_errors.SQLConnectionError: Unable to connect to SQL Server, see https://docs.datadoghq.com/database_monitoring/setup_sql_server/troubleshooting#common-driver-issues for more details on how to debug this issue. TCP-connection(OK), Exception: OperationalError(com_error(-2147352567, 'Exception occurred.', (0, 'ADODB.Connection', 'Provider cannot be found. It may not be properly installed.', 'C:\\\\Windows\\\\HELP\\\\ADOIRAMG.CHM', 1240655, -2146824582), None), 'Error opening connection to \"ConnectRetryCount=2;Provider=MSOLEDBSQL;Data Source=fwurgdae532sk1,1433;Initial Catalog=master;User ID=sqlsqlsql;Password=Si5123$#!@as\\\\rrrrg;\"')\ncode=common-driver-issues connection_host=fwurgdae532sk1,1433 connector=adodbapi database=master driver=None host=lukprdsql51,1433\n"}]`,
			want: `2024-07-02 10:40:18 EDT | CORE | ERROR | (pkg/collector/worker/check_logger.go:71 in Error) | check:sqlserver | Error running check: [{"message": "Unable to connect to SQL Server, see https://docs.datadoghq.com/database_monitoring/setup_sql_server/troubleshooting#common-driver-issues for more details on how to debug this issue. TCP-connection(OK), Exception: OperationalError(com_error(-2147352567, 'Exception occurred.', (0, 'ADODB.Connection', 'Provider cannot be found. It may not be properly installed.', 'C:\\\\Windows\\\\HELP\\\\ADOIRAMG.CHM', 1240655, -2146824582), None), 'Error opening connection to \"ConnectRetryCount=2;Provider=MSOLEDBSQL;Data Source=fwurgdae532sk1,1433;Initial Catalog=master;User ID=sqlsqlsql;Password=********;\"')\ncode=common-driver-issues connection_host=fwurgdae532sk1,1433 connector=adodbapi database=master driver=None host=fwurgdae532sk1,1433", "traceback": "Traceback (most recent call last):\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\base\\checks\\base.py\", line 1210, in run\n    initialization()\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\sqlserver.py\", line 238, in set_resolved_hostname\n    self.load_static_information()\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\sqlserver.py\", line 277, in load_static_information\n    with self.connection.open_managed_default_connection():\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\contextlib.py\", line 137, in __enter__\n    return next(self.gen)\n           ^^^^^^^^^^^^^^\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\connection.py\", line 227, in open_managed_default_connection\n    with self._open_managed_db_connections(self.DEFAULT_DB_KEY, key_prefix=key_prefix):\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\contextlib.py\", line 137, in __enter__\n    return next(self.gen)\n           ^^^^^^^^^^^^^^\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\connection.py\", line 232, in _open_managed_db_connections\n    self.open_db_connections(db_key, db_name, key_prefix=key_prefix)\n  File \"C:\\Program Files\\Datadog\\Datadog Agent\\embedded3\\Lib\\site-packages\\datadog_checks\\sqlserver\\connection.py\", line 315, in open_db_connections\n    raise_from(SQLConnectionError(check_err_message), None)\n  File \"<string>\", line 3, in raise_from\ndatadog_checks.sqlserver.connection_errors.SQLConnectionError: Unable to connect to SQL Server, see https://docs.datadoghq.com/database_monitoring/setup_sql_server/troubleshooting#common-driver-issues for more details on how to debug this issue. TCP-connection(OK), Exception: OperationalError(com_error(-2147352567, 'Exception occurred.', (0, 'ADODB.Connection', 'Provider cannot be found. It may not be properly installed.', 'C:\\\\Windows\\\\HELP\\\\ADOIRAMG.CHM', 1240655, -2146824582), None), 'Error opening connection to \"ConnectRetryCount=2;Provider=MSOLEDBSQL;Data Source=fwurgdae532sk1,1433;Initial Catalog=master;User ID=sqlsqlsql;Password=********;\"')\ncode=common-driver-issues connection_host=fwurgdae532sk1,1433 connector=adodbapi database=master driver=None host=lukprdsql51,1433\n"}]`,
		},
		{
			name: "real log test 2",
			log:  `2024-03-22 02:00:09 EDT | PROCESS | WARN | (pkg/process/procutil/process_windows.go:603 in ParseCmdLineArgs) | unexpected quotes in string, giving up ( /SQL "\"\OwnerDashboard\"" /SERVER fwurgdae532sk1 /CONNECTION EDWPRD;"\"Data Source=EDWPRD;User ID=qwimMAK;password=quark0n;Persist Security Info=True;Unicode=True;\"" /CONNECTION MRDPRD;"\"Data Source=MRDPRD;User ID=quirmak;password=s3llerj4m;Persist Security Info=True;Unicode=True;\"" /CONNECTION RPTEJMACPRD;"\"Data Source=RPTEJMACPRD;User ID=vwurpe;password=squ1rr3l;Persist Security Info=True;Unicode=True;\"" /CHECKPOINTING OFF /REPORTING E)`,
			want: `2024-03-22 02:00:09 EDT | PROCESS | WARN | (pkg/process/procutil/process_windows.go:603 in ParseCmdLineArgs) | unexpected quotes in string, giving up ( /SQL "\"\OwnerDashboard\"" /SERVER fwurgdae532sk1 /CONNECTION EDWPRD;"\"Data Source=EDWPRD;User ID=qwimMAK;password=********;Persist Security Info=True;Unicode=True;\"" /CONNECTION MRDPRD;"\"Data Source=MRDPRD;User ID=quirmak;password=********;Persist Security Info=True;Unicode=True;\"" /CONNECTION RPTEJMACPRD;"\"Data Source=RPTEJMACPRD;User ID=vwurpe;password=********;Persist Security Info=True;Unicode=True;\"" /CHECKPOINTING OFF /REPORTING E)`,
		},
		{
			name: "real log test 3",
			log:  `2024-05-14 00:05:01 BST | PROCESS | WARN | (pkg/process/procutil/process_windows.go:603 in ParseCmdLineArgs) | unexpected quotes in string, giving up (""C:\User\shared\jdk\open-jdk-8-win32\1.8"\bin\javaw"  -Djava.library.path="C:\windows\system32;C:\windows;C:\windows\System32\Wbem;C:\windows\System32\WindowsPowerShell\v1.0\;C:\windows\System32\OpenSSH\;C:\Users\thufpos\AppData\Local\Microsoft\WindowsApps;;C:\User\\pos\licence;C:\User\\pos\shared-obj;C:\User\\pos\jpos-lib"	-Xms512M -Xmx1024M	-XX:+HeapDumpOnOutOfMemoryError -XX:HeapDumpPath="C:\User\\pos\logs"		-Djavax.net.ssl.trustStore="C:\User\\pos\trust\.mobilePOS.trustStore"	-Djavax.net.ssl.trustStorePassword="QwermiAD#@1sdkjf#$%\\xsdf|f!"	-Denactor.forceAutoGenClassesDeploy="true" -Denactor.autoGenClassesFolder="pos"		-Dhttps.protocols=TLSv1.1,TLSv1.2	-Djdk.tls.client.protocols="TLSv1.1,TLSv1.2"	-cp ";C:\User\\pos\config;C:\User\\pos\ext-lib\*;C:\User\\pos\custom-lib\*;C:\User\\pos\jdbc\*;C:\User\\pos\enactor-lib\*;C:\User\\pos\shared-obj\*;C:\User\\pos\encrypted-lib\*;C:\User\\pos\jpos\*;C:\User\\pos\jpos-lib\*;"	com.enactor.pos.swing.SwingPosApplication		-noDeploy)`,
			want: `2024-05-14 00:05:01 BST | PROCESS | WARN | (pkg/process/procutil/process_windows.go:603 in ParseCmdLineArgs) | unexpected quotes in string, giving up (""C:\User\shared\jdk\open-jdk-8-win32\1.8"\bin\javaw"  -Djava.library.path="C:\windows\system32;C:\windows;C:\windows\System32\Wbem;C:\windows\System32\WindowsPowerShell\v1.0\;C:\windows\System32\OpenSSH\;C:\Users\thufpos\AppData\Local\Microsoft\WindowsApps;;C:\User\\pos\licence;C:\User\\pos\shared-obj;C:\User\\pos\jpos-lib"	-Xms512M -Xmx1024M	-XX:+HeapDumpOnOutOfMemoryError -XX:HeapDumpPath="C:\User\\pos\logs"		-Djavax.net.ssl.trustStore="C:\User\\pos\trust\.mobilePOS.trustStore"	-Djavax.net.ssl.trustStorePassword="********"	-Denactor.forceAutoGenClassesDeploy="true" -Denactor.autoGenClassesFolder="pos"		-Dhttps.protocols=TLSv1.1,TLSv1.2	-Djdk.tls.client.protocols="TLSv1.1,TLSv1.2"	-cp ";C:\User\\pos\config;C:\User\\pos\ext-lib\*;C:\User\\pos\custom-lib\*;C:\User\\pos\jdbc\*;C:\User\\pos\enactor-lib\*;C:\User\\pos\shared-obj\*;C:\User\\pos\encrypted-lib\*;C:\User\\pos\jpos\*;C:\User\\pos\jpos-lib\*;"	com.enactor.pos.swing.SwingPosApplication		-noDeploy)`,
		},
		{
			name: "real log test 4",
			log:  `2024-07-05 14:36:54 CEST | CORE | DEBUG | (pkg/collector/python/datadog_agent.go:135 in LogMessage) | http_check: login (via catalog):ef29cea7c32fc55 | (http_check.py:119) | Connecting to http://catalog.example.com:8080/search-engine/login.do?userName=Morbotron&userPassword=K#2asdfu!23%%x`,
			want: `2024-07-05 14:36:54 CEST | CORE | DEBUG | (pkg/collector/python/datadog_agent.go:135 in LogMessage) | http_check: login (via catalog):ef29cea7c32fc55 | (http_check.py:119) | Connecting to http://catalog.example.com:8080/search-engine/login.do?userName=Morbotron&userPassword=********`,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			assertClean(t, tc.log, tc.want)
		})
	}
}

func TestDockerSelfInspectApiKey(t *testing.T) {
	assertClean(t,
		`
	"Env": [
		"DD_API_KEY=3290abeefc68e1bbe852a25252bad88c",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"DOCKER_DD_AGENT=yes",
		"AGENT_VERSION=1:6.0",
		"DD_AGENT_HOME=/opt/datadog-agent6/"
	]`,
		`
	"Env": [
		"DD_API_KEY=****************************d88c",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"DOCKER_DD_AGENT=yes",
		"AGENT_VERSION=1:6.0",
		"DD_AGENT_HOME=/opt/datadog-agent6/"
	]`)
}

func TestConfigPassword(t *testing.T) {
	assertClean(t,
		`mysql_password: password`,
		`mysql_password: "********"`)
	assertClean(t,
		`mysql_pass: password`,
		`mysql_pass: "********"`)
	assertClean(t,
		`password_mysql: password`,
		`password_mysql: "********"`)
	assertClean(t,
		`mysql_password: p@ssw0r)`,
		`mysql_password: "********"`)
	assertClean(t,
		`mysql_password: 🔑 🔒 🔐 🔓`,
		`mysql_password: "********"`)
	assertClean(t,
		`mysql_password: password`,
		`mysql_password: "********"`)
	assertClean(t,
		`mysql_password: p@ssw0r)`,
		`mysql_password: "********"`)
	assertClean(t,
		`mysql_password: "password"`,
		`mysql_password: "********"`)
	assertClean(t,
		`mysql_password: 'password'`,
		`mysql_password: "********"`)
	assertClean(t,
		`   mysql_password:   'password'   `,
		`   mysql_password: "********"`)
	assertClean(t,
		`pwd: 'password'`,
		`pwd: "********"`)
	assertClean(t,
		`pwd: p@ssw0r`,
		`pwd: "********"`)
	assertClean(t,
		`cert_key_password: p@ssw0r`,
		`cert_key_password: "********"`)
	assertClean(t,
		`cert_key_password: 🔑 🔒 🔐 🔓`,
		`cert_key_password: "********"`)
}

func TestSNMPConfig(t *testing.T) {
	assertClean(t,
		`community_string: password`,
		`community_string: "********"`)
	assertClean(t,
		`authKey: password`,
		`authKey: "********"`)
	assertClean(t,
		`authkey: password`,
		`authkey: "********"`)
	assertClean(t,
		`auth_key: password`,
		`auth_key: "********"`)
	assertClean(t,
		`privKey: password`,
		`privKey: "********"`)
	assertClean(t,
		`privkey: password`,
		`privkey: "********"`)
	assertClean(t,
		`priv_key: password`,
		`priv_key: "********"`)
	assertClean(t,
		`community_string: p@ssw0r)`,
		`community_string: "********"`)
	assertClean(t,
		`community_string: 🔑 🔒 🔐 🔓`,
		`community_string: "********"`)
	assertClean(t,
		`community_string: password`,
		`community_string: "********"`)
	assertClean(t,
		`community_string: p@ssw0r)`,
		`community_string: "********"`)
	assertClean(t,
		`community_string: "password"`,
		`community_string: "********"`)
	assertClean(t,
		`community_string: 'password'`,
		`community_string: "********"`)
	assertClean(t,
		`   community_string:   'password'   `,
		`   community_string: "********"`)
	assertClean(t,
		`
network_devices:
  snmp_traps:
    community_strings:
		- 'password1'
		- 'password2'
other_config: 1
other_config_with_list: [abc]
`,
		`
network_devices:
  snmp_traps:
    community_strings: "********"
other_config: 1
other_config_with_list: [abc]
`)
	assertClean(t,
		`
network_devices:
  snmp_traps:
    community_strings: ['password1', 'password2']
other_config: 1
other_config_with_list: [abc]
`,
		`
network_devices:
  snmp_traps:
    community_strings: "********"
other_config: 1
other_config_with_list: [abc]
`)
	assertClean(t,
		`
network_devices:
  snmp_traps:
    community_strings: []
other_config: 1
other_config_with_list: [abc]
`,
		`
network_devices:
  snmp_traps:
    community_strings: "********"
other_config: 1
other_config_with_list: [abc]
`)
	assertClean(t,
		`
network_devices:
  snmp_traps:
    community_strings: [
   'password1',
   'password2']
other_config: 1
other_config_with_list: [abc]
`,
		`
network_devices:
  snmp_traps:
    community_strings: "********"
other_config: 1
other_config_with_list: [abc]
`)
	assertClean(t,
		`
snmp_traps_config:
  community_strings:
  - 'password1'
  - 'password2'
other_config: 1
other_config_with_list: [abc]
`,
		`snmp_traps_config:
  community_strings: "********"
other_config: 1
other_config_with_list: [abc]
`)
	assertClean(t,
		`community: password`,
		`community: "********"`)
	assertClean(t,
		`authentication_key: password`,
		`authentication_key: "********"`)
	assertClean(t,
		`privacy_key: password`,
		`privacy_key: "********"`)
}

func TestAddStrippedKeys(t *testing.T) {
	contents := `foobar: baz`
	cleaned, err := ScrubBytes([]byte(contents))
	require.NoError(t, err)

	// Sanity check
	assert.Equal(t, contents, string(cleaned))

	AddStrippedKeys([]string{"foobar"})

	assertClean(t, contents, `foobar: "********"`)

	dynamicReplacers = []Replacer{}
}

func TestAddStrippedKeysNewReplacer(t *testing.T) {
	contents := `foobar: baz`
	AddStrippedKeys([]string{"foobar"})

	newScrubber := New()
	AddDefaultReplacers(newScrubber)

	cleaned, err := newScrubber.ScrubBytes([]byte(contents))
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSpace(`foobar: "********"`), strings.TrimSpace(string(cleaned)))

	dynamicReplacers = []Replacer{}
}

func TestAddStrippedKeysMatchesKeysLiterally(t *testing.T) {
	t.Cleanup(func() { dynamicReplacers = []Replacer{} })

	t.Run("unbalanced brackets", func(t *testing.T) {
		require.NotPanics(t, func() {
			AddStrippedKeys([]string{"dsn(", "tok[0", "bad\xffkey"})
		})

		assertClean(t, `dsn(: s3cret`, `dsn(: "********"`)
		assertClean(t, `tok[0: s3cret`, `tok[0: "********"`)

		scrubbed, err := ScrubJSONString(`{"dsn(": "s3cret", "tok[0": "s3cret"}`)
		require.NoError(t, err)
		assert.JSONEq(t, `{"dsn(": "********", "tok[0": "********"}`, scrubbed)
	})

	t.Run("metacharacters and case", func(t *testing.T) {
		AddStrippedKeys([]string{"conn.str", "user+id", "Mixed_Case_Dsn", "İdent"})

		assertClean(t, `conn.str: s3cret`, `conn.str: "********"`)
		assertClean(t, `user+id: s3cret`, `user+id: "********"`)

		// Metacharacters are not interpreted as regexp syntax.
		assertClean(t, `connXstr: visible`, `connXstr: visible`)
		assertClean(t, `userrid: visible`, `userrid: visible`)

		scrubbed, err := ScrubJSONString(`{"conn.str": "s3cret", "user+id": "s3cret", "Mixed_Case_Dsn": "s3cret", "İdent": "s3cret", "connXstr": "visible", "userrid": "visible"}`)
		require.NoError(t, err)
		assert.JSONEq(t, `{"conn.str": "********", "user+id": "********", "Mixed_Case_Dsn": "********", "İdent": "********", "connXstr": "visible", "userrid": "visible"}`, scrubbed)
	})
}

func TestCertConfig(t *testing.T) {
	assertClean(t,
		`cert_key: >
		   -----BEGIN PRIVATE KEY-----
		   MIICdQIBADANBgkqhkiG9w0BAQEFAASCAl8wggJbAgEAAoGBAOLJKRals8tGoy7K
		   ljG6/hMcoe16W6MPn47Q601ttoFkMoSJZ1Jos6nxn32KXfG6hCiB0bmf1iyZtaMa
		   idae/ceT7ZNGvqcVffpDianq9r08hClhnU8mTojl38fsvHf//yqZNzn1ZUcLsY9e
		   wG6wl7CsbWCafxaw+PfaCB1uWlnhAgMBAAECgYAI+tQgrHEBFIvzl1v5HiFfWlvj
		   DlxAiabUvdsDVtvKJdCGRPaNYc3zZbjd/LOZlbwT6ogGZJjTbUau7acVk3gS8uKl
		   ydWWODSuxVYxY8Poxt9SIksOAk5WmtMgIg2bTltTb8z3AWAT3qZrHth03la5Zbix
		   ynEngzyj1+ND7YwQAQJBAP00t8/1aqub+rfza+Ddd8OYSMARFH22oxgy2W1O+Gwc
		   Y8Gn3z6TkadfhPxFaUPnBPx8wm3mN+XeSB1nf0KCAWECQQDlSc7jQ/Ps5rxcoekB
		   ldB+VmuR8TfcWdrWSOdHUiLyoJoj+Z7yfrf70gONPP9tUnwX6MYdT8YwzHK34aWv
		   8KiBAkBHddlql5jDVgIsaEbJ77cdPJ1Ll4Zw9FqTOcajUuZJnLmKrhYTUxKIaize
		   BbjvsQN3Pr6gxZiBB3rS0aLY4lgBAkApsH3ZfKWBUYK2JQpEq4S5M+VjJ8TMX9oW
		   VDMZGKoaC3F7UQvBc6DoPItAxvJ6YiEGB+Ddu3+Bp+rD3FdP4iYBAkBh17O56A/f
		   QX49RjRCRIT0w4nvZ3ph9gHEe50E4+Ky5CLQNOPLD/RbBXSEzez8cGysVvzDO3DZ
		   /iN4a8gloY3d
		   -----END PRIVATE KEY-----`,
		`cert_key: >
		   ********`)
	assertClean(t,
		`cert_key: |
			-----BEGIN CERTIFICATE-----
			MIICdQIBADANBgkqhkiG9w0BAQEFAASCAl8wggJbAgEAAoGBAOLJKRals8tGoy7K
			ljG6/hMcoe16W6MPn47Q601ttoFkMoSJZ1Jos6nxn32KXfG6hCiB0bmf1iyZtaMa
			idae/ceT7ZNGvqcVffpDianq9r08hClhnU8mTojl38fsvHf//yqZNzn1ZUcLsY9e
			wG6wl7CsbWCafxaw+PfaCB1uWlnhAgMBAAECgYAI+tQgrHEBFIvzl1v5HiFfWlvj
			DlxAiabUvdsDVtvKJdCGRPaNYc3zZbjd/LOZlbwT6ogGZJjTbUau7acVk3gS8uKl
			ydWWODSuxVYxY8Poxt9SIksOAk5WmtMgIg2bTltTb8z3AWAT3qZrHth03la5Zbix
			ynEngzyj1+ND7YwQAQJBAP00t8/1aqub+rfza+Ddd8OYSMARFH22oxgy2W1O+Gwc
			Y8Gn3z6TkadfhPxFaUPnBPx8wm3mN+XeSB1nf0KCAWECQQDlSc7jQ/Ps5rxcoekB
			ldB+VmuR8TfcWdrWSOdHUiLyoJoj+Z7yfrf70gONPP9tUnwX6MYdT8YwzHK34aWv
			8KiBAkBHddlql5jDVgIsaEbJ77cdPJ1Ll4Zw9FqTOcajUuZJnLmKrhYTUxKIaize
			BbjvsQN3Pr6gxZiBB3rS0aLY4lgBAkApsH3ZfKWBUYK2JQpEq4S5M+VjJ8TMX9oW
			VDMZGKoaC3F7UQvBc6DoPItAxvJ6YiEGB+Ddu3+Bp+rD3FdP4iYBAkBh17O56A/f
			QX49RjRCRIT0w4nvZ3ph9gHEe50E4+Ky5CLQNOPLD/RbBXSEzez8cGysVvzDO3DZ
			/iN4a8gloY3d
			-----END CERTIFICATE-----`,
		`cert_key: |
			********`)
}

func TestConfig(t *testing.T) {
	assertClean(t,
		`dd_url: https://app.datadoghq.com
api_key: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
proxy: http://user:password@host:port
password: foo
auth_token: bar
auth_token_file_path: /foo/bar/baz
kubelet_auth_token_path: /foo/bar/kube_token
# comment to strip
network_devices:
  snmp_traps:
    community_strings:
    - 'password1'
    - 'password2'
log_level: info`,
		`dd_url: https://app.datadoghq.com
api_key: "****************************aaaa"
proxy: http://user:********@host:port
password: "********"
auth_token: "********"
auth_token_file_path: /foo/bar/baz
kubelet_auth_token_path: /foo/bar/kube_token
network_devices:
  snmp_traps:
    community_strings: "********"
log_level: info`)
}

func TestDataSecurityScanningRulePatterns(t *testing.T) {
	t.Run("YAML object: only id and license under scanning_rules are kept", func(t *testing.T) {
		input := `scanning_rules:
  - id: rule-1
    license: proprietary
    pattern: '(\d+)'
    pattern_capture_groups: ['1']
    proximity_keywords:
      look_ahead_character_count: 30
      included_keywords: ['card']
    validator:
      type: LuhnChecksum
log_processing_rules:
  - pattern: 'keep\s+me'
    validator: keep-me
task_id: task-1
`
		expected := `scanning_rules:
  - id: rule-1
    license: proprietary
    pattern: "********"
    pattern_capture_groups: "********"
    proximity_keywords: "********"
    validator: "********"
log_processing_rules:
  - pattern: 'keep\s+me'
    validator: keep-me
task_id: task-1
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		require.YAMLEq(t, expected, scrubbed)
	})

	t.Run("single-line YAML text: pattern is scrubbed to end of line", func(t *testing.T) {
		input := `Scheduling integration.Config = { Name: "datasecurity", Instances: { []byte("scan_data:\n    - connection:\n        host: h\nscanning_rules:\n    - id: rule-1\n      pattern: '\\d{6}'\ntask_id: task-1\n"), } }`
		expected := `Scheduling integration.Config = { Name: "datasecurity", Instances: { []byte("scan_data:\n    - connection:\n        host: h\nscanning_rules:\n    - id: rule-1\n      pattern: "********"`
		assertClean(t, input, expected)
	})

	t.Run("YAML text: pattern outside of scanning_rules is preserved", func(t *testing.T) {
		input := "log_processing_rules:\n  - pattern: 'keep\\s+me'"
		assertClean(t, input, input)
	})
}

func TestOIDCProof(t *testing.T) {
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJhdWQiOiJkYXRhZG9nL29yZyJ9.c2lnbmF0dXJl"
	assertClean(t,
		`header value "Delegated oidc-`+jwt+`"`,
		`header value "Delegated oidc-********"`)
	assertClean(t,
		`failed to exchange oidc-`+jwt+` for an API key: 401`,
		`failed to exchange oidc-******** for an API key: 401`)
	unsigned := "eyJhbGciOiJub25lIn0.eyJhdWQiOiJkYXRhZG9nL29yZyJ9."
	assertClean(t, `proof oidc-`+unsigned, `proof oidc-********`)

	noEyJ := "eyAiYWxnIjoiUlMyNTYifQ.eyJhdWQiOiJkYXRhZG9nL29yZyJ9.c2lnbmF0dXJl"
	assertClean(t, `proof oidc-`+noEyJ, `proof oidc-********`)

	for _, issuer := range []string{
		`issuer https://oidc-provider.example.com/.well-known/openid-configuration`,
		`issuer https://oidc-production-identity.authentication-service.example.com/`,
		`issuer https://oidc-identityprovider.productioncluster.example/`,
	} {
		assertClean(t, issuer, issuer)
	}
}

func TestBearerToken(t *testing.T) {
	assertClean(t,
		`Bearer 2fe663014abcd1850076f6d68c0355666db98758262870811cace007cd4a62ba`,
		`Bearer ***********************************************************a62ba`)
	assertClean(t,
		`Error: Get "https://localhost:5001/agent/status": net/http: invalid header field value "Bearer 260a9c065b6426f81b7abae9e6bca9a16f7a842af65c940e89e3417c7aaec82d\n\n" for key Authorization`,
		`Error: Get "https://localhost:5001/agent/status": net/http: invalid header field value "Bearer ***********************************************************ec82d\n\n" for key Authorization`)
	// entirely clean token with different length that 64
	assertClean(t,
		`Bearer 2fe663014abcd18`,
		`Bearer ********`)
	assertClean(t,
		`Bearer 2fe663014abcd1850076f6d68c0355666db98758262870811cace007cd4a62bdsldijfoiwjeoimdfolisdjoijfewoa`,
		`Bearer ********`)
	assertClean(t,
		`Bearer abf243d1-9ba5-4d8d-8365-ac18229eb2ac`,
		`Bearer ********`)
	assertClean(t,
		`Bearer token with space`,
		`Bearer ********`)
	assertClean(t,
		`Bearer     123456798`,
		`Bearer ********`)
	assertClean(t,
		`AuthBearer 2fe663014abcd1850076f6d68c0355666db98758262870811cace007cd4a62ba`,
		`AuthBearer 2fe663014abcd1850076f6d68c0355666db98758262870811cace007cd4a62ba`)
}

func TestAuthorization(t *testing.T) {
	assertClean(t,
		`Authorization: some auth`,
		`Authorization: "********"`)
	assertClean(t,
		`  Authorization: some auth`,
		`  Authorization: "********"`)
	assertClean(t,
		`- Authorization: some auth`,
		`- Authorization: "********"`)
	assertClean(t,
		`  authorization: some auth`,
		`  authorization: "********"`)
}

func TestOAuthCredentials(t *testing.T) {
	// Test consumer_key
	assertClean(t,
		`consumer_key: my_consumer_key_123`,
		`consumer_key: "********"`)
	assertClean(t,
		`  consumer_key: "my_consumer_key_123"`,
		`  consumer_key: "********"`)

	// Test consumer_secret
	assertClean(t,
		`consumer_secret: my_consumer_secret_456`,
		`consumer_secret: "********"`)
	assertClean(t,
		`  consumer_secret: 'my_consumer_secret_456'`,
		`  consumer_secret: "********"`)

	// Test token_id
	assertClean(t,
		`token_id: my_token_id_789`,
		`token_id: "********"`)
	assertClean(t,
		`  token_id: "my_token_id_789"`,
		`  token_id: "********"`)

	// Test token_secret
	assertClean(t,
		`token_secret: my_token_secret_abc`,
		`token_secret: "********"`)
	assertClean(t,
		`  token_secret: 'my_token_secret_abc'`,
		`  token_secret: "********"`)

	// Test mixed OAuth configuration
	assertClean(t,
		`oauth_config:
  consumer_key: my_consumer_key
  consumer_secret: my_consumer_secret
  token_id: my_token_id
  token_secret: my_token_secret`,
		`oauth_config:
  consumer_key: "********"
  consumer_secret: "********"
  token_id: "********"
  token_secret: "********"`)
}

func TestSecretBackendCredentials(t *testing.T) {
	// Verifies that all sensitive credential keys used by secret backend integrations
	// are scrubbed when they appear under a nested session config block.
	assertClean(t,
		`secret_backend_config:
  session:
    azure_client_secret: my-sp-secret
    azure_client_certificate_password: my-cert-password
    aws_secret_access_key: AKIAIOSFODNN7EXAMPLE
    vault_secret_id: my-vault-secret-id
    vault_password: my-vault-password
    vault_ldap_password: my-ldap-password
    vault_token: s.my-vault-token
    vault_kubernetes_jwt: eyJhbGciOiJSUzI1NiJ9
    akeyless_access_key: my-akeyless-key`,
		`secret_backend_config:
  session:
    azure_client_secret: "********"
    azure_client_certificate_password: "********"
    aws_secret_access_key: "********"
    vault_secret_id: "********"
    vault_password: "********"
    vault_ldap_password: "********"
    vault_token: "********"
    vault_kubernetes_jwt: "********"
    akeyless_access_key: "********"`)
}

func TestSecretBackendCredentialsJSON(t *testing.T) {
	// The Helm chart and the Operator set secret_backend_config as a JSON environment variable, that envvars.log
	// lists as it is and that otel/otel-flare/environment.json holds escaped in a JSON string.
	config := `{"vault_address":"https://vault.example.com","vault_session":{"vault_auth_type":"approle","vault_role_id":"role","vault_secret_id":"sid-1"},` +
		`"azure_client_secret":"az-1","azure_client_certificate_password":"az-2","aws_secret_access_key":"aws-1","vault_password":"vp-1",` +
		`"vault_ldap_password":"lp-1","vault_token":"vt-1","vault_kubernetes_jwt":"jwt-1","akeyless_access_key":"ak-1"}`
	masked := `{"vault_address":"https://vault.example.com","vault_session":{"vault_auth_type":"approle","vault_role_id":"role","vault_secret_id":"********"},` +
		`"azure_client_secret":"********","azure_client_certificate_password":"********","aws_secret_access_key":"********","vault_password":"********",` +
		`"vault_ldap_password":"********","vault_token":"********","vault_kubernetes_jwt":"********","akeyless_access_key":"********"}`

	assertClean(t, ` -  DD_SECRET_BACKEND_CONFIG=`+config, ` -  DD_SECRET_BACKEND_CONFIG=`+masked)

	escape := func(s string) string { return strings.ReplaceAll(s, `"`, `\"`) }
	assertClean(t,
		`{"DD_SECRET_BACKEND_CONFIG":"`+escape(config)+`","HOSTNAME":"node-1"}`,
		`{"DD_SECRET_BACKEND_CONFIG":"`+escape(masked)+`","HOSTNAME":"node-1"}`)
}

func TestJSONKeys(t *testing.T) {
	tests := []struct {
		name, in, out string
	}{
		{"password", `{"db_password":"s3cret","user":"bob"}`, `{"db_password":"********","user":"bob"}`},
		{"password with a space", `{"password": "s3cret"}`, `{"password": "********"}`},
		{"pwd number", `{"pwd":12345}`, `{"pwd":"********"}`},
		{"token", `{"auth_token":"s3cret"}`, `{"auth_token":"********"}`},
		{"jwt boolean", `{"jwt":true}`, `{"jwt":"********"}`},
		{"secret", `{"client_secret":"s3cret"}`, `{"client_secret":"********"}`},
		{"secret id", `{"vault_secret_id":"s3cret"}`, `{"vault_secret_id":"********"}`},
		{"access key", `{"aws_secret_access_key":"s3cret"}`, `{"aws_secret_access_key":"********"}`},
		{"private key", `{"private_key":"s3cret"}`, `{"private_key":"********"}`},
		{"consumer key", `{"consumer_key":"s3cret","token_id":"s3cret"}`, `{"consumer_key":"********","token_id":"********"}`},
		{"snmp", `{"community_string":"s3cret","authKey":"s3cret"}`, `{"community_string":"********","authKey":"********"}`},
		{"header", `{"x-api-key":"s3cret","x-auth-token":"s3cret"}`, `{"x-api-key":"********","x-auth-token":"********"}`},
		{"exact key", `{"cookie":"s3cret","session_token":"s3cret"}`, `{"cookie":"********","session_token":"********"}`},
		{"exact key is matched as a whole", `{"cookie_name":"visible"}`, `{"cookie_name":"visible"}`},
		{"key with a dot", `{"mysql.password":"s3cret"}`, `{"mysql.password":"********"}`},
		{"spaces around the colon", `{"token" :  "s3cret"}`, `{"token" :  "********"}`},
		{"escaped quote in the value", `{"password":"s3\"cret"}`, `{"password":"********"}`},
		{"pretty printed", `    "client_secret": "s3cret",`, `    "client_secret": "********",`},
		{"escaped", `{"value":"{\"client_secret\":\"s3cret\",\"host\":\"h\"}"}`, `{"value":"{\"client_secret\":\"********\",\"host\":\"h\"}"}`},
		{"escaped number", `{"value":"{\"pwd\":12345}"}`, `{"value":"{\"pwd\":\"********\"}"}`},
		{"escaped quote and backslash in an escaped value", `{"value":"{\"password\":\"a\\\"b\\\\c\\n\",\"host\":\"h\"}"}`, `{"value":"{\"password\":\"********\",\"host\":\"h\"}"}`},
		{"value another rule would rewrite", `{"value":"{\"token_id\":\"abc,0123456789abcdef0123456789abcdef\"}"}`, `{"value":"{\"token_id\":\"********\"}"}`},
		{"bearer token under a key", `{"Authorization":"Bearer abc","host":"h"}`, `{"Authorization":"********","host":"h"}`},
		{"nested object is left to its keys", `{"vault_session":{"vault_secret_id":"s3cret"}}`, `{"vault_session":{"vault_secret_id":"********"}}`},
		{"word in a value", `{"msg":"password reset for token holders"}`, `{"msg":"password reset for token holders"}`},
		{"key that only starts like a rule", `{"tokens":"visible","secretary":"visible"}`, `{"tokens":"visible","secretary":"visible"}`},
		{"no value", `{"token":null}`, `{"token":null}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cleaned := ScrubLine(tc.in)
			assert.Equal(t, tc.out, cleaned)
			// scrubbing again changes nothing
			assert.Equal(t, cleaned, ScrubLine(cleaned))
			if json.Valid([]byte(tc.in)) {
				assert.True(t, json.Valid([]byte(cleaned)), "the JSON is no longer valid: %s", cleaned)
			}
		})
	}
}

func TestJSONKeysEscapedByTheOuterJSON(t *testing.T) {
	// JSON written by hand, then embedded by json.Marshal, which escapes some characters with one backslash
	for _, secret := range []string{"S3CR3T&1", "S3CR3T<2>", "S3CR3T\t3", "S3CR3T\n4"} {
		outer, err := json.Marshal(map[string]string{"DD_SECRET_BACKEND_CONFIG": `{"vault_secret_id":"` + secret + `","host":"h"}`})
		require.NoError(t, err)
		cleaned := ScrubLine(string(outer))
		assert.NotContains(t, cleaned, "S3CR3T", "in %s", outer)
		assert.Contains(t, cleaned, `\"vault_secret_id\":\"********\",\"host\":\"h\"`)
		assert.True(t, json.Valid([]byte(cleaned)), cleaned)
	}
}

func TestJSONKeysKeepENC(t *testing.T) {
	s := NewWithDefaults()
	s.SetPreserveENC(true)
	assert.Equal(t, `{"password":"ENC[db_password]"}`, s.ScrubLine(`{"password":"ENC[db_password]"}`))
	assert.Equal(t, `{"password":"********"}`, s.ScrubLine(`{"password":"s3cret"}`))
}

func TestJSONKeysInYAMLString(t *testing.T) {
	// kubelet_pods.yaml holds the JSON of a pod in an annotation, with its environment variables
	cleaned, err := ScrubYaml([]byte(`annotations:
  kubectl.kubernetes.io/last-applied-configuration: |
    {"env":[{"name":"DD_SECRET_BACKEND_CONFIG","value":"{\"vault_session\":{\"vault_secret_id\":\"sid-1\"}}"}]}
`))
	require.NoError(t, err)
	assert.NotContains(t, string(cleaned), "sid-1")
	assert.Contains(t, string(cleaned), "vault_secret_id")
}

func TestJSONKeyCheckAfterAnotherReplacer(t *testing.T) {
	// A replacer that adds a JSON key to the text, between two replacers of JSON keys: the second one has to see it
	s := New()
	s.AddReplacer(SingleLine, matchJSONKey(jsonKeysAmong("a"), nil))
	s.AddReplacer(SingleLine, Replacer{Regex: regexp.MustCompile(`X`), Repl: []byte(`{"k":"v"}`)})
	s.AddReplacer(SingleLine, matchJSONKey(jsonKeysAmong("k"), nil))
	assert.Equal(t, `{"k":"********"}`, s.ScrubLine(`X`))
}

func TestHoldsJSONKey(t *testing.T) {
	for in, want := range map[string]bool{
		`no quote: here`:      false,
		`a "quoted" word`:     false,
		`ends with a quote "`: false,
		`{"k":"v"}`:           true,
		`"k" : "v"`:           true,
		"\"k\"\t\t: 1":        true,
		`{\"k\":\"v\"}`:       true,
		`"a" "b" "c": 1`:      true,
		`"a", "b"; c:`:        false,
		`"`:                   false,
		``:                    false,
	} {
		assert.Equal(t, want, holdsJSONKey([]byte(in)), in)
	}
}

func TestHintSlotsShareHints(t *testing.T) {
	// replacers of a hint slot reuse each other's hint answer, so they must have the same hints
	hints := map[int][]string{}
	for _, r := range DefaultScrubber.singleLineReplacers {
		if r.hintSlot == 0 {
			continue
		}
		if prev, ok := hints[r.hintSlot]; ok {
			assert.Equal(t, prev, r.Hints, "hint slot %d", r.hintSlot)
		}
		hints[r.hintSlot] = r.Hints
	}
	assert.NotEmpty(t, hints)
}

func TestContainsFoldLargeInput(t *testing.T) {
	// The first character of the hint is everywhere in one case, nowhere in the other: the search must stay linear,
	// as on a large JSON value scrubbed with ScrubJSON
	data := []byte(strings.Repeat("a", 4*1024*1024))
	assert.False(t, containsFold(data, "aws"))
	assert.True(t, containsFold(append(data, "AwS"...), "aws"))
	upper := []byte(strings.Repeat("A", 4*1024*1024))
	assert.False(t, containsFold(upper, "aws"))
	assert.True(t, containsFold(append(upper, "aWs"...), "aws"))
}

func TestHintsIgnoreCaseAreLowerCase(t *testing.T) {
	// containsFold only finds hints given in lower case
	found := false
	for _, r := range DefaultScrubber.singleLineReplacers {
		if !r.hintsIgnoreCase {
			continue
		}
		found = true
		require.NotEmpty(t, r.Hints, "a replacer that ignores the case of its hints has some")
		for _, hint := range r.Hints {
			assert.Equal(t, strings.ToLower(hint), hint)
		}
	}
	assert.True(t, found)
}

func TestContainsFold(t *testing.T) {
	for _, tc := range []struct {
		data, hint string
		want       bool
	}{
		{"AWS_SECRET", "secret", true},
		{"SeCrEt", "secret", true},
		{"x secret", "secret", true},
		{"secre", "secret", false},
		{"sxcret secreT", "secret", true},
		{"Scrt S S secret", "secret", true},
		{"no match here", "secret", false},
		{"", "secret", false},
		{"anything", "", true},
		{"a3t", "a3t", true},
		{"A3T", "a3t", true},
		{"[aws]", "aws", true},
	} {
		assert.Equal(t, tc.want, containsFold([]byte(tc.data), tc.hint), "%q in %q", tc.hint, tc.data)
	}
}

func TestHintSlotsFit(t *testing.T) {
	// A hint slot at or above maxHintSlots still scrubs right, but its replacers look for their hints one by one
	for _, r := range DefaultScrubber.singleLineReplacers {
		assert.Less(t, r.hintSlot, maxHintSlots, "raise maxHintSlots for hint slot %d (hints %v)", r.hintSlot, r.Hints)
	}
}

func TestHintSlotCheckedAgainAfterAnotherReplacer(t *testing.T) {
	// The first replacer of the slot finds no hint, the second replacer adds one: the last replacer of the slot has to
	// check again
	s := New()
	keyRule := matchYAMLKeyEnding(`_?(token|jwt)`, jsonKeysEndingWith("token", "jwt"), []string{"token"},
		[]byte(`$1 "********"`))
	keyRule.hintSlot = 1
	s.AddReplacer(SingleLine, keyRule)
	s.AddReplacer(SingleLine, Replacer{Regex: regexp.MustCompile(`^X$`), Repl: []byte(`token: abc`)})
	s.AddReplacer(SingleLine, keyRule)
	assert.Equal(t, `token: "********"`, s.ScrubLine(`X`))
}

func TestAddStrippedKeysJSON(t *testing.T) {
	t.Cleanup(func() { dynamicReplacers = []Replacer{} })
	AddStrippedKeys([]string{"foobar"})

	assertClean(t, `{"foobar":"baz","other":"visible"}`, `{"foobar":"********","other":"visible"}`)
	assertClean(t, `{"value":"{\"foobar\":\"baz\"}"}`, `{"value":"{\"foobar\":\"********\"}"}`)

	newScrubber := NewWithDefaults()
	assert.Equal(t, `{"foobar":"********"}`, newScrubber.ScrubLine(`{"foobar":"baz"}`))

	// The API key rules add quotes after a comma, so the JSON rules of added keys mask the value before them
	value := "abc," + strings.Repeat("a", 32)
	for _, tc := range []struct {
		name     string
		scrubber *Scrubber
	}{{"default scrubber", DefaultScrubber}, {"new scrubber", newScrubber}} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, `{"foobar":"********"}`, tc.scrubber.ScrubLine(`{"foobar":"`+value+`"}`))
			assert.Equal(t, `{"value":"{\"foobar\":\"********\"}"}`,
				tc.scrubber.ScrubLine(`{"value":"{\"foobar\":\"`+value+`\"}"}`))
		})
	}
}

func TestAddStrippedKeysKeepsReplacersOfRunningScrub(t *testing.T) {
	t.Cleanup(func() { dynamicReplacers = []Replacer{} })
	// a replacer is told by its regexp, or by its JSON key matcher
	type replacerIdentity struct {
		regex       *regexp.Regexp
		jsonMatcher *jsonKeyMatcher
	}
	regexesOf := func(replacers []Replacer) []replacerIdentity {
		regexes := make([]replacerIdentity, len(replacers))
		for i, replacer := range replacers {
			regexes[i] = replacerIdentity{replacer.Regex, replacer.jsonMatcher}
		}
		return regexes
	}

	// A running scrub holds the replacers it started with. The spare capacity lets a change in place show up.
	DefaultScrubber.singleLineReplacers = slices.Grow(DefaultScrubber.singleLineReplacers, 2)
	runningScrubReplacers := DefaultScrubber.singleLineReplacers
	regexesBefore := regexesOf(runningScrubReplacers)

	AddStrippedKeys([]string{"foobar"})

	assert.True(t, slices.Equal(regexesBefore, regexesOf(runningScrubReplacers)),
		"AddStrippedKeys changed the replacers of a running scrub")
	assertClean(t, `{"foobar":"baz"}`, `{"foobar":"********"}`)
}

func TestScrubbersShareDefaultRegexps(t *testing.T) {
	first, second := NewWithDefaults(), NewWithDefaults()
	for _, tc := range []struct {
		name                                string
		replacersOfFirst, replacersOfSecond []Replacer
	}{
		{"single line", first.singleLineReplacers, second.singleLineReplacers},
		{"multi line", first.multiLineReplacers, second.multiLineReplacers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Len(t, tc.replacersOfSecond, len(tc.replacersOfFirst))
			for i := range tc.replacersOfFirst {
				if tc.replacersOfFirst[i].Regex != tc.replacersOfSecond[i].Regex ||
					tc.replacersOfFirst[i].YAMLKeyRegex != tc.replacersOfSecond[i].YAMLKeyRegex {
					t.Errorf("replacer %d: each scrubber compiled its own regexps", i)
				}
			}
		})
	}
}

func TestScrubCommandsEnv(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			"api key",
			`DD_API_KEY=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa agent run`,
			`DD_API_KEY=****************************aaaa agent run`,
		}, {
			"app key",
			`DD_APP_KEY=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa agent run`,
			`DD_APP_KEY=************************************aaaa agent run`,
		},
	}

	for _, tc := range testCases {
		t.Run("line "+tc.name, func(t *testing.T) {
			scrubbed := ScrubLine(tc.input)
			assert.EqualValues(t, tc.expected, scrubbed)
		})
		t.Run("bytes "+tc.name, func(t *testing.T) {
			scrubbed, err := ScrubBytes([]byte(tc.input))
			require.NoError(t, err)
			assert.EqualValues(t, tc.expected, scrubbed)
		})
	}
}

func TestSecretConfigurationVariablesNotScrubbed(t *testing.T) {
	// Test that secret-related configuration variables are NOT scrubbed
	// These should remain unchanged in the output
	secretConfigTests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			"secret_name",
			`secret_name: "my-secret-name"`,
			`secret_name: "my-secret-name"`,
		},
		{
			"secret_audit_file_max_size",
			`secret_audit_file_max_size: 1048576`,
			`secret_audit_file_max_size: 1048576`,
		},
		{
			"secret_backend_arguments",
			`secret_backend_arguments: ["arg1", "arg2"]`,
			`secret_backend_arguments: ["arg1", "arg2"]`,
		},
		{
			"secret_backend_command",
			`secret_backend_command: "/usr/local/bin/secret-helper"`,
			`secret_backend_command: "/usr/local/bin/secret-helper"`,
		},
		{
			"secret_backend_command_allow_group_exec_perm",
			`secret_backend_command_allow_group_exec_perm: true`,
			`secret_backend_command_allow_group_exec_perm: true`,
		},
		{
			"secret_backend_config",
			`secret_backend_config: {"key": "value"}`,
			`secret_backend_config: {"key": "value"}`,
		},
		{
			"secret_backend_output_max_size",
			`secret_backend_output_max_size: 1024`,
			`secret_backend_output_max_size: 1024`,
		},
		{
			"secret_backend_remove_trailing_line_break",
			`secret_backend_remove_trailing_line_break: false`,
			`secret_backend_remove_trailing_line_break: false`,
		},
		{
			"secret_backend_skip_checks",
			`secret_backend_skip_checks: true`,
			`secret_backend_skip_checks: true`,
		},
		{
			"secret_backend_timeout",
			`secret_backend_timeout: 30`,
			`secret_backend_timeout: 30`,
		},
		{
			"secret_backend_type",
			`secret_backend_type: "vault"`,
			`secret_backend_type: "vault"`,
		},
		{
			"secret_refresh_interval",
			`secret_refresh_interval: 3600`,
			`secret_refresh_interval: 3600`,
		},
		{
			"secret_refresh_scatter",
			`secret_refresh_scatter: true`,
			`secret_refresh_scatter: true`,
		},
		{
			"admission_controller.certificate.secret_name",
			`admission_controller:
  certificate:
    secret_name: "webhook-certificate"`,
			`admission_controller:
  certificate:
    secret_name: "webhook-certificate"`,
		},
		{
			"mixed secret configuration with sensitive data",
			`secret_backend_type: "vault"
secret_backend_command: "/usr/local/bin/vault-helper"
secret_backend_arguments: ["--config", "/etc/vault.conf"]
secret_backend_timeout: 30
secret_refresh_interval: 3600
api_key: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
password: "sensitive_password"
other_config: "not_secret"`,
			`secret_backend_type: "vault"
secret_backend_command: "/usr/local/bin/vault-helper"
secret_backend_arguments: ["--config", "/etc/vault.conf"]
secret_backend_timeout: 30
secret_refresh_interval: 3600
api_key: "****************************aaaa"
password: "********"
other_config: "not_secret"`,
		},
	}

	for _, tc := range secretConfigTests {
		t.Run(tc.name, func(t *testing.T) {
			assertClean(t, tc.input, tc.expected)
		})
	}
}

func TestConfigFile(t *testing.T) {
	cleanedConfigFile := `dd_url: https://app.datadoghq.com

api_key: "****************************aaaa"

proxy: http://user:********@host:port






dogstatsd_port : 8125


log_level: info
`

	wd, _ := os.Getwd()
	filePath := filepath.Join(wd, "test", "datadog.yaml")
	cleaned, err := ScrubFile(filePath)
	assert.NoError(t, err)
	cleanedString := string(cleaned)

	assert.Equal(t, cleanedConfigFile, cleanedString)
}

func TestNewHTTPHeaderAndExactKeys(t *testing.T) {
	// Test HTTP header-style API keys with "key" suffix
	assertClean(t,
		`x-api-key: abc123def456`,
		`x-api-key: "********"`)
	assertClean(t,
		`x-dreamfactory-api-key: secret123`,
		`x-dreamfactory-api-key: "********"`)
	assertClean(t,
		`x-functions-key: mykey456`,
		`x-functions-key: "********"`)
	assertClean(t,
		`x-lz-api-key: lzkey789`,
		`x-lz-api-key: "********"`)
	assertClean(t,
		`x-octopus-apikey: octopuskey`,
		`x-octopus-apikey: "********"`)
	assertClean(t,
		`x-pm-partner-key: partnerkey123`,
		`x-pm-partner-key: "********"`)
	assertClean(t,
		`x-rapidapi-key: rapidkey456`,
		`x-rapidapi-key: "********"`)
	assertClean(t,
		`x-sungard-idp-api-key: sungardkey`,
		`x-sungard-idp-api-key: "********"`)
	assertClean(t,
		`x-vtex-api-appkey: vtexkey789`,
		`x-vtex-api-appkey: "********"`)
	assertClean(t,
		`x-seel-api-key: seelkey123`,
		`x-seel-api-key: "********"`)
	assertClean(t,
		`x-goog-api-key: googlekey456`,
		`x-goog-api-key: "********"`)
	assertClean(t,
		`x-sonar-passcode: sonarpass789`,
		`x-sonar-passcode: "********"`)

	// Test HTTP header-style API keys with "token" suffix
	assertClean(t,
		`x-auth-token: authtoken123`,
		`x-auth-token: "********"`)
	assertClean(t,
		`x-rundeck-auth-token: rundecktoken`,
		`x-rundeck-auth-token: "********"`)
	assertClean(t,
		`x-consul-token: consultoken123`,
		`x-consul-token: "********"`)
	assertClean(t,
		`x-datadog-monitor-token: ddmonitortoken`,
		`x-datadog-monitor-token: "********"`)
	assertClean(t,
		`x-vault-token: vaulttoken456`,
		`x-vault-token: "********"`)
	assertClean(t,
		`x-vtex-api-apptoken: vtexapptoken`,
		`x-vtex-api-apptoken: "********"`)
	assertClean(t,
		`x-static-token: statictoken789`,
		`x-static-token: "********"`)

	// Test HTTP header-style API keys with "auth" suffix
	assertClean(t,
		`x-auth: authvalue123`,
		`x-auth: "********"`)
	assertClean(t,
		`x-stratum-auth: stratumauth`,
		`x-stratum-auth: "********"`)

	// Test HTTP header-style API keys with "secret" suffix
	assertClean(t,
		`x-api-secret: apisecret123`,
		`x-api-secret: "********"`)
	assertClean(t,
		`x-ibm-client-secret: ibmsecret456`,
		`x-ibm-client-secret: "********"`)
	assertClean(t,
		`x-chalk-client-secret: chalksecret789`,
		`x-chalk-client-secret: "********"`)

	// Test exact key matches
	assertClean(t,
		`auth-tenantid: tenant123`,
		`auth-tenantid: "********"`)
	assertClean(t,
		`authority: auth123`,
		`authority: "********"`)
	assertClean(t,
		`cainzapp-api-key: cainzkey456`,
		`cainzapp-api-key: "********"`)
	assertClean(t,
		`cms-svc-api-key: cmskey789`,
		`cms-svc-api-key: "********"`)
	assertClean(t,
		`dd-api-key: someapikey123`,
		`dd-api-key: "********"`)
	assertClean(t,
		`lodauth: lodauth123`,
		`lodauth: "********"`)
	assertClean(t,
		`sec-websocket-key: websocketkey`,
		`sec-websocket-key: "********"`)
	assertClean(t,
		`statuskey: status123`,
		`statuskey: "********"`)
	assertClean(t,
		`cookie: cookievalue123`,
		`cookie: "********"`)
	assertClean(t,
		`private-token: privatetoken456`,
		`private-token: "********"`)
	assertClean(t,
		`kong-admin-token: kongadmintoken`,
		`kong-admin-token: "********"`)
	assertClean(t,
		`accesstoken: accesstoken789`,
		`accesstoken: "********"`)
	assertClean(t,
		`session_token: sessiontoken123`,
		`session_token: "********"`)

	// Test that non-matching keys are not scrubbed
	assertClean(t,
		`regular_key: should_not_be_scrubbed`,
		`regular_key: should_not_be_scrubbed`)
	assertClean(t,
		`some-other-key: also_not_scrubbed`,
		`some-other-key: also_not_scrubbed`)
}

func TestPrivateActionRunnerPrivateKey(t *testing.T) {
	// Test private action runner key configuration
	assertClean(t,
		`private_key: abc123def456`,
		`private_key: "********"`)
}

func TestHideKeyExceptLastChars(t *testing.T) {
	tests := []struct {
		name     string
		key      string
		expected string
	}{
		{"empty", "", defaultReplacement},
		{"1 char", "a", defaultReplacement},
		{"4 chars", "abcd", defaultReplacement},
		{"5 chars: show 1", "abcde", "****e"},
		{"7 chars: show 1", "abcdefg", "******g"},
		{"8 chars: show 2", "abcdefgh", "******gh"},
		{"15 chars: show 2", "abcdefghijklmno", "*************no"},
		{"16 chars: show 3", "abcdefghijklmnop", "*************nop"},
		{"31 chars: show 3", "abcdefghijklmnopqrstuvwxyz01234", "****************************234"},
		{"32 chars: show 4 (DD API key length)", "abcdefghijklmnopqrstuvwxyz012345", "****************************2345"},
		{"40 chars: show 4 (DD app key length)", "abcdefghijklmnopqrstuvwxyz0123456789abcd", "************************************abcd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, HideKeyExceptLastChars(tt.key))
		})
	}
}

func TestDontScrubNonMapping(t *testing.T) {
	assertClean(t,
		`mysql_password:password`,
		`mysql_password:password`)
	assertClean(t,
		`- mysql_password:password`,
		`- mysql_password:password`)
	assertClean(t,
		`"mysql_password:password"`,
		`"mysql_password:password"`)
	assertClean(t,
		`- "mysql_password:password"`,
		`- "mysql_password:password"`)
}

// The credentials are the examples of the AWS documentation
const (
	awsTestAccessKeyID     = "AKIAIOSFODNN7EXAMPLE"
	awsTestSecretAccessKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
)

func TestAWSCredentials(t *testing.T) {
	id, secret := awsTestAccessKeyID, awsTestSecretAccessKey
	sessionToken := "IQoJb3JpZ2luX2VjEJr//////////wEaCXVzLWVhc3QtMSJHMEUCIQ=="
	otherSecret := "je7MtGbClwBF/2Zp9Utk/h3yCo8nvbEXAMPLEKEY"
	for _, tc := range []struct {
		name, in, out string
	}{
		// Container image history, as written in workload-list.log
		{"image history ENV",
			`- createdBy: ENV AWS_ACCESS_KEY_ID=` + id + ` AWS_SECRET_ACCESS_KEY=` + secret,
			`- createdBy: ENV AWS_ACCESS_KEY_ID=AKIA************MPLE AWS_SECRET_ACCESS_KEY=********`},
		{"image history legacy ENV",
			`- createdBy: /bin/sh -c #(nop)  ENV AWS_SECRET_ACCESS_KEY=` + secret,
			`- createdBy: /bin/sh -c #(nop)  ENV AWS_SECRET_ACCESS_KEY=********`},
		{"image history ENV without equal sign",
			`- createdBy: /bin/sh -c #(nop)  ENV AWS_SECRET_ACCESS_KEY ` + secret,
			`- createdBy: /bin/sh -c #(nop)  ENV AWS_SECRET_ACCESS_KEY ********`},
		{"image history build args",
			`- createdBy: RUN |2 AWS_ACCESS_KEY_ID=` + id + ` AWS_SECRET_ACCESS_KEY=` + secret + ` /bin/sh -c aws s3 cp s3://bucket/file /tmp/file # buildkit`,
			`- createdBy: RUN |2 AWS_ACCESS_KEY_ID=AKIA************MPLE AWS_SECRET_ACCESS_KEY=******** /bin/sh -c aws s3 cp s3://bucket/file /tmp/file # buildkit`},
		// Command lines
		{"spark-submit",
			`spark-submit --conf spark.hadoop.fs.s3a.access.key=` + id + ` --conf spark.hadoop.fs.s3a.secret.key=` + secret + ` app.jar`,
			`spark-submit --conf spark.hadoop.fs.s3a.access.key=AKIA************MPLE --conf spark.hadoop.fs.s3a.secret.key=******** app.jar`},
		{"cli flag",
			`aws-cli --aws-secret-access-key=` + secret,
			`aws-cli --aws-secret-access-key=********`},
		{"cli flag with space",
			`run --aws-secret-access-key ` + secret + ` --region us-east-1`,
			`run --aws-secret-access-key ******** --region us-east-1`},
		// A value separated from its key by whitespace only, not 40 characters long, so the contextual secret
		// access key replacer can't catch it
		{"session token cli flag with space",
			`aws configure set --aws-session-token ` + sessionToken + ` --profile dev`,
			`aws configure set --aws-session-token ******** --profile dev`},
		{"image history ENV session token without equal sign",
			`- createdBy: /bin/sh -c #(nop)  ENV AWS_SESSION_TOKEN ` + sessionToken,
			`- createdBy: /bin/sh -c #(nop)  ENV AWS_SESSION_TOKEN ********`},
		{"security token with space and quotes",
			`--aws-security-token "` + sessionToken + `"`,
			`--aws-security-token "********"`},
		{"secret key with space and tab", "AWS_SECRET_KEY \t" + secret[:30], "AWS_SECRET_KEY \t********"},
		// After a flag or an ENV instruction, a value is masked whatever it looks like
		{"cli flag with space and plain value",
			`--aws-session-token AbcdefghijklmnopQRST --region us-east-1`,
			`--aws-session-token ******** --region us-east-1`},
		{"image history ENV with short value",
			`- createdBy: /bin/sh -c #(nop)  ENV AWS_SECRET_ACCESS_KEY short`,
			`- createdBy: /bin/sh -c #(nop)  ENV AWS_SECRET_ACCESS_KEY ********`},
		{"cli flag without value", `--aws-session-token --region us-east-1`, `--aws-session-token --region us-east-1`},
		{"cli flag with space in escaped JSON",
			`{"cmd":"aws configure --aws-session-token \"` + sessionToken + `\" --profile dev"}`,
			`{"cmd":"aws configure --aws-session-token \"********\" --profile dev"}`},
		// The distance to an AWS keyword is counted in characters, not bytes
		{"secret after multibyte text",
			`AWS ` + strings.Repeat("漢", 22) + ` ` + secret,
			`AWS ` + strings.Repeat("漢", 22) + ` ********`},
		{"secret after a multibyte delimiter",
			`AWS ` + strings.Repeat("x", 63) + `漢` + secret,
			`AWS ` + strings.Repeat("x", 63) + `漢********`},
		{"secret too far after multibyte text",
			`AWS ` + strings.Repeat("漢", 65) + ` ` + secret,
			`AWS ` + strings.Repeat("漢", 65) + ` ` + secret},
		{"session token with space in brackets",
			`args=[--aws-session-token ` + sessionToken + `]`,
			`args=[--aws-session-token ********]`},
		{"session token with space in parentheses",
			`(AWS_SESSION_TOKEN ` + sessionToken + `)`,
			`(AWS_SESSION_TOKEN ********)`},
		// The syntax around a masked value is kept
		{"empty JSON value",
			`{"accessKeyId":"` + id + `","sessionToken":""}`,
			`{"accessKeyId":"AKIA************MPLE","sessionToken":""}`},
		{"empty escaped JSON value", `"{\"SessionToken\":\"\"}"`, `"{\"SessionToken\":\"\"}"`},
		{"value in brackets", `args=[--aws-session-token=some-token]`, `args=[--aws-session-token=********]`},
		{"value in parentheses", `(AWS_SECRET_ACCESS_KEY=short)`, `(AWS_SECRET_ACCESS_KEY=********)`},
		{"value in braces", `{aws_session_token=some-token}`, `{aws_session_token=********}`},
		{"query parameter",
			`GET /path?session_token=some-token&region=us-east-1`,
			`GET /path?session_token=********&region=us-east-1`},
		// Key names and keywords in any case
		{"mixed case key name", `AWS_SeCrEt_ACCESS_KEY=some-value`, `AWS_SeCrEt_ACCESS_KEY=********`},
		{"mixed case key name with space", `SeSsIoN_ToKeN ` + sessionToken, `SeSsIoN_ToKeN ********`},
		{"mixed case keyword", `Amzn s3 key ` + secret + `, ok`, `Amzn s3 key ********, ok`},
		{"session token with space and non-base64 characters",
			`AWS_SESSION_TOKEN Abcdefghijklmno1-rest_of.the-secret`,
			`AWS_SESSION_TOKEN ********`},
		// Key names
		{"dotted key", `foo.backup.archive.aws.secretkey=` + secret, `foo.backup.archive.aws.secretkey=********`},
		{"short secret", `AWS_SECRET_ACCESS_KEY=short`, `AWS_SECRET_ACCESS_KEY=********`},
		{"quoted value", `export AWS_SECRET_ACCESS_KEY="` + secret + `"`, `export AWS_SECRET_ACCESS_KEY="********"`},
		{"session token",
			`AWS_SESSION_TOKEN=IQoJb3JpZ2luX2VjEJr//////////wEaCXVzLWVhc3QtMSJHMEUCIQ==`,
			`AWS_SESSION_TOKEN=********`},
		{"security token", `aws_security_token = some-token`, `aws_security_token = ********`},
		{"JSON",
			`{"accessKeyId":"` + id + `","secretAccessKey":"` + secret + `","sessionToken":"` + sessionToken + `"}`,
			`{"accessKeyId":"AKIA************MPLE","secretAccessKey":"********","sessionToken":"********"}`},
		{"STS credentials JSON",
			`{"Credentials":{"AccessKeyId":"ASIAIOSFODNN7EXAMPLE","SecretAccessKey":"` + secret + `","SessionToken":"` + sessionToken + `"}}`,
			`{"Credentials":{"AccessKeyId":"ASIA************MPLE","SecretAccessKey":"********","SessionToken":"********"}}`},
		{"session token without AWS prefix", `session_token=` + sessionToken, `session_token=********`},
		{"JSON with spaces",
			`{"accessKeyId" : "` + id + `", "awsSecretKey" : "` + secret + `"}`,
			`{"accessKeyId" : "AKIA************MPLE", "awsSecretKey" : "********"}`},
		{"escaped JSON",
			`"{\"awsSecretKey\":\"` + secret + `\"}"`,
			`"{\"awsSecretKey\":\"********\"}"`},
		// Unnamed secrets close to an AWS keyword or an access key ID
		{"after access key ID",
			`Using AWS credentials ` + id + `:` + secret,
			`Using AWS credentials AKIA************MPLE:********`},
		{"after keyword", `amazon s3 key ` + secret + `, ok`, `amazon s3 key ********, ok`},
		{"temporary access key ID", `ASIAIOSFODNN7EXAMPLE`, `ASIA************MPLE`},
		{"two secrets after one keyword",
			`AWS keys: ` + secret + ` ` + otherSecret,
			`AWS keys: ******** ********`},
		{"secrets after two keywords",
			`aws ` + secret + ` and amazon ` + otherSecret,
			`aws ******** and amazon ********`},
		// Left as is
		{"region", `Using AWS region us-east-1`, `Using AWS region us-east-1`},
		{"unset variable",
			`AWS_SECRET_ACCESS_KEY is not set, using the instance profile`,
			`AWS_SECRET_ACCESS_KEY is not set, using the instance profile`},
		{"word after key name",
			`AWS_SESSION_TOKEN RefreshCredentialsFailed, retrying`,
			`AWS_SESSION_TOKEN RefreshCredentialsFailed, retrying`},
		{"path after key name",
			`session_token /var/run/secrets/eks.amazonaws.com/serviceaccount/token`,
			`session_token /var/run/secrets/eks.amazonaws.com/serviceaccount/token`},
		{"secret without AWS context", `request id ` + secret, `request id ` + secret},
		{"secret too far from AWS context",
			`AWS ` + strings.Repeat("x", 70) + ` ` + secret,
			`AWS ` + strings.Repeat("x", 70) + ` ` + secret},
		{"lowercase path", `aws s3 cp abcdefghijklmnopqrstuvwxyz/abcdefghijklm /tmp`, `aws s3 cp abcdefghijklmnopqrstuvwxyz/abcdefghijklm /tmp`},
		{"truncated access key ID", `AKIAIOSFODNN7EXAMPL`, `AKIAIOSFODNN7EXAMPL`},
		{"access key ID in a word", `XAKIAIOSFODNN7EXAMPLE`, `XAKIAIOSFODNN7EXAMPLE`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleaned := ScrubLine(tc.in)
			assert.Equal(t, tc.out, cleaned)
			assert.Equal(t, cleaned, ScrubLine(cleaned))
			assertClean(t, tc.in, tc.out)
		})
	}
}

func TestAWSCredentialsPreserveENC(t *testing.T) {
	encScrubber := NewWithDefaults()
	encScrubber.SetPreserveENC(true)
	secret := awsTestSecretAccessKey
	for _, tc := range []struct {
		name, in, out, outWithoutENC string
	}{
		{"ENC value", `AWS_SESSION_TOKEN=ENC[aws_token]`, `AWS_SESSION_TOKEN=ENC[aws_token]`, `AWS_SESSION_TOKEN=********`},
		{"quoted ENC value", `{"secretAccessKey":"ENC[aws_key]"}`, `{"secretAccessKey":"ENC[aws_key]"}`, `{"secretAccessKey":"********"}`},
		{"ENC value after flag", `--aws-session-token ENC[aws_token]`, `--aws-session-token ENC[aws_token]`, `--aws-session-token ********`},
		{"secret and unrelated ENC on the line",
			`AWS key ` + secret + ` password=ENC[db_password]`,
			`AWS key ******** password=ENC[db_password]`,
			`AWS key ******** password=********`},
		{"secret inside an ENC handle",
			`AWS key ENC[backend ` + secret + ` path]`,
			`AWS key ENC[backend ` + secret + ` path]`,
			`AWS key ENC[backend ******** path]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleaned, err := encScrubber.ScrubBytes([]byte(tc.in))
			require.NoError(t, err)
			assert.Equal(t, tc.out, string(cleaned))
			assert.Equal(t, tc.outWithoutENC, ScrubLine(tc.in))
		})
	}
}

func TestAWSCredentialsManyOnALine(t *testing.T) {
	// every secret is masked, each keyword and candidate visited once
	in := strings.Repeat(`aws `+awsTestSecretAccessKey+` `, 2000)
	assert.Equal(t, strings.Repeat(`aws ******** `, 2000), ScrubLine(in))
}

func TestAWSCredentialsYAML(t *testing.T) {
	assertClean(t,
		`aws_secret_access_key: `+awsTestSecretAccessKey,
		`aws_secret_access_key: "********"`)
	assertClean(t,
		`  secretAccessKey: `+awsTestSecretAccessKey,
		`  secretAccessKey: ********`)

	cleaned, err := ScrubYaml([]byte(`instances:
  - aws_access_key_id: ` + awsTestAccessKeyID + `
    aws_secret_access_key: ` + awsTestSecretAccessKey + `
    secretAccessKey: ` + awsTestSecretAccessKey + `
    AWS_SESSION_TOKEN: some-token
    SessionToken: other-token
    region: us-east-1
`))
	require.NoError(t, err)
	assert.NotContains(t, string(cleaned), awsTestSecretAccessKey)
	assert.NotContains(t, string(cleaned), "some-token")
	assert.NotContains(t, string(cleaned), "other-token")
	assert.NotContains(t, string(cleaned), awsTestAccessKeyID)
	assert.Contains(t, string(cleaned), "region: us-east-1")
}
