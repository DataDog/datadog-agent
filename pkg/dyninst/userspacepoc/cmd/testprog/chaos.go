package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"container/heap"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/big"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/template"
	"time"
	"unicode/utf8"
)

// The chaos workload runs standard library code that the chaos agent
// (cmd/chaos) probes at random functions and lines, and checks every result
// against one computed before any probe was installed. Around it, other
// goroutines make the conditions a probe has to survive: garbage
// collection, stack growth and shrinking, panics unwinding through library
// frames, threads that exit, fork and exec, and timer and channel churn.
// CPU profiling (SIGPROF) runs for the whole program.

// chaosCase is one deterministic computation: run returns a digest of its
// result, which must be the same every time.
type chaosCase struct {
	name string
	run  func(i int) string
}

type chaosRecord struct {
	ID     int               `json:"id"`
	Name   string            `json:"name"`
	Score  float64           `json:"score"`
	Tags   []string          `json:"tags"`
	Attrs  map[string]string `json:"attrs"`
	Nested *chaosRecord      `json:"nested,omitempty"`
}

func chaosRecords(i int) []chaosRecord {
	rs := make([]chaosRecord, 8+i%8)
	for j := range rs {
		rs[j] = chaosRecord{
			ID:    i*100 + j,
			Name:  fmt.Sprintf("rec-%d-%d", i, j),
			Score: float64(j)*1.25 + float64(i%7)/3,
			Tags:  []string{"a", strconv.Itoa(j), strings.Repeat("x", j%5)},
			Attrs: map[string]string{"k": strconv.Itoa(i), "j": strconv.Itoa(j)},
		}
		if j%3 == 0 {
			rs[j].Nested = &chaosRecord{ID: -j, Name: "nested", Score: math.Pi}
		}
	}
	return rs
}

type intHeap []int

func (h intHeap) Len() int           { return len(h) }
func (h intHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h intHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *intHeap) Push(x any)        { *h = append(*h, x.(int)) }
func (h *intHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

var chaosRE = regexp.MustCompile(`(\w+)-(\d+)-(\d+)|([a-f0-9]{4,})`)

var chaosTmpl = template.Must(template.New("t").Funcs(template.FuncMap{
	"upper": strings.ToUpper,
}).Parse(`{{range .}}{{.ID}}:{{upper .Name}}:{{printf "%.3f" .Score}}` +
	`{{if .Nested}}+{{.Nested.Name}}{{end}};{{end}}`))

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:8])
}

