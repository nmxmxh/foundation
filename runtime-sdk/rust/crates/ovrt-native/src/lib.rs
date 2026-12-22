#![forbid(unsafe_code)]

pub mod arena;
pub mod arena_blob;
mod buffer;
mod diagnostics;
#[cfg(unix)]
pub mod epoch_transport;
pub mod scheduler;
mod shared_memory;
mod stdio;

use std::collections::BTreeMap;
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use diagnostics::{NativeDiagnostics, Source};
use ovrt_core::{RuntimeDiagnostics, RuntimeRole};
use ovrt_unit::{RegisteredUnit, RuntimeOutput, RuntimeUnit, SliceOutput, UnitRegistry};

#[cfg(unix)]
use ovrt_dispatch::{class_mask_for_role_index, DispatchRequest, SampledUnit};

pub use arena_blob::{ArenaBlobUnit, ARENA_BLOB_MAGIC, ARENA_BLOB_REQUEST_BYTES};
pub use buffer::NativeBuffer;
pub use scheduler::{
    BitmaskScheduler, BoostCursor, PushError, SchedulerConfig, TaskPriority, MAX_SLOTS_PER_SUBTREE,
    MAX_SUBTREES, NUM_PRIORITIES,
};
pub use shared_memory::serve_transport;
pub use stdio::{
    process_runtime_buffer, process_runtime_buffer_in_place, process_runtime_buffer_unpublished,
    read_frame_bounded_into, read_frame_slice, serve_framed_session, serve_framed_session_scratch,
    serve_stdio, BufferOutcome, FrameReadError,
};

type TaskResult = Result<Vec<u8>, String>;
const DEFAULT_DISPATCH_TIMEOUT: Duration = Duration::from_secs(30);
const MAX_POOLED_RESPONSE_SLOTS: usize = 256;

struct ResponseSlotState {
    generation: u64,
    result: Option<TaskResult>,
    disconnected: bool,
}

enum SlotWaitError {
    Timeout,
    Disconnected,
}

struct ResponseSlot {
    state: Mutex<ResponseSlotState>,
    ready: Condvar,
}

impl ResponseSlot {
    fn new() -> Self {
        Self {
            state: Mutex::new(ResponseSlotState {
                generation: 0,
                result: None,
                disconnected: false,
            }),
            ready: Condvar::new(),
        }
    }

    fn complete(&self, generation: u64, result: TaskResult) {
        let Ok(mut guard) = self.state.lock() else {
            return;
        };
        if guard.generation == generation {
            guard.result = Some(result);
            self.ready.notify_one();
        }
    }

    fn disconnect(&self, generation: u64) {
        let Ok(mut guard) = self.state.lock() else {
            return;
        };
        if guard.generation == generation && guard.result.is_none() {
            guard.disconnected = true;
            self.ready.notify_one();
        }
    }

    fn wait_timeout(
        &self,
        generation: u64,
        timeout: Duration,
    ) -> Result<TaskResult, SlotWaitError> {
        let deadline = Instant::now() + timeout;
        let Ok(mut guard) = self.state.lock() else {
            return Err(SlotWaitError::Disconnected);
        };
        loop {
            if guard.generation != generation {
                return Err(SlotWaitError::Timeout);
            }
            if let Some(result) = guard.result.take() {
                guard.disconnected = false;
                guard.generation = guard.generation.wrapping_add(1);
                return Ok(result);
            }
            if guard.disconnected {
                guard.disconnected = false;
                guard.generation = guard.generation.wrapping_add(1);
                return Err(SlotWaitError::Disconnected);
            }
            let remaining = deadline.saturating_duration_since(Instant::now());
            if remaining.is_zero() {
                guard.generation = guard.generation.wrapping_add(1);
                return Err(SlotWaitError::Timeout);
            }
            let Ok((next_guard, wait_res)) = self.ready.wait_timeout(guard, remaining) else {
                return Err(SlotWaitError::Disconnected);
            };
            guard = next_guard;
            if wait_res.timed_out() && guard.result.is_none() && !guard.disconnected {
                guard.generation = guard.generation.wrapping_add(1);
                return Err(SlotWaitError::Timeout);
            }
        }
    }

    fn invalidate(&self) {
        if let Ok(mut guard) = self.state.lock() {
            guard.result = None;
            guard.disconnected = false;
            guard.generation = guard.generation.wrapping_add(1);
        }
    }
}

struct ResponseSlotPool {
    slots: Mutex<Vec<Arc<ResponseSlot>>>,
    max_slots: usize,
}

impl ResponseSlotPool {
    fn new(max_slots: usize) -> Self {
        let cap = max_slots.clamp(1, MAX_POOLED_RESPONSE_SLOTS);
        Self { slots: Mutex::new(Vec::with_capacity(cap)), max_slots: cap }
    }

    fn checkout(&self) -> (Arc<ResponseSlot>, u64) {
        let slot = self
            .slots
            .lock()
            .ok()
            .and_then(|mut pool| pool.pop())
            .unwrap_or_else(|| Arc::new(ResponseSlot::new()));
        let generation = slot.state.lock().map(|g| g.generation).unwrap_or(0);
        (slot, generation)
    }

