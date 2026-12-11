local common = import 'common.libsonnet';

local workDir = std.extVar('BB_WORK_DIR');
local enableFallback = std.extVar('BB_ENABLE_FALLBACK') == '1';
local fallbackAc = std.extVar('BB_FALLBACK_AC') == '1';
local upstreamFrontend = std.extVar('BB_UPSTREAM_FRONTEND');

local localBlockStore(subdir, klmBytes, blocksBytes, newBlocks, hierarchical) = {
  'local': {
    [if hierarchical then 'hierarchicalInstanceNames']: true,
    keyLocationMap: {
      onBlockDevice: {
        file: {
          path: workDir + '/storage/' + subdir + '/key_location_map',
          sizeBytes: klmBytes,
        },
      },
      maximumGetAttempts: 16,
      maximumPutAttempts: 64,
    },
    oldBlocks: 8,
    currentBlocks: 24,
    newBlocks: newBlocks,
    blocksOnBlockDevice: {
      source: {
        file: {
          path: workDir + '/storage/' + subdir + '/blocks',
          sizeBytes: blocksBytes,
        },
      },
      spareBlocks: 3,
      dataIntegrityValidationCache: common.dataIntegrityValidationCache,
    },
    persistent: {
      stateDirectoryPath: workDir + '/storage/' + subdir + '/persistent_state',
      minimumEpochInterval: '300s',
    },
  },
};

local upstreamHost = std.split(upstreamFrontend, ':')[0];
local isTrustedDatadogHost =
  std.endsWith(upstreamHost, '.ddbuild.io') && std.length(upstreamHost) > std.length('.ddbuild.io');

assert !enableFallback || isTrustedDatadogHost : 'BB_UPSTREAM_FRONTEND must end with .ddbuild.io when BB_ENABLE_FALLBACK=1 so Datadog credentials are never sent to untrusted hosts';

local upstreamGrpc = {
  grpc: {
    client: {
      address: upstreamFrontend,
      // Explicit serverName ensures advancedtls sends SNI so Datadog ingress serves *.us1.ddbuild.io.
      tls: { serverName: upstreamHost },
      addMetadataJmespathExpression: {
        expression: '{"authorization": [files.authorization]}',
        files: [{
          key: 'authorization',
          path: workDir + '/auth/authorization',
        }],
      },
    },
  },
};

local casLocal = localBlockStore('cas', 128 * 1024 * 1024, 16 * 1024 * 1024 * 1024, 3, true);
local acLocal = localBlockStore('ac', 16 * 1024 * 1024, 512 * 1024 * 1024, 1, false);
local isccLocal = localBlockStore('iscc', 1024 * 1024, 32 * 1024 * 1024, 1, false);
local fsacLocal = localBlockStore('fsac', 1024 * 1024, 32 * 1024 * 1024, 1, false);

// Put() writes only to primary; secondary (Datadog prod Buildbarn) is strictly read-only.
local casBackend = if enableFallback then {
  readFallback: {
    primary: casLocal,
    secondary: upstreamGrpc,
    replicator: { deduplicating: { 'local': {} } },
    disableFindMissingReplication: true,
  },
} else casLocal;

local acBackend = if (enableFallback && fallbackAc) then {
  readFallback: {
    primary: acLocal,
    secondary: upstreamGrpc,
    replicator: { 'local': {} },
  },
} else acLocal;

{
  // Unauthenticated loopback-only gRPC for a trusted single-user macOS host; never bind non-loopback.
  grpcServers: [{
    listenAddresses: ['127.0.0.1:8981'],
    authenticationPolicy: { allow: {} },
    maximumReceivedMessageSizeBytes: common.maximumMessageSizeBytes,
  }],
  maximumMessageSizeBytes: common.maximumMessageSizeBytes,
  supportedCompressors: ['ZSTD'],
  zstdPool: common.zstdPool,
  global: common.globalWithDiagnosticsHttpServer('127.0.0.1:9981'),
  contentAddressableStorage: {
    backend: {
      existenceCaching: {
        existenceCache: common.existenceCache,
        backend: casBackend,
      },
    },
    getAuthorizer: { allow: {} },
    putAuthorizer: { allow: {} },
    findMissingAuthorizer: { allow: {} },
  },
  actionCache: {
    backend: {
      completenessChecking: {
        backend: acBackend,
        maximumTotalTreeSizeBytes: common.completenessCheckingMaxTreeSizeBytes,
      },
    },
    getAuthorizer: { allow: {} },
    putAuthorizer: { allow: {} },
  },
  initialSizeClassCache: {
    backend: isccLocal,
    getAuthorizer: { allow: {} },
    putAuthorizer: { allow: {} },
  },
  fileSystemAccessCache: {
    backend: fsacLocal,
    getAuthorizer: { allow: {} },
    putAuthorizer: { allow: {} },
  },
}
