# System-Probe Modules

## Overview

System-probe modules are independent components that run within the system-probe process and expose functionality via HTTP endpoints. Modules are registered at initialization time and can provide various monitoring capabilities, especially those requiring kernel-level access through eBPF.

See also: `.cursor/rules/system_probe_modules.mdc` for a concise rule-style overview and links to related eBPF check docs.

## Module Registration

Each module is a `module.Factory` registered in `init()` with the following fields:

```go
var MyModule = &module.Factory{
    Name:             config.MyModuleName,           // Unique identifier
    Fn:               createModule,                   // Constructor function
    NeedsEBPF:        func() bool { return true },    // eBPF requirement indicator
}

func init() {
    registerModule(MyModule)
}
```

### Factory Fields

- **Name**: Unique module identifier (type `types.ModuleName`)
  - Defined as constant in `pkg/system-probe/config/config.go`
  - Used to route HTTP requests to the module

- **Fn**: Constructor function signature:
  ```go
  func(*sysconfigtypes.Config, module.FactoryDependencies) (module.Module, error)
  ```

- **NeedsEBPF**: Function returning whether the module requires eBPF support
  - Shared eBPF setup runs before constructors; failures are fatal when an originally enabled module requires it.
  - Auto-enabled DI is opportunistic: a shared setup failure skips DI rather than making a non-BPF module's startup fatal. Explicit DI enablement retains its eBPF requirement.

## Module Interface

Modules must implement the `module.Module` interface:

```go
type Module interface {
    Register(router *module.Router) error
    GetStats() map[string]interface{}
    Close()        // Required, releases module-owned resources
}
```

### Register(router *module.Router)

Sets up HTTP endpoints for the module:

```go
func (m *myModule) Register(httpMux *module.Router) error {
    httpMux.HandleFunc("/check", m.handleCheck)
    httpMux.HandleFunc("/stats", m.handleStats)
    return nil
}
```

Common patterns:
- `/check` - Main data endpoint for agent checks
- `/stats` - Module health and statistics
- Custom endpoints for specific functionality

### GetStats()

Returns module health metrics:

```go
func (m *myModule) GetStats() map[string]interface{} {
    return map[string]interface{}{
        "last_check": m.lastCheck.Load(),
        "event_count": m.eventCount.Load(),
    }
}
```

Use atomic operations for concurrent-safe counters.

### Close()

Release module-owned resources when the module shuts down. The interface requires this method even when it is a no-op:

```go
func (m *myModule) Close() {
    if m.tracer != nil {
        m.tracer.Close()
    }
}
```

## eBPF Modules Pattern

For modules using eBPF probes:

```go
type myModule struct {
    *probe.Tracer            // Embed the probe tracer
    lastCheck atomic.Int64   // Health tracking
}

func createModule(_ *sysconfigtypes.Config, _ module.FactoryDependencies) (module.Module, error) {
    tracer, err := probe.NewTracer(ebpf.NewConfig())
    if err != nil {
        return nil, fmt.Errorf("unable to start tracer: %w", err)
    }

    return &myModule{Tracer: tracer}, nil
}

func (m *myModule) Register(httpMux *module.Router) error {
    httpMux.HandleFunc("/check", func(w http.ResponseWriter, _ *http.Request) {
        m.lastCheck.Store(time.Now().Unix())
        stats := m.Tracer.GetAndFlush()
        utils.WriteAsJSON(w, stats, utils.CompactOutput)
    })
    return nil
}
```

Key points:
- Embed the probe tracer struct
- Create tracer in constructor
- `/check` endpoint calls `GetAndFlush()` and returns JSON
- Track last check time for health monitoring
- Use `utils.WriteAsJSON()` for consistent response format

## Module Communication

### From Agent to System-Probe

Agent checks use `sysprobeclient.GetCheck[T]()`:

```go
stats, err := sysprobeclient.GetCheck[model.Stats](
    sysProbeClient,
    sysconfig.MyModuleName,
)
```