    fn checkin(&self, slot: Arc<ResponseSlot>) {
        if let Ok(mut pool) = self.slots.lock() {
            if pool.len() < self.max_slots {
                pool.push(slot);
            }
        }
    }
}

struct Task {
    unit: Arc<RegisteredUnit>,
    input: Vec<u8>,
    respond_to: Arc<ResponseSlot>,
    generation: u64,
    completed: bool,
}

impl Drop for Task {
    fn drop(&mut self) {
        if !self.completed {
            self.respond_to.disconnect(self.generation);
        }
    }
}

pub struct NativeRuntimeHost {
    registry: UnitRegistry,
    diagnostics: Arc<NativeDiagnostics>,
    schedulers: BTreeMap<RuntimeRole, Arc<BitmaskScheduler<Task>>>,
    response_pool: ResponseSlotPool,
    in_flight: Arc<AtomicU32>,
    dispatch_timeout: Duration,
    /// Placement table consulted ahead of the static role pools.
    #[cfg(unix)]
    dispatch_block: Option<Arc<ovrt_dispatch::DispatchBlock>>,
    /// Local role pool to lane-slot mapping for placement and sampling.
    #[cfg(unix)]
    dispatch_lanes: BTreeMap<RuntimeRole, usize>,
    /// Jurisdiction this host serves; 0 accepts only global lanes, matching
    /// the fail-closed default for internal calls.
    #[cfg(unix)]
    dispatch_jurisdiction: u16,
}

impl Drop for NativeRuntimeHost {
    fn drop(&mut self) {
        for scheduler in self.schedulers.values() {
            scheduler.shutdown();
        }
    }
}

impl NativeRuntimeHost {
    /// Builds a native host using one queued slot per worker subtree (preserving
    /// bounded backpressure parity with single-slot per-worker queues).
    pub fn new(role_limits: BTreeMap<RuntimeRole, usize>) -> Self {
        Self::with_slots_per_subtree(role_limits, 1)
    }

    /// Builds a native host with an explicit bounded slot count (`1..=64`) per
    /// worker subtree for higher-fanout compute pools.
    pub fn with_slots_per_subtree(
        role_limits: BTreeMap<RuntimeRole, usize>,
        slots_per_subtree: usize,
    ) -> Self {
        let registry = UnitRegistry::default();
        let diagnostics = Arc::new(NativeDiagnostics::default());
        let in_flight = Arc::new(AtomicU32::new(0));
        let mut schedulers = BTreeMap::new();
        let mut startup_errors = Vec::new();
        let bounded_slots = slots_per_subtree.clamp(1, MAX_SLOTS_PER_SUBTREE);

        let mut total_workers = 0usize;
        for (role, workers) in role_limits {
            let worker_count = workers.clamp(1, MAX_SUBTREES);
            total_workers = total_workers.saturating_add(worker_count * 2);
            let scheduler = Arc::new(BitmaskScheduler::<Task>::new(worker_count, bounded_slots));
            let mut spawned_workers = 0;
            for worker_index in 0..worker_count {
                let worker_scheduler = Arc::clone(&scheduler);
                let worker_diagnostics = Arc::clone(&diagnostics);
                match thread::Builder::new()
                    .name(format!("ovrt-native-{role}-{worker_index}"))
                    .spawn(move || {
                        worker_loop(worker_index, worker_scheduler, worker_diagnostics);
                    }) {
                    Ok(_) => {
                        spawned_workers += 1;
                    }
                    Err(error) => {
                        startup_errors.push(format!(
                            "spawn native runtime worker {role}/{worker_index}: {error}"
                        ));
                    }
                }
            }
            if spawned_workers > 0 {
                schedulers.insert(role, scheduler);
            } else {
                scheduler.shutdown();
                startup_errors.push(format!("native runtime role {role} has no workers"));
            }
        }

        if !startup_errors.is_empty() {
            diagnostics.failure(Source::StartupError, &startup_errors.join("; "));
        }

        Self {
            registry,
            diagnostics,
            schedulers,
            response_pool: ResponseSlotPool::new(total_workers.max(8)),
            in_flight,
            dispatch_timeout: DEFAULT_DISPATCH_TIMEOUT,
            #[cfg(unix)]
            dispatch_block: None,
            #[cfg(unix)]
            dispatch_lanes: BTreeMap::new(),
            #[cfg(unix)]
            dispatch_jurisdiction: 0,
        }
    }

    pub fn with_dispatch_timeout(mut self, dispatch_timeout: Duration) -> Self {
        self.dispatch_timeout = dispatch_timeout;
        self
    }

    /// Attaches a placement table that every dispatch consults before falling
    /// back to the unit's default role pool.
    #[cfg(unix)]
    pub fn with_dispatch_block(
        mut self,
        block: Arc<ovrt_dispatch::DispatchBlock>,
        jurisdiction: u16,
    ) -> Self {
        self.dispatch_block = Some(block);
        self.dispatch_jurisdiction = jurisdiction;
        self
    }

