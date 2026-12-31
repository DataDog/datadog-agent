using System;
using System.ComponentModel;
using System.IO;
using System.Runtime.InteropServices;

namespace Datadog.CustomActions.Native
{
    /// <summary>
    /// Win32 extended-length path (<c>\\?\</c>) recursive directory deletion.
    /// </summary>
    /// <remarks>
    /// TODO: Replace with <see cref="Directory.Delete(string, bool)"/> once custom actions run on a
    /// runtime/host that supports extended-length paths natively (.NET 6+ or Go).
    ///
    /// Why we reimplement recursive deletion here:
    /// WiX DTF's native <c>SfxCA.dll</c> host loads the .NET Framework CLR without a v4.6.2+ managed
    /// entry assembly, and <c>CustomActionProxy</c> touches <see cref="Path"/> before our custom action
    /// entry point runs. As a result, <c>mscorlib</c> permanently caches
    /// <c>Switch.System.IO.UseLegacyPathHandling = true</c> for the process, ignoring both
    /// <c>CustomAction.config</c> (<c>&lt;AppContextSwitchOverrides&gt;</c>) and runtime
    /// <see cref="AppContext.SetSwitch"/>. In legacy path mode, <see cref="Directory.Delete(string, bool)"/>
    /// fails with <see cref="DirectoryNotFoundException"/> on nested paths &gt; MAX_PATH (260 chars, e.g.
    /// third-party integration TUF metadata under <c>.dd-remove-&lt;guid&gt;\embedded3</c>) and rejects
    /// the <c>\\?\</c> prefix with <see cref="ArgumentException"/> ("Illegal characters in path").
    /// Calling the Win32 Unicode <c>*W</c> APIs directly with <c>\\?\</c> works on Windows Server 2016+
    /// regardless of <c>LongPathsEnabled</c> or CLR quirks mode.
    /// </remarks>
    internal static class LongPathDirectory
    {
        private static readonly IntPtr InvalidHandleValue = new IntPtr(-1);
        private const int ErrorFileNotFound = 2;
        private const int ErrorPathNotFound = 3;
        private const int ErrorNoMoreFiles = 18;
        private const uint InvalidFileAttributes = 0xFFFFFFFF;
        private const uint FileAttributeReadOnly = 0x1;
        private const uint FileAttributeDirectory = 0x10;
        private const uint FileAttributeReparsePoint = 0x400;

        [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
        private struct WIN32_FIND_DATAW
        {
            public uint dwFileAttributes;
            public System.Runtime.InteropServices.ComTypes.FILETIME ftCreationTime;
            public System.Runtime.InteropServices.ComTypes.FILETIME ftLastAccessTime;
            public System.Runtime.InteropServices.ComTypes.FILETIME ftLastWriteTime;
            public uint nFileSizeHigh;
            public uint nFileSizeLow;
            public uint dwReserved0;
            public uint dwReserved1;
            [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 260)]
            public string cFileName;
            [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 14)]
            public string cAlternateFileName;
        }

        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern IntPtr FindFirstFileW(string lpFileName, out WIN32_FIND_DATAW lpFindFileData);

        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern bool FindNextFileW(IntPtr hFindFile, out WIN32_FIND_DATAW lpFindFileData);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool FindClose(IntPtr hFindFile);

        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern bool DeleteFileW(string lpFileName);

        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern bool RemoveDirectoryW(string lpPathName);

        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern bool SetFileAttributesW(string lpFileName, uint dwFileAttributes);

        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern uint GetFileAttributesW(string lpFileName);

