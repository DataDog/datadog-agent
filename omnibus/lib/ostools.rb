# ------------------------------------
# OS-detection helper functions
# ------------------------------------
def linux_target?()
    return %w(rhel debian fedora suse gentoo slackware arch exherbo).include? ohai['platform_family']
end

def redhat_target?()
    if not Omnibus::Config.host_distribution().nil?
      return %w(rhel fedora ociru).include? Omnibus::Config.host_distribution()
    end
    return %w(rhel fedora).include? ohai['platform_family']
end

def suse_target?()
    if not Omnibus::Config.host_distribution().nil?
      return Omnibus::Config.host_distribution() == 'suse'
    end
    return %w(suse).include? ohai['platform_family']
end

def debian_target?()
    if not Omnibus::Config.host_distribution().nil?
      return Omnibus::Config.host_distribution() == 'debian'
    end
    return ohai['platform_family'] == 'debian'
end

def osx_target?()
    return ohai['platform_family'] == 'mac_os_x'
end

def windows_target?()
    return ohai['platform_family'] == 'windows'
end

def arm_target?()
    return ohai["kernel"]["machine"].start_with?("aarch", "arm")
end

def heroku_target?()
    return ENV['AGENT_FLAVOR'] == 'heroku'
end

def os
    case RUBY_PLATFORM
    when /linux/
      'linux'
    when /darwin/
      'mac_os'
    when /x64-mingw32/
      'windows'
    else
      raise 'Unsupported OS'
    end
end

def fips_mode?()
  return ENV['AGENT_FLAVOR'] == "fips" && (linux_target? || windows_target?)
end

# Pin Omnibus build flags (flavor/FIPS platform, install_dir, host_distribution, Linux BTFs,
# coverage, release) consistently across Bazel invocations so the analysis cache stays warm.
# 💡 Mirrors `_insert_omnibazel_flags` in tasks/libs/build/bazel.py.
def omnibazel_flags()
  flags = []
  if fips_mode?
    flags << "--platforms=//bazel/platforms:#{os}_#{arm_target? ? 'arm64' : 'x86_64'}_fips"
  elsif ENV['AGENT_FLAVOR']
    flags << "--//packages/agent:flavor=#{ENV['AGENT_FLAVOR']}"
  end
  # In macos, omnibus install_dir is the build location, which is different from the expected install location
  flags << (osx_target? ? "--//:install_dir=/opt/datadog-agent" : "--//:install_dir=#{install_dir}")
  host_distribution = Omnibus::Config.host_distribution()
  flags << "--//packages/agent:host_distribution=#{host_distribution}" unless host_distribution.nil? || host_distribution.empty?
  if linux_target? && !heroku_target? && !ENV.fetch('SYSTEM_PROBE_BIN', '').empty?
    flags << "--//bazel/rules/ebpf:package_minimized_btfs=true"
  end
  flags << "--config=e2e-coverage" if ENV['E2E_COVERAGE_PIPELINE'] == 'true'
  # Only stamp release metadata (Go VCS build info, release compression) on deploy pipelines so PR builds stay cache-friendly.
  if ENV['DEPLOY_AGENT'] == 'true' || !ENV.fetch('DDR_WORKFLOW_ID', '').empty?
    flags << '--config=release'
  end
  flags.join(' ')
end
