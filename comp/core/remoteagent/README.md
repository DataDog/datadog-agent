# Remote Agent Component

The `remoteagent` component provides infrastructure for exposing any Agent process data to the Core Agent. Every Remote Agent advertises itself at startup to the Core Agent, sharing its gRPC endpoint and the services it provides. The Core Agent can then use the gRPC endpoint to call the Remote Agent services.

## Supported Services

The Remote Agent currently supports these services:

- **StatusProvider**: provides status details printed by the `agent status` command
- **FlareProvider**: provides flare files inserted in the flare archive  
- **TelemetryProvider**: provides telemetry data aggregated to the Core Agent telemetry component
- **RemoteCommandProvider**: lists diagnostic commands and streams their output and exit status
- **HealthPlatformProvider**: provides complete snapshots of active health issues when explicitly enabled

More services will be added in the future. Feel free to reach out to us (Agent-runtimes team) if you need any specific service.

## Quick Start

The easiest way to expose your Agent data to the Core Agent is to copy and customize the provided templates:

1. **Copy the templates** to your new component location:
   ```bash
   # Copy the fx module template
   cp -r comp/core/remoteagent/fx-template comp/core/remoteagent/fx-<your-agent-name>
   
   # Copy the implementation template  
   cp -r comp/core/remoteagent/impl-template comp/core/remoteagent/impl-<your-agent-name>
   ```

2. **Update import paths** in the copied `fx.go` and `remoteagent.go` files to match your new component location

3. **Customize the implementation** in your copied `impl-<your-agent-name>/remoteagent.go`:
   - Add your gRPC service registrations in the `NewComponent` function
   - Implement your business logic in the `remoteagentImpl` struct
   - Add any additional dependencies to the `Requires` struct

4. **Wire it up** using the fx module in your Agent's main function

## Example

Here's how to register Remote Agent services:

```go
// NewComponent creates a new remoteagent component
func NewComponent(reqs Requires) (Provides, error) {
   remoteAgentServer, err := helper.NewUnimplementedRemoteAgentServer(...)
   // ...

   // Register your services:
   pbcore.RegisterStatusProviderServer(remoteAgentServer.GetGRPCServer(), remoteagentImpl)

   // Optionally register a health snapshot callback before Start.
   if err := remoteAgentServer.RegisterHealthPlatformProvider(remoteagentImpl.healthSnapshot); err != nil {
      return Provides{}, err
   }

   remoteAgentServer.Start()
   // ...
}


// Then implement the service methods:
func (r *remoteagentImpl) GetStatusDetails(_ context.Context, req *pbcore.GetStatusDetailsRequest) (*pbcore.GetStatusDetailsResponse, error) {
	log.Printf("Got request for status details: %v", req)

	// Implement your business logic here

	return &pbcore.GetStatusDetailsResponse{
      // ...
   }, nil
}
```

## Health snapshots

`RegisterHealthPlatformProvider` accepts a callback with this signature, using the shared payload type from `github.com/DataDog/agent-payload/v5/healthplatform`:

```go
func(ctx context.Context) ([]*healthplatform.Issue, error)
```

Register it in the constructor before calling `Start()`. The helper advertises `datadog.remoteagent.health.v1.HealthPlatformProvider` through the existing gRPC service discovery, using the same listener, TLS, authentication, and session metadata as the other services. A nil callback, duplicate registration, or registration after `Start()` returns an error.

Every successful call must return the producer's **full current snapshot of active issues**, not a delta. The helper preserves each complete `Issue`, including its ID, name, type, severity, tags, remediation, and structured data. An empty slice or `nil, nil` means the producer successfully collected a snapshot with no active issues. Return an error when collection fails; the RPC then fails without publishing a successful empty or partial snapshot. The callback receives the RPC context and must honor cancellation and deadlines.

Callbacks may run concurrently. The helper passes returned issues directly to gRPC without cloning them, so the returned slice, each issue, and all nested data must remain immutable after the callback returns. A producer with mutable state must create an independent snapshot under its own synchronization, including deep copies of nested messages, slices, and maps. Returning a shared immutable snapshot is also safe.

Health is opt-in. Without registration, the service is absent from the advertised capabilities and `GetHealthIssues` returns gRPC `Unimplemented`. Add health registration only when the process has an authoritative health producer.

## Helper Package Features

The `helper` package handles the complex parts of remote Agent setup:

- **TLS Configuration**: Automatic TLS setup using the IPC component
- **Authentication**: Token-based authentication with the Core Agent
- **Registration**: Automatic registration and periodic refresh with the Core Agent  
- **Session Management**: Session ID handling for proper Agent identification
- **Lifecycle**: Proper startup/shutdown hooks and gRPC server management

## Important Notes

- **Service Registration**: Register every gRPC service in the constructor before explicitly calling `Start()`. `Start()` captures the registered services and begins serving immediately; lifecycle callbacks must not add services.
