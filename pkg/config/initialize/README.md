# Explicit configuration initialization (draft)

This package applies schema defaults, proxy environment settings, and resolved
secrets to configuration supplied by the caller. It has no dependency on the
`pkg/config/setup` package or its Agent/system-probe singletons. Schema-only
`setup/generatedsettings` is a separate module and contains no global accessors.

The legacy setup entry points delegate here to preserve existing callers and
initialization order. The OTel flare bootstrap uses the explicit proxy and secret
APIs directly.

This is the first separation step, before extending depguard to `cmd/`.
`LoadDatadog` is deliberately still in setup: besides its explicit config argument,
it reads the system-probe singleton internally. `InitConfig` also registers legacy
process-wide override callbacks. Those dependencies need explicit APIs before
moving those entry points. `InitConfigObjects` remains part of the global API.
