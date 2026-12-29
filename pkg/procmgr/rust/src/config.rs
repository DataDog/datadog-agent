// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use crate::config_gate::{ConditionConfigFile, HostOs};
use crate::platform;
use crate::spawn::{RequestedIdentity, translate};
use anyhow::{Context, Result};
use log::{debug, info, warn};
use serde::Deserialize;
use std::collections::{HashMap, HashSet};
use std::fmt;
use std::io::{self, ErrorKind};
use std::path::{Path, PathBuf};
use std::time::Duration;

pub struct ProcessDefinition {
    pub name: String,
    pub config: ProcessConfig,
}

/// A `processes.d` file that could not be turned into a `ProcessConfig`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct InvalidConfigEntry {
    pub name: String,
    pub path: PathBuf,
    pub error: String,
}

const CONFIG_ERROR_TRUNCATED_SUFFIX: &str = "… (truncated)";

pub const STORED_CONFIG_ERROR_MAX_CHARS: usize = 4096;
pub const LIST_CONFIG_ERROR_MAX_CHARS: usize = 256;

pub fn truncate_config_error(error: &str, max_chars: usize) -> String {
    let mut iter = error.chars();
    let head: String = iter.by_ref().take(max_chars).collect();
    if iter.next().is_none() {
        return head;
    }
    let suffix_len = CONFIG_ERROR_TRUNCATED_SUFFIX.chars().count();
    let keep = max_chars.saturating_sub(suffix_len);
    let trimmed: String = head.chars().take(keep).collect();
    format!("{trimmed}{CONFIG_ERROR_TRUNCATED_SUFFIX}")
}

/// Result of one catalog load: valid process configs plus named parse failures.
#[derive(Default)]
pub struct LoadedCatalog {
    pub processes: Vec<ProcessDefinition>,
    pub invalid: Vec<InvalidConfigEntry>,
}

impl LoadedCatalog {
    pub fn valid(processes: Vec<ProcessDefinition>) -> Self {
        Self {
            processes,
            invalid: Vec::new(),
        }
    }
}

pub trait ConfigLoader: Send + Sync {
    fn load(&self) -> LoadedCatalog;
    /// Loads for a reload. Fails when the catalog could not be read, so a failed read cannot look
    /// like an empty catalog.
    fn try_load(&self) -> Result<LoadedCatalog>;
    fn source(&self) -> &str;
    fn location(&self) -> String;
}

#[cfg(test)]
pub struct StaticConfigLoader(LoadedCatalog);

#[cfg(test)]
impl StaticConfigLoader {
    pub fn new(configs: Vec<ProcessDefinition>) -> Self {
        Self(LoadedCatalog::valid(configs))
    }

    pub fn with_catalog(catalog: LoadedCatalog) -> Self {
        Self(catalog)
    }
}

#[cfg(test)]
impl ConfigLoader for StaticConfigLoader {
    fn load(&self) -> LoadedCatalog {
        LoadedCatalog {
            processes: self
                .0
                .processes
                .iter()
                .map(|pd| ProcessDefinition {
                    name: pd.name.clone(),
                    config: pd.config.clone(),
                })
                .collect(),
            invalid: self.0.invalid.clone(),
        }
    }

    fn try_load(&self) -> Result<LoadedCatalog> {
        Ok(self.load())
    }

    fn source(&self) -> &str {
        "static"
    }

    fn location(&self) -> String {
        "in-memory (test)".to_string()
    }
}

#[cfg(test)]
pub struct MutableConfigLoader {
    catalog: std::sync::RwLock<LoadedCatalog>,
}

#[cfg(test)]
impl MutableConfigLoader {
    pub fn new(configs: Vec<ProcessDefinition>) -> Self {
        Self {
            catalog: std::sync::RwLock::new(LoadedCatalog::valid(configs)),
        }
    }

    pub fn set(&self, configs: Vec<ProcessDefinition>) {
        self.set_catalog(LoadedCatalog::valid(configs));
    }

    pub fn set_catalog(&self, catalog: LoadedCatalog) {
        *self.catalog.write().unwrap() = catalog;
    }
}

#[cfg(test)]
impl ConfigLoader for MutableConfigLoader {
    fn load(&self) -> LoadedCatalog {
        let catalog = self.catalog.read().unwrap();
        LoadedCatalog {
            processes: catalog
                .processes
                .iter()
                .map(|pd| ProcessDefinition {
                    name: pd.name.clone(),
                    config: pd.config.clone(),
                })
                .collect(),
            invalid: catalog.invalid.clone(),
        }
    }

    fn try_load(&self) -> Result<LoadedCatalog> {
        Ok(self.load())
    }

    fn source(&self) -> &str {
        "mutable"
    }

    fn location(&self) -> String {
        "in-memory (mutable test)".to_string()
    }
}

pub struct YamlConfigLoader {
    dir: PathBuf,
}

impl YamlConfigLoader {
    pub fn from_env() -> Self {
        Self { dir: config_dir() }
    }

    /// `transient_is_fatal` makes a transient read error (see [`is_transient_read_error`]) fail
    /// the scan instead of becoming an invalid entry, so a reload keeps the current catalog.
    ///
    /// When `transient_is_fatal` is set, a non-directory or dangling link in the config path or a
    /// parent also fails the scan. A dangling link for one file inside the directory stays an
    /// invalid entry, so one broken link does not block every reload.
    fn scan(&self, transient_is_fatal: bool) -> Result<LoadedCatalog> {
        let owned = self.dir.clone();
        let kind = crate::stop::bounded(&self.dir, move || classify_dir(&owned))
            .and_then(|result| result)
            .with_context(|| format!("cannot check config directory {}", self.dir.display()))?;
        let dir = self.dir.display();
        let problem = match kind {
            DirKind::Dir => None,
            DirKind::Missing => Some(format!("config directory {dir} does not exist")),
            DirKind::NotDir => Some(format!(
                "config path {dir}, or one of its parents, is not a directory"
            )),
            DirKind::DanglingLink => Some(format!(
                "config path {dir}, or one of its parents, is a dangling link"
            )),
        };
        if let Some(problem) = problem {
            if transient_is_fatal && kind != DirKind::Missing {
                anyhow::bail!("{problem}");
            }
            if kind == DirKind::Missing {
                info!("{problem}, no processes to manage");
            } else {
                warn!("{problem}, no processes to manage");
            }
            return Ok(LoadedCatalog::default());
        }

        let entries = read_config_dir(&self.dir)?;
        let catalog = load_configs_from_entries(
            &self.dir,
            entries.into_iter(),
            parse_config,
            transient_is_fatal,
        )?;
        info!(
            "loaded {} process config(s) ({} invalid) from {}",
            catalog.processes.len(),
            catalog.invalid.len(),
            self.dir.display()
        );
        Ok(catalog)
    }
}

impl ConfigLoader for YamlConfigLoader {
    fn source(&self) -> &str {
        "yaml"
    }

    fn location(&self) -> String {
        self.dir.display().to_string()
    }

    fn load(&self) -> LoadedCatalog {
        self.scan(false).unwrap_or_else(|e| {
            if crate::stop::is_stop_refusal(&e) {
                debug!(
                    "stop requested while reading config directory {}",
                    self.dir.display()
                );
            } else {
                warn!("cannot read config directory {}: {e:#}", self.dir.display());
            }
            LoadedCatalog::default()
        })
    }

