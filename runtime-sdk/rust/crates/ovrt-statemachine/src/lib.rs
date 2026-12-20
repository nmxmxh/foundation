//! Replicated state machine transitions for Rust, WASM, and the browser.
//!
//! A [`Machine`] is the Rust form of `server-kit/go/statemachine.Machine`:
//! `decide` and `evolve` are pure, and the same command gives the same events
//! and state on every runtime. Go records conformance vectors
//! (`vectors/ledger.v1.json`); [`check_vectors`] replays them here, and the
//! browser host replays them through the WASM build of this crate.
//!
//! [`export_machine!`] exports one machine through a small JSON ABI:
//! `sm_alloc`, `sm_free`, and `sm_call`. See [`call_json`] for the requests.

// deny, not forbid: the WASM exports in export_machine! need scoped unsafe.
#![deny(unsafe_code)]

pub mod json;
pub mod reference;

use json::Value;

/// A rejected command. The code must equal the Go `domainerr` code.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Rejection {
    pub code: String,
}

impl Rejection {
    /// Builds a rejection with a code.
    pub fn new(code: &str) -> Self {
        Rejection { code: code.to_string() }
    }
}

/// A pure state machine with a JSON mapping for each type.
pub trait Machine {
    type State: Clone;
    type Command;
    type Event;

    /// The aggregate type. It equals the Go `Machine.Type` and the event domain.
    const TYPE: &'static str;

    fn initial(&self) -> Self::State;
    fn decide(
        &self,
        state: &Self::State,
        command: &Self::Command,
    ) -> Result<Vec<Self::Event>, Rejection>;
    fn evolve(&self, state: Self::State, event: &Self::Event) -> Self::State;

    fn event_type(event: &Self::Event) -> &'static str;
    fn state_to_json(state: &Self::State) -> Value;
    fn state_from_json(value: &Value) -> Result<Self::State, String>;
    fn command_from_json(value: &Value) -> Result<Self::Command, String>;
    fn event_to_json(event: &Self::Event) -> Value;
    fn event_from_json(event_type: &str, payload: &Value) -> Result<Self::Event, String>;
}

/// The result of one step: events and the next state, or a rejection.
#[derive(Debug, Clone, PartialEq)]
pub enum StepResult {
    Accepted { events: Vec<(String, Value)>, state: Value },
    Rejected { code: String },
}

/// Runs decide and then evolve for every event, on JSON values.
pub fn step_json<M: Machine>(
    machine: &M,
    state: &Value,
    command: &Value,
) -> Result<StepResult, String> {
    let state = M::state_from_json(state)?;
    let command = M::command_from_json(command)?;
    match machine.decide(&state, &command) {
        Err(rejection) => Ok(StepResult::Rejected { code: rejection.code }),
        Ok(events) => {
            let mut next = state;
            let mut out = Vec::with_capacity(events.len());
            for event in &events {
                next = machine.evolve(next, event);
                out.push((M::event_type(event).to_string(), M::event_to_json(event)));
            }
            Ok(StepResult::Accepted { events: out, state: M::state_to_json(&next) })
        }
    }
}

/// Folds one stored event into a JSON state. A replica uses it to apply authoritative events.
pub fn evolve_json<M: Machine>(
    machine: &M,
    state: &Value,
    event_type: &str,
    payload: &Value,
) -> Result<Value, String> {
    let state = M::state_from_json(state)?;
    let event = M::event_from_json(event_type, payload)?;
    Ok(M::state_to_json(&machine.evolve(state, &event)))
}

/// Answers one ABI request. The request is JSON with an `op` member:
///
/// - `{"op":"initial"}` returns `{"ok":true,"state":S}`.
/// - `{"op":"step","state":S,"command":C}` returns `{"ok":true,"events":[{"type","payload"}],"state":S}`
///   or `{"ok":false,"reject":"code"}`.
/// - `{"op":"evolve","state":S,"event":{"type":T,"payload":P}}` returns `{"ok":true,"state":S}`.
///
/// Any other failure returns `{"ok":false,"error":"text"}`.
pub fn call_json<M: Machine>(machine: &M, request: &str) -> String {
    match answer(machine, request) {
        Ok(value) => value.to_json(),
        Err(error) => {
            Value::object([("ok", Value::Bool(false)), ("error", Value::String(error))]).to_json()
        }
    }
}

