use std::io::Write;
use std::process::ExitCode;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

use node_component_preflight::cli::{self, Command};
use node_component_preflight::fault::ALLOW_ENV;
use node_component_preflight::gpu::{cuda::Cuda, dcgm, workload};
use node_component_preflight::prng::hex;
use node_component_preflight::schema::{Status, TOOL};
use node_component_preflight::{checks, cpu, run, VERSION};
use signal_hook::consts::{SIGINT, SIGTERM};

const EXIT_INTERNAL: u8 = 1;
const EXIT_USAGE: u8 = 2;
const EXIT_INTERRUPTED: u8 = 3;

fn main() -> ExitCode {
    let allow_injection = std::env::var(ALLOW_ENV).is_ok_and(|v| v == "1");
    let cfg = match cli::parse(std::env::args().skip(1), allow_injection) {
        Ok(Command::Run(cfg)) => cfg,
        Ok(Command::Help) => {
            print!("{}", cli::HELP);
            return ExitCode::SUCCESS;
        }
        Ok(Command::Version) => {
            println!("{TOOL} {VERSION}");
            return ExitCode::SUCCESS;
        }
        Ok(Command::ListChecks) => {
            for name in checks::HOST {
                println!("{name}\tavailable\t{}", checks::describe(name));
            }
            // Whether a GPU check can run is a property of this machine.
            let gpus = Cuda::open().map_or(0, |c| {
                use node_component_preflight::gpu::Backend;
                c.devices().len()
            });
            for name in checks::GPU {
                let can_run = match name {
                    checks::GPU_DCGM_DIAG => {
                        dcgm::find(std::path::Path::new(dcgm::DEFAULT_PROGRAM)).is_some()
                    }
                    checks::GPU_NVLINK_BANDWIDTH => gpus >= 2,
                    _ => gpus >= 1,
                };
                let state = if can_run { "available" } else { "unavailable" };
                println!("{name}\t{state}\t{}", checks::describe(name));
            }
            return ExitCode::SUCCESS;
        }
        Ok(Command::CpuDigest { seed, iterations }) => {
            println!("{}", hex(cpu::digest(seed, iterations)));
            return ExitCode::SUCCESS;
        }
        Ok(Command::GpuDigest { seed, n, rounds }) => {
            let threads = std::thread::available_parallelism().map_or(1, |n| n.get());
            println!(
                "{}",
                hex(workload::reference_cycle(n, rounds, seed, threads))
            );
            return ExitCode::SUCCESS;
        }
        Err(e) => {
            eprintln!("{TOOL}: {e}\n{TOOL}: try --help");
            return ExitCode::from(EXIT_USAGE);
        }
    };

    // The first SIGTERM or SIGINT asks the stressors to stop, so the report
    // is still printed; a second one ends the process at once.
    let cancel = Arc::new(AtomicBool::new(false));
    for signal in [SIGTERM, SIGINT] {
        let armed =
            signal_hook::flag::register_conditional_shutdown(signal, 128 + signal, cancel.clone())
                .and_then(|_| signal_hook::flag::register(signal, cancel.clone()));
        if let Err(e) = armed {
            eprintln!("{TOOL}: could not handle signal {signal}: {e}");
            return ExitCode::from(EXIT_INTERNAL);
        }
    }

    let report = match run::run(&cfg, cancel.clone()) {
        Ok(r) => r,
        Err(e) => {
            eprintln!("{TOOL}: {e}");
            return ExitCode::from(EXIT_USAGE);
        }
    };
    if let Err(e) = report.validate() {
        eprintln!("{TOOL}: internal error: the report breaks its own schema: {e}");
        return ExitCode::from(EXIT_INTERNAL);
    }
    let text = if cfg.pretty {
        serde_json::to_string_pretty(&report)
    } else {
        serde_json::to_string(&report)
    };
    let printed = text
        .map_err(|e| e.to_string())
        .and_then(|t| writeln!(std::io::stdout().lock(), "{t}").map_err(|e| e.to_string()));
    if let Err(e) = printed {
        eprintln!("{TOOL}: could not write the report: {e}");
        return ExitCode::from(EXIT_INTERNAL);
    }
    let interrupted = cancel.load(Ordering::Relaxed)
        || report.checks.iter().any(|c| c.status == Status::Cancelled);
    if interrupted {
        return ExitCode::from(EXIT_INTERRUPTED);
    }
    ExitCode::SUCCESS
}
