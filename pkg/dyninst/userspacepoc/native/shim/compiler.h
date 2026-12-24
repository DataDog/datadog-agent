#ifndef __DN_COMPILER_H__
#define __DN_COMPILER_H__
#ifndef __maybe_unused
#define __maybe_unused __attribute__((__unused__))
#endif
#ifndef barrier
#define barrier() asm volatile("" : : : "memory")
#endif
#ifndef barrier_data
#define barrier_data(ptr) asm volatile("" : : "r"(ptr) : "memory")
#endif
#ifndef barrier_var
#define barrier_var(var) asm volatile("" : "+r"(var))
#endif
#endif