    /// Maps one local role pool onto a lane slot of the placement table.
    ///
    /// Registered units for that role start sampling completions into the
    /// slot, and a winning selection on that slot routes work here.
    #[cfg(unix)]
    pub fn with_dispatch_lane(mut self, role: RuntimeRole, lane: usize) -> Self {
        self.dispatch_lanes.insert(role, lane);
        self
    }

    pub fn register_unit(&self, unit: Arc<dyn RuntimeUnit>) -> Result<(), String> {
        let descriptor = unit.descriptor();
        // When a lane slot is mapped for this role, completions sample into
        // it so placement decisions run on measured latency from here on.
        #[cfg(unix)]
        let unit: Arc<dyn RuntimeUnit> =
            match (&self.dispatch_block, self.dispatch_lanes.get(&descriptor.role)) {
                (Some(block), Some(lane)) => {
                    Arc::new(SampledUnit::new(unit, Arc::clone(block), *lane))
                }
                _ => unit,
            };
        self.registry.register(unit)?;
        let count = self.registry.len()? as u32;
        self.diagnostics.active_units.fetch_max(count, Ordering::Relaxed);
        Ok(())
    }

    /// Dispatches a unit at default (`TaskPriority::Normal`) priority.
    pub fn dispatch(&self, unit_id: &str, input: Vec<u8>) -> Result<Vec<u8>, String> {
        self.dispatch_with_priority(unit_id, input, TaskPriority::Normal)
    }

    /// Dispatches a unit at an explicit user-space [`TaskPriority`].
    pub fn dispatch_with_priority(
        &self,
        unit_id: &str,
        input: Vec<u8>,
        priority: TaskPriority,
    ) -> Result<Vec<u8>, String> {
        let unit = self
            .registry
            .resolve(unit_id)?
            .ok_or_else(|| format!("runtime unit {unit_id} is not registered"))?;
        let descriptor = unit.descriptor();
        // Placement first: the table decides which mapped pool serves this
        // call; anything it cannot answer keeps today's default routing.
        #[cfg(unix)]
        let target_role = match &self.dispatch_block {
            Some(block) => self.select_role_by_placement(block, descriptor.role),
            None => descriptor.role,
        };
        #[cfg(not(unix))]
        let target_role = descriptor.role;
        let scheduler = self.schedulers.get(&target_role).ok_or_else(|| {
            format!("runtime role {target_role} does not have a native worker pool")
        })?;

        let in_flight = InFlightGuard::new(Arc::clone(&self.in_flight));
        let (respond_to, slot_generation) = self.response_pool.checkout();
        scheduler
            .push(
                Task {
                    unit,
                    input,
                    respond_to: Arc::clone(&respond_to),
                    generation: slot_generation,
                    completed: false,
                },
                priority,
            )
            .map_err(|error| {
                respond_to.invalidate();
                self.response_pool.checkin(Arc::clone(&respond_to));
                match error {
                    PushError::Full(_) => "native runtime queue is saturated".to_string(),
                    PushError::Shutdown(_) => "native runtime queue is unavailable".to_string(),
                }
            })?;

        let result = match respond_to.wait_timeout(slot_generation, self.dispatch_timeout) {
            Ok(result) => {
                self.response_pool.checkin(respond_to);
                result
            }
            Err(SlotWaitError::Timeout) => {
                let error =
                    format!("native runtime dispatch timed out after {:?}", self.dispatch_timeout);
                in_flight.finish();
                self.record_dispatch_failure(Source::Timeout, &error);
                return Err(error);
            }
            Err(SlotWaitError::Disconnected) => {
                let error = "native runtime worker stopped unexpectedly".to_string();
                in_flight.finish();
                self.record_dispatch_failure(Source::Disconnected, &error);
                return Err(error);
            }
        };
        in_flight.finish();

        match &result {
            Ok(_) => self.diagnostics.success(Source::Native)?,
            Err(error) => self.diagnostics.failure(Source::NativeError, error),
        }

        result
    }

    /// Cooperative priority poll: returns `true` when `role` has queued work at
    /// a strictly higher priority than `priority`.
    pub fn contains_higher_priority(&self, role: RuntimeRole, priority: TaskPriority) -> bool {
        self.schedulers
            .get(&role)
            .is_some_and(|scheduler| scheduler.contains_higher_priority(priority))
    }

    /// Off-hot-path starvation defense: promotes up to `budget` queued tasks in
    /// `role` one priority band upward (never into `TaskPriority::Realtime`).
    pub fn boost_starved(
        &self,
        role: RuntimeRole,
        cursor: &mut BoostCursor,
        budget: usize,
    ) -> usize {
        self.schedulers.get(&role).map_or(0, |scheduler| scheduler.boost_starved(cursor, budget))
    }

    pub fn dispatch_direct(&self, unit_id: &str, input: &[u8]) -> Result<Vec<u8>, String> {
        let mut output = Vec::new();
        self.dispatch_to(unit_id, input, &mut output)?;
        Ok(output)
    }

