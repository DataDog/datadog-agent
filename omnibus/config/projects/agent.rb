# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https:#www.datadoghq.com/).
# Copyright 2016-present Datadog, Inc.
require "./lib/ostools.rb"
require "./lib/project_helpers.rb"
require "./lib/omnibus/packagers/tarball.rb"
flavor = ENV['AGENT_FLAVOR']
output_config_dir = ENV["OUTPUT_CONFIG_DIR"]

if flavor.nil? || flavor == 'base'
  name 'agent'
  package_name 'datadog-agent'
else
  name "agent-#{flavor}"
  package_name "datadog-#{flavor}-agent"
end
license "Apache-2.0"
license_file "../LICENSE"

third_party_licenses "../LICENSE-3rdparty.csv"

homepage 'http://www.datadoghq.com'

if ENV.has_key?("OMNIBUS_WORKERS_OVERRIDE")
  COMPRESSION_THREADS = ENV["OMNIBUS_WORKERS_OVERRIDE"].to_i
else
  COMPRESSION_THREADS = 1
end

# We want an higher compression level on deploy pipelines.
if ENV.has_key?("DEPLOY_AGENT") && ENV["DEPLOY_AGENT"] == "true"
  COMPRESSION_LEVEL = 9
else
  COMPRESSION_LEVEL = 5
end

BUILD_OCIRU = Omnibus::Config.host_distribution == "ociru"

if ENV.has_key?("OMNIBUS_GIT_CACHE_DIR") && !BUILD_OCIRU
  Omnibus::Config.use_git_caching true
  Omnibus::Config.git_cache_dir ENV["OMNIBUS_GIT_CACHE_DIR"]
end

INSTALL_DIR = ENV["INSTALL_DIR"] || raise('INSTALL_DIR must be set in tasks/omnibus.py')

if windows_target?
  PYTHON_3_EMBEDDED_DIR = format('%s/embedded3', INSTALL_DIR)
end

install_dir INSTALL_DIR

if windows_target?
  python_3_embedded PYTHON_3_EMBEDDED_DIR
  maintainer 'Datadog Inc.' # Windows doesn't want our e-mail address :(
else
  if redhat_target? || suse_target?
    maintainer 'Datadog, Inc <package@datadoghq.com>'

    # NOTE: with script dependencies, we only care about preinst/postinst/posttrans,
    # because these would be used in a kickstart during package installation phase.
    # All of the packages that we depend on in prerm/postrm scripts always have to be
    # installed on all distros that we support, so we don't have to depend on them
    # explicitly.

    # postinst and posttrans scripts use a subset of preinst script deps, so we don't
    # have to list them, because they'll already be there because of preinst
    runtime_script_dependency :pre, "coreutils"
    runtime_script_dependency :pre, "findutils"
    runtime_script_dependency :pre, "grep"
    if redhat_target?
      runtime_script_dependency :pre, "glibc-common"
      runtime_script_dependency :pre, "shadow-utils"
      conflict "glibc-common < 2.17"
    else
      runtime_script_dependency :pre, "glibc"
      runtime_script_dependency :pre, "shadow"
    end
  else
    maintainer 'Datadog Packages <package@datadoghq.com>'
  end

  if debian_target?
    runtime_recommended_dependency 'datadog-signing-keys (>= 1:1.4.0)'
  end

  if osx_target?
    if ENV['SIGN_MAC'] == 'true'
      code_signing_identity 'Developer ID Application: Datadog, Inc. (JKFCB4CN7C)'
      entitlements_file "#{files_path}/macos/Entitlements.plist"
    end
  else
    conflict 'datadog-iot-agent'
  end
end

do_build = false
do_package = false

if ENV["OMNIBUS_PACKAGE_ARTIFACT_DIR"] or do_repackage?
  do_package = true
  skip_healthcheck true
else
  do_build = true
  if ENV["OMNIBUS_FORCE_PACKAGES"]
    do_package = true
  end
end

# For now we build and package in the same stage for heroku
if heroku_target?
  do_build = true
  do_package = true
end

# build_version is computed by an invoke command/function.
# We can't call it directly from there, we pass it through the environment instead.
build_version ENV['PACKAGE_VERSION']

