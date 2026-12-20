use std::collections::BTreeMap;
use std::env;
use std::fmt::Write as _;
use std::fs;
use std::hint::black_box;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

use ovrt_core::{RuntimeRole, RuntimeUnitDescriptor};
use ovrt_native::NativeRuntimeHost;
use ovrt_unit::{RuntimeOutput, RuntimeUnit};

struct DenseComputeUnit {
    rounds: usize,
}

impl RuntimeUnit for DenseComputeUnit {
    fn descriptor(&self) -> RuntimeUnitDescriptor {
        RuntimeUnitDescriptor {
            unit_id: "bench.compute_dense".to_owned(),
            role: RuntimeRole::Compute,
            input_schema: "bench/f64".to_owned(),
            output_schema: "bench/u64".to_owned(),
            supports_wasm: true,
            supports_native: true,
            requires_shared_memory: false,
            supports_gpu: false,
            max_concurrency: 16,
        }
    }

    fn execute(&self, input: &[u8], output: &mut dyn RuntimeOutput) -> Result<(), String> {
        let mut f0 = 1.00001_f64;
        let mut f1 = 0.99999_f64;
        let mut f2 = 1.00002_f64;
        let mut f3 = 0.99998_f64;
        let mut u0 = 0x243f_6a88_85a3_08d3_u64;
        let mut u1 = 0x1319_8a2e_0370_7344_u64;

        for _ in 0..self.rounds {
            for chunk in input.chunks_exact(32) {
                let w0 = u64::from_le_bytes(chunk[0..8].try_into().unwrap());
                let w1 = u64::from_le_bytes(chunk[8..16].try_into().unwrap());
                let w2 = u64::from_le_bytes(chunk[16..24].try_into().unwrap());
                let w3 = u64::from_le_bytes(chunk[24..32].try_into().unwrap());

                u0 = u0.wrapping_mul(0x9e37_79b9_7f4a_7c15) ^ w0;
                u1 = u1.wrapping_add(w1) ^ u0.rotate_right(19);
                f0 = f0.mul_add(1.0000001, (w0 & 0xffff) as f64 * 1e-6);
                f1 = f1.mul_add(0.9999999, (w1 & 0xffff) as f64 * 1e-6);
                f2 = f2.mul_add(1.0000002, (w2 & 0xffff) as f64 * 1e-6);
                f3 = f3.mul_add(0.9999998, (w3 & 0xffff) as f64 * 1e-6);
            }
        }
        let digest = u0 ^ u1 ^ (f0 + f1 + f2 + f3).to_bits();
        output.write(&digest.to_le_bytes())
    }
}

struct CacheProbeUnit {
    steps: usize,
}

impl RuntimeUnit for CacheProbeUnit {
    fn descriptor(&self) -> RuntimeUnitDescriptor {
        RuntimeUnitDescriptor {
            unit_id: "bench.cache_probe".to_owned(),
            role: RuntimeRole::Compute,
            input_schema: "bench/u64".to_owned(),
            output_schema: "bench/u64".to_owned(),
            supports_wasm: true,
            supports_native: true,
            requires_shared_memory: false,
            supports_gpu: false,
            max_concurrency: 16,
        }
    }

    fn execute(&self, input: &[u8], output: &mut dyn RuntimeOutput) -> Result<(), String> {
        let len = input.len() / 8;
        if len == 0 {
            return output.write(&0_u64.to_le_bytes());
        }
        let mut idx = 17_usize % len;
        let mut acc = 0_u64;
        for _ in 0..self.steps {
            let off = idx * 8;
            let val = u64::from_le_bytes(input[off..off + 8].try_into().unwrap());
            acc ^= val;
            idx = (idx + 997 + (val as usize & 63)) % len;
        }
        output.write(&acc.to_le_bytes())
    }
}

#[derive(Clone, Debug)]
struct Summary {
    count: usize,
    p50_ms: f64,
    p95_ms: f64,
    p99_ms: f64,
    max_ms: f64,
    ops_per_sec: f64,
}