    /// Executes directly into a caller-owned result region. Errors clear the entire destination.
    pub fn dispatch_direct_into(
        &self,
        unit_id: &str,
        input: &[u8],
        destination: &mut [u8],
    ) -> Result<usize, String> {
        let mut output = SliceOutput::new(destination);
        let result = self.dispatch_to(unit_id, input, &mut output);
        let written = output.written();
        if let Err(error) = result {
            destination.fill(0);
            return Err(error);
        }
        Ok(written)
    }

    fn dispatch_to(
        &self,
        unit_id: &str,
        input: &[u8],
        output: &mut dyn RuntimeOutput,
    ) -> Result<(), String> {
        let _active = self.diagnostics.begin();
        let result = self
            .registry
            .with_unit(unit_id, |unit| {
                match catch_unwind(AssertUnwindSafe(|| unit.execute(input, output))) {
                    Ok(result) => result,
                    Err(payload) => Err(panic_payload_message(payload)),
                }
            })
            .ok_or_else(|| format!("runtime unit {unit_id} is not registered"))?;
        match &result {
            Ok(_) => self.diagnostics.success(Source::Ffi)?,
            Err(error) => self.diagnostics.failure(Source::FfiError, error),
        }
        result
    }

    pub fn diagnostics(&self) -> Result<RuntimeDiagnostics, String> {
        self.diagnostics.snapshot(self.in_flight.load(Ordering::SeqCst))
    }

    fn record_dispatch_failure(&self, source: Source, error: &str) {
        self.diagnostics.failure(source, error);
    }

    /// Consults the placement table and returns the local pool that should
    /// serve this call.
    ///
    /// Every table-side failure degrades to the fallback role rather than
    /// failing the dispatch: a broken or unreadable table means dumber
    /// routing, never lost work.
    #[cfg(unix)]
    fn select_role_by_placement(
        &self,
        block: &ovrt_dispatch::DispatchBlock,
        fallback: RuntimeRole,
    ) -> RuntimeRole {
        // The click advances once per real decision so freshness windows run
        // on decisions, not wall time.
        let Ok(now) = block.advance_tick() else {
            return fallback;
        };
        let deadline_total = u128::from(self.dispatch_timeout.as_secs())
            .saturating_mul(1_000_000_000)
            .saturating_add(u128::from(self.dispatch_timeout.subsec_nanos()));
        let request = DispatchRequest {
            required_class_mask: class_mask_for_role_index(fallback as usize),
            jurisdiction: self.dispatch_jurisdiction,
            deadline_ns: if deadline_total > u128::from(u64::MAX) {
                u64::MAX
            } else {
                deadline_total as u64
            },
            affinity_key: 0,
        };

        let Ok(selected) = block.decide(now, &request) else {
            return fallback;
        };

        match selected {
            Some(lane_slot) => self
                .dispatch_lanes
                .iter()
                .find(|(_, slot)| **slot == usize::from(lane_slot))
                .map(|(role, _)| *role)
                .unwrap_or(fallback),
            None => fallback,
        }
    }
}

struct InFlightGuard {
    counter: Arc<AtomicU32>,
    active: bool,
}

impl InFlightGuard {
    fn new(counter: Arc<AtomicU32>) -> Self {
        counter.fetch_add(1, Ordering::SeqCst);
        Self { counter, active: true }
    }

    fn finish(mut self) {
        self.decrement();
    }

    fn decrement(&mut self) {
        if self.active {
            self.counter.fetch_sub(1, Ordering::SeqCst);
            self.active = false;
        }
    }
}

impl Drop for InFlightGuard {
    fn drop(&mut self) {
        self.decrement();
    }
}

fn worker_loop(
    worker_index: usize,
    scheduler: Arc<BitmaskScheduler<Task>>,
    diagnostics: Arc<NativeDiagnostics>,
) {
    let mut pop_counter = 0_u32;
    while let Some(mut task) =
        scheduler.pop_blocking_with_cursor(worker_index, &[], &mut pop_counter)
    {
        let result = match catch_unwind(AssertUnwindSafe(|| task.unit.run(&task.input))) {
            Ok(result) => result,
            Err(payload) => Err(panic_payload_message(payload)),
        };

        if let Err(error) = &result {
            diagnostics.failure(Source::NativeError, error);
        }

        task.completed = true;
        task.respond_to.complete(task.generation, result);
    }
}

fn panic_payload_message(payload: Box<dyn std::any::Any + Send>) -> String {
    if let Some(message) = payload.downcast_ref::<&str>() {
        return format!("runtime unit panicked: {message}");
    }
    if let Some(message) = payload.downcast_ref::<String>() {
        return format!("runtime unit panicked: {message}");
    }
    "runtime unit panicked".to_string()
}

#[cfg(test)]
mod tests {
    use ovrt_core::RuntimeMode;
    use std::collections::BTreeMap;
    use std::io::Cursor;
    use std::sync::Arc;

