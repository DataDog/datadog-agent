local common = import 'common.libsonnet';

{
  // SECURITY BOUNDARY: Loopback gRPC (:8980) uses allow-all auth/execution policies so any local
  // process on this host can submit commands to bb_runner. Intended strictly for a trusted
  // single-user macOS workstation; never expose on non-loopback interfaces.
  grpcServers: [{
    listenAddresses: ['127.0.0.1:8980'],
    authenticationPolicy: { allow: {} },
    stopGracefully: true,
    maximumReceivedMessageSizeBytes: common.maximumMessageSizeBytes,
  }],
  maximumMessageSizeBytes: common.maximumMessageSizeBytes,
  supportedCompressors: ['ZSTD'],
  zstdPool: common.zstdPool,
  global: common.globalWithDiagnosticsHttpServer('127.0.0.1:9980'),
  schedulers: {
    [common.instanceName]: {
      endpoint: {
        address: '127.0.0.1:8982',
        addMetadataJmespathExpression: {
          expression: |||
            {
              "build.bazel.remote.execution.v2.requestmetadata-bin": incomingGRPCMetadata."build.bazel.remote.execution.v2.requestmetadata-bin"
            }
          |||,
        },
      },
      addInstanceNamePrefix: common.instanceName,
    },
  },
  contentAddressableStorage: {
    backend: {
      existenceCaching: {
        existenceCache: common.existenceCache,
        backend: common.blobstore.contentAddressableStorage,
      },
    },
    getAuthorizer: { allow: {} },
    putAuthorizer: { allow: {} },
    findMissingAuthorizer: { allow: {} },
  },
  actionCache: {
    backend: common.blobstore.actionCache,
    getAuthorizer: { allow: {} },
    putAuthorizer: { allow: {} },
  },
  initialSizeClassCache: {
    backend: common.blobstore.initialSizeClassCache,
    getAuthorizer: { allow: {} },
    putAuthorizer: { allow: {} },
  },
  fileSystemAccessCache: {
    backend: common.blobstore.fileSystemAccessCache,
    getAuthorizer: { allow: {} },
    putAuthorizer: { allow: {} },
  },
  executeAuthorizer: { allow: {} },
}
