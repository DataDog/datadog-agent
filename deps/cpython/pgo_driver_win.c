/* PGO training driver for Windows CPython: sets PYTHONHOME and DLL search
 * path from --pgo-home <dir> before Py_Main runs Py_Initialize(). Child
 * processes spawned via sys.executable inherit PYTHONHOME/PATH directly. */

#include <stdlib.h>
#include <wchar.h>
#include <windows.h>

#include "Python.h"

int
wmain(int argc, wchar_t **argv)
{
    if (argc > 2 && wcscmp(argv[1], L"--pgo-home") == 0) {
        wchar_t *home = _wfullpath(NULL, argv[2], 0);
        if (!home) {
            return 2;
        }
        if (_wputenv_s(L"PYTHONHOME", home) != 0) {
            free(home);
            return 3;
        }

        /* Resolve relative LLVM_PROFILE_FILE against the execroot so child
         * processes spawned inside temporary working directories still write
         * to the training profile path without polluting stderr or temp dirs. */
        const wchar_t *prof = _wgetenv(L"LLVM_PROFILE_FILE");
        if (prof && prof[0] != L'\0') {
            wchar_t *abs_prof = _wfullpath(NULL, prof, 0);
            if (abs_prof) {
                _wputenv_s(L"LLVM_PROFILE_FILE", abs_prof);
                free(abs_prof);
            }
        }

        size_t dlls_len = wcslen(home) + 6;
        wchar_t *dlls = (wchar_t *)malloc(dlls_len * sizeof(wchar_t));
        if (!dlls) {
            free(home);
            return 4;
        }
        _snwprintf(dlls, dlls_len, L"%ls\\DLLs", home);
        SetDllDirectoryW(dlls);

        const wchar_t *old_path = _wgetenv(L"PATH");
        size_t new_len = wcslen(dlls) + 2 + (old_path ? wcslen(old_path) : 0);
        wchar_t *new_path = (wchar_t *)malloc(new_len * sizeof(wchar_t));
        if (new_path) {
            if (old_path && old_path[0] != L'\0') {
                _snwprintf(new_path, new_len, L"%ls;%ls", dlls, old_path);
            } else {
                _snwprintf(new_path, new_len, L"%ls", dlls);
            }
            _wputenv_s(L"PATH", new_path);
            free(new_path);
        }
        free(dlls);
        free(home);

        int new_argc = argc - 2;
        wchar_t **new_argv = (wchar_t **)malloc(((size_t)new_argc + 1) * sizeof(wchar_t *));
        if (!new_argv) {
            return 5;
        }
        new_argv[0] = argv[0];
        for (int i = 1; i < new_argc; i++) {
            new_argv[i] = argv[i + 2];
        }
        new_argv[new_argc] = NULL;
        int rc = Py_Main(new_argc, new_argv);
        free(new_argv);
        return rc;
    }
    return Py_Main(argc, argv);
}