    use ovrt_core::{
        RuntimeRole, RuntimeUnitDescriptor, BUFFER_TOTAL_BYTES, IDX_OUTPUT_WRITTEN,
        INT_IDX_STATUS_CODE,
    };
    use ovrt_unit::RuntimeUnit;

    use super::*;

    struct UppercaseUnit;

    struct PartialFailure;

    impl RuntimeUnit for PartialFailure {
        fn descriptor(&self) -> RuntimeUnitDescriptor {
            UppercaseUnit.descriptor()
        }
        fn execute(&self, _: &[u8], output: &mut dyn RuntimeOutput) -> Result<(), String> {
            output.write(b"private")?;
            Err("unit rejected output".to_owned())
        }
    }

    /// A short reply after a long one must not leave the old bytes in the
    /// shared output region past the new length.
    #[test]
    fn buffer_success_clears_stale_output_tail() {
        use ovrt_core::{
            INT_IDX_INPUT_LENGTH, INT_IDX_OUTPUT_LENGTH, OFFSET_INPUT_BYTES, OFFSET_OUTPUT_BYTES,
        };
        let host = NativeRuntimeHost::new(BTreeMap::new());
        host.register_unit(Arc::new(UppercaseUnit)).expect("register");
        let mut raw = vec![0_u8; BUFFER_TOTAL_BYTES as usize];
        let run = |raw: &mut Vec<u8>, input: &[u8]| {
            let len_off = ovrt_core::header_byte_offset(INT_IDX_INPUT_LENGTH) as usize;
            raw[len_off..len_off + 4].copy_from_slice(&(input.len() as i32).to_le_bytes());
            let in_off = OFFSET_INPUT_BYTES as usize;
            raw[in_off..in_off + input.len()].copy_from_slice(input);
            process_runtime_buffer_unpublished(&host, "text.compute", raw).expect("process");
            let out_len_off = ovrt_core::header_byte_offset(INT_IDX_OUTPUT_LENGTH) as usize;
            i32::from_le_bytes(raw[out_len_off..out_len_off + 4].try_into().expect("len")) as usize
        };
        assert_eq!(run(&mut raw, b"secret-tenant-a"), 15);
        assert_eq!(run(&mut raw, b"b"), 1);
        let out = OFFSET_OUTPUT_BYTES as usize;
        assert_eq!(&raw[out..out + 1], b"B");
        assert!(raw[out + 1..out + 15].iter().all(|&b| b == 0), "stale output tail survived");
    }

    #[test]
    fn direct_destinations_refuse_truncation_and_clear_failed_results() {
        let host = NativeRuntimeHost::new(BTreeMap::new());
        host.register_unit(Arc::new(UppercaseUnit)).expect("register");
        let mut output = [99; 8];
        let length = host
            .dispatch_direct_into("text.compute", b"hello", &mut output)
            .expect("direct output");
        assert_eq!(&output[..length], b"HELLO");
        assert_eq!(&output[length..], &[99; 3]);
        assert!(host.dispatch_direct_into("text.compute", b"too large", &mut output).is_err());
        assert_eq!(output, [0; 8]);
        host.register_unit(Arc::new(PartialFailure)).expect("replace");
        assert!(host.dispatch_direct_into("text.compute", b"ignored", &mut output).is_err());
        assert_eq!(output, [0; 8]);
        assert!(host.dispatch_direct_into("missing", b"", &mut output).is_err());
        assert_eq!(host.diagnostics().expect("diagnostics").in_flight, 0);
    }

    #[test]
    fn panicked_destinations_are_cleared_without_touching_adjacent_bytes() {
        struct PartialPanic;
        impl RuntimeUnit for PartialPanic {
            fn descriptor(&self) -> RuntimeUnitDescriptor {
                UppercaseUnit.descriptor()
            }
            fn execute(&self, _: &[u8], output: &mut dyn RuntimeOutput) -> Result<(), String> {
                output.write(b"secret")?;
                panic!("failed after writing");
            }
        }
        let host = NativeRuntimeHost::new(BTreeMap::new());
        host.register_unit(Arc::new(PartialPanic)).expect("register");
        let mut bytes = [99; 10];
        assert!(host.dispatch_direct_into("text.compute", b"", &mut bytes[1..9]).is_err());
        assert_eq!(bytes, [99, 0, 0, 0, 0, 0, 0, 0, 0, 99]);
        let state = host.diagnostics().expect("diagnostics");
        assert_eq!(state.in_flight, 0);
        assert!(state.degraded);
    }

    struct BlockingUnit {
        entered: std::sync::mpsc::SyncSender<()>,
        release: Arc<(Mutex<bool>, std::sync::Condvar)>,
    }

    impl RuntimeUnit for BlockingUnit {
        fn descriptor(&self) -> RuntimeUnitDescriptor {
            UppercaseUnit.descriptor()
        }

