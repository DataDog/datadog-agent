// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package parser

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/process/procutil"
)

func TestExtractServiceMetadata(t *testing.T) {
	tests := []struct {
		name                 string
		cmdline              []string
		comm                 string
		exe                  string
		useImprovedAlgorithm bool
		expectedServiceTag   string
	}{
		{
			name:               "title that ends in the executable's name",
			cmdline:            []string{"qa-t --password --api_key KEY sleep", "300"},
			comm:               "sleep",
			exe:                "/usr/bin/sleep",
			expectedServiceTag: "process_context:qa-t",
		},
		{
			name:               "title with a path in a later word",
			cmdline:            []string{"./worker --password x/worker-hunter2-worker", "300"},
			comm:               "worker",
			exe:                "/usr/bin/worker",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "single arg separated by tabs",
			cmdline:            []string{"python3\thunter2"},
			comm:               "sleep",
			expectedServiceTag: "process_context:python3",
		},
		{
			name:               "title with a colon that ends in the command name",
			cmdline:            []string{"./java: worker bin/java", "hunter2"},
			comm:               "java",
			expectedServiceTag: "process_context:java",
		},
		{
			name:               "title with whitespace before it",
			cmdline:            []string{"\n./worker bin/python3", "hunter2"},
			comm:               "python3",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "title with two colons in its first word",
			cmdline:            []string{"./python3:job:1", "hunter2"},
			comm:               "python3:job:1",
			expectedServiceTag: "process_context:python3",
		},
		{
			name:               "title alone with a colon after an interpreter",
			cmdline:            []string{"python: hunter2"},
			comm:               "python: hunter2",
			exe:                "/usr/bin/perl",
			expectedServiceTag: "process_context:python",
		},
		{
			name:               "title that starts with a path",
			cmdline:            []string{"/usr/bin/kube-controller (idle) --password hunter2", "300"},
			comm:               "kube-controller",
			exe:                "/usr/bin/kube-controller",
			expectedServiceTag: "process_context:kube-controller",
		},
		{
			name:               "title that starts with a path and ends in a file name",
			cmdline:            []string{"./worker --config conf/hunter2.yaml", "300"},
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "service name after a title that starts with a declaration",
			cmdline:            []string{"SOME=THING", "\nPGPASSWORD=x\npsql", "DD_SERVICE=hunter2"},
			comm:               "psql",
			expectedServiceTag: "",
		},
		{
			name:               "title that starts with a declaration, in quotes",
			cmdline:            []string{"\" PGPASSWORD=hunter2 psql orders\"", "300"},
			comm:               "psql",
			expectedServiceTag: "",
		},
		{
			name:               "declaration before a path that ends in a newline",
			cmdline:            []string{"PGDATABASE=orders /usr/bin/psql\n"},
			comm:               "psql",
			expectedServiceTag: "process_context:psql",
		},
		{
			name:               "title that starts with a flag and its value",
			cmdline:            []string{"--password=/hunter2 worker", "300"},
			comm:               "sleep",
			expectedServiceTag: "",
		},
		{
			name:               "title that starts with a service name",
			cmdline:            []string{"DD_SERVICE=api\nPGPASSWORD=hunter2 psql", "-h", "db"},
			comm:               "sleep",
			expectedServiceTag: "process_context:api",
		},
		{
			name:               "title that starts with a service tag",
			cmdline:            []string{"DD_TAGS=team:core infra,service:api\nPGPASSWORD=hunter2 psql", "-h", "db"},
			comm:               "sleep",
			expectedServiceTag: "process_context:api",
		},
		{
			name:               "title that starts with an empty service name",
			cmdline:            []string{"DD_SERVICE= mysql", "-phunter2"},
			comm:               "mysql",
			expectedServiceTag: "",
		},
		{
			name:               "title that starts with an empty service tag",
			cmdline:            []string{"DD_TAGS=service: mysql", "-phunter2"},
			comm:               "mysql",
			expectedServiceTag: "",
		},
		{
			name:               "title copied into the command name",
			cmdline:            []string{"db\u00a0-p\nhunter2", "300"},
			comm:               "db\u00a0-p\nhunter2",
			expectedServiceTag: "process_context:db",
		},
		{
			name:               "title with a path copied into the command name",
			cmdline:            []string{"./db x/hunter2", "300"},
			comm:               "./db x/hunter2",
			expectedServiceTag: "process_context:db",
		},
		{
			name:               "title that ends in a relative path to the executable",
			cmdline:            []string{"ruby\tbin/ruby", "hunter2"},
			comm:               "ruby",
			exe:                "/usr/bin/ruby",
			expectedServiceTag: "process_context:ruby",
		},
		{
			name:               "title with a trailing slash",
			cmdline:            []string{"./db -p hunter2/", "300"},
			expectedServiceTag: "process_context:db",
		},
		{
			name:               "title of whitespace",
			cmdline:            []string{" \t ", "hunter2"},
			comm:               "sleep",
			expectedServiceTag: "",
		},
		{
			name:               "title that ends in the executable's path",
			cmdline:            []string{"/usr/bin/worker\t/usr/bin/python3", "hunter2"},
			comm:               "python3",
			exe:                "/usr/bin/python3",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "title with a declaration before a path to the executable",
			cmdline:            []string{"./worker run MODE=fast bin/python3", "hunter2"},
			comm:               "python3",
			exe:                "/usr/bin/python3",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "title with a path in a flag before a path to the executable",
			cmdline:            []string{"./worker --dir=/srv/x bin/python3", "hunter2"},
			comm:               "python3",
			exe:                "/usr/bin/python3",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "title with a path before a path to the executable",
			cmdline:            []string{"./worker /etc/worker.conf bin/python3", "hunter2"},
			comm:               "python3",
			exe:                "/usr/bin/python3",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "title with a declaration in a directory before a path to the executable",
			cmdline:            []string{"./worker conf/a=b bin/python3", "hunter2"},
			comm:               "python3",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "title that ends in a path to the executable with a colon",
			cmdline:            []string{"./worker bin/python3:job", "hunter2"},
			comm:               "python3",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "title that ends in a path to the executable in another case",
			cmdline:            []string{"./worker bin/Regexe", "hunter2"},
			comm:               "regexe",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "title that ends in a path to another executable",
			cmdline:            []string{"./worker bin/python3", "hunter2"},
			comm:               "worker",
			exe:                "/usr/bin/python3.11",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "quoted path with a declaration in two directories",
			cmdline:            []string{"\"/data/year=2026/month=12/bin/server\"", "-phunter2"},
			comm:               "server",
			expectedServiceTag: "process_context:server",
		},
		{
			name:               "title that starts with a path with a colon in a directory",
			cmdline:            []string{"/srv/a:b/worker --password hunter2", "300"},
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "title that starts with a path with a declaration in a directory",
			cmdline:            []string{"/srv/build=42/bin/server --password=hunter2", "300"},
			comm:               "server",
			expectedServiceTag: "process_context:server",
		},
		{
			name:               "path with spaces and a declaration in a directory",
			cmdline:            []string{"/srv/build=42/My App/server", "--port", "80"},
			exe:                "/srv/build=42/My App/server",
			expectedServiceTag: "process_context:server",
		},
		{
			name:               "path to an interpreter with a declaration and a space in one directory",
			cmdline:            []string{"/srv/build=42 beta/bin/python3", "app.py"},
			comm:               "python3",
			expectedServiceTag: "process_context:app.py",
		},
		{
			name:               "interpreter with a newline after it",
			cmdline:            []string{"python3\n", "hunter2"},
			comm:               "python3",
			expectedServiceTag: "process_context:python3",
		},
		{
			name:               "path with a declaration, a colon and a space in a directory",
			cmdline:            []string{"/run/user=hunter2: x/sleep", "300"},
			comm:               "sleep",
			expectedServiceTag: "",
		},
		{
			name:               "path with a declaration and a space in the file name",
			cmdline:            []string{"/srv/build=42/pass=hunter2 x", "300"},
			comm:               "pass=hunter2 x",
			exe:                "/srv/build=42/pass=hunter2 x",
			expectedServiceTag: "",
		},
		{
			name:               "executable's path, with a colon and a space in a directory, after an env declaration",
			cmdline:            []string{"SOME=THING", "/opt/App: Beta/bin/python3", "app.py", "DD_SERVICE=hunter2"},
			comm:               "python3",
			exe:                "/opt/App: Beta/bin/python3",
			expectedServiceTag: "process_context:app.py",
		},
		{
			name:               "quoted path of an executable replaced since, with a declaration after a space",
			cmdline:            []string{"SOME=THING", "\"/opt/My App/build=42/bin/python3\"", "app.py"},
			exe:                "/opt/My App/build=42/bin/python3 (deleted)",
			expectedServiceTag: "process_context:app.py",
		},
		{
			name:               "executable's path in another case, with a declaration after a space",
			cmdline:            []string{"c:/program files/build=42/server.exe", "serve"},
			exe:                "C:/Program Files/build=42/Server.exe",
			expectedServiceTag: "process_context:server",
		},
		{
			name:               "service name before the executable's path, with a colon and a space in a directory",
			cmdline:            []string{"SOME=THING", "DD_SERVICE=api", "OTHER=THING", "/opt/App: Beta/bin/server"},
			exe:                "/opt/App: Beta/bin/server",
			expectedServiceTag: "process_context:api",
		},
		{
			name:               "executable's path as the last argument, with a colon and a space in a directory",
			cmdline:            []string{"SOME=THING", "/opt/App: Beta/my server"},
			exe:                "/opt/App: Beta/my server",
			expectedServiceTag: "process_context:my server",
		},
		{
			name:               "executable's path, with a declaration after a space in the file name",
			cmdline:            []string{"/srv/bin/my pass=hunter2", "300"},
			exe:                "/srv/bin/my pass=hunter2",
			expectedServiceTag: "process_context:my",
		},
		{
			name:               "executable's path, with a colon in the file name",
			cmdline:            []string{"/srv/bin/python3:job:1", "hunter2"},
			exe:                "/srv/bin/python3:job:1",
			expectedServiceTag: "process_context:python3",
		},
		{
			name:               "quoted path with a declaration in two directories and a space, after an env declaration",
			cmdline:            []string{"SOME=THING", "\"srv/build=42/month=12/my server\""},
			exe:                "/srv/build=42/month=12/my server",
			expectedServiceTag: "process_context:my server",
		},
		{
			name:               "path with a declaration in a directory, alone",
			cmdline:            []string{"/srv/build=42/bin/server"},
			comm:               "server",
			expectedServiceTag: "process_context:server",
		},
		{
			name:               "path with a declaration in a directory, after an env declaration",
			cmdline:            []string{"SOME=THING", "srv/build=42/bin/server", "DD_SERVICE=hunter2"},
			exe:                "/srv/build=42/bin/server",
			expectedServiceTag: "process_context:server",
		},
		{
			name:               "env declaration whose value is a path that ends in the command name",
			cmdline:            []string{"JAVA_HOME=/opt/jdk=21/java", "java", "-jar", "orders.jar"},
			comm:               "java",
			expectedServiceTag: "process_context:orders",
		},
		{
			name:               "env declaration whose value is a path, before a relative path to the executable",
			cmdline:            []string{"JAVA_HOME=/opt/jdk=21 bin/java", "hunter2"},
			comm:               "java",
			exe:                "/opt/jdk=21/bin/java",
			expectedServiceTag: "",
		},
		{
			name:               "title that starts with a path with a declaration in a directory, before a flag with a path",
			cmdline:            []string{"/run/user=bob/x --dir=bin/python3", "hunter2"},
			comm:               "python3",
			expectedServiceTag: "",
		},
		{
			name:               "title that starts with a path with a declaration in a directory, to another file",
			cmdline:            []string{"/run/user=bob/hunter2 /usr/bin/sleep", "300"},
			comm:               "sleep",
			expectedServiceTag: "",
		},
		{
			name:               "absolute path with a declaration in a directory, to another file",
			cmdline:            []string{"/run/user=bob/hunter2"},
			comm:               "sleep",
			exe:                "/usr/bin/sleep",
			expectedServiceTag: "",
		},
		{
			name:               "URL whose query ends in .exe",
			cmdline:            []string{"https://ci.example.com/get?token=hunter2&file=setup.exe"},
			expectedServiceTag: "",
		},
		{
			name:               "service name before a title that starts with a declaration",
			cmdline:            []string{"DD_SERVICE=api", "PGPASSWORD=x psql", "-h", "db"},
			expectedServiceTag: "process_context:api",
		},
		{
			name:               "service name before another env declaration",
			cmdline:            []string{"DD_SERVICE=api", "SOME=THING", "psql"},
			expectedServiceTag: "process_context:api",
		},
		{
			name:               "service name alone",
			cmdline:            []string{"DD_SERVICE=api"},
			expectedServiceTag: "process_context:api",
		},
		{
			name:               "service name without a command",
			cmdline:            []string{"SOME=THING", "DD_SERVICE=api", "OTHER=THING"},
			expectedServiceTag: "process_context:api",
		},
		{
			name:               "title before an empty argument",
			cmdline:            []string{"python3 --user=bob -p 80 hunter2", ""},
			comm:               "python3",
			exe:                "/usr/bin/python3",
			expectedServiceTag: "process_context:python3",
		},
		{
			name:               "title after an env declaration",
			cmdline:            []string{"SOME=THING\n", "qa-t --password --api_key KEY"},
			expectedServiceTag: "process_context:qa-t",
		},
		{
			name:               "command after a quoted env declaration with spaces",
			cmdline:            []string{"\" SOME=THING \"", "psql"},
			expectedServiceTag: "process_context:psql",
		},
		{
			name:               "command after an env declaration with a colon",
			cmdline:            []string{"PGHOST=db:5432", "psql"},
			expectedServiceTag: "process_context:psql",
		},
		{
			name:               "interpreter with a space before it",
			cmdline:            []string{" python3", "hunter2"},
			comm:               "python3",
			expectedServiceTag: "process_context:python3",
		},
		{
			name:               "interpreter with a space after it",
			cmdline:            []string{"python3 ", "hunter2"},
			comm:               "python3",
			expectedServiceTag: "process_context:python3",
		},
		{
			name:               "title that ends in a flag with a path to the executable",
			cmdline:            []string{"./worker --dir=bin/python3", "hunter2"},
			comm:               "python3",
			exe:                "/usr/bin/python3",
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "interpreter with a colon after an env declaration",
			cmdline:            []string{"SOME=THING", "java:", "hunter2"},
			expectedServiceTag: "process_context:java",
		},
		{
			name:               "single arg that ends in the command name",
			cmdline:            []string{"/usr/bin/python3 -m http.server --directory lib/python3"},
			comm:               "python3",
			expectedServiceTag: "process_context:http.server",
		},
		{
			name:               "path with spaces, a dash and a colon that ends in the command name",
			cmdline:            []string{"./My App - Copy: 2/bin/my app", "--port", "80"},
			comm:               "my app",
			exe:                "/usr/bin/busybox",
			expectedServiceTag: "process_context:my app",
		},
		{
			name:               "name with a space of the executable",
			cmdline:            []string{"my app", "--port", "80"},
			comm:               "my app",
			exe:                "/opt/My App/bin/my app",
			expectedServiceTag: "process_context:my app",
		},
		{
			name:               "name with a space of the executable, without .exe",
			cmdline:            []string{"my app", "--port", "80"},
			exe:                "C:/Program Files/App/my app.exe",
			expectedServiceTag: "process_context:my app",
		},
		{
			name:               "path with spaces of an executable replaced since",
			cmdline:            []string{"/opt/My App/bin/kube-controller-manager", "--port", "80"},
			comm:               "kube-controller",
			exe:                "/opt/My App/1.2/bin/kube-controller-manager (deleted)",
			expectedServiceTag: "process_context:kube-controller-manager",
		},
		{
			name:               "quoted executable name with a space, in another case",
			cmdline:            []string{"\"MY APP.EXE\"", "--port", "80"},
			exe:                "C:/Program Files/App/my app.exe",
			expectedServiceTag: "process_context:MY APP",
		},
		{
			name:               "executable path with spaces, without .exe and in another case",
			cmdline:            []string{"C:/Program Files (x86)/App/my app (1)", "--port", "80"},
			exe:                "C:/Program Files (x86)/App/MY APP (1).EXE",
			expectedServiceTag: "process_context:my app (1)",
		},
		{
			name:               "quoted .exe path with spaces of another executable",
			cmdline:            []string{"\"C:/Users/Jane Doe/AppData/Local/Microsoft/WindowsApps/python3.EXE\"", "app.py"},
			comm:               "python3.11.exe",
			exe:                "C:/Program Files/WindowsApps/Python.3.11/python3.11.exe",
			expectedServiceTag: "process_context:python3",
		},
		{
			name:               "title that starts with a path and ends in .exe",
			cmdline:            []string{"/opt/worker --password hunter2.exe", "300"},
			expectedServiceTag: "process_context:worker",
		},
		{
			name:               "quoted interpreter",
			cmdline:            []string{"\"/usr/bin/python3\"", "app.py"},
			expectedServiceTag: "process_context:app.py",
		},
		{
			name:               "interpreter with a colon before it",
			cmdline:            []string{":java", "hunter2"},
			expectedServiceTag: "process_context:java",
		},
		{
			name:               "empty",
			cmdline:            []string{},
			expectedServiceTag: "",
		},
		{
			name:               "blank",
			cmdline:            []string{""},
			expectedServiceTag: "",
		},
		{
			name: "single arg executable",
			cmdline: []string{
				"./my-server.sh",
			},
			expectedServiceTag: "process_context:my-server",
		},
		{
			name: "single arg executable with envs",
			cmdline: []string{
				"SOME=THING", "./my-server.sh",
			},
			expectedServiceTag: "process_context:my-server",
		},
		{
			name: "sudo",
			cmdline: []string{
				"sudo", "-E", "-u", "dog", "/usr/local/bin/myApp", "-items=0,1,2,3", "-foo=bar",
			},
			expectedServiceTag: "process_context:myApp",
		},
		{
			name: "python flask argument",
			cmdline: []string{
				"/opt/python/2.7.11/bin/python2.7", "flask", "run", "--host=0.0.0.0",
			},
			expectedServiceTag: "process_context:flask",
		},
		{
			name: "python - flask argument in path",
			cmdline: []string{
				"/opt/python/2.7.11/bin/python2.7", "/opt/dogweb/bin/flask", "run", "--host=0.0.0.0", "--without-threads",
			},
			expectedServiceTag: "process_context:flask",
		},
		{
			name: "python flask in single argument",
			cmdline: []string{
				"/opt/python/2.7.11/bin/python2.7 flask run --host=0.0.0.0",
			},
			expectedServiceTag: "process_context:flask",
		},
		{
			name: "python flask in single argument with envs",
			cmdline: []string{
				"ENV=VALUE /opt/python/2.7.11/bin/python2.7 flask run --host=0.0.0.0",
			},
			expectedServiceTag: "process_context:flask",
		},
		{
			name: "python flask in single argument with DD_SERVICE",
			cmdline: []string{
				"DD_SERVICE=svc /opt/python/2.7.11/bin/python2.7 flask run --host=0.0.0.0",
			},
			expectedServiceTag: "process_context:svc",
		},
		{
			name: "python - module hello",
			cmdline: []string{
				"python3", "-m", "hello",
			},
			expectedServiceTag: "process_context:hello",
		},
		{
			name: "python - module hello with unrelated env",
			cmdline: []string{
				"SOME=THING", "python3", "-m", "hello",
			},
			expectedServiceTag: "process_context:hello",
		},
		{
			name: "python - module hello with DD_SERVICE",
			cmdline: []string{
				"SOME=THING", "DD_SERVICE=myservice", "python3", "-m", "hello",
			},
			expectedServiceTag: "process_context:myservice",
		},
		{
			name: "python - zip file",
			cmdline: []string{
				"python3", "./hello.zip",
			},
			expectedServiceTag: "process_context:hello.zip",
		},
		{
			name: "python - zip file - improved algorithm",
			cmdline: []string{
				"python3", "./hello.zip",
			},
			useImprovedAlgorithm: true,
			expectedServiceTag:   "process_context:hello",
		},
		{
			name: "python .py",
			cmdline: []string{
				"python3", "hello.py",
			},
			expectedServiceTag: "process_context:hello.py",
		},
		{
			name: "ruby - td-agent",
			cmdline: []string{
				"ruby", "/usr/sbin/td-agent", "--log", "/var/log/td-agent/td-agent.log", "--daemon", "/var/run/td-agent/td-agent.pid",
			},
			expectedServiceTag: "process_context:td-agent",
		},
		{
			name: "java with envs",
			cmdline: []string{
				"DD_TAGS=a:b,c:d,service:mytag,e:f", "java", "-Xmx4000m", "-Xms4000m", "-XX:ReservedCodeCacheSize=256m", "-jar", "/opt/sheepdog/bin/myservice.jar",
			},
			expectedServiceTag: "process_context:mytag",
		},
		{
			name: "java using the -jar flag to define the service",
			cmdline: []string{
				"java", "-Xmx4000m", "-Xms4000m", "-XX:ReservedCodeCacheSize=256m", "-jar", "/opt/sheepdog/bin/myservice.jar",
			},
			expectedServiceTag: "process_context:myservice",
		},
		{
			name: "java class name as service",
			cmdline: []string{
				"java", "-Xmx4000m", "-Xms4000m", "-XX:ReservedCodeCacheSize=256m", "com.datadog.example.HelloWorld",
			},
			expectedServiceTag: "process_context:HelloWorld",
		},
		{
			name: "java kafka",
			cmdline: []string{
				"java", "-Xmx4000m", "-Xms4000m", "-XX:ReservedCodeCacheSize=256m", "kafka.Kafka",
			},
			expectedServiceTag: "process_context:Kafka",
		},
		{
			name: "java parsing for org.apache projects with cassandra as the service",
			cmdline: []string{
				"/usr/bin/java", "-Xloggc:/usr/share/cassandra/logs/gc.log", "-ea", "-XX:+HeapDumpOnOutOfMemoryError", "-Xss256k", "-Dlogback.configurationFile=logback.xml",
				"-Dcassandra.logdir=/var/log/cassandra", "-Dcassandra.storagedir=/data/cassandra",
				"-cp", "/etc/cassandra:/usr/share/cassandra/lib/HdrHistogram-2.1.9.jar:/usr/share/cassandra/lib/cassandra-driver-core-3.0.1-shaded.jar",
				"org.apache.cassandra.service.CassandraDaemon",
			},
			expectedServiceTag: "process_context:cassandra",
		},
		{
			name: "java with -m flag",
			cmdline: []string{
				"java", "-Des.networkaddress.cache.ttl=60", "-Des.networkaddress.cache.negative.ttl=10", "-Djava.security.manager=allow", "-XX:+AlwaysPreTouch",
				"-Xss1m", "-Djava.awt.headless=true", "-Dfile.encoding=UTF-8", "-Djna.nosys=true", "-XX:-OmitStackTraceInFastThrow", "-Dio.netty.noUnsafe=true",
				"-Dio.netty.noKeySetOptimization=true", "-Dio.netty.recycler.maxCapacityPerThread=0", "-Dlog4j.shutdownHookEnabled=false", "-Dlog4j2.disable.jmx=true",
				"-Dlog4j2.formatMsgNoLookups=true", "-Djava.locale.providers=SPI,COMPAT", "--add-opens=java.base/java.io=org.elasticsearch.preallocate",
				"-XX:+UseG1GC", "-Djava.io.tmpdir=/tmp/elasticsearch-11638915669270544049", "-XX:+HeapDumpOnOutOfMemoryError", "-XX:+ExitOnOutOfMemoryError",
				"-XX:HeapDumpPath=data", "-XX:ErrorFile=logs/hs_err_pid%p.log", "-Xlog:gc*,gc+age=trace,safepoint:file=logs/gc.log:utctime,level,pid,tags:filecount=32,filesize=64m",
				"-Des.cgroups.hierarchy.override=/", "-XX:ActiveProcessorCount=1", "-Djava.net.preferIPv4Stack=true", "-XX:-HeapDumpOnOutOfMemoryError", "-Xms786m", "-Xmx786m",
				"-XX:MaxDirectMemorySize=412090368", "-XX:G1HeapRegionSize=4m", "-XX:InitiatingHeapOccupancyPercent=30", "-XX:G1ReservePercent=15", "-Des.distribution.type=tar",
				"--module-path", "/usr/share/elasticsearch/lib", "--add-modules=jdk.net", "--add-modules=org.elasticsearch.preallocate", "-m",
				"org.elasticsearch.server/org.elasticsearch.bootstrap.Elasticsearch",
			},
			expectedServiceTag: "process_context:Elasticsearch",
		},
		{
			name: "java with --module flag",
			cmdline: []string{
				"java", "-Des.networkaddress.cache.ttl=60", "-Des.networkaddress.cache.negative.ttl=10", "-Djava.security.manager=allow", "-XX:+AlwaysPreTouch",
				"-Xss1m", "-Djava.awt.headless=true", "-Dfile.encoding=UTF-8", "-Djna.nosys=true", "-XX:-OmitStackTraceInFastThrow", "-Dio.netty.noUnsafe=true",
				"-Dio.netty.noKeySetOptimization=true", "-Dio.netty.recycler.maxCapacityPerThread=0", "-Dlog4j.shutdownHookEnabled=false", "-Dlog4j2.disable.jmx=true",
				"-Dlog4j2.formatMsgNoLookups=true", "-Djava.locale.providers=SPI,COMPAT", "--add-opens=java.base/java.io=org.elasticsearch.preallocate",
				"-XX:+UseG1GC", "-Djava.io.tmpdir=/tmp/elasticsearch-11638915669270544049", "-XX:+HeapDumpOnOutOfMemoryError", "-XX:+ExitOnOutOfMemoryError",
				"-XX:HeapDumpPath=data", "-XX:ErrorFile=logs/hs_err_pid%p.log", "-Xlog:gc*,gc+age=trace,safepoint:file=logs/gc.log:utctime,level,pid,tags:filecount=32,filesize=64m",
				"-Des.cgroups.hierarchy.override=/", "-XX:ActiveProcessorCount=1", "-Djava.net.preferIPv4Stack=true", "-XX:-HeapDumpOnOutOfMemoryError", "-Xms786m", "-Xmx786m",
				"-XX:MaxDirectMemorySize=412090368", "-XX:G1HeapRegionSize=4m", "-XX:InitiatingHeapOccupancyPercent=30", "-XX:G1ReservePercent=15", "-Des.distribution.type=tar",
				"--module-path", "/usr/share/elasticsearch/lib", "--add-modules=jdk.net", "--add-modules=org.elasticsearch.preallocate", "--module",
				"org.elasticsearch.server/org.elasticsearch.bootstrap.Elasticsearch",
			},
			expectedServiceTag: "process_context:Elasticsearch",
		},
		{
			name: "java with --module flag without main class",
			cmdline: []string{
				"java", "-Des.networkaddress.cache.ttl=60", "-Des.networkaddress.cache.negative.ttl=10", "-Djava.security.manager=allow", "-XX:+AlwaysPreTouch",
				"--module-path", "/usr/share/elasticsearch/lib", "--add-modules=jdk.net", "--add-modules=org.elasticsearch.preallocate", "--module",
				"org.elasticsearch.server",
			},
			expectedServiceTag: "process_context:server",
		},
		{
			name: "java space in java executable path",
			cmdline: []string{
				"/home/dd/my java dir/java", "com.dog.cat",
			},
			comm:               "java",
			expectedServiceTag: "process_context:cat",
		},
		{
			name: "java jar with dd.Service",
			cmdline: []string{
				"/usr/lib/jvm/java-1.17.0-openjdk-amd64/bin/java", "-Dsun.misc.URLClassPath.disableJarChecking=true",
				"-Xms1024m", "-Xmx1024m", "-Dlogging.config=file:/usr/local/test/etc/logback-spring-datadog.xml",
				"-Dlog4j2.formatMsgNoLookups=true", "-javaagent:/opt/datadog-agent/dd-java-agent.jar",
				"-Ddd.profiling.enabled=true", "-Ddd.logs.injection=true", "-Ddd.trace.propagation.style.inject=datadog,b3multi",
				"-Ddd.rabbitmq.legacy.tracing.enabled=false", "-Ddd.service=myservice", "-jar",
				"/usr/local/test/app/myservice-core-1.1.15-SNAPSHOT.jar", "--spring.profiles.active=test",
			},
			expectedServiceTag: "process_context:myservice",
		},
		{
			name: "java with unknown flags",
			cmdline: []string{
				"java", "-Des.networkaddress.cache.ttl=60", "-Des.networkaddress.cache.negative.ttl=10",
				"-Djava.security.manager=allow", "-XX:+AlwaysPreTouch", "-Xss1m",
			},
			expectedServiceTag: "process_context:java",
		},
		{
			name: "java jar with snapshot",
			cmdline: []string{
				"/usr/lib/jvm/java-1.17.0-openjdk-amd64/bin/java", "-Dsun.misc.URLClassPath.disableJarChecking=true",
				"-Xms1024m", "-Xmx1024m", "-Dlogging.config=file:/usr/local/test/etc/logback-spring-datadog.xml",
				"-Dlog4j2.formatMsgNoLookups=true", "-javaagent:/opt/datadog-agent/dd-java-agent.jar",
				"-Ddd.profiling.enabled=true", "-Ddd.logs.injection=true", "-Ddd.trace.propagation.style.inject=datadog,b3multi",
				"-Ddd.rabbitmq.legacy.tracing.enabled=false", "-jar",
				"/usr/local/test/app/myservice-core-1.1.15-SNAPSHOT.jar", "--spring.profiles.active=test",
			},
			expectedServiceTag: "process_context:myservice-core",
		},
		{
			name: "java jar with snapshot with another version",
			cmdline: []string{
				"/usr/lib/jvm/java-1.17.0-openjdk-amd64/bin/java", "-Dsun.misc.URLClassPath.disableJarChecking=true",
				"-Xms1024m", "-Xmx1024m", "-Dlogging.config=file:/usr/local/test/etc/logback-spring-datadog.xml",
				"-Dlog4j2.formatMsgNoLookups=true", "-javaagent:/opt/datadog-agent/dd-java-agent.jar",
				"-Ddd.profiling.enabled=true", "-Ddd.logs.injection=true", "-Ddd.trace.propagation.style.inject=datadog,b3multi",
				"-Ddd.rabbitmq.legacy.tracing.enabled=false", "-jar",
				"/usr/local/test/app/myservice-core-1-SNAPSHOT.jar", "--spring.profiles.active=test",
			},
			expectedServiceTag: "process_context:myservice-core",
		},
		{
			name: "java jar with snapshot without version",
			cmdline: []string{
				"/usr/lib/jvm/java-1.17.0-openjdk-amd64/bin/java", "-Dsun.misc.URLClassPath.disableJarChecking=true",
				"-Xms1024m", "-Xmx1024m", "-Dlogging.config=file:/usr/local/test/etc/logback-spring-datadog.xml",
				"-Dlog4j2.formatMsgNoLookups=true", "-javaagent:/opt/datadog-agent/dd-java-agent.jar",
				"-Ddd.profiling.enabled=true", "-Ddd.logs.injection=true", "-Ddd.trace.propagation.style.inject=datadog,b3multi",
				"-Ddd.rabbitmq.legacy.tracing.enabled=false", "-jar",
				"/usr/local/test/app/myservice-core-SNAPSHOT.jar", "--spring.profiles.active=test",
			},
			expectedServiceTag: "process_context:myservice-core",
		},
		{
			name: "node js with advanced guess disabled",
			cmdline: []string{
				"/usr/bin/node",
				"--require",
				"/private/node-patches_legacy/register.js",
				"--preserve-symlinks-main",
				"--",
				"/somewhere/index.js",
			},
			expectedServiceTag: "process_context:node",
		},
		{
			name:                 "node js with advanced guess enabled with a broken package.json",
			useImprovedAlgorithm: true,
			cmdline: []string{
				"/usr/bin/node",
				"./nodejs/testdata/inner/index.js",
			},
			expectedServiceTag: "process_context:node",
		},
		{
			name:                 "node js with advanced guess enabled and found a valid package.json",
			useImprovedAlgorithm: true,
			cmdline: []string{
				"/usr/bin/node",
				"--require",
				"/private/node-patches_legacy/register.js",
				"--preserve-symlinks-main",
				"--",
				"./nodejs/testdata/index.js",
			},
			expectedServiceTag: "process_context:my-awesome-package",
		},
		{
			name: "dotnet cmd with dll",
			cmdline: []string{
				"/usr/bin/dotnet", "./myservice.dll",
			},
			useImprovedAlgorithm: true,
			expectedServiceTag:   "process_context:myservice",
		},
		{
			name: "dotnet cmd with dll and options",
			cmdline: []string{
				"/usr/bin/dotnet", "-v", "--", "/app/lib/myservice.dll",
			},
			useImprovedAlgorithm: true,
			expectedServiceTag:   "process_context:myservice",
		},
		{
			name: "dotnet cmd with unrecognized options",
			cmdline: []string{
				"/usr/bin/dotnet", "run", "--project", "./projects/proj1/proj1.csproj",
			},
			useImprovedAlgorithm: true,
			expectedServiceTag:   "process_context:dotnet",
		},
		{
			name: "dotnet cmd with improved algorithm disabled",
			cmdline: []string{
				"/usr/bin/dotnet", "./myservice.dll",
			},
			expectedServiceTag: "process_context:dotnet",
		},
		{
			name: "envs but no command",
			cmdline: []string{
				"ENV=VALUE",
			},
			expectedServiceTag: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proc := procutil.Process{
				Pid:     1,
				Cmdline: tt.cmdline,
				Comm:    tt.comm,
				Exe:     tt.exe,
			}
			procsByPid := map[int32]*procutil.Process{proc.Pid: &proc}
			serviceExtractorEnabled := true
			useWindowsServiceName := true
			useImprovedAlgorithm := tt.useImprovedAlgorithm
			se := NewServiceExtractor(serviceExtractorEnabled, useWindowsServiceName, useImprovedAlgorithm)
			se.Extract(procsByPid)
			if tt.expectedServiceTag != "" {
				assert.Equal(t, []string{tt.expectedServiceTag}, se.GetServiceContext(proc.Pid))
			} else {
				assert.Nil(t, se.GetServiceContext(proc.Pid))
			}
		})
	}
}

