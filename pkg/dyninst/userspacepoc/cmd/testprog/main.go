// Command testprog is the stress program the agent probes. It calls
// main.probed from many goroutines under conditions that stress a live
// patcher and an entry trampoline: stack growth through deep recursion with
// large frames, short-lived goroutines, GC pressure, a high-rate CPU profile
// (SIGPROF), async preemption (SIGURG), and cgo calls. Every result is
// checked, so a trampoline that corrupts a register or the stack makes the
// program panic.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/fpcheck"
)

// probed is the probe target. It is not a leaf, so it has a stack-bound
// check in its prologue.
//
//go:noinline
func probed(worker, seq int, s string, f float64) int {
	return mix(worker, seq) + len(s) + int(f*2)
}

// fval is the float argument passed with seq; probed adds int(2*fval)
// to its integer result. expect is the result for (w, seq, s).
func fval(seq int) float64 { return float64(seq&1023) + 0.5 }

func expect(w, seq int, s string) int { return (w ^ seq) + len(s) + 2*(seq&1023) + 1 }

//go:noinline
func mix(a, b int) int { return a ^ b }

// request is a structured argument for dyninst probes, which capture
// pointers, slices and maps.
type request struct {
	ID    int
	Name  string
	Tags  []string
	Attrs map[string]int
	Next  *request
}

// handle is a second probe target, with a pointer argument.
//
//go:noinline
func handle(r *request, worker int) int {
	return r.ID + len(r.Tags) + r.Attrs["seq"] + mix(worker, 0)
}

// scaled is a probe target that is only inlined: into withInlined, after a
// call, so that its probe cannot run from withInlined's stack-bound check.
func scaled(r *request, k int) int { return r.ID*k + len(r.Name) }

//go:noinline
func withInlined(r *request, worker int) int {
	return mix(worker, 0) + scaled(r, 2)
}

// fpAround calls probed and checks that the frame pointer it saved on entry
// is unchanged afterwards. probed starts with fpAround's SP, so on arm64 a
// probe stub at probed's entry that writes below SP would hit that slot.
//
//go:noinline
func fpAround(w, seq int) int {
	before := fpcheck.SavedFP()
	r := probed(w, seq, "fp", fval(seq))
	if after := fpcheck.SavedFP(); after != before {
		panic(fmt.Sprintf("saved frame pointer changed from fp%+#x to fp%+#x", before, after))
	}
	return r
}

// recurse calls probed at the bottom of a chain of frames large enough to
// force the goroutine stack to grow (and be copied) repeatedly.
//
//go:noinline
func recurse(depth, w, seq int, s string) int {
	var pad [512]byte
	pad[depth%len(pad)] = byte(depth)
	if depth == 0 {
		return probed(w, seq, s, fval(seq)) + int(pad[0])
	}
	return recurse(depth-1, w, seq, s) + int(pad[depth%len(pad)]) - int(byte(depth))
}

// inaccessibleRequest returns a pointer into a PROT_NONE page, which stays
// mapped so that nothing else is mapped there. The garbage collector ignores
// pointers outside the heap.
func inaccessibleRequest() *request {
	b, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_NONE,
		syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		panic(err)
	}
	return (*request)(unsafe.Pointer(&b[0]))
}

// stopTracer stops dd-trace-go, if the program started it.
var stopTracer = func() {}

// keepTimerPending keeps a timer pending, for each stop of the world to
// see. Since Go 1.26 a stop of the world can miss a P whose goroutine
// enters a system call (golang/go#81759, fixed for Go 1.28). The P is
// then taken only by sysmon, which sleeps during a stop until the next
// timer, or for 60s, and takes the P on its second wake. Without a timer
// pending, the stop and every goroutine waiting for it stall for a minute
// or two.
func keepTimerPending() {
	for {
		time.Sleep(10 * time.Millisecond)
	}
}