        fn execute(
            &self,
            _: &[u8],
            __ovrt_output: &mut dyn ovrt_unit::RuntimeOutput,
        ) -> Result<(), String> {
            let __ovrt_run = || -> Result<Vec<u8>, String> {
                self.entered.send(()).map_err(|error| error.to_string())?;
                let (lock, condition) = &*self.release;
                let ready = lock.lock().map_err(|error| error.to_string())?;
                let (ready, _) = condition
                    .wait_timeout_while(ready, Duration::from_secs(2), |ready| !*ready)
                    .map_err(|error| error.to_string())?;
                if !*ready {
                    return Err("test release timed out".to_owned());
                }
                Ok(b"old".to_vec())
            };
            let __ovrt_result = __ovrt_run()?;
            __ovrt_output.write_owned(__ovrt_result)
        }
    }

    #[test]
    fn saturated_queue_rejects_work_and_pins_the_accepted_implementation() {
        let (entered, starts) = std::sync::mpsc::sync_channel(2);
        let release = Arc::new((Mutex::new(false), std::sync::Condvar::new()));
        let host = Arc::new(NativeRuntimeHost::new(BTreeMap::from([(RuntimeRole::Compute, 1)])));
        host.register_unit(Arc::new(BlockingUnit { entered, release: Arc::clone(&release) }))
            .expect("register");
        let caller = Arc::clone(&host);
        let running = thread::spawn(move || caller.dispatch("text.compute", vec![]));
        starts.recv_timeout(Duration::from_secs(2)).expect("active request");
        let queued = Arc::new(ResponseSlot::new());
        let unit = host.registry.resolve("text.compute").expect("resolve").expect("unit");
        assert!(host.schedulers[&RuntimeRole::Compute]
            .push(
                Task {
                    unit,
                    input: vec![],
                    respond_to: Arc::clone(&queued),
                    generation: 0,
                    completed: false,
                },
                TaskPriority::Normal,
            )
            .is_ok());
        assert_eq!(
            host.dispatch("text.compute", vec![]).expect_err("queue must reject"),
            "native runtime queue is saturated"
        );
        host.register_unit(Arc::new(UppercaseUnit)).expect("replace while executing");
        *release.0.lock().expect("release lock") = true;
        release.1.notify_all();
        assert_eq!(running.join().expect("caller").expect("active output"), b"old");
        assert_eq!(
            queued
                .wait_timeout(0, Duration::from_secs(2))
                .ok()
                .expect("queued response")
                .expect("queued output"),
            b"old"
        );
        assert_eq!(host.dispatch("text.compute", b"new".to_vec()).expect("replacement"), b"NEW");
        assert_eq!(host.diagnostics().expect("diagnostics").in_flight, 0);
    }

    #[test]
    fn dispatch_with_priority_serves_realtime_ahead_of_low() {
        let (entered, starts) = std::sync::mpsc::sync_channel(4);
        let release = Arc::new((Mutex::new(false), std::sync::Condvar::new()));
        let order = Arc::new(Mutex::new(Vec::<String>::new()));

        struct RecordingUnit {
            order: Arc<Mutex<Vec<String>>>,
        }
        impl RuntimeUnit for RecordingUnit {
            fn descriptor(&self) -> RuntimeUnitDescriptor {
                RuntimeUnitDescriptor {
                    unit_id: "record.order".to_string(),
                    role: RuntimeRole::Compute,
                    input_schema: "test".to_string(),
                    output_schema: "test".to_string(),
                    supports_wasm: false,
                    supports_native: true,
                    requires_shared_memory: false,
                    supports_gpu: false,
                    max_concurrency: 1,
                }
            }
            fn execute(&self, input: &[u8], out: &mut dyn RuntimeOutput) -> Result<(), String> {
                let label = String::from_utf8_lossy(input).to_string();
                self.order.lock().expect("order lock").push(label);
                out.write(input)
            }
        }

        let host = Arc::new(NativeRuntimeHost::with_slots_per_subtree(
            BTreeMap::from([(RuntimeRole::Compute, 1)]),
            4,
        ));
        host.register_unit(Arc::new(BlockingUnit { entered, release: Arc::clone(&release) }))
            .expect("register blocker");
        host.register_unit(Arc::new(RecordingUnit { order: Arc::clone(&order) }))
            .expect("register recorder");

        // Occupy the single worker so subsequent tasks queue in the bitmask tree.
        let h_block = Arc::clone(&host);
        let blocker = thread::spawn(move || h_block.dispatch("text.compute", vec![]));
        starts.recv_timeout(Duration::from_secs(2)).expect("blocker active");

        let h_low = Arc::clone(&host);
        let t_low = thread::spawn(move || {
            h_low.dispatch_with_priority("record.order", b"low".to_vec(), TaskPriority::Low)
        });
        // Give low a brief moment to enqueue before realtime.
        thread::sleep(Duration::from_millis(5));
        let h_rt = Arc::clone(&host);
        let t_rt = thread::spawn(move || {
            h_rt.dispatch_with_priority(
                "record.order",
                b"realtime".to_vec(),
                TaskPriority::Realtime,
            )
        });
        // Wait until Realtime appears in the root bitmask.
        let deadline = Instant::now() + Duration::from_secs(2);
        while !host.contains_higher_priority(RuntimeRole::Compute, TaskPriority::High) {
            assert!(Instant::now() < deadline, "realtime task did not enqueue");
            thread::yield_now();
        }

        *release.0.lock().expect("release lock") = true;
        release.1.notify_all();
        blocker.join().expect("blocker join").expect("blocker ok");
        assert_eq!(t_rt.join().expect("rt join").expect("rt ok"), b"realtime");
        assert_eq!(t_low.join().expect("low join").expect("low ok"), b"low");
        assert_eq!(*order.lock().expect("order"), vec!["realtime", "low"]);
    }

