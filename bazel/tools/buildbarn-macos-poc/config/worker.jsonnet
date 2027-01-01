local common = import 'common.libsonnet';

local workDir = std.extVar('BB_WORK_DIR');
local mode = std.extVar('BB_MODE');
local slots = std.parseInt(std.extVar('BB_SLOTS'));
local socketDir = std.extVar('BB_SOCKET_DIR');

assert slots >= 1 && slots <= 4 : 'BB_SLOTS must be in 1..4 to fit the 16 GiB shared filePool (4 GiB/slot) without overcommit';

local runnerSpec(slot, concurrency) = {
  endpoint: { address: 'unix://' + socketDir + '/r/runner-' + std.toString(slot) + '.sock' },
  concurrency: concurrency,
  instanceNamePrefix: common.instanceName,
  platform: common.platform,
  sizeClass: 0,
  // 4 GiB per slot * 4 slots = 16 GiB shared filePool (no overcommit).
  maximumFilePoolFileCount: 50000,
  maximumFilePoolSizeBytes: 4 * 1024 * 1024 * 1024,
  workerId: {
    hostname: 'local-macbook',
    slot: std.toString(slot),
  },
  environmentVariables: {
    PATH: '/usr/bin:/bin:/usr/sbin:/sbin',
  },
};

local nativeDir(slot, cacheBytes, cacheFiles, concurrency) = {
  native: {
    buildDirectoryPath: workDir + '/worker/build-' + std.toString(slot),
    cacheDirectoryPath: workDir + '/worker/cache-' + std.toString(slot),
    maximumCacheFileCount: cacheFiles,
    maximumCacheSizeBytes: cacheBytes,
    cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
  },
  runners: [runnerSpec(slot, concurrency)],
};

local nfsv4Dir(slot, minorVersion, hiddenPattern) = {
  virtual: {
    maximumExecutionTimeoutCompensation: '3600s',
    shuffleDirectoryListings: false,
    maximumWritableFileUploadDelay: '60s',
    [if hiddenPattern != '' then 'hiddenFilesPattern']: hiddenPattern,
    mount: {
      mountPath: workDir + '/worker/build-' + std.toString(slot),
      nfsv4: {
        darwin: {
          socketPath: socketDir + '/n/nfs-' + std.toString(slot) + '.sock',
          accessCacheSize: 8,
          minorVersion: minorVersion,
        },
        enforcedLeaseTime: '120s',
        announcedLeaseTime: '60s',
      },
    },
  },
  runners: [runnerSpec(slot, 1)],
};

local buildDirectories =
  if mode == 'native-1dir' then
    [nativeDir(0, 32 * 1024 * 1024 * 1024, 400000, slots)]
  else if mode == 'native-4dir' then
    [nativeDir(i, 8 * 1024 * 1024 * 1024, 100000, 1) for i in std.range(0, slots - 1)]
  else if mode == 'nfsv4.0-4dir' then
    [nfsv4Dir(i, 0, '^\\.nfs\\.[0-9a-f]{8}\\.[0-9a-f]{4}$') for i in std.range(0, slots - 1)]
  else if mode == 'nfsv4.1-4dir' then
    [nfsv4Dir(i, 1, '') for i in std.range(0, slots - 1)]
  else
    error 'Unsupported BB_MODE: ' + mode;

{
  blobstore: {
    actionCache: common.blobstore.actionCache,
    contentAddressableStorage: {
      readCaching: {
        slow: common.blobstore.contentAddressableStorage,
        fast: {
          'local': {
            hierarchicalInstanceNames: true,
            keyLocationMap: {
              onBlockDevice: {
                file: {
                  path: workDir + '/worker/cas/key_location_map',
                  sizeBytes: 128 * 1024 * 1024,
                },
              },
              maximumGetAttempts: 16,
              maximumPutAttempts: 64,
            },
            oldBlocks: 8,
            currentBlocks: 24,
            newBlocks: 3,
            blocksOnBlockDevice: {
              source: {
                file: {
                  path: workDir + '/worker/cas/blocks',
                  sizeBytes: 32 * 1024 * 1024 * 1024,
                },
              },
              spareBlocks: 3,
              dataIntegrityValidationCache: common.dataIntegrityValidationCache,
            },
            persistent: {
              stateDirectoryPath: workDir + '/worker/cas/persistent_state',
              minimumEpochInterval: '300s',
            },
          },
        },
        replicator: { deduplicating: { 'local': {} } },
      },
    },
  },
  portalUrl: common.portalUrl,
  maximumMessageSizeBytes: common.maximumMessageSizeBytes,
  scheduler: { address: '127.0.0.1:8983' },
  global: common.globalWithDiagnosticsHttpServer('127.0.0.1:9986'),
  buildDirectories: buildDirectories,
  filePool: {
    blockDevice: {
      file: {
        path: workDir + '/worker/filepool',
        sizeBytes: 16 * 1024 * 1024 * 1024,
      },
    },
  },
  inputDownloadConcurrency: 10,
  outputUploadConcurrency: 11,
  directoryCache: {
    maximumCount: 10000,
    maximumSizeBytes: 64 * 1024 * 1024,
    cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
  },
}