func TestExtractSingle(t *testing.T) {
	se := NewServiceExtractor(true, false, true)
	se.ExtractSingle(&procutil.Process{Pid: 2, Cmdline: []string{"redis"}})
	for _, tt := range []struct {
		name    string
		cmdline []string
		want    []string
	}{
		{"fork, which has the parent's command line", []string{"nginx", "-g", "daemon off;"}, []string{"process_context:nginx"}},
		{"exec", []string{"java", "-jar", "orders.jar"}, []string{"process_context:orders"}},
		{"zombie", []string{""}, []string{"process_context:orders"}},
		{"process gone before its command line is read", []string{}, []string{"process_context:orders"}},
		{"exec with an empty name", []string{"", "300"}, nil},
		{"exec of a named command", []string{"java", "-jar", "orders.jar"}, []string{"process_context:orders"}},
		{"exec of another jar", []string{"java", "-jar", "billing.jar"}, []string{"process_context:billing"}},
		{"exec of a command that gives no tag", []string{"PGPASSWORD=hunter2 psql", "-h", "db"}, nil},
		{"second exec of a named command", []string{"java", "-jar", "orders.jar"}, []string{"process_context:orders"}},
		{"title of declarations", []string{"state=idle conns=3"}, nil},
		{"third exec of a named command", []string{"java", "-jar", "orders.jar"}, []string{"process_context:orders"}},
		{"title of declarations before an empty argument", []string{"state=idle conns=3", ""}, nil},
	} {
		se.ExtractSingle(&procutil.Process{Pid: 1, Cmdline: tt.cmdline})
		assert.Equal(t, tt.want, se.GetServiceContext(1), tt.name)
	}
	assert.Equal(t, []string{"process_context:redis"}, se.GetServiceContext(2))
}

