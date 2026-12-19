local common = import 'common.libsonnet';

{
  deprecatedAdminHttpServers: [{
    listenAddresses: ['127.0.0.1:7982'],
    authenticationPolicy: { allow: {} },
  }],
  deprecatedPortalUrl: common.portalUrl,
  clientGrpcServers: [{
    listenAddresses: ['127.0.0.1:8982'],
    authenticationPolicy: { allow: {} },
    maximumReceivedMessageSizeBytes: common.maximumMessageSizeBytes,
  }],
  workerGrpcServers: [{
    listenAddresses: ['127.0.0.1:8983'],
    authenticationPolicy: { allow: {} },
    maximumReceivedMessageSizeBytes: common.maximumMessageSizeBytes,
  }],
  buildQueueStateGrpcServers: [{
    listenAddresses: ['127.0.0.1:8984'],
    authenticationPolicy: { allow: {} },
    maximumReceivedMessageSizeBytes: common.maximumMessageSizeBytes,
  }],
  contentAddressableStorage: common.blobstore.contentAddressableStorage,
  initialSizeClassCache: common.blobstore.initialSizeClassCache,
  maximumMessageSizeBytes: common.maximumMessageSizeBytes,
  global: common.globalWithDiagnosticsHttpServer('127.0.0.1:9982'),
  predeclaredPlatformQueues: [{
    instanceNamePrefix: common.instanceName,
    platform: common.platform,
    sizeClasses: [0],
  }],
  executeAuthorizer: { allow: {} },
  modifyDrainsAuthorizer: { allow: {} },
  killOperationsAuthorizer: { allow: {} },
  synchronizeAuthorizer: { allow: {} },
  actionRouter: {
    simple: {
      platformKeyExtractor: { action: {} },
      invocationKeyExtractors: [
        { correlatedInvocationsId: {} },
        { toolInvocationId: {} },
      ],
      initialSizeClassAnalyzer: {
        defaultExecutionTimeout: '1800s',
        maximumExecutionTimeout: '7200s',
      },
    },
  },
  platformQueueWithNoWorkersTimeout: '900s',
}