fn summarize(samples: &[f64], total: Duration) -> Summary {
    if samples.is_empty() {
        return Summary {
            count: 0,
            p50_ms: 0.0,
            p95_ms: 0.0,
            p99_ms: 0.0,
            max_ms: 0.0,
            ops_per_sec: 0.0,
        };
    }
    let mut sorted = samples.to_vec();
    sorted.sort_by(f64::total_cmp);
    let q = |frac: f64| -> f64 {
        let idx = ((sorted.len() as f64 * frac).ceil() as usize).saturating_sub(1);
        (sorted[idx.min(sorted.len() - 1)] * 1000.0).round() / 1000.0
    };
    let ops = if total.as_secs_f64() > 0.0 {
        ((samples.len() as f64 / total.as_secs_f64()) * 100.0).round() / 100.0
    } else {
        0.0
    };
    Summary {
        count: samples.len(),
        p50_ms: q(0.50),
        p95_ms: q(0.95),
        p99_ms: q(0.99),
        max_ms: q(1.00),
        ops_per_sec: ops,
    }
}

fn parse_ranges() -> Vec<Duration> {
    if let Ok(raw) = env::var("FOUNDATION_SUSTAINED_RANGES") {
        let mut out = Vec::new();
        for part in raw.split(',') {
            let trimmed = part.trim();
            if let Some(ms) = trimmed.strip_suffix("ms") {
                if let Ok(v) = ms.parse::<u64>() {
                    if v > 0 {
                        out.push(Duration::from_millis(v));
                    }
                }
            } else if let Some(s) = trimmed.strip_suffix('s') {
                if let Ok(v) = s.parse::<f64>() {
                    if v > 0.0 {
                        out.push(Duration::from_secs_f64(v));
                    }
                }
            }
        }
        if !out.is_empty() {
            return out;
        }
    }
    if env::var("FOUNDATION_SUSTAINED_SOAK").as_deref() == Ok("1") {
        vec![
            Duration::from_millis(250),
            Duration::from_secs(1),
            Duration::from_secs(5),
            Duration::from_secs(15),
            Duration::from_secs(30),
            Duration::from_secs(60),
        ]
    } else {
        vec![Duration::from_millis(250), Duration::from_secs(1), Duration::from_secs(3)]
    }
}

fn fill_prng(dst: &mut [u8], mut seed: u64) {
    for chunk in dst.chunks_exact_mut(8) {
        seed = seed.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mut z = seed;
        z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        z ^= z >> 31;
        chunk.copy_from_slice(&z.to_le_bytes());
    }
}

fn run_burst(
    host: &NativeRuntimeHost,
    threads: usize,
    unit_id: &str,
    input: &[u8],
    window: Duration,
) -> (Vec<(f64, f64)>, Duration) {
    let stop = AtomicBool::new(false);
    let started = Instant::now();
    let per_thread = thread::scope(|scope| {
        let mut handles = Vec::with_capacity(threads);
        for _ in 0..threads {
            handles.push(scope.spawn(|| {
                let mut out = [0_u8; 8];
                let mut local = Vec::with_capacity(1024);
                while !stop.load(Ordering::Relaxed) {
                    let wall_ms = started.elapsed().as_secs_f64() * 1000.0;
                    let t0 = Instant::now();
                    let written = host
                        .dispatch_direct_into(unit_id, black_box(input), black_box(&mut out))
                        .expect("dispatch_direct_into");
                    black_box(written);
                    let dt_ms = t0.elapsed().as_secs_f64() * 1000.0;
                    local.push((wall_ms, dt_ms));
                    if started.elapsed() >= window {
                        stop.store(true, Ordering::Relaxed);
                        break;
                    }
                }
                local
            }));
        }
        let mut all = Vec::new();
        for handle in handles {
            all.extend(handle.join().expect("worker thread"));
        }
        all
    });
    (per_thread, started.elapsed())
}

fn calibrate_rounds(input: &[u8], target_ms: f64) -> usize {
    let mut rounds = 64_usize;
    for _ in 0..5 {
        let host = NativeRuntimeHost::new(BTreeMap::from([(RuntimeRole::Compute, 16)]));
        host.register_unit(Arc::new(DenseComputeUnit { rounds })).expect("register");
        let mut out = [0_u8; 8];
        let _ = host.dispatch_direct_into("bench.compute_dense", input, &mut out);
        let t0 = Instant::now();
        let _ = host.dispatch_direct_into("bench.compute_dense", input, &mut out);
        let dt_ms = t0.elapsed().as_secs_f64() * 1000.0;
        if dt_ms >= target_ms * 0.6 && dt_ms <= target_ms * 1.6 {
            break;
        }
        let next = ((rounds as f64) * (target_ms / dt_ms.max(0.05))).round() as usize;
        rounds = next.clamp(4, 16_384);
    }
    rounds
}