func TestExtractAgainAfterChange(t *testing.T) {
	node := "/opt/My App/bin/node"
	for name, extract := range map[string]func(*ServiceExtractor, *procutil.Process){
		"Extract":       func(se *ServiceExtractor, p *procutil.Process) { se.Extract(map[int32]*procutil.Process{p.Pid: p}) },
		"ExtractSingle": (*ServiceExtractor).ExtractSingle,
	} {
		se := NewServiceExtractor(true, false, true)
		// each row is the next read of one process
		for _, tt := range []struct {
			name           string
			cmdline        []string
			comm, exe, cwd string
			want           string
		}{
			{"start", []string{node, "--inspect"}, "node", "", "nodejs/testdata", "process_context:node"},
			{"another comm", []string{node, "--inspect"}, "MainThread", "", "nodejs/testdata", "process_context:node"},
			{"more arguments", []string{node, "--inspect", "index.js"}, "node", "", "nodejs/testdata", "process_context:my-awesome-package"},
			{"another comm, exe and working directory", []string{node, "--inspect", "index.js"}, "MainThread", node, "/", "process_context:my-awesome-package"},
			{"another middle argument", []string{node, "--require", "index.js"}, "node", node, "nodejs/testdata", "process_context:node"},
			{"fewer arguments", []string{node, "--inspect"}, "node", node, "/", "process_context:node"},
			{"another exe", []string{node, "--inspect"}, "MainThread", "/usr/bin/bash", "/", "process_context:node"},
			{"another last argument", []string{node, "index.js"}, "node", node, "nodejs/testdata", "process_context:my-awesome-package"},
			{"another first argument", []string{"vim", "index.js"}, "vim", "/usr/bin/vim", "/", "process_context:vim"},
			{"a single argument", []string{"node index.js"}, "node", node, "nodejs/testdata", "process_context:my-awesome-package"},
			{"a single argument and another working directory", []string{"node index.js"}, "node", node, "/", "process_context:my-awesome-package"},
		} {
			p := &procutil.Process{Pid: 1, Cmdline: tt.cmdline, Comm: tt.comm, Exe: tt.exe, Cwd: tt.cwd}
			extract(se, p)
			assert.Equal(t, []string{tt.want}, se.GetServiceContext(1), "%s: %s", name, tt.name)
			meta := se.serviceByPID[1]
			extract(se, p)
			assert.Same(t, meta, se.serviceByPID[1], "%s again: %s", name, tt.name)
		}
		extract(se, &procutil.Process{Pid: 1, Cmdline: []string{"PGPASSWORD=hunter2 psql", "-h", "db"}})
		assert.Nil(t, se.GetServiceContext(1), "%s of a command that gives no tag", name)
	}
}