build_iteration 1

description 'Datadog Monitoring Agent
 The Datadog Monitoring Agent is a lightweight process that monitors system
 processes and services, and sends information back to your Datadog account.

 This package installs and runs the advanced Agent daemon, which queues and
 forwards metrics from your applications as well as system services.

 See http://www.datadoghq.com/ for more information
'

# ------------------------------------
# Generic package information
# ------------------------------------

# .deb specific flags
package :deb do
  skip_packager !do_package
  vendor 'Datadog <package@datadoghq.com>'
  epoch 1
  license 'Apache License Version 2.0'
  section 'utils'
  priority 'extra'
  compression_threads COMPRESSION_THREADS
  compression_level COMPRESSION_LEVEL
  compression_algo "xz"
  if ENV.has_key?('DEB_SIGNING_PASSPHRASE') and not ENV['DEB_SIGNING_PASSPHRASE'].empty?
    signing_passphrase "#{ENV['DEB_SIGNING_PASSPHRASE']}"
    if ENV.has_key?('DEB_GPG_KEY_NAME') and not ENV['DEB_GPG_KEY_NAME'].empty?
      gpg_key_name "#{ENV['DEB_GPG_KEY_NAME']}"
    end
  end
end

# .rpm specific flags
package :rpm do
  skip_packager !do_package
  vendor 'Datadog <package@datadoghq.com>'
  epoch 1
  dist_tag ''
  license 'Apache License Version 2.0'
  category 'System Environment/Daemons'
  priority 'extra'
  compression_threads COMPRESSION_THREADS
  compression_level COMPRESSION_LEVEL
  compression_algo "xz"
  if ENV.has_key?('RPM_SIGNING_PASSPHRASE') and not ENV['RPM_SIGNING_PASSPHRASE'].empty?
    signing_passphrase "#{ENV['RPM_SIGNING_PASSPHRASE']}"
    if ENV.has_key?('RPM_GPG_KEY_NAME') and not ENV['RPM_GPG_KEY_NAME'].empty?
      gpg_key_name "#{ENV['RPM_GPG_KEY_NAME']}"
    end
  end
end

# OSX .pkg specific flags
package :pkg do
  skip_packager BUILD_OCIRU
  identifier 'com.datadoghq.agent'
  # This defines where the package will be installed in the target system
  install_location "/opt/datadog-agent"
  if ENV['SIGN_MAC'] == 'true'
    signing_identity 'Developer ID Installer: Datadog, Inc. (JKFCB4CN7C)'
  end
end
compress :dmg do
  window_bounds '200, 200, 584, 632'

  pkg_position '10, 10'
end

# Windows .zip specific flags
package :zip do
  # noinspection RubyLiteralArrayInspection
  extra_package_dirs [
    "#{Omnibus::Config.source_dir()}\\cf-root"
  ]
end

package :msi do
  skip_packager true
end

package :xz do
  skip_packager (!do_build && !BUILD_OCIRU) || heroku_target? || (ENV["SKIP_PKG_COMPRESSION"] == "true")
  compression_threads COMPRESSION_THREADS
  compression_level COMPRESSION_LEVEL
end

# Uncompressed tar for faster local builds (skip the slow XZ compression)
package :tarball do
  skip_packager !(ENV["SKIP_PKG_COMPRESSION"] == "true")
end

# ------------------------------------
# Dependencies
# ------------------------------------

if do_build
  # Datadog agent
  dependency 'datadog-agent'

  # this dependency puts few files out of the omnibus install dir and move them
  # in the final destination. This way such files will be listed in the packages
  # manifest and owned by the package manager. This is the only point in the build
  # process where we operate outside the omnibus install dir, thus the need of
  # the `extra_package_file` directive.
  # This must be the last dependency in the project.
  dependency 'datadog-agent-finalize'
  # Special csae for heroku which does build & packaging in a single step
  if do_package
    dependency "init-scripts-agent"
  end
elsif do_package
  dependency "init-scripts-agent"
  dependency 'datadog-agent-installer-symlinks'
  if do_repackage?
    dependency "existing-agent-package"
    dependency "datadog-agent"
  else
    dependency "package-artifact"
  end
