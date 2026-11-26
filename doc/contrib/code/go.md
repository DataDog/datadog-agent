# Go guidelines

-----

## Imports

The imports defined in the `imports ( ... )` block of each Go file should be separated into the following sections, in order.

1. Standard library packages (e.g. `fmt`, `net/http`)
1. External packages (e.g. `github.com/stretchr/testify/assert`, `github.com/DataDog/datadog-agent/pkg/util/log`)
1. [Internal](#public-apis) packages (e.g. `github.com/DataDog/datadog-agent/<parent>/internal`)

This is not verified by our [static analysis](../../dev/test/static-analysis.md) during CI. Instead, we suggest configuring your editor to keep imports properly sorted.

/// details | Editor setup
The [goimports](https://pkg.go.dev/golang.org/x/tools/cmd/goimports) tool supports a "local packages" section. Use the flag `-local github.com/DataDog/datadog-agent`.

//// tab | VS Code / Cursor
See the [wiki](https://github.com/golang/vscode-go/wiki/features#format-and-organize-imports) for more details.

```json
{
  "gopls": {
    "formatting.local": "github.com/DataDog/datadog-agent"
  }
}
```
////

//// tab | Vim
Configure [vim-go](https://github.com/fatih/vim-go) as follows.

```vim
let g:go_fmt_options = {
\ 'goimports': '-local github.com/DataDog/datadog-agent',
\ }
```
////
///

## Public APIs

Go [supports](https://go.dev/doc/modules/layout#package-or-command-with-supporting-packages) the use of private `internal` packages to control the public API of a Go module. This prevents packages from being used outside of the parent module, which is useful for decoupling different parts of our codebase.

When adding new code, carefully consider what API is exported by both taking care of what symbols are uppercase and by making judicious use of `internal` directories.

1. When in doubt, prefer hiding public APIs as it's much easier to refactor code to expose something that was private than doing it the other way around.
1. When refactoring a struct into its own package, try moving it into its own `internal` directory if possible (see example below).
1. If the directory you are editing already has `internal` directories, try to move code to these `internal` directories instead of creating new ones.
1. When creating new `internal` directories, try to use the deepest possible `internal` directory to limit the packages that can import yours. For example, if making `a/b/c/d` internal, consider moving it to `a/b/c/internal/d` instead of `a/internal/b/c/d`. With the first path, code from `a/b` won't be able to access the `d` package, while it could with the second path.

/// details | Example
Sometimes one wants to hide private fields of a struct from other code in the same package to enforce a particular code invariant. In this case, the struct should be moved to a different folder within the same package **making this folder `internal`**.

Consider a module named `example` where you want to move `exampleStruct` from the `a` package to a subfolder to hide its private fields from `a`'s code.

Before the refactor, the code will look like this:

//// tab | :octicons-file-code-16: example/a/code.go
```go
package a

type exampleStruct struct {
    // Public
    Foo string
    // Private
    bar string
}

func doSomethingWithExampleStruct(e exampleStruct) {
    // some code goes here ...
}
```
////

After the refactor, you should move `exampleStruct` to an `a/internal/b` directory:

//// tab | :octicons-file-code-16: example/a/internal/b/examplestruct.go
```go
package b

type ExampleStruct struct {
    // Public
    Foo string
    // Private
    bar string
}
```
////

and import this package from `a/code.go`:

//// tab | :octicons-file-code-16: example/a/code.go
```go
package a

import (
    "example/a/internal/b"
)

func doSomethingWithExampleStruct(e b.ExampleStruct) {
    // some code goes here
}
```
////

In this way, no new public API is exposed on the `a` folder: `ExampleStruct` remains private to `a`, while we have improved encapsulation as we wanted.
///

## Atomics

/// details | Avoid atomics!
    type: warning

Atomics are a _very_ low-level concept and full of subtle gotchas and dramatic performance differences across platforms. If you can use something higher-level, such as something from the standard library's `sync` [package](https://pkg.go.dev/sync), prefer to do so. Otherwise, if you are in search of performance, be sure to benchmark your work carefully and on multiple platforms.

It's tempting to use an atomic to avoid complaints from the [race detector](../../dev/test/unit.md#race-detection), but this is almost always a mistake -- it is merely hiding your race from the race detector. Consider carefully why the implementation is racing, and try to address that behavior directly.

The exception to this is tests, where atomics can be useful for sensing some value that you would like to assert on that is manipulated in another goroutine. Even here, be wary of race conditions, such as assuming that a background goroutine has executed before the test goroutine makes its assertions.
///

When you do need an atomic, use the typed atomics from the standard library's [`sync/atomic`](https://pkg.go.dev/sync/atomic) package: `atomic.Bool`, `atomic.Int32`, `atomic.Int64`, `atomic.Uint32`, `atomic.Uint64`, `atomic.Uintptr`, and `atomic.Pointer[T]`.

Prefer `atomic.Pointer[T]` over `atomic.Value`: it is typed, so loads need no type assertion and storing the wrong type does not compile, and storing `nil` does not panic.

/// details | Why?
The typed atomics avoid the two pitfalls of atomic code:

1. **Alignment.** 64-bit atomic operations need 64-bit aligned memory, which Go does not guarantee for struct fields on 32-bit platforms. `atomic.Int64` and `atomic.Uint64` are always correctly aligned, wherever they are declared.
1. **Mixed access.** It is very easy to access a raw integer variable using a mix of atomic and non-atomic operations. This mix may be enough to satisfy the race detector, but not sufficient to actually prevent undefined behavior. A typed atomic can only be accessed through its methods.
///

Declare them as plain values; no pointer is needed. The zero value is ready to use:

```go
type FooTracker struct {
    count atomic.Uint64
}

func NewFooTracker() *FooTracker {
    return &FooTracker{}
}

func (t *FooTracker) Record() {
    t.count.Add(1)
}
```

To start from a non-zero value, call `Store` in the constructor.

Do not copy a struct holding an atomic once it is in use: pass a pointer to it instead. `go vet` reports such copies.

Do not use the functions of `sync/atomic` such as `atomic.AddInt64(&x, 1)` on plain integer variables in new code: this brings back both pitfalls above.

### `go.uber.org/atomic`

A lot of existing code uses [`go.uber.org/atomic`](https://pkg.go.dev/go.uber.org/atomic), which predates the typed atomics of the standard library. Keep using it where you need what the standard library does not provide:

- types such as `atomic.Duration`, `atomic.Float64`, `atomic.String`, `atomic.Time`, and `atomic.Error`, or conveniences such as `Inc`/`Dec`;
- JSON marshaling: pointers to `go.uber.org/atomic` types marshal to their enclosed value, while the standard library types marshal to `{}`;
- the <<<repo("pkg/util/atomicstats", "`atomicstats`")>>> package, which only reads pointers to `go.uber.org/atomic` values: a tagged field such as `*atomic.Int64` works, while `atomic.Int64` makes `Report` panic.

Unlike the standard library types, `go.uber.org/atomic.Int64` and `Uint64` are not aligned automatically. Declare them using a pointer, for example `maxCount *atomic.Uint64` created with `atomic.NewUint64(42)`. If the additional pointer allocation poses an undue performance burden, include the value as the *first* element in the struct, with a comment saying that it must remain in that position and why a pointer was not suitable.

Types such as `expvar.Int` are simple wrappers around an integer, and are accessed using `sync/atomic`. Go will properly align variables (whether global or local) but not struct fields, so any expvar types embedded in a struct must use a pointer.

<div class="grid cards" markdown>

-   :white_check_mark: Good

    ---

    ```go
    type Example struct {
        field *expvar.Int{}
    }
    ```

-   :x: Bad

    ---

    ```go
    type Example struct {
        field expvar.Int{}
    }
    ```

</div>

## Testing

### Failing fast

The functions in [`github.com/stretchr/testify/require`](https://pkg.go.dev/github.com/stretchr/testify/require) automatically abort the test when an assertion fails, whereas [`github.com/stretchr/testify/assert`](https://pkg.go.dev/github.com/stretchr/testify/assert) does not.

For example, given an error, `assert.NoError(t, err)` causes the test to be marked as a failure, but continues to the next statement, possibly leading to a `nil` dereference or other such failure. In contrast, `require.NoError(t, err)` aborts the test when an error is encountered.

Where a test makes a sequence of independent assertions, `assert` is a good choice. When each assertion depends on the previous having been successful, use `require`.

### Time

Tests based on time are a major source of flakes. If you find yourself thinking something like "the ticker should run three times in 500ms", you will be disappointed at how often that is not true in CI. Even if that test is not flaky, it will take at least 500ms to run. Summing such delays over thousands of tests means _very_ long test runs and slower work for everyone.

When the code you are testing requires time, the first strategy is to remove that requirement. For example, if you are testing the functionality of a poller, factor the code such that the tests can call the `poll()` method directly, instead of waiting for a Ticker to do so.

Where this is not possible, prefer the standard library's [`testing/synctest`](https://pkg.go.dev/testing/synctest) for new code. Run the code under test in a bubble with `synctest.Test(t, func(t *testing.T) { ... })`: inside it, the `time` package uses a fake clock that advances as soon as every goroutine in the bubble is durably blocked, so the code under test keeps calling `time.Now` and `time.NewTicker` directly and needs no clock threaded through its constructor.

```go
func TestThingFunctionality(t *testing.T) {
    synctest.Test(t, func(t *testing.T) {
        thing := NewThing(...)
        start := time.Now()

        // Returns immediately: the 100ms elapses in virtual time.
        require.True(t, thing.WaitForSomething(time.Second))
        assert.Equal(t, 100*time.Millisecond, time.Since(start))
    })
}
```

Keep such a test self-contained, as the package's own documentation advises: start inside the bubble whatever the test coordinates with, and call `synctest.Wait()` before asserting on state that another bubble goroutine sets. Mind that locking a mutex, doing I/O and making syscalls are *not* durably blocking, so code that waits on a real lock or socket needs a fake to be tested this way.

A Clock from [`github.com/benbjohnson/clock`](https://pkg.go.dev/github.com/benbjohnson/clock) remains the right tool when a test has to control time explicitly while goroutines run, for instance to jump to an absolute instant. In production, create a `clock.Clock`, and in tests, inject a `clock.Mock`. When time should pass in your test execution, call `clock.Add(..)` to deterministically advance the clock. It is also what most existing tests use, so match the surrounding file when adding to one.

A common pattern for objects that embed a timer is as follows:

```go
func NewThing(arg1, arg2) *Thing {
    return newThingWithClock(arg1, arg2, clock.New())
}

func newThingWithClock(arg1, arg2, clock clock.Clock) *Thing {
    return &Thing{
        ...,
        clock: clock,
    }
}

func TestThingFunctionality(t *testing.T) {
    clk := clock.NewMock()
    thing := newThingWithClock(..., clk)

    // ...

    clk.Add(100 * time.Millisecond)

    // ...
}
```

## Logging

Logging utilizes the [`log/slog`](https://pkg.go.dev/log/slog) package as its underlying framework.
You can access logging through `pkg/util/log` and the `comp/core/log` component wrappers.
Using the component wrapper is recommended, as it adheres to [component best practices](../../impl/framework/component/guideline.md).