    fn try_load(&self) -> Result<LoadedCatalog> {
        self.scan(true)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum DirKind {
    Dir,
    NotDir,
    DanglingLink,
    Missing,
}

fn kind_of(meta: &std::fs::Metadata) -> DirKind {
    if meta.is_dir() {
        DirKind::Dir
    } else {
        DirKind::NotDir
    }
}

/// What `dir` is. It is absent only when a resolving directory has no `dir` below it, or the path
/// is relative with nothing in it. Any other failure is an error, so a reload is refused.
fn classify_dir(dir: &Path) -> std::io::Result<DirKind> {
    use std::io::ErrorKind::{NotADirectory, NotFound};
    // A trailing separator or `.` would hide a leaf link from `ancestors`.
    let dir: PathBuf = dir.components().collect();
    let first = match std::fs::metadata(&dir) {
        Ok(meta) => return Ok(kind_of(&meta)),
        Err(err) if err.kind() == NotADirectory => return Ok(DirKind::NotDir),
        Err(err) if err.kind() == NotFound => err,
        Err(err) => return Err(err),
    };
    // A dangling link, as the path or a parent, is unreadable for now, not absent.
    for candidate in dir.ancestors() {
        let link = match std::fs::symlink_metadata(candidate) {
            Ok(link) => link,
            Err(err) if err.kind() == NotFound => continue,
            Err(err) => return Err(err),
        };
        return match std::fs::metadata(candidate) {
            Err(err) if err.kind() == NotFound && link.file_type().is_symlink() => {
                Ok(DirKind::DanglingLink)
            }
            Err(err) => Err(err),
            // Windows reports a file in the path as `NotFound`.
            Ok(meta) if !meta.is_dir() => Ok(DirKind::NotDir),
            Ok(_) if candidate == dir => Ok(DirKind::Dir),
            // A link repointed since the first check can make `dir` exist now.
            Ok(_) => match std::fs::metadata(&dir) {
                Ok(meta) => Ok(kind_of(&meta)),
                Err(err) if err.kind() == NotADirectory => Ok(DirKind::NotDir),
                Err(err) if err.kind() == NotFound => Ok(DirKind::Missing),
                Err(err) => Err(err),
            },
        };
    }
    // An unmounted drive or unreachable share. `Z:dir` has a prefix but no root.
    if dir.has_root()
        || matches!(
            dir.components().next(),
            Some(std::path::Component::Prefix(_))
        )
    {
        Err(first)
    } else {
        Ok(DirKind::Missing)
    }
}

fn default_true() -> bool {
    true
}

fn default_inherit() -> String {
    "inherit".to_string()
}

fn default_restart() -> RestartPolicy {
    RestartPolicy::Never
}

#[derive(Debug, Clone, PartialEq, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum RestartPolicy {
    Always,
    OnFailure,
    OnSuccess,
    Never,
}

impl fmt::Display for RestartPolicy {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            RestartPolicy::Always => write!(f, "always"),
            RestartPolicy::OnFailure => write!(f, "on-failure"),
            RestartPolicy::OnSuccess => write!(f, "on-success"),
            RestartPolicy::Never => write!(f, "never"),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Deserialize)]
pub struct ProcessConfig {
    #[serde(default)]
    #[allow(dead_code)]
    pub description: Option<String>,
    pub command: String,
    #[serde(default)]
    pub args: Vec<String>,
    #[serde(default)]
    pub env: HashMap<String, String>,
    pub environment_file: Option<String>,
    pub working_dir: Option<String>,
    /// Parsed for forward-compatibility but not yet acted upon.
    #[allow(dead_code)]
    pub pidfile: Option<String>,
    #[serde(default = "default_inherit")]
    pub stdout: String,
    #[serde(default = "default_inherit")]
    pub stderr: String,
    #[serde(default = "default_true")]
    pub auto_start: bool,
    pub condition_path_exists: Option<String>,
    #[serde(default)]
    pub condition_config_any: Vec<ConditionConfigFile>,
    /// Keys that must all be false for the process to start. Vetoes the any-of above.
    #[serde(default)]
    pub condition_config_none: Vec<ConditionConfigFile>,
    pub stop_timeout: Option<u64>,
    #[serde(default = "default_restart")]
    pub restart: RestartPolicy,
    pub restart_sec: Option<f64>,
    pub restart_max_delay_sec: Option<f64>,
    /// Restarts allowed within `start_limit_interval_sec`. Must be at least 1 unless
    /// `start_limit_interval_sec` is `0`, which disables the limit and ignores the burst.
    pub start_limit_burst: Option<u32>,
    /// Window for `start_limit_burst`. `0` disables the burst limit.
    pub start_limit_interval_sec: Option<u64>,
    pub runtime_success_sec: Option<u64>,
    #[serde(default)]
    pub after: Vec<String>,
    #[serde(default)]
    pub before: Vec<String>,
    /// Exit the daemon with this process's code (incl. 0). Overrides `restart`.
    #[serde(default)]
    pub exit_with_supervisor: bool,
    // Crate-private: ProcessConfig is public and RequestedIdentity is not.
    #[serde(default)]
    pub(crate) identity: RequestedIdentity,
}

const DEFAULT_STOP_TIMEOUT_SECS: u64 = 90;
const DEFAULT_RESTART_SEC: f64 = 1.0;
const DEFAULT_RESTART_MAX_DELAY_SEC: f64 = 60.0;
const DEFAULT_START_LIMIT_BURST: u32 = 5;
const DEFAULT_START_LIMIT_INTERVAL_SEC: u64 = 10;
const DEFAULT_RUNTIME_SUCCESS_SEC: u64 = 1;

impl Default for ProcessConfig {
    fn default() -> Self {
        Self {
            description: None,
            command: String::new(),
            args: vec![],
            env: HashMap::new(),
            environment_file: None,
            working_dir: None,
            pidfile: None,
            stdout: "inherit".to_string(),
            stderr: "inherit".to_string(),
            auto_start: true,
            condition_path_exists: None,
            condition_config_any: Vec::new(),
            condition_config_none: Vec::new(),
            stop_timeout: None,
            restart: RestartPolicy::Never,
            restart_sec: None,
            restart_max_delay_sec: None,
            start_limit_burst: None,
            start_limit_interval_sec: None,
            runtime_success_sec: None,
            after: vec![],
            before: vec![],
            exit_with_supervisor: false,
            identity: RequestedIdentity::default(),
        }
    }
}

impl ProcessConfig {
    pub fn stop_timeout(&self) -> Duration {
        Duration::from_secs(self.stop_timeout.unwrap_or(DEFAULT_STOP_TIMEOUT_SECS))
    }

    pub fn restart_delay(&self) -> f64 {
        self.restart_sec.unwrap_or(DEFAULT_RESTART_SEC)
    }

    pub fn max_restart_delay(&self) -> f64 {
        self.restart_max_delay_sec
            .unwrap_or(DEFAULT_RESTART_MAX_DELAY_SEC)
    }

    pub fn burst_limit(&self) -> u32 {
        self.start_limit_burst.unwrap_or(DEFAULT_START_LIMIT_BURST)
    }

    pub fn burst_interval(&self) -> Duration {
        Duration::from_secs(
            self.start_limit_interval_sec
                .unwrap_or(DEFAULT_START_LIMIT_INTERVAL_SEC),
        )
    }

    pub fn runtime_success(&self) -> Duration {
        Duration::from_secs(
            self.runtime_success_sec
                .unwrap_or(DEFAULT_RUNTIME_SUCCESS_SEC),
        )
    }
}

pub fn config_dir() -> PathBuf {
    std::env::var("DD_PM_CONFIG_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|_| platform::default_config_dir())
}

/// Scan a directory for `*.yaml` files and parse each into a ProcessConfig.
/// The process name is derived from the filename (without extension).
/// Files that fail to parse are logged and returned as invalid catalog entries.
pub fn load_configs(dir: &Path) -> Result<LoadedCatalog> {
    let entries = read_config_dir(dir)?;
    load_configs_from_entries(dir, entries.into_iter(), parse_config, false)
}

/// Opens `dir` and lists its entries. Only the open can fail with a missing directory: an error
/// on an entry is reported per entry, so it can never look like a missing directory.
fn read_config_dir(dir: &Path) -> Result<Vec<std::io::Result<PathBuf>>> {
    // Collect the ReadDir on the helper thread: iterating a stalled mount blocks. Only paths
    // leave it, since a DirEntry keeps the directory stream open and its close could block here.
    let owned = dir.to_path_buf();
    crate::stop::bounded(dir, move || {
        std::fs::read_dir(owned).map(|rd| {
            rd.map(|entry| entry.map(|entry| entry.path()))
                .collect::<Vec<_>>()
        })
    })
    .and_then(|result| result)
    .with_context(|| format!("failed to read config directory: {}", dir.display()))
}

#[derive(Debug)]
struct BoundedCallError {
    path: PathBuf,
    source: io::Error,
}

impl std::fmt::Display for BoundedCallError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "reading {}", self.path.display())
    }
}

impl std::error::Error for BoundedCallError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        Some(&self.source)
    }
}

