local common = import 'common.libsonnet';

local slot = std.extVar('BB_RUNNER_SLOT');
local buildDir = std.extVar('BB_RUNNER_BUILD_DIR');
local socketPath = std.extVar('BB_RUNNER_SOCKET');
local metricsPort = std.extVar('BB_RUNNER_METRICS_PORT');
local runnerUid = std.extVar('BB_RUNNER_UID');
local runnerGid = std.extVar('BB_RUNNER_GID');
local isolatedUid = runnerUid != '';

{
  buildDirectoryPath: buildDir,
  global: common.globalWithDiagnosticsHttpServer('127.0.0.1:' + metricsPort),
  grpcServers: [{
    listenPaths: [socketPath],
    authenticationPolicy: { allow: {} },
    stopGracefully: true,
    maximumReceivedMessageSizeBytes: common.maximumMessageSizeBytes,
  }],
  setTmpdirEnvironmentVariable: true,
  cleanProcessTable: isolatedUid,
  [if isolatedUid then 'runCommandsAs']: {
    userId: std.parseInt(runnerUid),
    groupId: std.parseInt(runnerGid),
  },
}