var chaosCases = []chaosCase{
	{"hot", hotRun},
	{"json", func(i int) string {
		b, err := json.Marshal(chaosRecords(i))
		if err != nil {
			panic(err)
		}
		var back []chaosRecord
		if err := json.Unmarshal(b, &back); err != nil {
			panic(err)
		}
		b2, _ := json.MarshalIndent(back, "", " ")
		return digest(b) + digest(b2)
	}},
	{"flate", func(i int) string {
		var src bytes.Buffer
		for j := 0; j < 200+i%50; j++ {
			fmt.Fprintf(&src, "line %d of %d: %s\n", j, i, strings.Repeat("ab", j%13))
		}
		var z bytes.Buffer
		w, _ := flate.NewWriter(&z, 1+i%9)
		_, _ = w.Write(src.Bytes())
		_ = w.Close()
		out, err := io.ReadAll(flate.NewReader(bytes.NewReader(z.Bytes())))
		if err != nil || !bytes.Equal(out, src.Bytes()) {
			panic(fmt.Sprintf("flate round trip: %v", err))
		}
		return digest(z.Bytes())
	}},
	{"gzip", func(i int) string {
		var z bytes.Buffer
		w := gzip.NewWriter(&z)
		w.ModTime = time.Unix(0, 0)
		for j := 0; j < 50; j++ {
			fmt.Fprintf(w, "%d-%x-%q\n", i*j, j, strconv.Itoa(j))
		}
		_ = w.Close()
		r, err := gzip.NewReader(&z)
		if err != nil {
			panic(err)
		}
		out, err := io.ReadAll(r)
		if err != nil {
			panic(err)
		}
		return digest(out) + strconv.FormatUint(uint64(crc32.ChecksumIEEE(out)), 16)
	}},
	{"regexp", func(i int) string {
		var sb strings.Builder
		for j := 0; j < 40; j++ {
			fmt.Fprintf(&sb, "word-%d-%d %x ", i, j, i*j+0x1000)
		}
		ms := chaosRE.FindAllStringSubmatch(sb.String(), -1)
		repl := chaosRE.ReplaceAllString(sb.String(), "<$1|$4>")
		return fmt.Sprintf("%d-", len(ms)) + digest([]byte(repl))
	}},
	{"sort", func(i int) string {
		xs := make([]int, 300)
		x := uint32(i*2654435761 + 1)
		for j := range xs {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			xs[j] = int(x % 10007)
		}
		ys := slices.Clone(xs)
		sort.Ints(xs)
		slices.SortStableFunc(ys, func(a, b int) int { return a%97 - b%97 })
		h := intHeap(slices.Clone(xs[:50]))
		heap.Init(&h)
		heap.Push(&h, i)
		s := 0
		for h.Len() > 0 {
			s = s*31 + heap.Pop(&h).(int)
		}
		return fmt.Sprint(xs[0], xs[len(xs)-1], ys[0], ys[len(ys)-1], s)
	}},
	{"floats", func(i int) string {
		// Float formatting and parsing: a probe that changed an FP or
		// vector register would show up here.
		var sb strings.Builder
		f := float64(i) * 1.000001
		for j := 0; j < 30; j++ {
			f = math.Sqrt(f*f+float64(j)) * 1.5
			sb.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
			sb.WriteString(fmt.Sprintf("|%.9e|%v|", math.Sin(f), float32(f)))
			if g, err := strconv.ParseFloat(strconv.FormatFloat(f, 'e', 17, 64), 64); err != nil || g != f {
				panic(fmt.Sprintf("float round trip %v: %v %v", f, g, err))
			}
		}
		return digest([]byte(sb.String()))
	}},
	{"big", func(i int) string {
		a := new(big.Int).Exp(big.NewInt(int64(3+i%11)), big.NewInt(200), nil)
		b := new(big.Int).Exp(big.NewInt(7), big.NewInt(int64(90+i%30)), nil)
		c := new(big.Int).Mul(a, b)
		q, r := new(big.Int).QuoRem(c, big.NewInt(1000003), new(big.Int))
		rat := new(big.Rat).SetFrac(a, b)
		return digest([]byte(q.Text(36) + r.String() + rat.FloatString(20)))
	}},
	{"template", func(i int) string {
		var sb strings.Builder
		if err := chaosTmpl.Execute(&sb, chaosRecords(i)); err != nil {
			panic(err)
		}
		return digest([]byte(sb.String()))
	}},
	{"text", func(i int) string {
		var sb strings.Builder
		for j := 0; j < 64; j++ {
			sb.WriteRune(rune(0x41 + (i+j)%26))
			sb.WriteRune(rune(0x3b1 + j%20))
		}
		s := sb.String()
		enc := base64.StdEncoding.EncodeToString([]byte(s))
		dec, err := base64.StdEncoding.DecodeString(enc)
		if err != nil || string(dec) != s {
			panic("base64 round trip")
		}
		fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r > 0x3c0 })
		sc := bufio.NewScanner(strings.NewReader(strings.Join(fields, "\n")))
		n := 0
		for sc.Scan() {
			n += utf8.RuneCountInString(sc.Text())
		}
		return fmt.Sprintf("%d-%d-", n, len(fields)) + digest([]byte(enc))
	}},
	{"panic", func(i int) string {
		// A panic raised in a less function unwinds through sort's frames
		// (possibly probed) and is recovered here.
		xs := make([]int, 64)
		for j := range xs {
			xs[j] = (j * 37) % 64
		}
		limit := 10 + i%40
		calls := 0
		err := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("%v", r)
				}
			}()
			sort.Slice(xs, func(a, b int) bool {
				calls++
				if calls == limit {
					panic(errors.New("chaos"))
				}
				return xs[a] < xs[b]
			})
			return nil
		}()
		return fmt.Sprintf("%v-%d", err, calls)
	}},
}

// chaosGrow recurses with a large frame, so that the goroutine's stack is
// copied (and later shrunk by the GC) while library frames may be probed.
func chaosGrow(depth int, c chaosCase, i int) string {
	var pad [1024]byte
	pad[depth%len(pad)] = byte(depth)
	if depth == 0 {
		return c.run(i)
	}
	return chaosGrow(depth-1, c, i) + string(pad[depth%len(pad):depth%len(pad)])
}

// runChaos starts n workers on the chaos cases and the disturbance
// goroutines, which run until stop is closed. Every result is checked; a
// mismatch panics.
// chaosWorkersStarted is 1 once runChaos has computed its reference results
// and starts its workers. The chaos agent reads it from the target's memory:
// a target starved of CPU can spend a whole run on the reference results,
// running little of the code the probes are on.
var chaosWorkersStarted atomic.Uint64

