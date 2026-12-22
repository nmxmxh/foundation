//! Stress benchmark suite comparing Foundation's legacy `Arc<Mutex<mpsc::Receiver>>`
//! shared queue against [`BitmaskScheduler`] across Joblet's four core axes:
//! 1. Steady-state multi-thread scaling (`1, 2, 4, 6, 8` threads) across priorities
//! 2. Oversubscription (8 threads hammering 1 subtree / 1 shared queue)
//! 3. 1-Producer-to-N-Consumers handoff & burst drain
//! 4. Urgent (`Realtime`) tail latency & starvation coverage under continuous `Low` loaders
//! 5. End-to-end `NativeRuntimeHost::dispatch` throughput

use std::collections::BTreeMap;
use std::hint::black_box;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{mpsc, Arc, Barrier, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use ovrt_core::{RuntimeRole, RuntimeUnitDescriptor};
use ovrt_native::{BitmaskScheduler, BoostCursor, NativeRuntimeHost, PushError, TaskPriority};
use ovrt_unit::{RuntimeOutput, RuntimeUnit};

struct EchoUnit;

impl RuntimeUnit for EchoUnit {
    fn descriptor(&self) -> RuntimeUnitDescriptor {
        RuntimeUnitDescriptor {
            unit_id: "bench.echo".to_string(),
            role: RuntimeRole::Compute,
            input_schema: "foundation/v1/envelope.capnp".to_string(),
            output_schema: "foundation/v1/envelope.capnp".to_string(),
            supports_wasm: false,
            supports_native: true,
            requires_shared_memory: false,
            supports_gpu: false,
            max_concurrency: 64,
        }
    }

    fn execute(&self, input: &[u8], output: &mut dyn RuntimeOutput) -> Result<(), String> {
        output.write(input)
    }
}

fn calc_cv(samples: &[f64]) -> f64 {
    if samples.len() <= 1 {
        return 0.0;
    }
    let mean = samples.iter().sum::<f64>() / samples.len() as f64;
    if mean == 0.0 {
        return 0.0;
    }
    let var = samples.iter().map(|v| (v - mean) * (v - mean)).sum::<f64>() / samples.len() as f64;
    var.sqrt() / mean
}

fn nearest_rank_ns(sorted: &[u64], pct: f64) -> u64 {
    if sorted.is_empty() {
        return 0;
    }
    let rank = ((pct / 100.0) * sorted.len() as f64).ceil() as usize;
    sorted[rank.saturating_sub(1).min(sorted.len() - 1)]
}

fn bench_legacy_shared_queue_steady(threads: usize, duration: Duration) -> (f64, f64) {
    let (tx, rx) = mpsc::sync_channel::<u64>(threads * 64);
    let rx = Arc::new(Mutex::new(rx));
    for i in 0..(threads * 32) {
        tx.try_send(i as u64).expect("seed");
    }

    let stop = Arc::new(AtomicBool::new(false));
    let barrier = Arc::new(Barrier::new(threads + 1));
    let mut handles = Vec::with_capacity(threads);

    for _ in 0..threads {
        let tx = tx.clone();
        let rx = Arc::clone(&rx);
        let stop = Arc::clone(&stop);
        let barrier = Arc::clone(&barrier);
        handles.push(thread::spawn(move || {
            barrier.wait();
            let mut ops = 0_u64;
            while !stop.load(Ordering::Relaxed) {
                let item = {
                    let guard = rx.lock().expect("lock");
                    guard.try_recv().ok()
                };
                if let Some(v) = item {
                    black_box(v);
                    let _ = tx.try_send(v.wrapping_add(1));
                    ops += 1;
                }
            }
            ops
        }));
    }

    barrier.wait();
    let start = Instant::now();
    thread::sleep(duration);
    stop.store(true, Ordering::Relaxed);
    let elapsed = start.elapsed().as_secs_f64();

    let counts: Vec<f64> = handles.into_iter().map(|h| h.join().expect("join") as f64).collect();
    let total: f64 = counts.iter().sum();
    (total / elapsed / 1e6, calc_cv(&counts))
}

fn bench_bitmask_steady(threads: usize, priority: TaskPriority, duration: Duration) -> (f64, f64) {
    let sched = Arc::new(BitmaskScheduler::<u64>::new(threads, 64));
    for w in 0..threads {
        for i in 0..32 {
            sched.push_to_subtree(w, i as u64, priority).expect("seed");
        }
    }

    let stop = Arc::new(AtomicBool::new(false));
    let barrier = Arc::new(Barrier::new(threads + 1));
    let mut handles = Vec::with_capacity(threads);

    for w in 0..threads {
        let sched = Arc::clone(&sched);
        let stop = Arc::clone(&stop);
        let barrier = Arc::clone(&barrier);
        handles.push(thread::spawn(move || {
            barrier.wait();
            let mut ops = 0_u64;
            while !stop.load(Ordering::Relaxed) {
                if let Some(v) = sched.try_pop(w, &[]) {
                    black_box(v);
                    let _ = sched.push_to_subtree(w, v.wrapping_add(1), priority);
                    ops += 1;
                }
            }
            ops
        }));
    }

    barrier.wait();
    let start = Instant::now();
    thread::sleep(duration);
    stop.store(true, Ordering::Relaxed);
    let elapsed = start.elapsed().as_secs_f64();

    let counts: Vec<f64> = handles.into_iter().map(|h| h.join().expect("join") as f64).collect();
    let total: f64 = counts.iter().sum();
    (total / elapsed / 1e6, calc_cv(&counts))
}

fn bench_oversubscription(threads: usize, duration: Duration) -> (f64, f64) {
    // Legacy: N threads on 1 shared mutex queue (capacity 64).
    let (legacy_mops, _) = bench_legacy_shared_queue_steady(threads, duration);

    // BitmaskScheduler: N threads all hammering 1 single subtree (capacity 64).
    let sched = Arc::new(BitmaskScheduler::<u64>::new(1, 64));
    for i in 0..32 {
        sched.push_to_subtree(0, i as u64, TaskPriority::Normal).expect("seed");
    }
    let stop = Arc::new(AtomicBool::new(false));
    let barrier = Arc::new(Barrier::new(threads + 1));
    let mut handles = Vec::with_capacity(threads);
    for _ in 0..threads {
        let sched = Arc::clone(&sched);
        let stop = Arc::clone(&stop);
        let barrier = Arc::clone(&barrier);
        handles.push(thread::spawn(move || {
            barrier.wait();
            let mut ops = 0_u64;
            while !stop.load(Ordering::Relaxed) {
                if let Some(v) = sched.try_pop(0, &[]) {
                    black_box(v);
                    let _ = sched.push_to_subtree(0, v.wrapping_add(1), TaskPriority::Normal);
                    ops += 1;
                }
            }
            ops
        }));
    }
    barrier.wait();
    let start = Instant::now();
    thread::sleep(duration);
    stop.store(true, Ordering::Relaxed);
    let elapsed = start.elapsed().as_secs_f64();
    let bitmask_total: u64 = handles.into_iter().map(|h| h.join().expect("join")).sum();
    let bitmask_mops = bitmask_total as f64 / elapsed / 1e6;
    (legacy_mops, bitmask_mops)
}

fn bench_1p_nc_handoff(consumers: usize, total_items: usize) -> (f64, f64) {
    // Legacy 1P-NC.
    let legacy_mops = {
        let (tx, rx) = mpsc::sync_channel::<u64>(consumers * 64);
        let rx = Arc::new(Mutex::new(rx));
        let consumed = Arc::new(AtomicU64::new(0));
        let barrier = Arc::new(Barrier::new(consumers + 1));
        let mut handles = Vec::with_capacity(consumers);
        for _ in 0..consumers {
            let rx = Arc::clone(&rx);
            let consumed = Arc::clone(&consumed);
            let barrier = Arc::clone(&barrier);
            handles.push(thread::spawn(move || {
                barrier.wait();
                loop {
                    let msg = {
                        let guard = rx.lock().expect("lock");
                        guard.recv()
                    };
                    match msg {
                        Ok(v) => {
                            black_box(v);
                            consumed.fetch_add(1, Ordering::Relaxed);
                        }
                        Err(_) => break,
                    }
                }
            }));
        }
        barrier.wait();
        let start = Instant::now();
        for i in 0..total_items {
            tx.send(i as u64).expect("send");
        }
        drop(tx);
        for h in handles {
            h.join().expect("join");
        }
        let elapsed = start.elapsed().as_secs_f64();
        total_items as f64 / elapsed / 1e6
    };

    // BitmaskScheduler 1P-NC.
    let bitmask_mops = {
        let sched = Arc::new(BitmaskScheduler::<u64>::new(consumers, 64));
        let consumed = Arc::new(AtomicU64::new(0));
        let barrier = Arc::new(Barrier::new(consumers + 1));
        let mut handles = Vec::with_capacity(consumers);
        for w in 0..consumers {
            let sched = Arc::clone(&sched);
            let consumed = Arc::clone(&consumed);
            let barrier = Arc::clone(&barrier);
            handles.push(thread::spawn(move || {
                barrier.wait();
                let mut counter = 0_u32;
                while let Some(v) = sched.pop_blocking_with_cursor(w, &[], &mut counter) {
                    black_box(v);
                    consumed.fetch_add(1, Ordering::Relaxed);
                }
            }));
        }
        barrier.wait();
        let start = Instant::now();
        for i in 0..total_items {
            let mut val = i as u64;
            loop {
                match sched.push_to_subtree(i % consumers, val, TaskPriority::Normal) {
                    Ok(()) => break,
                    Err(PushError::Full(v)) => {
                        val = v;
                        std::hint::spin_loop();
                    }
                    Err(PushError::Shutdown(_)) => panic!("shutdown"),
                }
            }
        }
        while consumed.load(Ordering::Acquire) < total_items as u64 {
            std::hint::spin_loop();
        }
        let elapsed = start.elapsed().as_secs_f64();
        sched.shutdown();
        for h in handles {
            h.join().expect("join");
        }
        total_items as f64 / elapsed / 1e6
    };

    (legacy_mops, bitmask_mops)
}

fn bench_urgent_wait_and_starvation(workers: usize, urgent_samples: usize) {
    let sched = Arc::new(BitmaskScheduler::<(u8, Instant)>::new(workers, 64));
    let stop = Arc::new(AtomicBool::new(false));
    let urgent_latencies = Arc::new(Mutex::new(Vec::<u64>::with_capacity(urgent_samples)));
    let low_seeded_completed = Arc::new(AtomicU64::new(0));
    let low_seeded_count = 64_u64;

    // Seed 64 tagged Low tasks that must all complete via boost_starved despite continuous High load.
    for i in 0..low_seeded_count {
        sched
            .push_to_subtree(i as usize % workers, (2, Instant::now()), TaskPriority::Low)
            .expect("seed low");
    }

    let mut handles = Vec::new();
    for w in 0..workers {
        let sched = Arc::clone(&sched);
        let stop = Arc::clone(&stop);
        let lats = Arc::clone(&urgent_latencies);
        let low_done = Arc::clone(&low_seeded_completed);
        handles.push(thread::spawn(move || {
            let mut counter = 0_u32;
            while let Some((kind, enqueued)) = sched.pop_blocking_with_cursor(w, &[], &mut counter)
            {
                match kind {
                    0 => {
                        let ns = enqueued.elapsed().as_nanos() as u64;
                        if let Ok(mut g) = lats.lock() {
                            g.push(ns);
                        }
                    }
                    2 => {
                        low_done.fetch_add(1, Ordering::Relaxed);
                    }
                    _ => {
                        // Refill background High traffic while running.
                        if !stop.load(Ordering::Relaxed) {
                            let _ = sched.push_to_subtree(w, (1, enqueued), TaskPriority::High);
                        }
                    }
                }
            }
        }));
    }

    // Seed continuous High background traffic (16 per worker).
    for w in 0..workers {
        for _ in 0..16 {
            let _ = sched.push_to_subtree(w, (1, Instant::now()), TaskPriority::High);
        }
    }

    // Heartbeat thread calling boost_starved every 1 ms.
    let s_boost = Arc::clone(&sched);
    let stop_boost = Arc::clone(&stop);
    let booster = thread::spawn(move || {
        let mut cursor = BoostCursor::new();
        while !stop_boost.load(Ordering::Relaxed) {
            let _ = s_boost.boost_starved(&mut cursor, 16);
            thread::sleep(Duration::from_millis(1));
        }
    });

    // Inject urgent Realtime samples at steady intervals.
    for i in 0..urgent_samples {
        let now = Instant::now();
        let _ = sched.push_to_subtree(i % workers, (0, now), TaskPriority::Realtime);
        thread::sleep(Duration::from_micros(50));
    }

    // Wait briefly for urgent samples and boosted low tasks to drain.
    let wait_start = Instant::now();
    while (urgent_latencies.lock().expect("lats").len() < urgent_samples
        || low_seeded_completed.load(Ordering::Relaxed) < low_seeded_count)
        && wait_start.elapsed() < Duration::from_secs(2)
    {
        thread::sleep(Duration::from_millis(1));
    }

    stop.store(true, Ordering::Relaxed);
    sched.shutdown();
    booster.join().expect("booster");
    for h in handles {
        h.join().expect("worker");
    }

    let mut lats = urgent_latencies.lock().expect("lats").clone();
    lats.sort_unstable();
    let completed_low = low_seeded_completed.load(Ordering::Relaxed);
    println!(
        "urgent_realtime_wait (workers={workers}, n={}): p50={} ns  p95={} ns  p99={} ns  low_starvation_completed={}/{} ({:.1}%)",
        lats.len(),
        nearest_rank_ns(&lats, 50.0),
        nearest_rank_ns(&lats, 95.0),
        nearest_rank_ns(&lats, 99.0),
        completed_low,
        low_seeded_count,
        (completed_low as f64 / low_seeded_count as f64) * 100.0
    );
}

fn bench_native_runtime_host_dispatch(callers: usize, duration: Duration) -> f64 {
    let host = Arc::new(NativeRuntimeHost::with_slots_per_subtree(
        BTreeMap::from([(RuntimeRole::Compute, callers)]),
        16,
    ));
    host.register_unit(Arc::new(EchoUnit)).expect("register");

    let stop = Arc::new(AtomicBool::new(false));
    let barrier = Arc::new(Barrier::new(callers + 1));
    let mut handles = Vec::with_capacity(callers);

    for _ in 0..callers {
        let host = Arc::clone(&host);
        let stop = Arc::clone(&stop);
        let barrier = Arc::clone(&barrier);
        handles.push(thread::spawn(move || {
            barrier.wait();
            let mut ops = 0_u64;
            while !stop.load(Ordering::Relaxed) {
                let res = host
                    .dispatch_with_priority("bench.echo", vec![7_u8; 64], TaskPriority::Normal)
                    .expect("dispatch");
                black_box(res);
                ops += 1;
            }
            ops
        }));
    }

    barrier.wait();
    let start = Instant::now();
    thread::sleep(duration);
    stop.store(true, Ordering::Relaxed);
    let elapsed = start.elapsed().as_secs_f64();
    let total: u64 = handles.into_iter().map(|h| h.join().expect("join")).sum();
    total as f64 / elapsed
}

fn main() {
    let window = Duration::from_millis(250);
    println!("=== 1. Steady-state scaling (250 ms/cell, M ops/sec) ===");
    println!(
        "{:<8} {:>12} {:>12} {:>12} {:>12} {:>10}",
        "threads", "legacy_mux", "bitmask_rt", "bitmask_norm", "bitmask_low", "speedup"
    );
    for &t in &[1_usize, 2, 4, 6, 8] {
        let (legacy, _) = bench_legacy_shared_queue_steady(t, window);
        let (rt, _) = bench_bitmask_steady(t, TaskPriority::Realtime, window);
        let (norm, cv) = bench_bitmask_steady(t, TaskPriority::Normal, window);
        let (low, _) = bench_bitmask_steady(t, TaskPriority::Low, window);
        println!(
            "{:<8} {:>12.2} {:>12.2} {:>12.2} {:>12.2} {:>9.1}x  (norm_cv={:.3})",
            t,
            legacy,
            rt,
            norm,
            low,
            norm / legacy.max(0.001),
            cv
        );
    }

    println!("\n=== 2. Oversubscription (all threads on 1 subtree/queue, 250 ms) ===");
    for &t in &[4_usize, 8] {
        let (legacy, bitmask) = bench_oversubscription(t, window);
        println!(
            "threads={t}: legacy_shared={legacy:.2} M ops/s  bitmask_single_subtree={bitmask:.2} M ops/s  ({:.2}x)",
            bitmask / legacy.max(0.001)
        );
    }

    println!("\n=== 3. 1-Producer-to-N-Consumers handoff (200k items, M ops/sec) ===");
    for &c in &[1_usize, 2, 4, 6] {
        let (legacy, bitmask) = bench_1p_nc_handoff(c, 200_000);
        println!(
            "consumers={c}: legacy_shared={legacy:.2} M ops/s  bitmask={bitmask:.2} M ops/s  ({:.2}x)",
            bitmask / legacy.max(0.001)
        );
    }

    println!("\n=== 4. Urgent Realtime latency & boost_starved starvation coverage ===");
    bench_urgent_wait_and_starvation(6, 1_000);

    println!(
        "\n=== 5. NativeRuntimeHost::dispatch_with_priority end-to-end (64B echo, 250 ms) ==="
    );
    for &c in &[1_usize, 4, 6, 8] {
        let ops_s = bench_native_runtime_host_dispatch(c, window);
        println!("callers={c}: {ops_s:.0} ops/s ({:.0} ns/op agg)", 1e9 / ops_s.max(1.0));
    }
}
