#!/bin/sh
set -e
cd "$(dirname "$0")"

cc -g -fsanitize=address,undefined -fno-sanitize-recover=all parser-test.c -o parser-test
./parser-test

cc -g -fsanitize=address,undefined -fno-sanitize-recover=all parser-fuzz.c -o parser-fuzz
./parser-fuzz ./*.der

# With FUZZ_SECONDS set and clang available, also run libFuzzer seeded with the fixtures
if [ -n "$FUZZ_SECONDS" ]; then
    clang -g -O1 -fsanitize=fuzzer,address,undefined -DFUZZING_BUILD_MODE_UNSAFE_FOR_PRODUCTION parser-fuzz.c -o parser-libfuzzer
    corpus=$(mktemp -d)
    cp ./*.der "$corpus"
    ./parser-libfuzzer -max_total_time="$FUZZ_SECONDS" -max_len=8192 "$corpus"
fi
