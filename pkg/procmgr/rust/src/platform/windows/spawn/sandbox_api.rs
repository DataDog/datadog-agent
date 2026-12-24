// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Runtime binding for the experimental Windows composable sandbox API.
//!
//! The API is absent from older Windows releases. Loading it must fail the
//! sandbox launch, rather than fall back to an ordinary `CreateProcessW`.
//! https://learn.microsoft.com/en-us/windows/win32/secauthz/createprocessinsandbox

use std::ffi::c_void;
use std::mem;
use std::ptr;
use std::sync::OnceLock;

use anyhow::{Context, Result, ensure};
use windows_sys::Win32::Foundation::FreeLibrary;
use windows_sys::Win32::Security::SECURITY_ATTRIBUTES;
use windows_sys::Win32::System::LibraryLoader::{
    GetProcAddress, LOAD_LIBRARY_SEARCH_SYSTEM32, LoadLibraryExW,
};
use windows_sys::Win32::System::Threading::{
    CREATE_UNICODE_ENVIRONMENT, PROCESS_INFORMATION, STARTF_USESTDHANDLES, STARTUPINFOW,
};

use super::super::wide;
use super::inputs::SpawnInputs;

type CreateProcessInSandbox = unsafe extern "system" fn(
    application_name: *const u16,
    command_line: *mut u16,
    process_attributes: *const SECURITY_ATTRIBUTES,
    thread_attributes: *const SECURITY_ATTRIBUTES,
    inherit_handles: i32,
    creation_flags: u32,
    environment: *const c_void,
    current_directory: *const u16,
    startup_info: *const STARTUPINFOW,
    identity: *const u16,
    specification: *const c_void,
    specification_size: u32,
    process_information: *mut PROCESS_INFORMATION,
) -> i32;

pub(super) struct SandboxApi {
    create_process: CreateProcessInSandbox,
}

