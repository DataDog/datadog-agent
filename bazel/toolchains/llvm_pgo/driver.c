__declspec(dllimport) int pgo_dll_work(int value);

int main(void) {
    int total = 0;
    for (int i = 0; i < 100000; ++i) {
        total += pgo_dll_work(i % 100 == 0 ? 1 : 10);
    }
    return total != 696000;
}
