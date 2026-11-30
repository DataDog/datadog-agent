# How to build standalone agent binaries

-----

## Building agent binaries

The Core Agent is built using the `dda inv agent.build` command.

```
dda inv agent.build --build-exclude=systemd
```

Running this command will:

- Discard any changes done in `bin/agent/dist`.
- Build the Agent and write the binary to `bin/agent/agent`, with a `.exe` extension on Windows.
- Copy files from <<<repo("dev/dist/README.md", "`dev/dist`")>>> to `bin/agent/dist`.

/// note | Caveat
If you built an older version of the Agent and are encountering the error `make: *** No targets specified and no makefile found`, remove the `rtloader/CMakeCache.txt` file.
///

/// info | Other Agent binaries

Other agent binaries are built using `dda inv <target>.build` commands. Some examples are:

```
dda inv dogstatsd.build
dda inv otel-agent.build
dda inv system-probe.build
dda inv trace-agent.build
```

Building `system-probe` for Linux via Invoke requires `readelf` and an `objcopy` that supports the target architecture. For cross-builds, set `OBJCOPY` to a suitable executable if the tool is not discovered on `PATH`.

You can find the full list of buildable agent-related binaries [here](../../reference/builds/components.md#agent-binaries).
///

### Including or excluding Agent features

Different features of the Agent can be included / excluded at build time, by leveraging [Go build constraints](https://pkg.go.dev/cmd/go#hdr-Build_constraints). This can be done by passing the `--build-include` or `--build-exclude` flags to the build commands. A (non-exhaustive) list of available features can be found [here](../../reference/builds/components.md#agent-features).

The set of features enabled by default (i.e. with no flag) depends on the build context: which binary you are trying to build, which flavor of the agent, which platform you are building on etc.

/// info
If you want to replicate the same configuration of the Agent as the one distributed in system packages, you need to use this default set of features - so **no flag needs to be passed**.
///

/// details | Determining the default set of features
    open: False
    type: tip

The default set of features is determined by <<<repo("tasks/build_tags.py", "the `get_default_build_tags` method", match="^def get_default_build_tags")>>>.

There is a command you can use to print out the default build tags for your build context:
```bash
dda inv print-default-build-tags
```

You can give more info about your build context using the `-b`, `-f` and `-p` flags:
```bash
dda inv print-default-build-tags -b otel-agent -p windows
> otlp,zlib
dda inv print-default-build-tags -f fips
> bundle_installer,datadog.no_waf,ec2,fargateprocess,goexperiment.systemcrypto,grpcnotrace,jmx,kubeapiserver,kubelet,kvstore,ncm,oracle,otlp,python,requirefips,trivy_no_javadb,zlib
```
Run `dda inv print-default-build-tags --help` for more details.
///

/// example
To include the `zlib`, `kvstore` and `python` features:
```bash
dda inv <target>.build --build-include=zlib,kvstore,python
```

To exclude some features that would otherwise be enabled:
```bash
dda inv <target>.build --build-exclude=systemd,python
```
///

## Running agents

You can run the Core Agent directly in the foreground with the following command.

```
./bin/agent/agent run -c bin/agent/dist/datadog.yaml
```

/// note
The file `bin/agent/dist/datadog.yaml` is copied from `dev/dist/datadog.yaml` by `dda inv agent.build` and must contain a valid API key. If this did not already exist, you can create a file at any path and reference that with the `-c` flag instead.
///