    impl RuntimeUnit for UppercaseUnit {
        fn descriptor(&self) -> RuntimeUnitDescriptor {
            RuntimeUnitDescriptor {
                unit_id: "text.compute".to_string(),
                role: RuntimeRole::Compute,
                input_schema: "foundation/v1/envelope.capnp".to_string(),
                output_schema: "foundation/v1/envelope.capnp".to_string(),
                supports_wasm: true,
                supports_native: true,
                requires_shared_memory: false,
                supports_gpu: false,
                max_concurrency: 2,
            }
        }

        fn execute(
            &self,
            input: &[u8],
            __ovrt_output: &mut dyn ovrt_unit::RuntimeOutput,
        ) -> Result<(), String> {
            let __ovrt_run = || -> Result<Vec<u8>, String> {
                Ok(input.iter().map(|byte| byte.to_ascii_uppercase()).collect())
            };
            let __ovrt_result = __ovrt_run()?;
            __ovrt_output.write_owned(__ovrt_result)
        }
    }

    #[test]
    fn dispatches_registered_units_via_role_pool() {
        let mut role_limits = BTreeMap::new();
        role_limits.insert(RuntimeRole::Compute, 2);

        let host = NativeRuntimeHost::new(role_limits);
        host.register_unit(Arc::new(UppercaseUnit)).expect("register unit");

        let output = host.dispatch("text.compute", b"pulse".to_vec()).expect("dispatch unit");
        assert_eq!(output, b"PULSE");

        let diagnostics = host.diagnostics().expect("read diagnostics");
        assert_eq!(diagnostics.mode, RuntimeMode::Native);
        assert_eq!(diagnostics.active_units, 1);
    }

    #[test]
    fn dispatch_direct_uses_registered_units_without_role_pool() {
        let host = NativeRuntimeHost::new(BTreeMap::new());
        host.register_unit(Arc::new(UppercaseUnit)).expect("register unit");

        let output = host.dispatch_direct("text.compute", b"epochs").expect("dispatch direct");
        assert_eq!(output, b"EPOCHS");

        let diagnostics = host.diagnostics().expect("read diagnostics");
        assert_eq!(diagnostics.last_runtime_source, "native-ffi");
    }

    struct PanicUnit;

    impl RuntimeUnit for PanicUnit {
        fn descriptor(&self) -> RuntimeUnitDescriptor {
            RuntimeUnitDescriptor {
                unit_id: "panic.compute".to_string(),
                role: RuntimeRole::Compute,
                input_schema: "foundation/v1/envelope.capnp".to_string(),
                output_schema: "foundation/v1/envelope.capnp".to_string(),
                supports_wasm: false,
                supports_native: true,
                requires_shared_memory: false,
                supports_gpu: false,
                max_concurrency: 1,
            }
        }

        fn execute(
            &self,
            _input: &[u8],
            __ovrt_output: &mut dyn ovrt_unit::RuntimeOutput,
        ) -> Result<(), String> {
            let __ovrt_run = || -> Result<Vec<u8>, String> { panic!("panic compute") };
            let __ovrt_result = __ovrt_run()?;
            __ovrt_output.write_owned(__ovrt_result)
        }
    }

    #[test]
    fn converts_panics_into_runtime_errors() {
        let mut role_limits = BTreeMap::new();
        role_limits.insert(RuntimeRole::Compute, 1);

        let host = NativeRuntimeHost::new(role_limits);
        host.register_unit(Arc::new(PanicUnit)).expect("register unit");

        let err =
            host.dispatch("panic.compute", b"boom".to_vec()).expect_err("panic must be reported");
        assert!(err.contains("runtime unit panicked"));
    }

    struct SlowUnit;

    impl RuntimeUnit for SlowUnit {
        fn descriptor(&self) -> RuntimeUnitDescriptor {
            RuntimeUnitDescriptor {
                unit_id: "slow.compute".to_string(),
                role: RuntimeRole::Compute,
                input_schema: "foundation/v1/envelope.capnp".to_string(),
                output_schema: "foundation/v1/envelope.capnp".to_string(),
                supports_wasm: false,
                supports_native: true,
                requires_shared_memory: false,
                supports_gpu: false,
                max_concurrency: 1,
            }
        }

        fn execute(
            &self,
            input: &[u8],
            __ovrt_output: &mut dyn ovrt_unit::RuntimeOutput,
        ) -> Result<(), String> {
            let __ovrt_run = || -> Result<Vec<u8>, String> {
                std::thread::sleep(Duration::from_millis(25));
                Ok(input.to_vec())
            };
            let __ovrt_result = __ovrt_run()?;
            __ovrt_output.write_owned(__ovrt_result)
        }
    }