func TestTitleWithBackslash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a backslash separates directories on Windows")
	}
	se := NewServiceExtractor(true, false, true)
	se.ExtractSingle(&procutil.Process{
		Pid:     1,
		Cmdline: []string{`CORP\svc bin/python3`, "hunter2"},
		Exe:     "/usr/bin/python3",
	})
	assert.Equal(t, []string{`process_context:CORP\svc`}, se.GetServiceContext(1))
}

func TestExtractServiceMetadataDisabled(t *testing.T) {
	proc := procutil.Process{
		Pid:     1,
		Cmdline: []string{"/bin/bash"},
	}
	procsByPid := map[int32]*procutil.Process{proc.Pid: &proc}
	serviceExtractorEnabled := false
	useWindowsServiceName := false
	useImprovedAlgorithm := false
	se := NewServiceExtractor(serviceExtractorEnabled, useWindowsServiceName, useImprovedAlgorithm)
	se.Extract(procsByPid)
	assert.Empty(t, se.GetServiceContext(proc.Pid))
}

func TestChooseServiceNameFromEnvs(t *testing.T) {
	tests := []struct {
		name     string
		envs     []string
		expected string
		found    bool
	}{
		{
			name: "extract from DD_SERVICE",
			envs: []string{
				"DD_TRACE_DEBUG=true",
				"DD_TAGS=env:test",
				"DD_SERVICE=myservice",
			},
			expected: "myservice",
			found:    true,
		},
		{
			name: "extract from DD_TAGS",
			envs: []string{
				"DD_TAGS=env:test,dc:dc1,service:myservice",
			},
			expected: "myservice",
			found:    true,
		},
		{
			name: "could not extract from env",
			envs: []string{
				"DD_TRACE_DEBUG=true",
				"DD_TAGS=peer_service:test",
			},
			expected: "",
			found:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, ok := ChooseServiceNameFromEnvs(tt.envs)
			require.Equal(t, tt.expected, value)
			require.Equal(t, tt.found, ok)
		})
	}
}
