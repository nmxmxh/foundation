//! The reference ledger. It mirrors the Go test ledger in `server-kit/go/statemachine`.
//!
//! An account opens once and never goes below zero. Balance arithmetic wraps on
//! overflow, as Go `int64` does, so both runtimes agree on every input.

use crate::json::Value;
use crate::{Machine, Rejection};

/// The largest Burst that decide accepts. Go uses the same bound.
pub const MAX_BURST: i64 = 1024;

/// The ledger machine.
#[derive(Debug, Clone, Copy, Default)]
pub struct Ledger;

/// The account state.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Account {
    pub open: bool,
    pub owner: String,
    pub balance: i64,
}

/// A ledger command. The JSON field names equal the Go field names.
#[derive(Debug, Clone, Default)]
pub struct Command {
    pub open: String,
    pub deposit: i64,
    pub withdraw: i64,
    pub burst: i64,
}

/// A ledger event.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Event {
    Opened { owner: String },
    Deposited { amount: i64 },
    Withdrawn { amount: i64 },
}

const OPENED: &str = "account:opened:success";
const DEPOSITED: &str = "account:deposited:success";
const WITHDRAWN: &str = "account:withdrawn:success";

impl Machine for Ledger {
    type State = Account;
    type Command = Command;
    type Event = Event;
    const TYPE: &'static str = "account";

    fn initial(&self) -> Account {
        Account::default()
    }

    fn decide(&self, state: &Account, cmd: &Command) -> Result<Vec<Event>, Rejection> {
        if !cmd.open.is_empty() {
            if state.open {
                return Err(Rejection::new("already_open"));
            }
            return Ok(vec![Event::Opened { owner: cmd.open.clone() }]);
        }
        if !state.open {
            return Err(Rejection::new("not_open"));
        }
        if cmd.burst > MAX_BURST {
            return Err(Rejection::new("too_many_events"));
        }
        if cmd.burst > 0 {
            return Ok((0..cmd.burst).map(|_| Event::Deposited { amount: 1 }).collect());
        }
        if cmd.deposit > 0 {
            return Ok(vec![Event::Deposited { amount: cmd.deposit }]);
        }
        if cmd.withdraw > 0 {
            if cmd.withdraw > state.balance {
                return Err(Rejection::new("insufficient_funds"));
            }
            return Ok(vec![Event::Withdrawn { amount: cmd.withdraw }]);
        }
        Ok(Vec::new())
    }

    fn evolve(&self, mut state: Account, event: &Event) -> Account {
        match event {
            Event::Opened { owner } => {
                state.open = true;
                state.owner = owner.clone();
            }
            Event::Deposited { amount } => state.balance = state.balance.wrapping_add(*amount),
            Event::Withdrawn { amount } => state.balance = state.balance.wrapping_sub(*amount),
        }
        state
    }

    fn event_type(event: &Event) -> &'static str {
        match event {
            Event::Opened { .. } => OPENED,
            Event::Deposited { .. } => DEPOSITED,
            Event::Withdrawn { .. } => WITHDRAWN,
        }
    }

    fn state_to_json(state: &Account) -> Value {
        let mut out =
            vec![("open", Value::Bool(state.open)), ("balance", Value::int(state.balance))];
        // Go writes owner with omitempty.
        if !state.owner.is_empty() {
            out.push(("owner", Value::String(state.owner.clone())));
        }
        Value::Object(out.into_iter().map(|(k, v)| (k.to_string(), v)).collect())
    }

    fn state_from_json(value: &Value) -> Result<Account, String> {
        Ok(Account {
            open: optional(value, "open", Value::as_bool)?.unwrap_or(false),
            owner: optional(value, "owner", |v| v.as_str().map(str::to_string))?
                .unwrap_or_default(),
            balance: optional(value, "balance", Value::as_i64)?.unwrap_or(0),
        })
    }

    fn command_from_json(value: &Value) -> Result<Command, String> {
        if !matches!(value, Value::Object(_)) {
            return Err("command is not an object".to_string());
        }
        // Panic is a Go test hook. A command that asks for it is not portable.
        if optional(value, "Panic", Value::as_bool)?.unwrap_or(false) {
            return Err("Panic is a Go test hook".to_string());
        }
        Ok(Command {
            open: optional(value, "Open", |v| v.as_str().map(str::to_string))?.unwrap_or_default(),
            deposit: optional(value, "Deposit", Value::as_i64)?.unwrap_or(0),
            withdraw: optional(value, "Withdraw", Value::as_i64)?.unwrap_or(0),
            burst: optional(value, "Burst", Value::as_i64)?.unwrap_or(0),
        })
    }

    fn event_to_json(event: &Event) -> Value {
        match event {
            Event::Opened { owner } => Value::object([("owner", Value::String(owner.clone()))]),
            Event::Deposited { amount } | Event::Withdrawn { amount } => {
                Value::object([("amount", Value::int(*amount))])
            }
        }
    }

    fn event_from_json(event_type: &str, payload: &Value) -> Result<Event, String> {
        match event_type {
            OPENED => {
                Ok(Event::Opened { owner: required(payload, "owner")?.as_str()?.to_string() })
            }
            DEPOSITED => Ok(Event::Deposited { amount: required(payload, "amount")?.as_i64()? }),
            WITHDRAWN => Ok(Event::Withdrawn { amount: required(payload, "amount")?.as_i64()? }),
            other => Err(format!("event type {other} is not registered")),
        }
    }
}

/// Reads an optional member. A null member counts as absent, as in Go.
fn optional<T>(
    value: &Value,
    key: &str,
    read: impl Fn(&Value) -> Result<T, String>,
) -> Result<Option<T>, String> {
    match value.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(v) => read(v).map(Some).map_err(|e| format!("{key}: {e}")),
    }
}

fn required<'a>(value: &'a Value, key: &str) -> Result<&'a Value, String> {
    value.get(key).ok_or_else(|| format!("payload has no {key}"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn balance_wraps_like_go_int64() {
        let state = Account { open: true, owner: String::new(), balance: i64::MAX };
        let next = Ledger.evolve(state, &Event::Deposited { amount: 1 });
        assert_eq!(next.balance, i64::MIN);
    }

    #[test]
    fn burst_is_bounded() {
        let open = Account { open: true, ..Account::default() };
        let cmd = Command { burst: MAX_BURST + 1, ..Command::default() };
        assert_eq!(Ledger.decide(&open, &cmd), Err(Rejection::new("too_many_events")));
        let cmd = Command { burst: MAX_BURST, ..Command::default() };
        assert_eq!(Ledger.decide(&open, &cmd).unwrap().len(), MAX_BURST as usize);
    }

    #[test]
    fn decoding_rejects_wrong_types() {
        assert!(Ledger::command_from_json(&Value::int(1)).is_err());
        assert!(
            Ledger::command_from_json(&crate::json::parse(r#"{"Panic":true}"#).unwrap()).is_err()
        );
        assert!(Ledger::event_from_json("account:closed:success", &Value::Null).is_err());
        assert!(Ledger::event_from_json(DEPOSITED, &crate::json::parse("{}").unwrap()).is_err());
        assert!(
            Ledger::state_from_json(&crate::json::parse(r#"{"balance":"1"}"#).unwrap()).is_err()
        );
    }
}