    #[test]
    fn dispatch_times_out_instead_of_waiting_unbounded() {
        let mut role_limits = BTreeMap::new();
        role_limits.insert(RuntimeRole::Compute, 1);

        let host =
            NativeRuntimeHost::new(role_limits).with_dispatch_timeout(Duration::from_millis(1));
        host.register_unit(Arc::new(SlowUnit)).expect("register unit");

        let err = host
            .dispatch("slow.compute", b"late".to_vec())
            .expect_err("slow dispatch must time out");
        assert!(err.contains("timed out"));

        let diagnostics = host.diagnostics().expect("read diagnostics");
        assert!(diagnostics.degraded);
        assert_eq!(diagnostics.last_runtime_source, "native-timeout");
    }

    #[test]
    fn serves_runtime_buffers_over_framed_io() {
        let mut role_limits = BTreeMap::new();
        role_limits.insert(RuntimeRole::Compute, 1);

        let host = NativeRuntimeHost::new(role_limits);
        host.register_unit(Arc::new(UppercaseUnit)).expect("register unit");

        let mut buffer =
            NativeBuffer::new(vec![0_u8; BUFFER_TOTAL_BYTES as usize]).expect("buffer");
        buffer.initialize_control_plane(3).expect("init");
        buffer.write_input_bytes(b"pulse").expect("write input");
        let raw = buffer.into_inner();

        let mut input_stream = Vec::new();
        stdio::write_frame_for_test(&mut input_stream, b"text.compute").expect("write unit");
        stdio::write_frame_for_test(&mut input_stream, &raw).expect("write buffer");

        let mut reader = Cursor::new(input_stream);
        let mut writer = Cursor::new(Vec::<u8>::new());
        serve_framed_session(&host, &mut reader, &mut writer).expect("serve session");

        let output_frame = stdio::read_frame_for_test(&mut Cursor::new(writer.into_inner()))
            .expect("read output frame");
        let output_buffer = NativeBuffer::new(output_frame).expect("output buffer");
        assert_eq!(output_buffer.header_int(INT_IDX_STATUS_CODE).expect("status"), 0);
        assert_eq!(output_buffer.read_output_bytes().expect("output"), b"PULSE");
        assert_eq!(output_buffer.load_epoch(IDX_OUTPUT_WRITTEN), 1);
    }

    #[test]
    #[cfg(unix)]
    fn placement_table_routes_and_samples_completions() {
        use ovrt_core::DISPATCH_REGION_BYTES;
        use ovrt_dispatch::{class_mask_for_role_index, DispatchBlock, DispatchLaneDescriptor};

        struct EchoCompute;

        impl RuntimeUnit for EchoCompute {
            fn descriptor(&self) -> RuntimeUnitDescriptor {
                RuntimeUnitDescriptor {
                    unit_id: "echo.placement".to_string(),
                    role: RuntimeRole::Compute,
                    input_schema: "test".to_string(),
                    output_schema: "test".to_string(),
                    supports_wasm: true,
                    supports_native: true,
                    requires_shared_memory: false,
                    supports_gpu: false,
                    max_concurrency: 4,
                }
            }

            fn execute(
                &self,
                input: &[u8],
                __ovrt_output: &mut dyn ovrt_unit::RuntimeOutput,
            ) -> Result<(), String> {
                __ovrt_output.write(input)
            }
        }

        let file = tempfile::NamedTempFile::new().expect("temp file");
        file.as_file().set_len(u64::from(DISPATCH_REGION_BYTES)).expect("size region");
        let block = Arc::new(DispatchBlock::open(file.path()).expect("open block"));

        let compute_bit = class_mask_for_role_index(RuntimeRole::Compute as usize);
        let lane0 = DispatchLaneDescriptor {
            lane_id: 0,
            jurisdiction: 0,
            max_concurrency: 4,
            generation: 1,
            unit_class_mask: compute_bit,
            affinity_bloom: 0,
        };
        block.publish_descriptors(&[lane0], 1).expect("publish table");

        let mut role_limits = BTreeMap::new();
        role_limits.insert(RuntimeRole::Compute, 2);
        let host = NativeRuntimeHost::new(role_limits)
            .with_dispatch_block(Arc::clone(&block), 0)
            .with_dispatch_lane(RuntimeRole::Compute, 0);
        host.register_unit(Arc::new(EchoCompute)).expect("register unit");

        let output = host.dispatch("echo.placement", b"ping".to_vec()).expect("dispatch");
        assert_eq!(output, b"ping");

        // The routed completion must have sampled into the mapped lane and
        // left the in-flight counter balanced.
        let stats = block.stat_row(0).expect("stat row").snapshot();
        assert!(stats.ewma_ns > 0, "completion must seed the measured estimate");
        assert_eq!(stats.inflight, 0, "claim/release must stay balanced");
        assert!(stats.last_tick_seen > 0, "heartbeat must carry a real click");
    }
}
