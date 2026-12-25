//go:build cgo

package main

/*
#include <pthread.h>
#include <signal.h>
#include <unistd.h>

// Runs forever with every signal blocked, as a C library's worker thread
// may (librdkafka blocks every signal in the threads it creates).
static void* masked_thread(void* arg) {
  (void)arg;
  for (;;) {
    usleep(1000);
  }
  return NULL;
}

// Starts masked_thread. The thread inherits the creator's signal mask, so
// the creator blocks every signal around pthread_create.
static int start_masked_thread(void) {
  sigset_t all, old;
  sigfillset(&all);
  pthread_sigmask(SIG_SETMASK, &all, &old);
  pthread_t t;
  int r = pthread_create(&t, NULL, masked_thread, NULL);
  pthread_sigmask(SIG_SETMASK, &old, NULL);
  if (r == 0) {
    pthread_detach(t);
  }
  return r;
}
*/
import "C"

import (
	"fmt"
	"os"
)

// With DYNPOC_MASKED_THREAD set, the program starts a C thread that blocks
// every signal for its whole life.
func init() {
	if os.Getenv("DYNPOC_MASKED_THREAD") == "" {
		return
	}
	if r := C.start_masked_thread(); r != 0 {
		fmt.Fprintf(os.Stderr, "masked thread: pthread_create: %d\n", r)
		os.Exit(1)
	}
	fmt.Println("dynpoc: started a thread that blocks every signal")
}