// dumpOnSignal writes the stacks of every goroutine to goroutinesFile on
// each SIGPWR. The chaos agent asks for them when the workload of a round
// stalls; no other part of the test sends that signal.
func dumpOnSignal() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGPWR)
	for range ch {
		buf := make([]byte, 16<<20)
		buf = buf[:runtime.Stack(buf, true /* all */)]
		name := goroutinesFile(os.Getpid())
		if err := os.WriteFile(name+".tmp", buf, 0o644); err == nil {
			_ = os.Rename(name+".tmp", name)
		}
	}
}

// goroutinesFile is where dumpOnSignal writes the goroutines of process pid.
func goroutinesFile(pid int) string {
	return fmt.Sprintf("%s/testprog-%d-goroutines.txt", os.TempDir(), pid)
}

func main() {
	go dumpOnSignal()
	go keepTimerPending()
	workers := flag.Int("workers", 2*runtime.GOMAXPROCS(0), "worker goroutines")
	duration := flag.Duration("duration", 20*time.Second, "run time")
	until := flag.String("until", "", "stop once this file exists, or after "+
		"-duration at the latest")
	maxDepth := flag.Int("max-depth", 48, "max recursion depth")
	tight := flag.Int("tight", 0, "goroutines calling probed in a tight loop, "+
		"as workers 1000, 1001, ... with the string \"tight\"; they keep "+
		"threads inside the patch region often")
	stealSig := flag.Int("steal-signal", 0, "signal number the program takes "+
		"with signal.Notify after -steal-after (tests the runtime moving its "+
		"stop signal)")
	stealAfter := flag.Duration("steal-after", 3*time.Second, "see -steal-signal")
	loadPath := flag.String("load", "", "libdynpoc.so to start from the "+
		"running program with the Go loader after -load-after, as a tracer "+
		"would")
	loadAfter := flag.Duration("load-after", 2*time.Second, "see -load")
	agentSocket := flag.String("agent-socket", "", "with -load: the agent's "+
		"socket to hand the runtime to")
	badPointers := flag.Bool("bad-pointers", false, "point Next of one in 64 "+
		"requests passed to handle at an inaccessible page, so that probes "+
		"capturing it read a bad address")
	chaos := flag.Int("chaos", 0, "workers running the chaos workload (see "+
		"chaos.go) next to the others")
	chaosOnly := flag.String("chaos-cases", "", "with -chaos: comma-separated "+
		"names of the chaos cases to run (default all), e.g. hot to keep the "+
		"workers in the hot functions")
	storm := flag.Bool("storm", false, "with -chaos: flood every thread with "+
		"signals, resize the scheduler and run the collector and tracebacks "+
		"constantly")
	stwHold := flag.Duration("stw-storm", 0, "stop Go's world all the time, "+
		"holding it stopped for up to this long (see stwstorm.go); needs "+
		"-ldflags=-checklinkname=0")
	flag.Parse()
	var badNext *request
	if *badPointers {
		badNext = inaccessibleRequest()
	}

	fmt.Printf("pid %d workers %d\n", os.Getpid(), *workers)
	if *loadPath != "" {
		go func() {
			time.Sleep(*loadAfter)
			if err := loadRuntime(*loadPath, *agentSocket); err != nil {
				panic(err)
			}
			fmt.Println("dynpoc started with the Go loader")
		}()
	}

	runtime.SetCPUProfileRate(1000)
	_ = pprof.StartCPUProfile(io.Discard)
	defer pprof.StopCPUProfile()

	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				runtime.GC()
			}
		}
	}()

	var total atomic.Int64
	last := make([]int, *workers)
	var wg sync.WaitGroup
	var stwStops int64
	if *stwHold > 0 {
		stwStorm(stop, &wg, *stwHold, &stwStops)
	}
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for seq := 1; ; seq++ {
				select {
				case <-stop:
					last[w] = seq - 1
					return
				default:
				}
				s := fmt.Sprintf("w%d-%d", w, seq)
				depth := rng.Intn(*maxDepth + 1)
				var r int
				switch {
				case seq%16 == 0:
					ch := make(chan int)
					go func() { ch <- recurse(depth, w, seq, s) }()
					r = <-ch
				case seq%64 == 1:
					r = cgoAdd(0, probed(w, seq, s, fval(seq)))
				default:
					r = recurse(depth, w, seq, s)
				}
				if want := expect(w, seq, s); r != want {
					panic(fmt.Sprintf("worker %d seq %d: got %d want %d", w, seq, r, want))
				}
				if seq%8 == 0 {
					req := &request{
						ID:    seq,
						Name:  s,
						Tags:  []string{"t", s},
						Attrs: map[string]int{"seq": seq, "w": w},
						Next:  &request{ID: -seq, Name: "next"},
					}
					if badNext != nil && seq%64 == 0 {
						req.Next = badNext
					}
					if got, want := handle(req, w), 2*seq+2+w; got != want {
						panic(fmt.Sprintf("worker %d seq %d: handle got %d want %d", w, seq, got, want))
					}
					if got, want := withInlined(req, w), w+2*seq+len(s); got != want {
						panic(fmt.Sprintf("worker %d seq %d: withInlined got %d want %d", w, seq, got, want))
					}
				}
				if seq%32 == 0 {
					checkUnwound(w, seq)
				}
				total.Add(1)
			}
		}(w)
	}
	for i := 0; i < *tight; i++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for seq := 1; ; seq++ {
				if seq%1024 == 0 {
					select {
					case <-stop:
						return
					default:
					}
				}
				if r, want := probed(w, seq, "tight", fval(seq)), expect(w, seq, "tight"); r != want {
					panic(fmt.Sprintf("tight %d seq %d: got %d want %d", w, seq, r, want))
				}
				total.Add(1)
			}
		}(1000 + i)
	}
	// Worker 2000 calls probed through fpAround, with the string "fp".
	wg.Add(1)
	go func(w int) {
		defer wg.Done()
		for seq := 1; ; seq++ {
			if seq%1024 == 0 {
				select {
				case <-stop:
					return
				default:
				}
			}
			if got, want := fpAround(w, seq), expect(w, seq, "fp"); got != want {
				panic(fmt.Sprintf("fp %d seq %d: got %d want %d", w, seq, got, want))
			}
			total.Add(1)
		}
	}(2000)
	wg.Add(1)
	go func() {
		defer wg.Done()
		lineLoop(stop, &total)
	}()
	if *chaos > 0 {
		if *chaosOnly != "" {
			keep := chaosCases[:0:0]
			for _, c := range chaosCases {
				if slices.Contains(strings.Split(*chaosOnly, ","), c.name) {
					keep = append(keep, c)
				}
			}
			if len(keep) == 0 {
				log.Fatalf("-chaos-cases %q: no such case", *chaosOnly)
			}
			chaosCases = keep
		}
		runChaos(*chaos, *storm, stop, &wg, &total)
	}
	var stolen atomic.Int64
	if *stealSig != 0 {
		go func() {
			time.Sleep(*stealAfter)
			ch := make(chan os.Signal, 16)
			signal.Notify(ch, syscall.Signal(*stealSig))
			fmt.Printf("took signal %d\n", *stealSig)
			for range ch {
				stolen.Add(1)
			}
		}()
	}
	waitUntil(*until, *duration)
	if *stealSig != 0 {
		fmt.Printf("signal %d delivered to the program %d times\n", *stealSig, stolen.Load())
	}
	// The tracer stops while the workers still run, so its probes come out
	// under load.
	stopTracer()
	close(stop)
	wg.Wait()
	fmt.Printf("calls %d\n", total.Load())
	printGoSTW()
	if *stwHold > 0 {
		fmt.Printf("stops of Go's world %d\n", stwStops)
	}
	for w, l := range last {
		fmt.Printf("worker %d last %d\n", w, l)
	}
	fmt.Println("target OK")
}

// waitUntil returns once the file at path exists, or after max. With no path
// it waits max.
func waitUntil(path string, max time.Duration) {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		if path != "" {
			if _, err := os.Stat(path); err == nil {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
}
