//! The component preflight suite of node-health: stressors for a node's CPU,
//! memory, storage and GPUs, run by the `node-component-preflight` binary, which
//! prints one JSON report. See README.md for the schema and the flags, and
//! pkg/preflight/component for the Go adapter that turns the report into
//! preflight check results.

#![deny(unsafe_code)]

pub mod budget;
pub mod checks;
pub mod cli;
pub mod cpu;
pub mod fault;
pub mod gpu;
pub mod memory;
pub mod prng;
pub mod run;
pub mod schema;
pub mod storage;
#[allow(unsafe_code)]
pub mod sys;

pub const VERSION: &str = env!("CARGO_PKG_VERSION");
