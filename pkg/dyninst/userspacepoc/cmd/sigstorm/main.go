// Command sigstorm sends signals to random threads of a process, for the
// stress tests of real programs (run-real.sh): Go's handlers take them on
// whatever the thread runs, probe runs and stubs included.
package main

import (
	"flag"
	"log"
	"math/rand"
	"os"
	"strconv"
	"syscall"
	"time"
)

func main() {
	pid := flag.Int("pid", 0, "process to signal")
	rate := flag.Int("rate", 20000, "signals per second")
	flag.Parse()
	// Signals that Go handles without effect on a program that does not
	// ask for them: SIGURG is its preemption signal, SIGPROF is dropped
	// when the profiler is off, SIGWINCH and SIGCHLD are ignored.
	sigs := []syscall.Signal{syscall.SIGURG, syscall.SIGPROF, syscall.SIGWINCH,
		syscall.SIGCHLD}
	dir := "/proc/" + strconv.Itoa(*pid) + "/task"
	var tids []int
	refresh := time.Now()
	burst := *rate / 1000
	if burst < 1 {
		burst = 1
	}
	for {
		if len(tids) == 0 || time.Since(refresh) > 100*time.Millisecond {
			ents, err := os.ReadDir(dir)
			if err != nil {
				log.Printf("sigstorm: %v", err)
				return
			}
			tids = tids[:0]
			for _, e := range ents {
				if t, err := strconv.Atoi(e.Name()); err == nil {
					tids = append(tids, t)
				}
			}
			refresh = time.Now()
		}
		for i := 0; i < burst && len(tids) > 0; i++ {
			err := syscall.Tgkill(*pid, tids[rand.Intn(len(tids))],
				sigs[rand.Intn(len(sigs))])
			if err == syscall.ESRCH {
				if syscall.Kill(*pid, 0) != nil {
					return
				}
			}
		}
		time.Sleep(time.Millisecond)
	}
}