func runChaos(n int, storm bool, stop <-chan struct{}, wg *sync.WaitGroup, total *atomic.Int64) {
	// Let the chaos agent read /proc/<pid>/mem to compare the program text
	// with the executable, under Yama's ptrace scope 1 (PR_SET_PTRACER,
	// PR_SET_PTRACER_ANY).
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, 0x59616d61,
		^uintptr(0), 0); e != 0 && e != syscall.EINVAL {
		panic(fmt.Sprintf("PR_SET_PTRACER: %v", e))
	}
	const inputs = 64
	golden := make([][]string, len(chaosCases))
	for k, c := range chaosCases {
		golden[k] = make([]string, inputs)
		for i := range golden[k] {
			golden[k][i] = c.run(i)
		}
	}
	chaosWorkersStarted.Store(1)
	stopped := func() bool {
		select {
		case <-stop:
			return true
		default:
			return false
		}
	}
	for w := 0; w < n; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for seq := 0; !stopped(); seq++ {
				k := (w + seq) % len(chaosCases)
				i := (w*7 + seq) % inputs
				c := chaosCases[k]
				var got string
				switch seq % 4 {
				case 0:
					got = chaosGrow(seq%40, c, i)
				case 1:
					// On a fresh goroutine, whose stack starts small.
					ch := make(chan string)
					go func() { ch <- chaosGrow(seq%25, c, i) }()
					got = <-ch
				default:
					got = c.run(i)
				}
				if got != golden[k][i] {
					panic(fmt.Sprintf("chaos %s input %d: got %q want %q",
						c.name, i, got, golden[k][i]))
				}
				total.Add(1)
			}
		}(w)
	}
	// Threads that exit: a goroutine that returns while locked to its
	// thread takes the thread with it.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stopped() {
			done := make(chan string)
			go func() {
				runtime.LockOSThread()
				done <- chaosCases[0].run(3)
			}()
			if got := <-done; got != golden[0][3] {
				panic("chaos on an exiting thread: wrong result")
			}
			time.Sleep(time.Millisecond)
		}
	}()
	// fork and exec (os/exec uses vfork-style clone), and the reaping.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stopped() {
			out, err := exec.Command("/bin/echo", "chaos").Output()
			if err != nil || string(out) != "chaos\n" {
				panic(fmt.Sprintf("exec: %q %v", out, err))
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	if storm {
		chaosStorm(stopped, wg)
	}
	// Timer, channel and mutex churn, and frequent forced collections.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var mu sync.Mutex
		var cond = sync.NewCond(&mu)
		var count int
		for !stopped() {
			var inner sync.WaitGroup
			for j := 0; j < 32; j++ {
				inner.Add(1)
				go func() {
					defer inner.Done()
					t := time.NewTimer(time.Duration(j%5) * 50 * time.Microsecond)
					<-t.C
					mu.Lock()
					count++
					cond.Broadcast()
					mu.Unlock()
				}()
			}
			inner.Wait()
			if count%320 == 0 {
				runtime.GC()
			}
		}
	}()
}

// chaosStorm adds what makes stopping the world and running probes hardest:
// signals at every thread all the time, signal handlers of the program's
// own, the scheduler resizing, and the collector and tracebacks running
// constantly.
func chaosStorm(stopped func() bool, wg *sync.WaitGroup) {
	pid := syscall.Getpid()
	// SIGURG, Go's preemption signal and the runtime's stop signal, at
	// random threads.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var tids []int
		for n := 0; !stopped(); n++ {
			if n%256 == 0 {
				tids = threadIDs()
			}
			for _, tid := range tids {
				if n%3 == 0 || tid%7 == n%7 {
					_ = syscall.Tgkill(pid, tid, syscall.SIGURG)
				}
			}
			time.Sleep(20 * time.Microsecond)
		}
	}()
	// Signals the program handles itself, sent to the process, so that the
	// kernel picks the thread, and drained by os/signal's thread.
	ch := make(chan os.Signal, 64)
	signal.Notify(ch, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGCHLD,
		syscall.SIGWINCH)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stopped() {
			select {
			case <-ch:
			case <-time.After(10 * time.Millisecond):
			}
		}
		signal.Stop(ch)
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		sigs := []syscall.Signal{syscall.SIGUSR1, syscall.SIGUSR2,
			syscall.SIGCHLD, syscall.SIGWINCH}
		for n := 0; !stopped(); n++ {
			for i := 0; i < 8; i++ {
				_ = syscall.Kill(pid, sigs[(n+i)%len(sigs)])
			}
			time.Sleep(200 * time.Microsecond)
		}
	}()
	// The scheduler resizing (each change stops Go's world), the collector
	// at a low target, memory returned to the system, and every
	// goroutine's stack walked.
	wg.Add(1)
	go func() {
		defer wg.Done()
		max := runtime.GOMAXPROCS(0)
		defer runtime.GOMAXPROCS(max)
		old := debug.SetGCPercent(5)
		defer debug.SetGCPercent(old)
		for n := 1; !stopped(); n++ {
			runtime.GOMAXPROCS(1 + n%max)
			if n%16 == 0 {
				debug.FreeOSMemory()
			}
			if n%4 == 0 {
				_ = pprof.Lookup("goroutine").WriteTo(io.Discard, 1)
			}
			time.Sleep(time.Duration(1+n%10) * time.Millisecond)
		}
	}()
}

func threadIDs() []int {
	ents, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return nil
	}
	tids := make([]int, 0, len(ents))
	for _, e := range ents {
		if tid, err := strconv.Atoi(e.Name()); err == nil {
			tids = append(tids, tid)
		}
	}
	return tids
}