fn summary_json(s: &Summary) -> String {
    format!(
        "{{\"count\":{},\"p50Ms\":{:.3},\"p95Ms\":{:.3},\"p99Ms\":{:.3},\"maxMs\":{:.3},\"opsPerSec\":{:.2}}}",
        s.count, s.p50_ms, s.p95_ms, s.p99_ms, s.max_ms, s.ops_per_sec
    )
}

fn main() {
    let ranges = parse_ranges();
    let payload_len = 64 * 1024;
    let zero_buf = vec![0_u8; payload_len];
    let mut prng_buf = vec![0_u8; payload_len];
    fill_prng(&mut prng_buf, 0x2026_1208);

    let mut cache_buf = vec![0_u8; 16 * 1024 * 1024];
    fill_prng(&mut cache_buf, 0xdead_beef_cafe_1234);

    let rounds = calibrate_rounds(&prng_buf, 2.0);
    let host = NativeRuntimeHost::new(BTreeMap::from([(RuntimeRole::Compute, 16)]));
    host.register_unit(Arc::new(DenseComputeUnit { rounds })).expect("register dense");
    host.register_unit(Arc::new(CacheProbeUnit { steps: 120_000 })).expect("register cache");

    println!("rust sustained_power_bench rounds={rounds} threads_sweep=1,2,4,6,8,12");

    // 1. Multi-range duration ramp on 4 threads.
    let mut ramp_json = String::from("[");
    for (idx, dur) in ranges.iter().enumerate() {
        thread::sleep(Duration::from_millis(250));
        let (samples, elapsed) = run_burst(&host, 4, "bench.compute_dense", &prng_buf, *dur);
        let latencies: Vec<f64> = samples.iter().map(|s| s.1).collect();
        let early: Vec<f64> = samples.iter().filter(|s| s.0 < 20.0).map(|s| s.1).collect();
        let late: Vec<f64> = samples.iter().filter(|s| s.0 >= 40.0).map(|s| s.1).collect();
        let overall = summarize(&latencies, elapsed);
        let early_s = summarize(&early, Duration::from_millis(20));
        let late_s = summarize(&late, elapsed.saturating_sub(Duration::from_millis(40)));
        println!(
            "ramp\t{}ms\tops={}\tp50={:.3}ms\tp95={:.3}ms\tearly_p50={:.3}ms\tlate_p50={:.3}ms\tops_s={:.2}",
            dur.as_millis(),
            overall.count,
            overall.p50_ms,
            overall.p95_ms,
            early_s.p50_ms,
            late_s.p50_ms,
            overall.ops_per_sec
        );
        if idx > 0 {
            ramp_json.push(',');
        }
        let _ = write!(
            ramp_json,
            "{{\"targetMs\":{},\"actualMs\":{},\"overall\":{},\"early0To20Ms\":{},\"late40MsPlus\":{}}}",
            dur.as_millis(),
            elapsed.as_millis(),
            summary_json(&overall),
            summary_json(&early_s),
            summary_json(&late_s)
        );
    }
    ramp_json.push(']');

    // 2. Thread-count power-knee sweep.
    let thread_counts = [1_usize, 2, 4, 6, 8, 12];
    let mut knee_json = String::from("[");
    let mut base_ops = 0.0_f64;
    for (idx, &threads) in thread_counts.iter().enumerate() {
        let _ =
            run_burst(&host, threads, "bench.compute_dense", &prng_buf, Duration::from_millis(150));
        let (samples, elapsed) =
            run_burst(&host, threads, "bench.compute_dense", &prng_buf, Duration::from_secs(2));
        let latencies: Vec<f64> = samples.iter().map(|s| s.1).collect();
        let sum = summarize(&latencies, elapsed);
        if threads == 1 {
            base_ops = sum.ops_per_sec;
        }
        let eff = if base_ops > 0.0 {
            ((sum.ops_per_sec / (base_ops * threads as f64)) * 1000.0).round() / 1000.0
        } else {
            1.0
        };
        println!(
            "knee\tthreads={threads}\tops_s={:.2}\teff={eff:.3}\tp50={:.3}ms\tp95={:.3}ms",
            sum.ops_per_sec, sum.p50_ms, sum.p95_ms
        );
        if idx > 0 {
            knee_json.push(',');
        }
        let _ = write!(
            knee_json,
            "{{\"threads\":{threads},\"scalingEfficiency\":{eff:.3},\"summary\":{}}}",
            summary_json(&sum)
        );
    }
    knee_json.push(']');

    // 3. Zero vs PRNG alternating bursts.
    let mut zero_lat = Vec::new();
    let mut prng_lat = Vec::new();
    let mut zero_dur = Duration::ZERO;
    let mut prng_dur = Duration::ZERO;
    for round in 0..4 {
        let order = if round % 2 == 0 { [true, false] } else { [false, true] };
        for is_zero in order {
            thread::sleep(Duration::from_millis(200));
            let buf = if is_zero { &zero_buf } else { &prng_buf };
            let (samples, elapsed) =
                run_burst(&host, 4, "bench.compute_dense", buf, Duration::from_millis(400));
            if is_zero {
                zero_lat.extend(samples.into_iter().map(|s| s.1));
                zero_dur += elapsed;
            } else {
                prng_lat.extend(samples.into_iter().map(|s| s.1));
                prng_dur += elapsed;
            }
        }
    }
    let zero_sum = summarize(&zero_lat, zero_dur);
    let prng_sum = summarize(&prng_lat, prng_dur);
    println!(
        "entropy\tzero_p50={:.3}ms\tprng_p50={:.3}ms\tzero_ops_s={:.2}\tprng_ops_s={:.2}",
        zero_sum.p50_ms, prng_sum.p50_ms, zero_sum.ops_per_sec, prng_sum.ops_per_sec
    );

    // 4. Recovery tail on L3 cache probe after 1s 8-thread compute burst.
    thread::sleep(Duration::from_millis(300));
    let mut rested = Vec::new();
    let mut probe_out = [0_u8; 8];
    for _ in 0..12 {
        let t0 = Instant::now();
        host.dispatch_direct_into("bench.cache_probe", &cache_buf, &mut probe_out)
            .expect("cache probe");
        rested.push(t0.elapsed().as_secs_f64() * 1000.0);
    }
    let rested_sum = summarize(&rested, Duration::from_secs(1));

    let mut rec_json = String::from("[");
    for (idx, gap_ms) in [0_u64, 20, 50, 100, 200].iter().enumerate() {
        let mut gap_samples = Vec::new();
        for _ in 0..3 {
            let _ = run_burst(&host, 8, "bench.compute_dense", &prng_buf, Duration::from_secs(1));
            if *gap_ms > 0 {
                thread::sleep(Duration::from_millis(*gap_ms));
            }
            let t0 = Instant::now();
            host.dispatch_direct_into("bench.cache_probe", &cache_buf, &mut probe_out)
                .expect("cache probe");
            gap_samples.push(t0.elapsed().as_secs_f64() * 1000.0);
            thread::sleep(Duration::from_millis(250));
        }
        let gap_sum = summarize(&gap_samples, Duration::from_secs(1));
        println!(
            "recovery\tgap={}ms\tp50={:.3}ms\trested_p50={:.3}ms",
            gap_ms, gap_sum.p50_ms, rested_sum.p50_ms
        );
        if idx > 0 {
            rec_json.push(',');
        }
        let _ = write!(rec_json, "{{\"gapMs\":{gap_ms},\"probe\":{}}}", summary_json(&gap_sum));
    }
    rec_json.push(']');

    let out_dir = env::var("FOUNDATION_SUSTAINED_OUT_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|_| PathBuf::from("benchmark-results"));
    let _ = fs::create_dir_all(&out_dir);
    let out_file = out_dir.join("rust_ovrt_sustained.json");
    let json = format!(
        "{{\n  \"arch\": \"{}\",\n  \"os\": \"{}\",\n  \"calibratedRounds\": {},\n  \"durationRamp\": {},\n  \"threadKnee\": {},\n  \"entropyZero\": {},\n  \"entropyPRNG\": {},\n  \"restedCacheProbe\": {},\n  \"recoveryTail\": {}\n}}\n",
        env::consts::ARCH,
        env::consts::OS,
        rounds,
        ramp_json,
        knee_json,
        summary_json(&zero_sum),
        summary_json(&prng_sum),
        summary_json(&rested_sum),
        rec_json
    );
    fs::write(&out_file, json).expect("write rust sustained report");
    println!("wrote {}", out_file.display());
}
