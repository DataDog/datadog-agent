# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https:#www.datadoghq.com/).
# Copyright 2016-present Datadog, Inc.
require "./lib/ostools.rb"

flavor = ENV['AGENT_FLAVOR']

if flavor.nil? || flavor == 'base'
  name 'installer'
  package_name 'datadog-installer'
else
  name "installer-#{flavor}"
  package_name "datadog-#{flavor}-installer"
end
license "Apache-2.0"
license_file "../LICENSE"

third_party_licenses "../LICENSE-3rdparty.csv"

homepage 'http://www.datadoghq.com'

INSTALL_DIR = ENV['INSTALL_DIR'] || raise('INSTALL_DIR must be set in tasks/omnibus.py')
install_dir INSTALL_DIR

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

if windows_target?
  maintainer 'Datadog Inc.'
else
  maintainer 'Datadog Packages <package@datadoghq.com>'
end

# build_version is computed by an invoke command/function.
# We can't call it directly from there, we pass it through the environment instead.
build_version ENV['PACKAGE_VERSION']

build_iteration 1

description 'Datadog Installer
 The Datadog Installer is a lightweight process that installs and updates the Datadog Agent
 and Tracers.

 See http://www.datadoghq.com/ for more information
'

dependency 'installer'

# ------------------------------------
# Generic package information
# ------------------------------------

package :deb do
  skip_packager true
end

package :rpm do
  skip_packager true
end

package :msi do
  skip_packager true
end

package :xz do
  compression_threads COMPRESSION_THREADS
  compression_level COMPRESSION_LEVEL
end

exclude '\.git*'
exclude 'bundler\/git'

if windows_target?
  BINARIES = [
    "#{install_dir}\\datadog-installer.exe"
  ]
  BINARIES.each do |bin|
    windows_symbol_stripping_file bin
    if ENV['SIGN_WINDOWS_DD_WCS']
      sign_file bin
    end
  end
end

if linux_target? or windows_target?
  # the stripper will drop the symbols in a `.debug` folder in the installdir
  # we want to make sure that directory is not in the main build, while present
  # in the debug package.
  strip_build true
  debug_path ".debug"  # the strip symbols will be in here
end