fn answer<M: Machine>(machine: &M, request: &str) -> Result<Value, String> {
    let request = json::parse(request)?;
    let field = |name: &str| request.get(name).ok_or_else(|| format!("request has no {name}"));
    match field("op")?.as_str()? {
        "initial" => Ok(ok_state(M::state_to_json(&machine.initial()))),
        "step" => match step_json(machine, field("state")?, field("command")?)? {
            StepResult::Rejected { code } => {
                Ok(Value::object([("ok", Value::Bool(false)), ("reject", Value::String(code))]))
            }
            StepResult::Accepted { events, state } => {
                let events = events
                    .into_iter()
                    .map(|(t, p)| Value::object([("type", Value::String(t)), ("payload", p)]))
                    .collect();
                Ok(Value::object([
                    ("ok", Value::Bool(true)),
                    ("events", Value::Array(events)),
                    ("state", state),
                ]))
            }
        },
        "evolve" => {
            let event = field("event")?;
            let event_type = event.get("type").ok_or("event has no type")?.as_str()?;
            let payload = event.get("payload").ok_or("event has no payload")?;
            Ok(ok_state(evolve_json(machine, field("state")?, event_type, payload)?))
        }
        other => Err(format!("unknown op {other:?}")),
    }
}

fn ok_state(state: Value) -> Value {
    Value::object([("ok", Value::Bool(true)), ("state", state)])
}

/// Replays a Go vector file on machine and returns the number of steps checked.
/// The first difference is an error that names the case and the step.
pub fn check_vectors<M: Machine>(machine: &M, vectors: &str) -> Result<usize, String> {
    let set = json::parse(vectors)?;
    let name = set.get("machine").ok_or("vectors have no machine")?.as_str()?;
    if name != M::TYPE || set.get("format").map(Value::as_i64) != Some(Ok(1)) {
        return Err(format!("vectors are for {name}, machine is {}", M::TYPE));
    }
    let initial = M::state_to_json(&machine.initial());
    if Some(&initial) != set.get("initial") {
        return Err(format!("initial state is {}", initial.to_json()));
    }
    let Some(Value::Array(cases)) = set.get("cases") else {
        return Err("vectors have no cases".to_string());
    };
    let mut checked = 0;
    for case in cases {
        let case_name = case.get("name").map(|v| v.to_json()).unwrap_or_default();
        let Some(Value::Array(steps)) = case.get("steps") else {
            return Err(format!("case {case_name} has no steps"));
        };
        let mut state = initial.clone();
        for (i, step) in steps.iter().enumerate() {
            state = check_step(machine, &state, step)
                .map_err(|e| format!("vector {case_name} step {i}: {e}"))?;
            checked += 1;
        }
    }
    Ok(checked)
}

fn check_step<M: Machine>(machine: &M, state: &Value, step: &Value) -> Result<Value, String> {
    let command = step.get("command").ok_or("step has no command")?;
    let want_state = step.get("state").ok_or("step has no state")?;
    let want_reject = step.get("reject").map(Value::as_str).transpose()?;
    let next = match (step_json(machine, state, command)?, want_reject) {
        (StepResult::Rejected { code }, Some(want)) if code == want => state.clone(),
        (StepResult::Rejected { code }, want) => {
            return Err(format!("rejection {code:?}, want {want:?}"))
        }
        (StepResult::Accepted { .. }, Some(want)) => {
            return Err(format!("accepted, want rejection {want:?}"))
        }
        (StepResult::Accepted { events, state }, None) => {
            let want_events = match step.get("events") {
                Some(Value::Array(items)) => items.as_slice(),
                _ => &[],
            };
            if events.len() != want_events.len() {
                return Err(format!("{} events, want {}", events.len(), want_events.len()));
            }
            for (i, ((t, payload), want)) in events.iter().zip(want_events).enumerate() {
                if Some(&Value::String(t.clone())) != want.get("type")
                    || Some(payload) != want.get("payload")
                {
                    return Err(format!(
                        "event {i} is {t} {}, want {}",
                        payload.to_json(),
                        want.to_json()
                    ));
                }
            }
            state
        }
    };
    if &next != want_state {
        return Err(format!("state is {}, want {}", next.to_json(), want_state.to_json()));
    }
    Ok(next)
}