/// A read failure that may clear on its own: a [`crate::stop::bounded`] failure, a timed-out,
/// interrupted, `WouldBlock`, or stale network file handle I/O error, or a Windows sharing/lock
/// violation. Bad files stay invalid entries.
fn is_transient_read_error(err: &anyhow::Error) -> bool {
    err.chain().any(|cause| {
        cause.downcast_ref::<BoundedCallError>().is_some()
            || cause
                .downcast_ref::<io::Error>()
                .is_some_and(is_transient_io_error)
    })
}

fn is_transient_io_error(err: &io::Error) -> bool {
    matches!(
        err.kind(),
        ErrorKind::TimedOut
            | ErrorKind::Interrupted
            | ErrorKind::WouldBlock
            | ErrorKind::StaleNetworkFileHandle
    ) || is_sharing_violation(err)
}

#[cfg(windows)]
fn is_sharing_violation(err: &io::Error) -> bool {
    // ERROR_SHARING_VIOLATION (32) and ERROR_LOCK_VIOLATION (33) are not mapped to WouldBlock by
    // std::io::ErrorKind.
    matches!(err.raw_os_error(), Some(32 | 33))
}

#[cfg(not(windows))]
fn is_sharing_violation(_err: &io::Error) -> bool {
    false
}

fn load_configs_from_entries<I, P>(
    dir: &Path,
    entries: I,
    parse: P,
    transient_is_fatal: bool,
) -> Result<LoadedCatalog>
where
    I: Iterator<Item = std::io::Result<PathBuf>>,
    P: Fn(&Path) -> Result<ProcessConfig>,
{
    let mut yaml_files: Vec<PathBuf> = Vec::new();
    for entry in entries {
        let path = entry.with_context(|| {
            format!(
                "failed to read entry in config directory: {}",
                dir.display()
            )
        })?;
        let is_yaml = path
            .extension()
            .is_some_and(|ext| ext == "yaml" || ext == "yml");
        if !is_yaml {
            debug!("skipping non-YAML file: {}", path.display());
            continue;
        }
        yaml_files.push(path);
    }

    yaml_files.sort_by(|a, b| a.file_name().cmp(&b.file_name()));

    let mut processes = Vec::new();
    let mut invalid = Vec::new();
    for path in yaml_files {
        // Check before the read as well as after it, so a stop recorded earlier refuses before
        // opening a file.
        if crate::stop::is_requested() {
            return Err(stop_interrupted());
        }
        let name = path
            .file_stem()
            .and_then(|s| s.to_str())
            .unwrap_or("unknown")
            .to_string();

        // The read is bounded and refuses anything that is not a regular file on its open handle.
        let parsed = parse(&path);
        if crate::stop::is_requested() {
            // Stop reading once a stop is requested. The rest of the scan would only be refused.
            return Err(stop_interrupted());
        }
        let e = match parsed {
            Ok(config) => {
                processes.push(ProcessDefinition { name, config });
                continue;
            }
            Err(e) if transient_is_fatal && is_transient_read_error(&e) => return Err(e),
            Err(e) if transient_is_fatal => {
                if entry_vanished(&e, &path)? {
                    return Err(e.context(format!(
                        "{} was removed or replaced while the reload read it",
                        path.display()
                    )));
                }
                e
            }
            Err(e) => e,
        };
        let error = truncate_config_error(&format!("{e:#}"), STORED_CONFIG_ERROR_MAX_CHARS);
        // The parse error can quote a value from the file, so the log names the file only.
        warn!(
            "[{name}] skipping config {}: failed to parse",
            path.display()
        );
        invalid.push(InvalidConfigEntry { name, path, error });
    }

    // `.yaml` and `.yml` can share a stem. A valid file wins over an invalid sibling, which would
    // otherwise shadow it. Between two invalid siblings, the first in sorted order wins.
    let mut claimed: HashSet<String> = processes.iter().map(|p| p.name.clone()).collect();
    invalid.retain(|entry| {
        if claimed.insert(entry.name.clone()) {
            return true;
        }
        warn!(
            "[{}] ignoring {}: another config of the same name was loaded",
            entry.name,
            entry.path.display()
        );
        false
    });

    // A scan that finishes after a stop was requested must not return a catalog, even one with no
    // files left to check.
    if crate::stop::is_requested() {
        return Err(stop_interrupted());
    }
    Ok(LoadedCatalog { processes, invalid })
}

fn stop_interrupted() -> anyhow::Error {
    io::Error::new(
        ErrorKind::Interrupted,
        "stop requested while reading the config directory",
    )
    .into()
}

/// Whether a strict reload must refuse an entry whose read found nothing. A save that replaces
/// the entry (or a symlink's target) can leave it briefly missing, and an invalid entry would stop
/// a running process. A confirmed dangling link is still an invalid entry. A check that fails or
/// times out propagates its error so the reload is refused with the real cause.
///
/// The checks are not one atomic snapshot: the read's `stat`, then this `lstat`, then this `stat`.
/// Under that order, a single non-atomic save (unlink then recreate of the link or its target)
/// completing between the calls is refused, not misread as a dangling link. A dangling link that
/// is unlinked after the `lstat` is still classified as dangling (an invalid entry), because it was
/// dangling at the read and at the `lstat`. Closing that window would need locking.
fn entry_vanished(err: &anyhow::Error, path: &Path) -> Result<bool> {
    let not_found = crate::stop::io_kinds(err).any(|k| k == ErrorKind::NotFound);
    if !not_found {
        return Ok(false);
    }
    let owned = path.to_path_buf();
    crate::stop::bounded(path, move || {
        let meta = match std::fs::symlink_metadata(&owned) {
            Ok(meta) => meta,
            Err(err) if err.kind() == ErrorKind::NotFound => return Ok(true),
            Err(err) => return Err(err),
        };
        if !meta.file_type().is_symlink() {
            return Ok(true);
        }
        match std::fs::metadata(&owned) {
            Err(err) if err.kind() == ErrorKind::NotFound => Ok(false),
            Err(err) => Err(err),
            Ok(_) => Ok(true),
        }
    })
    .and_then(|result| result)
    .with_context(|| format!("cannot check config entry {}", path.display()))
}

fn parse_config(path: &Path) -> Result<ProcessConfig> {
    let contents = read_config_file(path)?;
    let config: ProcessConfig =
        serde_yaml::from_str(&contents).with_context(|| format!("parsing {}", path.display()))?;
    validate_identity(&config.identity, HostOs::CURRENT)
        .with_context(|| format!("parsing {}", path.display()))?;
    validate_start_limit_burst(&config).with_context(|| format!("parsing {}", path.display()))?;
    Ok(config)
}

/// Rejects `start_limit_burst: 0` unless `start_limit_interval_sec` is `0`. With a nonzero
/// interval, a zero burst would refuse every restart. A zero interval already disables the limit,
/// so the burst is ignored and is accepted.
fn validate_start_limit_burst(config: &ProcessConfig) -> Result<()> {
    if config.start_limit_burst == Some(0) && config.start_limit_interval_sec != Some(0) {
        anyhow::bail!("start_limit_burst must be at least 1 unless start_limit_interval_sec is 0");
    }
    Ok(())
}

fn read_config_file(path: &Path) -> Result<String> {
    let owned = path.to_path_buf();
    let result = crate::stop::bounded(path, move || crate::stop::read_regular_file(&owned))
        .map_err(|source| BoundedCallError {
            path: path.to_path_buf(),
            source,
        })?;
    result.with_context(|| format!("reading {}", path.display()))
}

