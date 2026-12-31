using System;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using Datadog.CustomActions.Interfaces;
using Datadog.CustomActions.Native;
using Newtonsoft.Json;
using Newtonsoft.Json.Serialization;

namespace Datadog.CustomActions.Rollback
{
    internal class RollbackDataStore
    {
        private readonly ISession _session;
        private readonly IFileSystemServices _fileSystemServices;
        private readonly IServiceController _serviceController;
        private readonly string _storageName;
        private readonly string _dataPath;

        private List<IRollbackAction> RollbackActions { get; set; }

        public bool Exists() => File.Exists(_dataPath);

        static string StorageBasePath() => Path.Combine(Path.GetTempPath(), "datadog-installer");

        static string StorageRootPath() => Path.Combine(StorageBasePath(), "rollback");

        // Used to safely bind serialized JSON to a .NET type
        // TypeNameHandling.Auto/All is unsafe by itself
        // https://www.newtonsoft.com/json/help/html/SerializeSerializationBinder.htm
        private class KnownTypesBinder : ISerializationBinder
        {
            public IList<Type> KnownTypes { get; set; }

            public Type BindToType(string assemblyName, string typeName)
            {
                return KnownTypes.SingleOrDefault(t => t.Name == typeName);
            }

            public void BindToName(Type serializedType, out string assemblyName, out string typeName)
            {
                assemblyName = null;
                typeName = serializedType.Name;
            }
        }

        public RollbackDataStore(ISession session, string name, IFileSystemServices fileSystemServices, IServiceController serviceController)
            : this(session, name, fileSystemServices, serviceController, null)
        {
        }

        internal RollbackDataStore(ISession session, string name, IFileSystemServices fileSystemServices, IServiceController serviceController, string customStorageRoot)
        {
            _session = session;
            _fileSystemServices = fileSystemServices;
            _serviceController = serviceController;
            _storageName = name;
            _dataPath = string.IsNullOrEmpty(customStorageRoot)
                ? CreateStoragePath()
                : Path.Combine(customStorageRoot, $"{_storageName}.json");

            RollbackActions = new List<IRollbackAction>();
        }

        public RollbackDataStore(ISession session, string name)
            : this(
                session,
                name,
                new FileSystemServices(),
                new ServiceController()
            )
        {
        }

        /// <summary>
        /// Create the directories used to store the rollback data, and return the path of the file
        /// the data is stored in.
        /// </summary>
        /// <remarks>
        /// Done when the store is created, before the custom actions change anything, so a store we
        /// could not write fails the action early.
        /// </remarks>
        private string CreateStoragePath()
        {
            SecureDirectory.CreateAndSecure(_session, StorageBasePath());
            SecureDirectory.CreateAndSecure(_session, StorageRootPath());

            return Path.Combine(StorageRootPath(), $"{_storageName}.json");
        }

        /// <summary>
        /// Return settings to be used for serializing/deserializing the rollback data
        /// To avoid deserialization vulnerabilities, use a SerializationBinder to restrict the
        /// deserializable types.
        /// </summary>
        private JsonSerializerSettings GetSerializerSettings() => new()
        {
            TypeNameHandling = TypeNameHandling.Objects,
            SerializationBinder = new KnownTypesBinder
            {
                KnownTypes = System.Reflection.Assembly.GetExecutingAssembly().GetTypes()
                    .Where(p => (p.GetInterfaces().Contains(typeof(IRollbackAction)) && typeof(IRollbackAction).IsAssignableFrom(p))
                                || p == typeof(RegistryValueSnapshot))
                    .ToList()
            }
        };

        /// <summary>
        /// Add an action the the store of rollback actions
        /// </summary>
        /// <param name="action"></param>
        public void Add(IRollbackAction action)
        {
            RollbackActions.Add(action);
        }

        /// <summary>
        /// Apply the rollback actions.
        /// Actions are applied in reverse order as they were added to the store.
        /// </summary>
        public void Restore()
        {
            Load();
            for (var i = RollbackActions.Count - 1; i >= 0; i--)
            {
                // Restore is best-effort: a failure on one entry must not prevent the remaining
                // entries from being restored. Log and continue so a single bad item cannot
                // poison the rest of the rollback.
                try
                {
                    RollbackActions[i].Restore(_session, _fileSystemServices, _serviceController);
                }
                catch (Exception e)
                {
                    _session.Log($"Error restoring rollback action {RollbackActions[i].GetType().Name}: {e}");
                }
            }
        }

        /// <summary>
        /// Read and deserialize the rollback actions from the file store
        /// </summary>
        public void Load()
        {
            var jsonString = File.ReadAllText(_dataPath);
            _session.Log($"Loading rollback info: {jsonString}");
            RollbackActions = JsonConvert.DeserializeObject<List<IRollbackAction>>(jsonString, GetSerializerSettings());
        }

        /// <summary>
        /// Serialize and write the rollback actions to the file store
        /// </summary>
        public void Store()
        {
            var jsonString = JsonConvert.SerializeObject(RollbackActions, Formatting.Indented, GetSerializerSettings());
            _session.Log($"Saving rollback info: {jsonString}");
            // Delete rather than overwrite in place, so the file is created fresh and inherits the
            // DACL of the parent directory.
            File.Delete(_dataPath);
            File.WriteAllText(_dataPath, jsonString);
        }
    }
}
