// Links the rc-x509-ffi crate into a static library for the Agent's Go client.
// The crate's #[no_mangle] C functions come with it; re-exporting it makes
// sure rustc links it in.
pub use rc_x509_ffi::*;