/// Exports `machine` through the WASM ABI: `sm_alloc`, `sm_free`, and `sm_call`.
///
/// The host writes a request with `sm_alloc`, calls `sm_call(ptr, len)`, and reads the
/// reply at the packed `(ptr << 32) | len`. The host frees both buffers with `sm_free`.
/// Use it once per WASM module.
#[macro_export]
macro_rules! export_machine {
    ($machine:expr) => {
        /// Allocates `len` bytes in WASM memory for one request and returns the pointer.
        #[allow(unsafe_code)]
        #[unsafe(no_mangle)]
        pub extern "C" fn sm_alloc(len: u32) -> u32 {
            let buffer = vec![0u8; len as usize].into_boxed_slice();
            Box::into_raw(buffer) as *mut u8 as u32
        }

        /// Frees a buffer that `sm_alloc` or `sm_call` returned.
        ///
        /// # Safety
        /// `ptr` and `len` must come from `sm_alloc` or `sm_call`, and the host frees each buffer once.
        #[allow(unsafe_code)]
        #[unsafe(no_mangle)]
        pub unsafe extern "C" fn sm_free(ptr: u32, len: u32) {
            let slice = core::ptr::slice_from_raw_parts_mut(ptr as *mut u8, len as usize);
            // SAFETY: the caller contract says `slice` is a boxed buffer from this module, freed once.
            drop(unsafe { Box::from_raw(slice) });
        }

        /// Answers one JSON request and returns the reply buffer as `(ptr << 32) | len`.
        ///
        /// # Safety
        /// `ptr` and `len` must describe a live `sm_alloc` buffer.
        #[allow(unsafe_code)]
        #[unsafe(no_mangle)]
        pub unsafe extern "C" fn sm_call(ptr: u32, len: u32) -> u64 {
            // SAFETY: the caller contract says `ptr` and `len` describe a live `sm_alloc` buffer.
            let input = unsafe { core::slice::from_raw_parts(ptr as *const u8, len as usize) };
            let reply = match core::str::from_utf8(input) {
                Ok(request) => $crate::call_json(&$machine, request),
                Err(_) => String::from(r#"{"error":"request is not UTF-8","ok":false}"#),
            };
            let bytes = reply.into_bytes().into_boxed_slice();
            let out_len = bytes.len() as u64;
            let out_ptr = Box::into_raw(bytes) as *mut u8 as u32 as u64;
            (out_ptr << 32) | out_len
        }
    };
}

#[cfg(feature = "reference-wasm")]
export_machine!(crate::reference::Ledger);

#[cfg(test)]
mod tests {
    use super::*;
    use reference::Ledger;

    const LEDGER_VECTORS: &str = include_str!("../vectors/ledger.v1.json");

    #[test]
    fn reference_ledger_reproduces_go_vectors() {
        let checked = check_vectors(&Ledger, LEDGER_VECTORS).expect("Rust ledger must match Go");
        assert!(checked >= 18, "only {checked} steps checked");
    }

    #[test]
    fn vectors_catch_a_divergent_machine() {
        // A planted bug: the tampered file says a deposit of 10 gives a balance of 11.
        let tampered = LEDGER_VECTORS.replacen("\"balance\": 10", "\"balance\": 11", 1);
        assert_ne!(tampered, LEDGER_VECTORS, "the plant must apply");
        assert!(check_vectors(&Ledger, &tampered).is_err());
        let wrong_reject = LEDGER_VECTORS.replacen("insufficient_funds", "overdrawn", 1);
        assert!(check_vectors(&Ledger, &wrong_reject).is_err());
    }

    #[test]
    fn abi_answers_every_op() {
        let init = call_json(&Ledger, r#"{"op":"initial"}"#);
        assert_eq!(init, r#"{"ok":true,"state":{"balance":0,"open":false}}"#);
        let step = call_json(
            &Ledger,
            r#"{"op":"step","state":{"open":false,"balance":0},"command":{"Open":"ada"}}"#,
        );
        assert!(step.contains(r#""type":"account:opened:success""#), "{step}");
        let reject = call_json(
            &Ledger,
            r#"{"op":"step","state":{"open":false,"balance":0},"command":{"Deposit":1}}"#,
        );
        assert_eq!(reject, r#"{"ok":false,"reject":"not_open"}"#);
        let evolved = call_json(
            &Ledger,
            r#"{"op":"evolve","state":{"open":true,"balance":1},"event":{"type":"account:deposited:success","payload":{"amount":2}}}"#,
        );
        assert_eq!(evolved, r#"{"ok":true,"state":{"balance":3,"open":true}}"#);
        for bad in
            [r#"{"op":"fly"}"#, "{", r#"{"op":"step"}"#, r#"{"op":"evolve","state":{},"event":{}}"#]
        {
            assert!(call_json(&Ledger, bad).contains(r#""ok":false"#), "{bad}");
        }
        let bad_command = call_json(
            &Ledger,
            r#"{"op":"step","state":{"open":true,"balance":0},"command":{"Open":7}}"#,
        );
        assert!(bad_command.contains("error"), "{bad_command}");
    }
}
