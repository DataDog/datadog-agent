// Keep a visible function in a separate PE image, like python313.dll.
__declspec(dllexport) int pgo_dll_work(int value) {
    return value == 10 ? 7 : value * 3;
}