        internal static string ToExtendedLengthPath(string path)
        {
            if (string.IsNullOrWhiteSpace(path))
            {
                throw new ArgumentException("Path cannot be null or empty.", nameof(path));
            }
            if (path.StartsWith(@"\\?\", StringComparison.Ordinal))
            {
                return path.TrimEnd('\\');
            }
            // Canonicalize before prepending \\?\ because Win32 skips path normalization ("..", "/")
            // once the extended-length prefix is present.
            var fullPath = Path.GetFullPath(path);
            var root = Path.GetPathRoot(fullPath);
            if (string.Equals(fullPath.TrimEnd('\\'), root?.TrimEnd('\\'), StringComparison.OrdinalIgnoreCase))
            {
                throw new ArgumentException($"Refusing to delete drive or share root \"{path}\".", nameof(path));
            }
            fullPath = fullPath.TrimEnd('\\');
            if (fullPath.StartsWith(@"\\", StringComparison.Ordinal))
            {
                return @"\\?\UNC\" + fullPath.Substring(2);
            }
            return @"\\?\" + fullPath;
        }

        /// <summary>
        /// Recursively deletes directory <paramref name="path"/> using Win32 Unicode APIs with <c>\\?\</c>.
        /// Matches <see cref="Directory.Delete(string, bool)"/> protections:
        /// - Canonicalizes the root path and refuses drive/share roots or non-directory targets.
        /// - Never follows directory reparse points (junctions/symlinks); unlinks the reparse point only.
        /// - Clears <c>FILE_ATTRIBUTE_READONLY</c> on normal entries so read-only files do not wedge cleanup.
        /// </summary>
        internal static void DeleteRecursive(string path)
        {
            var extendedPath = ToExtendedLengthPath(path);
            var attrs = GetFileAttributesW(extendedPath);
            if (attrs == InvalidFileAttributes)
            {
                var err = Marshal.GetLastWin32Error();
                if (err == ErrorFileNotFound || err == ErrorPathNotFound)
                {
                    return;
                }
                throw new Win32Exception(err, $"GetFileAttributesW failed for \"{path}\"");
            }

            if ((attrs & FileAttributeDirectory) == 0)
            {
                throw new IOException($"Target path \"{path}\" is not a directory.");
            }

            DeleteDirectoryEntry(extendedPath, attrs);
        }

        private static void DeleteDirectoryEntry(string extendedDirPath, uint dirAttrs)
        {
            // Never recurse into directory reparse points (junctions / symlinks) — unlink only.
            if ((dirAttrs & FileAttributeReparsePoint) == 0)
            {
                var searchPattern = extendedDirPath + @"\*";
                var handle = FindFirstFileW(searchPattern, out var findData);
                if (handle == InvalidHandleValue)
                {
                    var err = Marshal.GetLastWin32Error();
                    if (err != ErrorFileNotFound && err != ErrorPathNotFound)
                    {
                        throw new Win32Exception(err, $"FindFirstFileW failed for \"{extendedDirPath}\"");
                    }
                }
                else
                {
                    try
                    {
                        do
                        {
                            var name = findData.cFileName;
                            if (name == "." || name == "..")
                            {
                                continue;
                            }

                            var childPath = extendedDirPath + @"\" + name;
                            if ((findData.dwFileAttributes & FileAttributeDirectory) != 0)
                            {
                                DeleteDirectoryEntry(childPath, findData.dwFileAttributes);
                            }
                            else
                            {
                                DeleteFileEntry(childPath, findData.dwFileAttributes);
                            }
                        }
                        while (FindNextFileW(handle, out findData));

                        var err = Marshal.GetLastWin32Error();
                        if (err != ErrorNoMoreFiles)
                        {
                            throw new Win32Exception(err, $"FindNextFileW failed for \"{extendedDirPath}\"");
                        }
                    }
                    finally
                    {
                        FindClose(handle);
                    }
                }
            }

            if ((dirAttrs & FileAttributeReadOnly) != 0 && (dirAttrs & FileAttributeReparsePoint) == 0)
            {
                SetFileAttributesW(extendedDirPath, dirAttrs & ~FileAttributeReadOnly);
            }

            if (!RemoveDirectoryW(extendedDirPath))
            {
                var err = Marshal.GetLastWin32Error();
                if (err != ErrorFileNotFound && err != ErrorPathNotFound)
                {
                    throw new Win32Exception(err, $"RemoveDirectoryW failed for \"{extendedDirPath}\"");
                }
            }
        }

        private static void DeleteFileEntry(string extendedFilePath, uint fileAttrs)
        {
            if ((fileAttrs & FileAttributeReadOnly) != 0 && (fileAttrs & FileAttributeReparsePoint) == 0)
            {
                SetFileAttributesW(extendedFilePath, fileAttrs & ~FileAttributeReadOnly);
            }

            if (!DeleteFileW(extendedFilePath))
            {
                var err = Marshal.GetLastWin32Error();
                if (err != ErrorFileNotFound && err != ErrorPathNotFound)
                {
                    throw new Win32Exception(err, $"DeleteFileW failed for \"{extendedFilePath}\"");
                }
            }
        }
    }
}