fn validate_identity(identity: &RequestedIdentity, os: HostOs) -> Result<()> {
    translate(identity, os)
        .map(|_| ())
        .map_err(anyhow::Error::msg)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[cfg(unix)]
    use crate::test_helpers;
    use std::fs;

    #[cfg(unix)]
    #[test]
    fn a_fifo_entry_is_invalid_without_waiting_for_a_writer() {
        let dir = tempfile::tempdir().unwrap();
        let fifo = dir.path().join("blocked.yaml");
        test_helpers::make_fifo(&fifo);
        std::os::unix::fs::symlink(&fifo, dir.path().join("linked.yaml")).unwrap();
        fs::write(dir.path().join("good.yaml"), "command: /usr/bin/true\n").unwrap();
        let loader = YamlConfigLoader {
            dir: dir.path().to_path_buf(),
        };

        let catalog = loader.load();
        assert_eq!(catalog.processes.len(), 1, "the valid config must load");
        let mut names: Vec<_> = catalog.invalid.iter().map(|e| e.name.as_str()).collect();
        names.sort();
        assert_eq!(names, ["blocked", "linked"]);
        assert!(
            catalog
                .invalid
                .iter()
                .all(|e| e.error.contains("not a regular file")),
            "{:?}",
            catalog.invalid.iter().map(|e| &e.error).collect::<Vec<_>>()
        );

        // A FIFO is a definite answer about the file, so a strict reload keeps it invalid instead
        // of failing the reload.
        let reloaded = loader
            .try_load()
            .expect("a FIFO entry must not fail a reload");
        assert_eq!(reloaded.processes.len(), 1);
        assert_eq!(reloaded.invalid.len(), 2);
    }

    /// A blocking open of a FIFO with no writer never returns, so the call runs on its own thread
    /// and a hang fails the test instead of stalling the run.
    #[cfg(unix)]
    #[test]
    fn a_fifo_is_refused_at_open_without_waiting_for_a_writer() {
        let dir = tempfile::tempdir().unwrap();
        let fifo = dir.path().join("replaced.yaml");
        test_helpers::make_fifo(&fifo);
        let (tx, rx) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            // Called directly so the open-and-type-check path is exercised without the path check.
            let _ = tx.send(crate::stop::read_open_file(&fifo));
        });
        let err = rx
            .recv_timeout(Duration::from_secs(5))
            .expect("opening a FIFO must not wait for a writer")
            .unwrap_err();
        assert_eq!(err.kind(), ErrorKind::InvalidInput, "{err}");
    }

    #[test]
    fn a_stop_before_an_empty_scan_refuses_the_load() {
        let dir = tempfile::tempdir().unwrap();
        let loader = YamlConfigLoader {
            dir: dir.path().to_path_buf(),
        };

        // The directory check and the listing are the only checks before the final one, so the stop
        // lands on the final check.
        let _stop = crate::stop::testing::stop_after(2);
        let err = loader
            .try_load()
            .err()
            .expect("a stop before an empty scan returns must refuse the reload");

        assert!(
            crate::stop::io_kinds(&err).any(|k| k == ErrorKind::Interrupted),
            "{err:#}"
        );
        assert!(
            format!("{err:#}").contains("stop requested while reading the config directory"),
            "{err:#}"
        );
    }

    #[test]
    fn a_stop_during_the_scan_refuses_the_load_instead_of_a_partial_catalog() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("first.yaml"), "command: /usr/bin/true\n").unwrap();
        fs::write(dir.path().join("second.yaml"), "command: /usr/bin/true\n").unwrap();
        let loader = YamlConfigLoader {
            dir: dir.path().to_path_buf(),
        };

        // Each check consumes one count: the directory check, the directory listing, the pre-read
        // stop check, the file read, then the post-read stop check. The stop is seen by that last
        // check, so `first.yaml` is read and the scan refuses instead of returning a partial catalog.
        let _stop = crate::stop::testing::stop_after(4);
        let err = loader
            .try_load()
            .err()
            .expect("a stop during the scan must refuse the reload");

        assert!(
            crate::stop::io_kinds(&err).any(|k| k == ErrorKind::Interrupted),
            "{err:#}"
        );
        assert!(
            format!("{err:#}").contains("stop requested while reading the config directory"),
            "{err:#}"
        );
    }

    #[test]
    fn a_stalled_config_file_is_invalid() {
        let dir = tempfile::tempdir().unwrap();
        let blocked = dir.path().join("blocked.yaml");
        fs::write(&blocked, "command: /usr/bin/true\n").unwrap();
        let _stall = crate::stop::testing::stall(&blocked);
        fs::write(dir.path().join("good.yaml"), "command: /usr/bin/true\n").unwrap();

        let catalog = YamlConfigLoader {
            dir: dir.path().to_path_buf(),
        }
        .load();
        assert_eq!(
            catalog.processes.len(),
            1,
            "the valid config must still load"
        );
        assert_eq!(catalog.invalid.len(), 1);
        assert_eq!(catalog.invalid[0].name, "blocked");
        assert!(
            catalog.invalid[0].error.contains("no result within"),
            "{}",
            catalog.invalid[0].error
        );
    }

    #[test]
    fn only_transient_read_errors_are_transient() {
        let bounded: anyhow::Error = BoundedCallError {
            path: PathBuf::from("svc.yaml"),
            source: io::Error::other("refused"),
        }
        .into();
        assert!(is_transient_read_error(&bounded));
        assert_eq!(format!("{bounded:#}"), "reading svc.yaml: refused");

        for kind in [
            ErrorKind::TimedOut,
            ErrorKind::Interrupted,
            ErrorKind::WouldBlock,
            ErrorKind::StaleNetworkFileHandle,
        ] {
            let err: anyhow::Error = io::Error::new(kind, "transient").into();
            assert!(
                is_transient_read_error(&err),
                "{kind:?} should be transient"
            );
        }

        for kind in [
            ErrorKind::NotFound,
            ErrorKind::PermissionDenied,
            ErrorKind::InvalidInput,
        ] {
            let err: anyhow::Error = io::Error::new(kind, "permanent").into();
            assert!(
                !is_transient_read_error(&err),
                "{kind:?} should not be transient"
            );
        }

        #[cfg(windows)]
        for code in [32, 33] {
            let err: anyhow::Error = io::Error::from_raw_os_error(code).into();
            assert!(
                is_transient_read_error(&err),
                "Windows error {code} should be transient"
            );
        }
    }

    #[test]
    fn a_stalled_config_file_fails_a_reload() {
        let dir = tempfile::tempdir().unwrap();
        let first = dir.path().join("a_blocked.yaml");
        let second = dir.path().join("b_blocked.yaml");
        fs::write(&first, "command: /usr/bin/true\n").unwrap();
        fs::write(&second, "command: /usr/bin/true\n").unwrap();
        let _stall_first = crate::stop::testing::stall(&first);
        let _stall_second = crate::stop::testing::stall(&second);
        fs::write(dir.path().join("good.yaml"), "command: /usr/bin/true\n").unwrap();

        let err = YamlConfigLoader {
            dir: dir.path().to_path_buf(),
        }
        .try_load()
        .err()
        .expect("a timed-out read must fail the reload, not mark the config invalid");
        let msg = format!("{err:#}");
        assert_eq!(msg.matches("no result within").count(), 1, "{msg}");
        assert!(msg.contains("a_blocked.yaml"), "{msg}");
        assert!(
            !msg.contains("b_blocked.yaml"),
            "reload should stop at the first stalled file: {msg}"
        );
    }

    #[test]
    fn a_stalled_config_directory_loads_an_empty_catalog() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("good.yaml"), "command: /usr/bin/true\n").unwrap();
        let _stall = crate::stop::testing::stall(dir.path());

        let catalog = YamlConfigLoader {
            dir: dir.path().to_path_buf(),
        }
        .load();
        assert!(
            catalog.processes.is_empty(),
            "the directory read must time out"
        );
        assert!(catalog.invalid.is_empty());
    }

    #[test]
    fn a_stalled_config_directory_fails_a_reload() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("good.yaml"), "command: /usr/bin/true\n").unwrap();
        let _stall = crate::stop::testing::stall(dir.path());

        let loader = YamlConfigLoader {
            dir: dir.path().to_path_buf(),
        };
        assert!(
            loader.try_load().is_err(),
            "a timed-out read must fail the reload, not read as an empty catalog"
        );
    }

    #[test]
    fn a_stop_before_a_file_read_does_not_parse_the_file() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("svc.yaml"), "command: /usr/bin/true\n").unwrap();
        let entries = fs::read_dir(dir.path())
            .unwrap()
            .map(|e| e.map(|entry| entry.path()));
        let parse_calls = std::cell::Cell::new(0);

        let _stop = crate::stop::testing::force_stop();
        let err = load_configs_from_entries(
            dir.path(),
            entries,
            |path| {
                parse_calls.set(parse_calls.get() + 1);
                parse_config(path)
            },
            false,
        )
        .err()
        .expect("a stop before the read must refuse the load");

        // Without the check before the read, the regular file reaches the parser.
        assert_eq!(
            parse_calls.get(),
            0,
            "a stop must refuse before the file is parsed"
        );
        assert!(
            crate::stop::io_kinds(&err).any(|k| k == ErrorKind::Interrupted),
            "{err:#}"
        );
    }

    #[test]
    fn a_zero_start_limit_burst_is_rejected_unless_the_interval_is_zero() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("svc.yaml");
        fs::write(&path, "command: /usr/bin/true\nstart_limit_burst: 0\n").unwrap();
        let err = parse_config(&path).expect_err("start_limit_burst: 0 must be rejected");
        assert!(
            format!("{err:#}").contains("start_limit_burst must be at least 1"),
            "{err:#}"
        );
        // An explicit nonzero interval keeps the limit, so a zero burst is still rejected.
        fs::write(
            &path,
            "command: /usr/bin/true\nstart_limit_burst: 0\nstart_limit_interval_sec: 10\n",
        )
        .unwrap();
        let err = parse_config(&path)
            .expect_err("start_limit_burst: 0 must be rejected with interval 10");
        assert!(
            format!("{err:#}").contains("start_limit_burst must be at least 1"),
            "{err:#}"
        );

        // Positive controls: the smallest burst loads, and a zero burst loads when the
        // interval is 0, because the interval already disables the limit.
        fs::write(&path, "command: /usr/bin/true\nstart_limit_burst: 1\n").unwrap();
        parse_config(&path).expect("start_limit_burst: 1 must load");
        fs::write(
            &path,
            "command: /usr/bin/true\nstart_limit_burst: 0\nstart_limit_interval_sec: 0\n",
        )
        .unwrap();
        parse_config(&path).expect("start_limit_burst: 0 must load with interval 0");
    }

    #[cfg(unix)]
    #[test]
    fn a_symlink_to_a_regular_config_loads() {
        // Kubernetes ConfigMap mounts expose config files as symlinks. metadata follows them, so the
        // target is read as a regular file.
        let dir = tempfile::tempdir().unwrap();
        let target_dir = tempfile::tempdir().unwrap();
        let target = target_dir.path().join("svc.yaml");
        fs::write(&target, "command: /usr/bin/true\n").unwrap();
        std::os::unix::fs::symlink(&target, dir.path().join("svc.yaml")).unwrap();
        let loader = YamlConfigLoader {
            dir: dir.path().to_path_buf(),
        };

        let catalog = loader.try_load().unwrap();
        assert_eq!(catalog.processes.len(), 1);
        assert_eq!(catalog.processes[0].name, "svc");
        assert!(catalog.invalid.is_empty());
    }

    #[test]
    fn test_parse_full_config() {
        let dir = tempfile::tempdir().unwrap();
        let yaml = r#"
description: Test Process
command: /usr/bin/sleep
args:
  - "9999"
env:
  FOO: bar
  BAZ: qux
working_dir: /tmp
pidfile: /tmp/test.pid
stdout: inherit
stderr: inherit
auto_start: true
condition_path_exists: /usr/bin/sleep
"#;
        fs::write(dir.path().join("test-proc.yaml"), yaml).unwrap();

        let configs = load_configs(dir.path()).unwrap().processes;
        assert_eq!(configs.len(), 1);

        let np = &configs[0];
        assert_eq!(np.name, "test-proc");
        assert_eq!(np.config.command, "/usr/bin/sleep");
        assert_eq!(np.config.args, vec!["9999"]);
        assert_eq!(np.config.env.get("FOO").unwrap(), "bar");
        assert_eq!(np.config.working_dir.as_deref(), Some("/tmp"));
        assert_eq!(np.config.pidfile.as_deref(), Some("/tmp/test.pid"));
        assert!(np.config.auto_start);
        assert_eq!(
            np.config.condition_path_exists.as_deref(),
            Some("/usr/bin/sleep")
        );
    }

    #[test]
    fn test_parse_minimal_config() {
        let dir = tempfile::tempdir().unwrap();
        let yaml = "command: /usr/bin/true\n";
        fs::write(dir.path().join("minimal.yaml"), yaml).unwrap();

        let configs = load_configs(dir.path()).unwrap().processes;
        assert_eq!(configs.len(), 1);

        let np = &configs[0];
        assert_eq!(np.name, "minimal");
        assert_eq!(np.config.command, "/usr/bin/true");
        assert!(np.config.args.is_empty());
        assert!(np.config.env.is_empty());
        assert!(np.config.auto_start);
        assert_eq!(np.config.stdout, "inherit");
        assert_eq!(np.config.stderr, "inherit");
        assert!(np.config.condition_path_exists.is_none());
    }

    #[test]
    fn test_records_invalid_files() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("good.yaml"), "command: /usr/bin/true\n").unwrap();
        fs::write(dir.path().join("bad.yaml"), "not: valid: yaml: [").unwrap();
        fs::write(
            dir.path().join("no-command.yaml"),
            "description: missing command\n",
        )
        .unwrap();

        let catalog = load_configs(dir.path()).unwrap();
        assert_eq!(catalog.processes.len(), 1);
        assert_eq!(catalog.processes[0].name, "good");
        assert_eq!(catalog.invalid.len(), 2);
        let names: Vec<&str> = catalog.invalid.iter().map(|e| e.name.as_str()).collect();
        assert_eq!(names, vec!["bad", "no-command"]);
        for entry in &catalog.invalid {
            assert!(
                !entry.error.is_empty(),
                "invalid entry {} should carry a parse error",
                entry.name
            );
            assert_eq!(entry.path, dir.path().join(format!("{}.yaml", entry.name)));
        }
    }

    #[test]
    fn test_invalid_sibling_does_not_shadow_a_valid_config() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("svc.yaml"), "command: /usr/bin/true\n").unwrap();
        fs::write(dir.path().join("svc.yml"), "not: valid: yaml: [").unwrap();

        let catalog = load_configs(dir.path()).unwrap();
        assert_eq!(catalog.processes.len(), 1);
        assert_eq!(catalog.processes[0].name, "svc");
        assert!(
            catalog.invalid.is_empty(),
            "a spawnable config must win over a broken file sharing its name"
        );
    }

    #[test]
    fn test_truncate_config_error_keeps_short_text() {
        let err = "missing field `command`";
        assert_eq!(truncate_config_error(err, LIST_CONFIG_ERROR_MAX_CHARS), err);
    }

    #[test]
    fn test_truncate_config_error_respects_budget() {
        let err = "a".repeat(LIST_CONFIG_ERROR_MAX_CHARS + 50);
        let out = truncate_config_error(&err, LIST_CONFIG_ERROR_MAX_CHARS);
        assert_eq!(out.chars().count(), LIST_CONFIG_ERROR_MAX_CHARS);
        assert!(out.ends_with(CONFIG_ERROR_TRUNCATED_SUFFIX));
    }

    #[test]
    fn test_load_configs_caps_stored_parse_error() {
        let dir = tempfile::tempdir().unwrap();
        let huge = "z".repeat(STORED_CONFIG_ERROR_MAX_CHARS + 8_000);
        fs::write(
            dir.path().join("huge.yaml"),
            format!("command: /a\nargs: \"{huge}\"\n"),
        )
        .unwrap();

        let catalog = load_configs(dir.path()).unwrap();
        assert_eq!(catalog.invalid.len(), 1);
        let error = &catalog.invalid[0].error;
        assert!(
            error.chars().count() <= STORED_CONFIG_ERROR_MAX_CHARS,
            "stored parse error must be capped, got {} chars",
            error.chars().count()
        );
        assert!(
            error.contains("truncated"),
            "capped diagnostics must mark the cut: {error}"
        );
    }

    /// The flare scrubber in pkg/procmgr/coat strips these echoed values when an operator asks for
    /// arguments to be stripped, and it recognizes them by the way serde quotes them. The spelling
    /// is therefore a contract between the two, not an implementation detail of this crate.
    #[test]
    fn test_rejected_scalars_are_echoed_in_the_parse_error() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(
            dir.path().join("text.yaml"),
            "command: /a\nargs: \"--token abc123\"\n",
        )
        .unwrap();
        fs::write(
            dir.path().join("number.yaml"),
            "command: /a\nargs: 1234567\n",
        )
        .unwrap();

        let errors: Vec<String> = load_configs(dir.path())
            .unwrap()
            .invalid
            .into_iter()
            .map(|e| e.error)
            .collect();

        assert!(
            errors
                .iter()
                .any(|e| e.contains("invalid type: string \"--token abc123\"")),
            "{errors:?}"
        );
        assert!(
            errors
                .iter()
                .any(|e| e.contains("invalid type: integer `1234567`")),
            "{errors:?}"
        );
    }

    /// Two broken siblings claim the same catalog name, and only the first of them could ever be
    /// described or counted as itself, so the second is not a row worth having.
    #[test]
    fn test_invalid_siblings_collapse_to_one_entry() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("svc.yaml"), "not: valid: yaml: [").unwrap();
        fs::write(dir.path().join("svc.yml"), "description: no command\n").unwrap();

        let catalog = load_configs(dir.path()).unwrap();
        assert!(catalog.processes.is_empty());
        assert_eq!(catalog.invalid.len(), 1);
        assert_eq!(catalog.invalid[0].name, "svc");
        assert_eq!(
            catalog.invalid[0].path,
            dir.path().join("svc.yaml"),
            "the winner should follow the sorted scan rather than readdir order"
        );
    }

    #[test]
    fn test_empty_directory() {
        let dir = tempfile::tempdir().unwrap();
        let catalog = load_configs(dir.path()).unwrap();
        assert!(catalog.processes.is_empty());
        assert!(catalog.invalid.is_empty());
    }

    #[test]
    fn test_sorted_alphabetically() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("charlie.yaml"), "command: /c\n").unwrap();
        fs::write(dir.path().join("alpha.yaml"), "command: /a\n").unwrap();
        fs::write(dir.path().join("bravo.yaml"), "command: /b\n").unwrap();

        let configs = load_configs(dir.path()).unwrap().processes;
        let names: Vec<&str> = configs.iter().map(|np| np.name.as_str()).collect();
        assert_eq!(names, vec!["alpha", "bravo", "charlie"]);
    }

    #[test]
    fn test_ignores_non_yaml() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("proc.yaml"), "command: /a\n").unwrap();
        fs::write(dir.path().join("readme.txt"), "not a config").unwrap();
        fs::write(dir.path().join("notes.md"), "also not").unwrap();

        let configs = load_configs(dir.path()).unwrap().processes;
        assert_eq!(configs.len(), 1);
    }

    #[test]
    fn test_auto_start_defaults_true() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("p.yaml"), "command: /a\n").unwrap();
        let configs = load_configs(dir.path()).unwrap().processes;
        assert!(configs[0].config.auto_start);
    }

    #[test]
    fn test_auto_start_false() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(
            dir.path().join("p.yaml"),
            "command: /a\nauto_start: false\n",
        )
        .unwrap();
        let configs = load_configs(dir.path()).unwrap().processes;
        assert!(!configs[0].config.auto_start);
    }

    #[test]
    fn test_exit_with_supervisor_defaults_false() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("p.yaml"), "command: /a\n").unwrap();
        let configs = load_configs(dir.path()).unwrap().processes;
        assert!(!configs[0].config.exit_with_supervisor);
    }

    #[test]
    fn test_exit_with_supervisor_true() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(
            dir.path().join("p.yaml"),
            "command: /a\nexit_with_supervisor: true\n",
        )
        .unwrap();
        let configs = load_configs(dir.path()).unwrap().processes;
        assert!(configs[0].config.exit_with_supervisor);
    }

    #[test]
    fn test_load_configs_nonexistent_directory() {
        let result = load_configs(Path::new("/nonexistent/processes.d"));
        assert!(result.is_err());
    }

    #[cfg(unix)]
    #[test]
    fn test_load_configs_unreadable_directory() {
        use nix::unistd::Uid;
        use std::os::unix::fs::PermissionsExt;

        if Uid::effective().is_root() {
            eprintln!("skipping test_load_configs_unreadable_directory: running as root");
            return;
        }

        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("proc.yaml"), "command: /a\n").unwrap();
        fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o000)).unwrap();

        let result = load_configs(dir.path());
        fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o755)).unwrap();
        assert!(result.is_err());
    }

    #[test]
    fn a_missing_config_directory_loads_an_empty_catalog() {
        let dir = tempfile::tempdir().unwrap();

        let catalog = YamlConfigLoader {
            dir: dir.path().join("missing"),
        }
        .try_load()
        .expect("a missing directory is an empty catalog");
        assert!(catalog.processes.is_empty());
        assert!(catalog.invalid.is_empty());
    }

    #[test]
    fn an_invalid_config_directory_path_fails_a_reload() {
        // A NUL byte fails the directory check with InvalidInput on every platform, and as any user.
        let loader = YamlConfigLoader {
            dir: PathBuf::from("procmgr\0config"),
        };

        assert!(
            loader.try_load().is_err(),
            "a failed read must fail the reload, not read as an empty catalog"
        );
        let catalog = loader.load();
        assert!(catalog.processes.is_empty());
        assert!(catalog.invalid.is_empty());
    }

    #[test]
    fn a_directory_entry_read_error_fails_the_load() {
        let dir = tempfile::tempdir().unwrap();
        let valid = dir.path().join("svc-a.yaml");
        fs::write(&valid, "command: /usr/bin/true\n").unwrap();

        let entries = [
            Ok(valid),
            Err(std::io::Error::other("simulated readdir failure")),
        ];
        let err = load_configs_from_entries(dir.path(), entries.into_iter(), parse_config, false)
            .err()
            .expect(
                "a directory entry read error must fail the load, not return a partial catalog",
            );
        assert!(
            format!("{err:#}").contains("simulated readdir failure"),
            "{err:#}"
        );
    }

    #[test]
    fn a_missing_directory_entry_fails_the_load_instead_of_an_empty_catalog() {
        let dir = tempfile::tempdir().unwrap();
        let entries: [std::io::Result<PathBuf>; 1] = [Err(std::io::Error::new(
            ErrorKind::NotFound,
            "entry vanished during the scan",
        ))];
        let Err(err) =
            load_configs_from_entries(dir.path(), entries.into_iter(), parse_config, false)
        else {
            panic!(
                "an entry that vanishes mid-scan must fail the load, not read as an empty catalog"
            );
        };
        assert!(
            crate::stop::io_kinds(&err).any(|k| k == ErrorKind::NotFound),
            "{err:#}"
        );
    }

    #[test]
    fn test_process_agent_config_gate_parsing() {
        let dir = tempfile::tempdir().unwrap();
        let yaml = r#"
command: /bin/process-agent
auto_start: true
condition_config_any:
  - path: /etc/datadog-agent/datadog.yaml
    keys:
      - process_config.enabled
      - process_config.process_collection.enabled
  - path: /etc/datadog-agent/system-probe.yaml
    keys:
      - network_config.enabled
"#;
        fs::write(dir.path().join("proc.yaml"), yaml).unwrap();
        let configs = load_configs(dir.path()).unwrap().processes;
        assert_eq!(configs.len(), 1);
        assert_eq!(configs[0].config.condition_config_any.len(), 2);
        assert_eq!(
            configs[0].config.condition_config_any[0].keys,
            vec![
                "process_config.enabled".to_string(),
                "process_config.process_collection.enabled".to_string(),
            ]
        );
        assert_eq!(
            configs[0].config.condition_config_any[1].path,
            "/etc/datadog-agent/system-probe.yaml"
        );
    }

    #[test]
    fn test_config_gate_defaults_to_empty() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("p.yaml"), "command: /a\n").unwrap();
        let configs = load_configs(dir.path()).unwrap().processes;
        assert!(
            configs[0].config.condition_config_any.is_empty(),
            "a yaml without condition_config_any should leave the gate open"
        );
    }

    #[test]
    fn test_ddot_example_config() {
        let dir = tempfile::tempdir().unwrap();
        let yaml = r#"
description: Datadog Distribution of OpenTelemetry Collector
command: /opt/datadog-agent/ext/ddot/embedded/bin/otel-agent
args:
  - run
  - --config
  - /etc/datadog-agent/otel-config.yaml
  - --core-config
  - /etc/datadog-agent/datadog.yaml
  - --pidfile
  - /opt/datadog-agent/run/otel-agent.pid
auto_start: true
condition_path_exists: /opt/datadog-agent/ext/ddot/embedded/bin/otel-agent
env:
  DD_FLEET_POLICIES_DIR: /etc/datadog-agent/managed/datadog-agent/stable
stdout: inherit
stderr: inherit
"#;
        fs::write(dir.path().join("datadog-agent-ddot.yaml"), yaml).unwrap();

        let configs = load_configs(dir.path()).unwrap().processes;
        assert_eq!(configs.len(), 1);
        let np = &configs[0];
        assert_eq!(np.name, "datadog-agent-ddot");
        assert_eq!(
            np.config.command,
            "/opt/datadog-agent/ext/ddot/embedded/bin/otel-agent"
        );
        assert_eq!(np.config.args.len(), 7);
        assert!(np.config.auto_start);
        assert_eq!(
            np.config.condition_path_exists.as_deref(),
            Some("/opt/datadog-agent/ext/ddot/embedded/bin/otel-agent")
        );
    }

    #[test]
    fn test_absent_empty_and_bare_identity_are_the_default() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("absent.yaml"), "command: /bin/true\n").unwrap();
        fs::write(
            dir.path().join("empty.yaml"),
            "command: /bin/true\nidentity: {}\n",
        )
        .unwrap();
        fs::write(
            dir.path().join("bare.yaml"),
            "command: /bin/true\nidentity:\n",
        )
        .unwrap();

        let catalog = load_configs(dir.path()).unwrap();
        assert!(
            catalog.invalid.is_empty(),
            "default identity forms must load: {:?}",
            catalog.invalid
        );
        assert_eq!(catalog.processes.len(), 3);
        let absent = &catalog.processes[0].config;
        let bare = &catalog.processes[1].config;
        let empty = &catalog.processes[2].config;
        assert_eq!(absent.identity, RequestedIdentity::default());
        assert_eq!(bare.identity, RequestedIdentity::default());
        assert_eq!(empty.identity, RequestedIdentity::default());
        assert_eq!(absent, bare);
        assert_eq!(bare, empty);
    }

    #[test]
    fn test_identity_parses_run_as_and_grants() {
        use crate::spawn::{Grant, RunAs};
        use std::collections::BTreeSet;

        let privileged: ProcessConfig =
            serde_yaml::from_str("command: /bin/true\nidentity:\n  run_as: privileged\n").unwrap();
        assert_eq!(
            privileged.identity,
            RequestedIdentity {
                run_as: RunAs::Privileged,
                grants: BTreeSet::new(),
            }
        );

        let bind: ProcessConfig = serde_yaml::from_str(
            "command: /bin/true\nidentity:\n  run_as: agent\n  grants: [bind-privileged-ports]\n",
        )
        .unwrap();
        assert_eq!(
            bind.identity,
            RequestedIdentity {
                run_as: RunAs::Agent,
                grants: BTreeSet::from([Grant::BindPrivilegedPorts]),
            }
        );

        let raw: ProcessConfig = serde_yaml::from_str(
            "command: /bin/true\nidentity:\n  run_as: agent\n  grants: [raw-network]\n",
        )
        .unwrap();
        assert_eq!(
            raw.identity,
            RequestedIdentity {
                run_as: RunAs::Agent,
                grants: BTreeSet::from([Grant::RawNetwork]),
            }
        );

        let bare_grants: ProcessConfig =
            serde_yaml::from_str("command: /bin/true\nidentity:\n  grants:\n").unwrap();
        assert_eq!(bare_grants.identity, RequestedIdentity::default());
    }

    #[test]
    fn test_identity_grant_order_does_not_change_the_config() {
        let forward: ProcessConfig = serde_yaml::from_str(
            "command: /bin/true\nidentity:\n  grants: [raw-network, bind-privileged-ports]\n",
        )
        .unwrap();
        let reverse: ProcessConfig = serde_yaml::from_str(
            "command: /bin/true\nidentity:\n  grants: [bind-privileged-ports, raw-network]\n",
        )
        .unwrap();
        assert_eq!(forward, reverse);
    }

    #[test]
    fn test_invalid_identity_is_invalid_config() {
        let dir = tempfile::tempdir().unwrap();
        let cases = [
            (
                "unknown-key.yaml",
                "command: /bin/true\nidentity:\n  extra: 1\n",
                "unknown field `extra`",
            ),
            (
                "unknown-run-as.yaml",
                "command: /bin/true\nidentity:\n  run_as: root\n",
                "unknown variant `root`",
            ),
            (
                "unknown-grant.yaml",
                "command: /bin/true\nidentity:\n  grants: [not-a-grant]\n",
                "unknown variant `not-a-grant`",
            ),
            (
                "duplicate-grant.yaml",
                "command: /bin/true\nidentity:\n  grants: [raw-network, raw-network]\n",
                "duplicate grant raw-network",
            ),
            (
                "null.yaml",
                "command: /bin/true\nidentity: null\n",
                "unit value, expected a mapping with optional run_as and grants",
            ),
            (
                "tilde.yaml",
                "command: /bin/true\nidentity: ~\n",
                "unit value, expected a mapping with optional run_as and grants",
            ),
            (
                "integer.yaml",
                "command: /bin/true\nidentity: 1\n",
                "integer `1`, expected a mapping with optional run_as and grants",
            ),
            (
                "privileged-grant.yaml",
                "command: /bin/true\nidentity:\n  run_as: privileged\n  grants: [bind-privileged-ports]\n",
                "identity: grants are not allowed with run_as privileged",
            ),
            (
                "sequence.yaml",
                "command: /bin/true\nidentity: [bind-privileged-ports]\n",
                "sequence, expected a mapping with optional run_as and grants",
            ),
            (
                "string.yaml",
                "command: /bin/true\nidentity: agent\n",
                "string \"agent\", expected a mapping with optional run_as and grants",
            ),
        ];
        for (name, yaml, _) in cases {
            fs::write(dir.path().join(name), yaml).unwrap();
        }

        let catalog = load_configs(dir.path()).unwrap();
        assert!(catalog.processes.is_empty());
        assert_eq!(catalog.invalid.len(), cases.len());
        for (name, _, needle) in cases {
            let stem = name.trim_end_matches(".yaml");
            let entry = catalog
                .invalid
                .iter()
                .find(|entry| entry.name == stem)
                .unwrap_or_else(|| panic!("missing invalid entry {stem}"));
            assert!(
                entry.error.contains(needle),
                "{stem} error should name the problem ({needle}): {}",
                entry.error
            );
        }
    }

    #[test]
    fn test_unknown_top_level_key_still_loads() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(
            dir.path().join("future.yaml"),
            "command: /bin/true\nfuture_key: 1\n",
        )
        .unwrap();

        let catalog = load_configs(dir.path()).unwrap();
        assert!(catalog.invalid.is_empty(), "{:?}", catalog.invalid);
        assert_eq!(catalog.processes.len(), 1);
        assert_eq!(catalog.processes[0].config.command, "/bin/true");
        assert_eq!(
            catalog.processes[0].config.identity,
            RequestedIdentity::default()
        );
    }

    #[test]
    fn test_validate_identity_for_every_host_os() {
        use crate::spawn::{Grant, RunAs};
        use std::collections::BTreeSet;

        // `Unavailable` is a grant the given `HostOs` cannot translate. `Unsupported` is
        // `run_as: privileged` on `HostOs::Other`.
        enum Expect {
            Ok,
            Unavailable(&'static str, &'static str),
            Unsupported,
        }

        let agent = RequestedIdentity::default();
        let bind = RequestedIdentity {
            run_as: RunAs::Agent,
            grants: BTreeSet::from([Grant::BindPrivilegedPorts]),
        };
        let raw = RequestedIdentity {
            run_as: RunAs::Agent,
            grants: BTreeSet::from([Grant::RawNetwork]),
        };
        let privileged = RequestedIdentity {
            run_as: RunAs::Privileged,
            grants: BTreeSet::new(),
        };

        let hosts = [HostOs::Linux, HostOs::MacOs, HostOs::Windows, HostOs::Other];
        for os in hosts {
            validate_identity(&agent, os)
                .unwrap_or_else(|err| panic!("agent with no grants should pass on {os:?}: {err}"));
        }

        let cases = [
            (HostOs::Linux, &bind, Expect::Ok),
            (
                HostOs::MacOs,
                &bind,
                Expect::Unavailable("bind-privileged-ports", "macos"),
            ),
            (HostOs::Windows, &bind, Expect::Ok),
            (
                HostOs::Other,
                &bind,
                Expect::Unavailable("bind-privileged-ports", "other"),
            ),
            (HostOs::Linux, &raw, Expect::Ok),
            (
                HostOs::MacOs,
                &raw,
                Expect::Unavailable("raw-network", "macos"),
            ),
            (
                HostOs::Windows,
                &raw,
                Expect::Unavailable("raw-network", "windows"),
            ),
            (
                HostOs::Other,
                &raw,
                Expect::Unavailable("raw-network", "other"),
            ),
            (HostOs::Linux, &privileged, Expect::Ok),
            (HostOs::MacOs, &privileged, Expect::Ok),
            (HostOs::Windows, &privileged, Expect::Ok),
            (HostOs::Other, &privileged, Expect::Unsupported),
        ];

        for (os, identity, expect) in cases {
            match expect {
                Expect::Ok => {
                    validate_identity(identity, os)
                        .unwrap_or_else(|err| panic!("{os:?} {identity:?} should pass: {err}"));
                }
                Expect::Unavailable(grant, platform) => {
                    let err = match validate_identity(identity, os) {
                        Ok(_) => panic!("{os:?} {identity:?} should fail"),
                        Err(err) => err.to_string(),
                    };
                    assert!(err.starts_with("identity:"), "{os:?}: {err}");
                    assert!(err.contains(grant), "{os:?}: {err}");
                    assert!(err.contains(platform), "{os:?}: {err}");
                }
                Expect::Unsupported => {
                    let err = validate_identity(identity, os)
                        .expect_err("privileged on Other should fail")
                        .to_string();
                    assert!(err.starts_with("identity:"), "{err}");
                    assert!(err.contains("run_as privileged"), "{err}");
                    assert!(err.contains("other"), "{err}");
                }
            }
        }
    }

    #[test]
    fn a_file_in_the_config_path_fails_only_a_reload() {
        let root = tempfile::tempdir().unwrap();
        let file = root.path().join("datadog");
        fs::write(&file, "").unwrap();
        for dir in [file.clone(), file.join("processes.d")] {
            let loader = YamlConfigLoader { dir };
            let err = loader
                .try_load()
                .err()
                .expect("a reload must refuse a file in the path");
            assert!(
                format!("{err:#}").contains("is not a directory"),
                "the same message on every platform: {err:#}"
            );
            let catalog = loader.load();
            assert!(catalog.processes.is_empty() && catalog.invalid.is_empty());
        }
    }

    #[cfg(unix)]
    #[test]
    fn an_unreadable_config_directory_fails_only_a_reload() {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let config = dir.path().join("processes.d");
        fs::create_dir(&config).unwrap();
        fs::write(config.join("a.yaml"), "command: /bin/true\n").unwrap();
        fs::set_permissions(&config, fs::Permissions::from_mode(0o000)).unwrap();
        // Root ignores the mode bits.
        let readable = fs::read_dir(&config).is_ok();
        let loader = YamlConfigLoader {
            dir: config.clone(),
        };
        let reload = loader.try_load();
        let startup = loader.load();
        fs::set_permissions(&config, fs::Permissions::from_mode(0o755)).unwrap();
        if readable {
            return;
        }

        assert!(
            reload.is_err(),
            "a reload must refuse an unreadable directory"
        );
        assert!(startup.processes.is_empty() && startup.invalid.is_empty());
    }

    #[cfg(unix)]
    #[test]
    fn a_dangling_link_in_the_config_path_fails_only_a_reload() {
        let root = tempfile::tempdir().unwrap();
        let link = root.path().join("processes.d");
        std::os::unix::fs::symlink(root.path().join("gone"), &link).unwrap();
        let spelled = |suffix: &str| PathBuf::from(format!("{}{suffix}", link.display()));
        for dir in [link.clone(), spelled("/"), spelled("/."), link.join("sub")] {
            let loader = YamlConfigLoader { dir: dir.clone() };
            assert!(
                loader.try_load().is_err(),
                "a reload must refuse a dangling link spelled {dir:?}"
            );
            let catalog = loader.load();
            assert!(catalog.processes.is_empty() && catalog.invalid.is_empty());
        }
    }

    #[cfg(unix)]
    #[test]
    fn a_config_path_that_resolves_still_loads() {
        let root = tempfile::tempdir().unwrap();
        let live = root.path().join("live");
        fs::create_dir(&live).unwrap();
        fs::write(live.join("a.yaml"), "command: /bin/true\n").unwrap();
        let loader = YamlConfigLoader {
            dir: PathBuf::from(format!("{}/", live.display())),
        };
        let catalog = loader.try_load().expect("a live directory still loads");
        assert_eq!(catalog.processes.len(), 1);

        let resolving = root.path().join("resolving");
        std::os::unix::fs::symlink(&live, &resolving).unwrap();
        let loader = YamlConfigLoader {
            dir: resolving.join("missing"),
        };
        let catalog = loader
            .try_load()
            .expect("a missing directory under a resolving link is absent");
        assert!(catalog.processes.is_empty() && catalog.invalid.is_empty());
    }

    #[cfg(unix)]
    #[test]
    fn a_dangling_entry_link_is_an_invalid_entry() {
        let dir = tempfile::tempdir().unwrap();
        std::os::unix::fs::symlink(dir.path().join("gone"), dir.path().join("broken.yaml"))
            .unwrap();
        fs::write(dir.path().join("good.yaml"), "command: /bin/true\n").unwrap();
        let loader = YamlConfigLoader {
            dir: dir.path().to_path_buf(),
        };

        let catalog = loader
            .try_load()
            .expect("a dangling entry must not refuse a reload");
        assert_eq!(catalog.processes.len(), 1);
        assert_eq!(catalog.invalid.len(), 1);
        assert_eq!(catalog.invalid[0].name, "broken");
    }

    #[test]
    fn a_read_that_finds_nothing_refuses_a_reload_unless_the_entry_is_a_dangling_link() {
        let dir = tempfile::tempdir().unwrap();
        let not_found = || {
            anyhow::Error::new(std::io::Error::from(std::io::ErrorKind::NotFound))
                .context("reading x")
        };

        let removed = dir.path().join("removed.yaml");
        assert!(
            entry_vanished(&not_found(), &removed).unwrap(),
            "an entry that was removed must refuse the reload"
        );

        let replaced = dir.path().join("replaced.yaml");
        fs::write(&replaced, "command: /bin/true\n").unwrap();
        assert!(
            entry_vanished(&not_found(), &replaced).unwrap(),
            "a regular file that replaced the entry must refuse the reload"
        );

        #[cfg(unix)]
        {
            let link = dir.path().join("broken.yaml");
            std::os::unix::fs::symlink(dir.path().join("gone"), &link).unwrap();
            assert!(
                !entry_vanished(&not_found(), &link).unwrap(),
                "a dangling link must stay an invalid entry"
            );

            let valid_link = dir.path().join("resolving.yaml");
            std::os::unix::fs::symlink(&replaced, &valid_link).unwrap();
            assert!(
                entry_vanished(&not_found(), &valid_link).unwrap(),
                "a symlink whose target now resolves must refuse the reload"
            );
        }

        let denied = anyhow::Error::new(std::io::Error::from(std::io::ErrorKind::PermissionDenied))
            .context("reading x");
        assert!(
            !entry_vanished(&denied, &removed).unwrap(),
            "only a NotFound read is checked for a vanished entry"
        );

        let _stop = crate::stop::testing::stop_after(0);
        let err = entry_vanished(&not_found(), &removed)
            .expect_err("a stop during the follow-up check must propagate its error");
        assert!(
            crate::stop::is_stop_refusal(&err),
            "stop error must remain detectable as a stop refusal: {err:#}"
        );
    }

    #[test]
    fn a_vanished_entry_during_strict_scan_refuses_the_reload() {
        let dir = tempfile::tempdir().unwrap();
        let removed = dir.path().join("removed.yaml");

        let err = load_configs_from_entries(
            dir.path(),
            [Ok(removed.clone())].into_iter(),
            parse_config,
            true,
        )
        .err()
        .expect("a strict scan must refuse when a listed entry vanishes before it is read");
        assert!(
            format!("{err:#}").contains("was removed or replaced while the reload read it"),
            "error must report the vanished entry: {err:#}"
        );

        let lenient =
            load_configs_from_entries(dir.path(), [Ok(removed)].into_iter(), parse_config, false)
                .expect("startup scan must keep a vanished entry as invalid");
        assert_eq!(lenient.invalid.len(), 1);
        assert_eq!(lenient.invalid[0].name, "removed");
    }

    #[test]
    fn classify_dir_reports_missing_for_nonexistent_relative_path() {
        let missing = Path::new("nonexistent-procmgr-config-dir/nested");
        assert_eq!(classify_dir(missing).unwrap(), DirKind::Missing);
    }
}
