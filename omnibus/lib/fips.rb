require './lib/ostools.rb'

# Check that the FIPS flavor had an actual effect: the //bazel/platforms:*_fips
# platforms select the fips140 Go SDK, which links upstream Go's FIPS 140-3
# module (https://go.dev/doc/security/fips140) into the binary. Verify it is
# really in there.
def fips_check_binary_for_expected_symbol(path)
  fips_check_binary_build_tags(path)

  # The versioned snapshot packages (crypto/internal/fips140/v<version>) are only
  # linked by a GOFIPS140 build; plain builds route through the unversioned
  # in-tree crypto/internal/fips140 packages, so they prove nothing.
  symbol = "crypto/internal/fips140/v"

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
  # Our stable FIPS flavor tag; the toolchain's own tags are version-suffixed
  # (fips140v1.0, fips140v1.26, ...) and move with the toolchain.
  expected = ["fips140"]

  build_info = shellout!("bazel run #{omnibazel_flags} @rules_go//go -- version -m #{path}").stdout
  tags = build_info[/^\s+build\s+-tags=(\S+)/, 1].to_s.split(",")
  missing = expected - tags
  unless missing.empty?
    raise FIPSSymbolsNotFound.new("Expected '#{path}' to be built with tags #{missing.join(", ")}, but its tags are: #{tags.join(",")}")
  end

  # GOFIPS140 records the resolved snapshot (e.g. v1.0.0-c2097c7c); only the go
  # command stamps it, not rules_go, so it is informational here.
  if (gofips = build_info[/^\s+build\s+GOFIPS140=(\S+)/, 1])
    unless gofips.match?(/\Av\d/)
      raise FIPSSymbolsNotFound.new("Expected '#{path}' to record a resolved GOFIPS140 snapshot (v-prefixed), got '#{gofips}'")
    end
    log.info(log_key) { "Binary '#{path}' records GOFIPS140=#{gofips}." }
  end
  log.info(log_key) { "Binary '#{path}' was built with tags #{expected.join(", ")}." }
end