This performs:
1. HTTP GET to `/modules/{ModuleName}/check`
2. JSON unmarshal into type `T`
3. Error handling with startup grace period

### Response Format

Modules should return JSON-serializable data:

```go
utils.WriteAsJSON(w, data, utils.CompactOutput)
```

Options:
- `utils.CompactOutput` - Compact JSON (no whitespace)
- `utils.PrettyOutput` - Pretty-printed JSON (for debugging)

## Configuration

Module configuration follows the namespace pattern:

```go
// In pkg/config/setup/system_probe.go
const myModuleNS = "my_module"

cfg.BindEnvAndSetDefault(join(myModuleNS, "enabled"), false)
cfg.BindEnvAndSetDefault(join(myModuleNS, "option1"), "default")
```

Access in module:
```go
enabled := cfg.GetBool("my_module.enabled")
```

## Build Tags

eBPF modules require appropriate build tags:

```go
//go:build linux && bpf
```

This ensures the module only compiles on Linux with eBPF support.

## Examples

### Simple eBPF Module

See `tcp_queue_tracer.go`, `oom_kill.go`, `seccomp_tracer.go`

### Complex Module with Multiple Endpoints

See `gpu.go` for a module with multiple endpoints and complex state management

### Network Monitoring

See `network_tracer.go` for large-scale eBPF-based network monitoring

## Testing

Test module startup directly with fake dependencies where possible:
- Factory and loader tests verify prerequisite failures and startup isolation without loading eBPF.
- Keep connection/authentication tests independent of BPF construction so they can run natively. Exercise the production client against local TLS with valid and invalid credentials; checking that credentials exist does not prove they are sent.
- Test failed endpoint registration through the loader, not just the router helper: endpoints must be removed, the failed module closed, and other modules allowed to start.
- DI storage-security checks apply equally to automatic and explicit enablement. Keep root-owned state outside the `dd-agent`-owned installation/run tree; only failure reporting depends on enablement mode.
- For lazily initialized modules, distinguish startup preflight from successful probe loading: a small capability check cannot guarantee full-sized allocations or verifier acceptance. Keep shutdown safe before first use and after failed initialization; test that idle startup never calls expensive factories.
- Probe tests verify eBPF functionality on supported Linux/KMT targets
- Integration tests verify end-to-end agent check communication
- Module registration is tested via system-probe startup tests

## Best Practices

1. **Error Handling**: Always wrap errors with context
   ```go
   return nil, fmt.Errorf("failed to initialize: %w", err)
   ```

2. **Atomic Counters**: Use `atomic` package for thread-safe stats
   ```go
   lastCheck atomic.Int64
   lastCheck.Store(time.Now().Unix())
   ```

3. **Resource Cleanup**: Implement Close() for proper shutdown
   ```go
   func (m *myModule) Close() {
       m.tracer.Close()
   }
   ```

4. **Health Tracking**: Track last check time and error counts
   ```go
   m.lastCheck.Store(time.Now().Unix())
   ```

5. **JSON Responses**: Use standard utilities for consistency
   ```go
   utils.WriteAsJSON(w, data, utils.CompactOutput)
   ```

6. **Build Tags**: Ensure proper platform targeting
   ```go
   //go:build linux && bpf
   ```

## Module Lifecycle

1. **Init Time**: `init()` calls `registerModule()`
2. **Startup**: System-probe calls factory `Fn` if module is enabled
3. **Registration**: Module's `Register()` sets up HTTP routes
4. **Runtime**: Agent makes HTTP requests to module endpoints
5. **Shutdown**: Module's `Close()` cleans up resources. Constructors must also clean up partial initialization before returning an error.

## Debugging

- Check module stats: `curl http://localhost:3333/debug/stats`
- View module status: Check system-probe logs for module initialization
- Test endpoint: `curl http://localhost:3333/modules/{module_name}/check`
