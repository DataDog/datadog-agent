{
  instanceName: 'ci/datadog-agent',
  maximumMessageSizeBytes: 16 * 1024 * 1024,
  portalUrl: 'http://127.0.0.1:7982',

  platform: {
    properties: [
      { name: 'ISA', value: 'arm64' },
      { name: 'OSFamily', value: 'macos' },
    ],
  },

  zstdPool: {
    maximumEncoders: 16,
    maximumDecoders: 16,
    encoderWindowSizeBytes: 4 * 1024 * 1024,
    decoderWindowSizeBytes: 4 * 1024 * 1024,
    encoderLevel: 3,
  },

  dataIntegrityValidationCache: {
    cacheSize: 50000,
    cacheDuration: '14400s',
    cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
  },

  existenceCache: {
    cacheSize: 2000000,
    cacheDuration: '1200s',
    cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
  },

  completenessCheckingMaxTreeSizeBytes: 64 * 1024 * 1024,

  globalWithDiagnosticsHttpServer(listenAddress): {
    diagnosticsHttpServer: {
      httpServers: [{
        listenAddresses: [listenAddress],
        authenticationPolicy: { allow: {} },
      }],
      enablePrometheus: true,
      enablePprof: true,
      enableActiveSpans: true,
    },
  },

  storageGrpcBackend: {
    grpc: {
      client: { address: '127.0.0.1:8981' },
    },
  },

  blobstore: {
    contentAddressableStorage: self.storageGrpcBackend,
    actionCache: {
      completenessChecking: {
        backend: self.storageGrpcBackend,
        maximumTotalTreeSizeBytes: self.completenessCheckingMaxTreeSizeBytes,
      },
    },
    initialSizeClassCache: self.storageGrpcBackend,
    fileSystemAccessCache: self.storageGrpcBackend,
  },
}
