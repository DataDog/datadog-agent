require './lib/ostools.rb'

# Check that the build tags had an actual effect:
# the build tags added by fips mode (https://github.com/DataDog/datadog-agent/blob/7.75.1/tasks/build_tags.py#L140)
# only have the desired effect with the microsoft go compiler
# and may be silently ignored by other compilers.
# As a consequence the build succeeding isn't enough of a guarantee,
# we need to check the symbols for a proof that openSSL is used.
# (in practice, the default compiler fails compilation on Linux since at least 1.24 when it was made FIPS-aware)
def fips_check_binary_for_expected_symbol(path)
  fips_check_binary_build_tags(path)

  if linux_target?
    symbol = "vendor/github.com/microsoft/go-crypto-openssl/openssl"
  elsif windows_target?
    # This is currently deadcode, see omnibus/config/projects/agent.rb
    symbol = "github.com/microsoft/go-crypto-winnative"
  else
    raise "Unsupported OS for FIPS"
  end

  inspector = Proc.new{ |symbols|
    count = symbols.scan(symbol).count
    if count > 0
      log.info(log_key) { "Symbol '#{symbol}' found #{count} times in binary '#{path}'." }
    else
      raise FIPSSymbolsNotFound.new("Expected to find '#{symbol}' symbol in '#{path}' but did not")
    end
  }
  GoSymbolsInspector.new(omnibazel_flags, path, &inspector).inspect()
end

def fips_check_binary_build_tags(path)
  expected = ["goexperiment.systemcrypto"]
  expected << "requirefips" if linux_target?

  build_info = shellout!("bazel run #{omnibazel_flags} @rules_go//go -- version -m #{path}").stdout
  tags = build_info[/^\s+build\s+-tags=(\S+)/, 1].to_s.split(",")
  missing = expected - tags
  unless missing.empty?
    raise FIPSSymbolsNotFound.new("Expected '#{path}' to be built with tags #{missing.join(", ")}, but its tags are: #{tags.join(",")}")
  end
  log.info(log_key) { "Binary '#{path}' was built with tags #{expected.join(", ")}." }
end