impl SandboxApi {
    pub(super) fn load() -> Result<&'static Self> {
        static API: OnceLock<Result<SandboxApi>> = OnceLock::new();
        API.get_or_init(Self::load_from_system32)
            .as_ref()
            .map_err(|error| anyhow::anyhow!("{error:#}"))
    }

    fn load_from_system32() -> Result<Self> {
        let dll = wide::null_terminated("processmodel.dll");
        // Restrict loading to the OS directory: a DLL beside the Agent binary
        // must never supply the sandbox implementation for a LocalSystem caller.
        let module =
            unsafe { LoadLibraryExW(dll.as_ptr(), ptr::null_mut(), LOAD_LIBRARY_SEARCH_SYSTEM32) };
        if module.is_null() {
            return Err(std::io::Error::last_os_error()).context(
                "Windows sandbox unavailable: LoadLibraryExW(processmodel.dll) failed; executor will not start",
            );
        }

        let function = unsafe {
            GetProcAddress(
                module,
                c"Experimental_CreateProcessInSandbox".as_ptr().cast(),
            )
        };
        let Some(function) = function else {
            let error = std::io::Error::last_os_error();
            unsafe { FreeLibrary(module) };
            return Err(error).context(
                "Windows sandbox unavailable: Experimental_CreateProcessInSandbox is not exported by processmodel.dll; executor will not start",
            );
        };

        // SAFETY: this signature matches Microsoft's documented ABI. The module
        // remains loaded for the lifetime of the cached function pointer.
        let create_process = unsafe {
            mem::transmute::<unsafe extern "system" fn() -> isize, CreateProcessInSandbox>(function)
        };
        Ok(Self { create_process })
    }

    /// Returns owned process/thread handles on success. The caller must close
    /// both, including when later supervision setup fails.
    pub(super) fn create(
        &self,
        inputs: &mut SpawnInputs,
        startup_info: &mut STARTUPINFOW,
        creation_flags: u32,
        identity: &[u16],
        specification: &[u8],
    ) -> Result<PROCESS_INFORMATION> {
        ensure!(
            identity.len() > 1
                && identity.last() == Some(&0)
                && !identity[..identity.len() - 1].contains(&0),
            "Windows sandbox identity must be a nonempty null-terminated string"
        );
        ensure!(
            specification.get(4..8) == Some(b"SBOX"),
            "Windows sandbox specification must be a compiled SBOX FlatBuffer"
        );
        let size = u32::try_from(specification.len())
            .context("Windows sandbox specification exceeds the API size limit")?;
        ensure!(
            startup_info.dwFlags & STARTF_USESTDHANDLES == 0,
            "Windows sandbox does not support inherited standard I/O handles"
        );

        let mut information: PROCESS_INFORMATION = unsafe { mem::zeroed() };
        crate::stop::refuse_if_requested("starting the sandboxed process")?;
        // SAFETY: SpawnInputs owns the writable command line and UTF-16
        // environment until the call returns; all other buffers are borrowed
        // for that same duration. Reserved arguments are null/false as required.
        let ok = unsafe {
            (self.create_process)(
                ptr::null(),
                inputs.command_line_mut_ptr(),
                ptr::null(),
                ptr::null(),
                0,
                creation_flags | CREATE_UNICODE_ENVIRONMENT,
                inputs.env_ptr(),
                inputs.cwd_ptr(),
                startup_info,
                identity.as_ptr(),
                specification.as_ptr().cast(),
                size,
                &mut information,
            )
        };
        if ok == 0 {
            return Err(std::io::Error::last_os_error()).context(
                "Experimental_CreateProcessInSandbox failed; refusing an unsandboxed executor",
            );
        }
        Ok(information)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::RefCell;
    use windows_sys::Win32::Foundation::{ERROR_NOT_SUPPORTED, SetLastError};

    use super::super::credential::SpawnCredential;
    use crate::config::ProcessConfig;
    use crate::spawn::SpawnRequest;

    #[derive(Debug)]
    struct Call {
        reserved_arguments_clear: bool,
        creation_flags: u32,
        has_environment: bool,
        identity: String,
        specification: Vec<u8>,
    }

    thread_local! {
        static CALLS: RefCell<Vec<Call>> = const { RefCell::new(Vec::new()) };
    }

    // This callback exercises the real argument-marshalling boundary without
    // requiring an experimental Windows build or starting a child process.
    unsafe extern "system" fn reject_launch(
        application_name: *const u16,
        _command_line: *mut u16,
        process_attributes: *const SECURITY_ATTRIBUTES,
        thread_attributes: *const SECURITY_ATTRIBUTES,
        inherit_handles: i32,
        creation_flags: u32,
        environment: *const c_void,
        _current_directory: *const u16,
        _startup_info: *const STARTUPINFOW,
        identity: *const u16,
        specification: *const c_void,
        specification_size: u32,
        _process_information: *mut PROCESS_INFORMATION,
    ) -> i32 {
        let specification = unsafe {
            std::slice::from_raw_parts(specification.cast::<u8>(), specification_size as usize)
        };
        CALLS.with_borrow_mut(|calls| {
            calls.push(Call {
                reserved_arguments_clear: application_name.is_null()
                    && process_attributes.is_null()
                    && thread_attributes.is_null()
                    && inherit_handles == 0,
                creation_flags,
                has_environment: !environment.is_null(),
                identity: wide::from_ptr(identity),
                specification: specification.to_vec(),
            });
        });
        unsafe { SetLastError(ERROR_NOT_SUPPORTED) };
        0
    }

    fn inputs() -> SpawnInputs {
        CALLS.with_borrow_mut(Vec::clear);
        let config = ProcessConfig {
            command: "cmd.exe".to_string(),
            args: vec!["/C".to_string(), "exit 0".to_string()],
            stdout: "null".to_string(),
            stderr: "null".to_string(),
            ..Default::default()
        };
        let request = SpawnRequest::from_config("sandbox", &config, true).unwrap();
        SpawnInputs::prepare(
            "sandbox",
            &request,
            &SpawnCredential::privileged(),
            ptr::null_mut(),
        )
        .unwrap()
    }

    fn startup_info() -> STARTUPINFOW {
        let mut startup: STARTUPINFOW = unsafe { mem::zeroed() };
        startup.cb = mem::size_of::<STARTUPINFOW>() as u32;
        startup
    }

    // Only the fake API consumes this framing fixture. Real launch policies
    // must also pass the OS's FlatBuffer verifier.
    const FRAMING: &[u8] = b"\x08\x00\x00\x00SBOX";

    #[test]
    fn rejected_native_launch_preserves_error_and_never_falls_back() {
        let mut inputs = inputs();
        let api = SandboxApi {
            create_process: reject_launch,
        };
        let result = api.create(
            &mut inputs,
            &mut startup_info(),
            0,
            &wide::null_terminated("Datadog.Test"),
            FRAMING,
        );
        let error = result.err().expect("sandbox rejection must fail the spawn");
        assert!(format!("{error:#}").contains("refusing an unsandboxed executor"));
        assert_eq!(
            error
                .downcast_ref::<std::io::Error>()
                .unwrap()
                .raw_os_error(),
            Some(ERROR_NOT_SUPPORTED as i32)
        );
        CALLS.with_borrow(|calls| {
            assert_eq!(calls.len(), 1, "a rejected policy must not be retried");
            let call = &calls[0];
            assert!(call.reserved_arguments_clear, "{call:?}");
            assert_eq!(call.creation_flags, CREATE_UNICODE_ENVIRONMENT);
            assert!(call.has_environment);
            assert_eq!(call.identity, "Datadog.Test");
            assert_eq!(call.specification, FRAMING);
        });
    }

    #[test]
    fn invalid_identity_is_rejected_before_the_native_call() {
        let mut inputs = inputs();
        let api = SandboxApi {
            create_process: reject_launch,
        };
        for identity in [vec![], vec![0], vec![65], vec![65, 0, 66, 0]] {
            let error = api
                .create(&mut inputs, &mut startup_info(), 0, &identity, FRAMING)
                .err()
                .expect("invalid sandbox identity must be rejected");
            assert!(error.to_string().contains("identity"), "{error:#}");
        }
        CALLS.with_borrow(|calls| assert!(calls.is_empty()));
    }

    #[test]
    fn invalid_specification_is_rejected_before_the_native_call() {
        let mut inputs = inputs();
        let api = SandboxApi {
            create_process: reject_launch,
        };
        for specification in [b"".as_slice(), b"{}".as_slice(), b"\0\0\0\0PSEC".as_slice()] {
            let error = api
                .create(
                    &mut inputs,
                    &mut startup_info(),
                    0,
                    &wide::null_terminated("Datadog.Test"),
                    specification,
                )
                .err()
                .expect("uncompiled policy must be rejected");
            assert!(error.to_string().contains("SBOX"), "{error:#}");
        }
        CALLS.with_borrow(|calls| assert!(calls.is_empty()));
    }

    #[test]
    fn inherited_stdio_is_rejected_before_the_native_call() {
        let mut inputs = inputs();
        let api = SandboxApi {
            create_process: reject_launch,
        };
        let mut startup = startup_info();
        startup.dwFlags = STARTF_USESTDHANDLES;
        let error = api
            .create(
                &mut inputs,
                &mut startup,
                0,
                &wide::null_terminated("Datadog.Test"),
                FRAMING,
            )
            .err()
            .expect("sandbox must refuse inherited handles");
        assert!(error.to_string().contains("standard I/O handles"));
        CALLS.with_borrow(|calls| assert!(calls.is_empty()));
    }

    #[test]
    fn stop_before_native_call_refuses_sandbox_creation() {
        let mut inputs = inputs();
        let api = SandboxApi {
            create_process: reject_launch,
        };
        let _stop = crate::stop::testing::force_stop();
        let error = api
            .create(
                &mut inputs,
                &mut startup_info(),
                0,
                &wide::null_terminated("Datadog.Test"),
                FRAMING,
            )
            .err()
            .expect("shutdown must prevent sandbox creation");
        assert!(crate::stop::io_kinds(&error).any(|kind| kind == std::io::ErrorKind::Interrupted));
        CALLS.with_borrow(|calls| assert!(calls.is_empty()));
    }
}
