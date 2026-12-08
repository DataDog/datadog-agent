"""Platform transition rule building a target under a Linux FIPS platform."""

def _linux_fips_transition_impl(_settings, attr):
    return {"//command_line_option:platforms": str(attr.platform)}

_linux_fips_transition = transition(
    implementation = _linux_fips_transition_impl,
    inputs = [],
    outputs = ["//command_line_option:platforms"],
)

def _linux_fips_binary_impl(ctx):
    src = ctx.attr.src[0]
    return [DefaultInfo(files = src[DefaultInfo].files)]

linux_fips_binary = rule(
    implementation = _linux_fips_binary_impl,
    attrs = {
        "platform": attr.label(
            mandatory = True,
            providers = [platform_common.PlatformInfo],
        ),
        "src": attr.label(
            cfg = _linux_fips_transition,
            mandatory = True,
        ),
    },
)