end

# version manifest is based on the built softwares.
# When packaging, we only build 2, which causes very incomplete manifests
# to be generated. However, we build correct ones during the build stage, which
# gets extracted in the correct location in the "package-artifacts" recipe.
# By disabling manifest generation during packaging jobs, we ensure the manifest we
# will package is the correct one
disable_version_manifest do_package


if linux_target?
  extra_package_file "#{output_config_dir}/etc/datadog-agent/"
  extra_package_file '/usr/bin/dd-agent'
  extra_package_file '/var/log/datadog/'
  extra_package_file "#{install_dir}/.install_root"
end

# all flavors use the same package scripts
if linux_target?
  if do_package
    if debian_target?
      package_scripts_path "#{Omnibus::Config.project_root}/package-scripts/agent-deb"
    else
      package_scripts_path "#{Omnibus::Config.project_root}/package-scripts/agent-rpm"
    end
  end
elsif osx_target?
    package_scripts_path "#{Omnibus::Config.project_root}/package-scripts/agent-dmg"
end

resources_path "#{Omnibus::Config.project_root}/resources/agent"

exclude '\.git*'
exclude 'bundler\/git'

# Exclude headers that are not needed in the final package
exclude "embedded/include/systemd"

if windows_target?
  FORBIDDEN_SYMBOLS = [
    "github.com/golang/glog"
  ]

  raise_if_forbidden_symbol_found = Proc.new { |symbols|
    FORBIDDEN_SYMBOLS.each do |fs|
      count = symbols.scan(fs).count()
      if count > 0
        raise ForbiddenSymbolsFoundError.new("#{fs} should not be present in the Agent binary but #{count} was found")
      end
    end
  }

  GO_BINARIES = [
    "#{install_dir}\\bin\\agent\\agent.exe",
    "#{install_dir}\\bin\\agent\\trace-agent.exe",
    "#{install_dir}\\bin\\agent\\process-agent.exe",
    "#{install_dir}\\bin\\agent\\system-probe.exe",
    "#{install_dir}\\bin\\agent\\secret-generic-connector.exe",
    "#{install_dir}\\bin\\agent\\ddtray.exe",
    "#{install_dir}\\datadog-installer.exe"
  ]

  if not fips_mode?
    # TODO(ACTP-XXX): PAR is not enabled in Gov yet
    GO_BINARIES << "#{install_dir}\\bin\\agent\\privateactionrunner.exe"
  end

  if ENV['WINDOWS_DDPROCMON_DRIVER'] and not ENV['WINDOWS_DDPROCMON_DRIVER'].empty?
    GO_BINARIES << "#{install_dir}\\bin\\agent\\security-agent.exe"
  end

  raise_if_fips_symbol_not_found = Proc.new { |symbols|
    count = symbols.scan("github.com/microsoft/go-crypto-winnative").count()
    if count == 0
      raise FIPSSymbolsNotFound.new("Expected to find symbol 'github.com/microsoft/go-crypto-winnative' but no symbol was found.")
    end
  }

  GO_BINARIES.each do |bin|
    # Check the exported symbols from the binary
    inspect_binary(bin, &raise_if_forbidden_symbol_found)

    if fips_mode?
      # Check that CNG symbols are present
      inspect_binary(bin, &raise_if_fips_symbol_not_found)
    end

    # strip the binary of debug symbols
    windows_symbol_stripping_file bin
  end

  # We need to strip the debug symbols from the rtloader files and from the compile policy binary
  windows_symbol_stripping_file "#{install_dir}\\bin\\agent\\libdatadog-agent-three.dll"
  windows_symbol_stripping_file "#{install_dir}\\bin\\agent\\dd-compile-policy.exe"

  # Rust binaries (not in GO_BINARIES — no Go symbol inspection needed)
  windows_symbol_stripping_file "#{install_dir}\\bin\\agent\\dd-procmgrd.exe"
  windows_symbol_stripping_file "#{install_dir}\\bin\\agent\\dd-procmgr.exe"
  windows_symbol_stripping_file "#{install_dir}\\bin\\agent\\agent-data-plane.exe"

  if not fips_mode?
    # TODO(ACTP-XXX): PAR is not enabled in Gov yet
    windows_symbol_stripping_file "#{install_dir}\\bin\\agent\\par-control.exe"
  end

  # Strip openssl binaries
  windows_symbol_stripping_file "#{install_dir}\\embedded3\\DLLs\\libcrypto-3-x64.dll"
  windows_symbol_stripping_file "#{install_dir}\\embedded3\\DLLs\\libssl-3-x64.dll"
  windows_symbol_stripping_file "#{install_dir}\\embedded3\\bin\\openssl.exe"
  if fips_mode?
    windows_symbol_stripping_file "#{install_dir}\\embedded3\\bin\\libcrypto-3-x64.dll"
    windows_symbol_stripping_file "#{install_dir}\\embedded3\\bin\\libssl-3-x64.dll"
    windows_symbol_stripping_file "#{install_dir}\\embedded3\\lib\\engines-3\\capi.dll"
    windows_symbol_stripping_file "#{install_dir}\\embedded3\\lib\\engines-3\\loader_attic.dll"
    windows_symbol_stripping_file "#{install_dir}\\embedded3\\lib\\engines-3\\padlock.dll"
    windows_symbol_stripping_file "#{install_dir}\\embedded3\\lib\\ossl-modules\\fips.dll"
    windows_symbol_stripping_file "#{install_dir}\\embedded3\\lib\\ossl-modules\\legacy.dll"
  end

  if windows_signing_enabled?
    # Sign additional binaries from here.
    # We can't request signing from the respective components/software definitions
    # for now since the binaries may be restored from cache, which would
    # shortcut the associated build directives, which would not schedule the files
    # for signing.
    PYTHON_BINARIES = [
      "#{python_3_embedded}\\python.exe",
      "#{python_3_embedded}\\pythonw.exe",
      "#{python_3_embedded}\\python3.dll",
      "#{python_3_embedded}\\python313.dll",
    ]
    OPENSSL_BINARIES = [
      "#{python_3_embedded}\\DLLs\\libcrypto-3-x64.dll",
      "#{python_3_embedded}\\DLLs\\libssl-3-x64.dll",
      "#{python_3_embedded}\\bin\\openssl.exe",
    ] + (fips_mode? ? [
      "#{python_3_embedded}\\bin\\libcrypto-3-x64.dll",
      "#{python_3_embedded}\\bin\\libssl-3-x64.dll",
      "#{python_3_embedded}\\lib\\engines-3\\capi.dll",
      "#{python_3_embedded}\\lib\\engines-3\\loader_attic.dll",
      "#{python_3_embedded}\\lib\\engines-3\\padlock.dll",
      "#{python_3_embedded}\\lib\\ossl-modules\\fips.dll",
      "#{python_3_embedded}\\lib\\ossl-modules\\legacy.dll",
    ] : [])

    BINARIES_TO_SIGN = GO_BINARIES + PYTHON_BINARIES + OPENSSL_BINARIES + [
      "#{install_dir}\\bin\\agent\\libdatadog-agent-three.dll",
      "#{install_dir}\\bin\\agent\\dd-compile-policy.exe",
      "#{install_dir}\\bin\\agent\\dd-procmgrd.exe",
      "#{install_dir}\\bin\\agent\\dd-procmgr.exe",
      "#{install_dir}\\bin\\agent\\agent-data-plane.exe",
    ] + (fips_mode? ? [] : ["#{install_dir}\\bin\\agent\\par-control.exe"])

    BINARIES_TO_SIGN.each do |bin|
      sign_file bin
    end
  end

end

if linux_target? or windows_target?
  # the stripper will drop the symbols in a `.debug` folder in the installdir
  # we want to make sure that directory is not in the main build, while present
  # in the debug package.
  strip_build windows_target? || do_build
  debug_path ".debug"  # the strip symbols will be in here
end

if linux_target?
  # Strip runs before packaging, so restore final perms after strip.
  chmod_before_packaging "#{install_dir}/embedded/bin/dd-compile-policy", 0555
  chmod_before_packaging "#{install_dir}/embedded/bin/secret-generic-connector", 0500
end
