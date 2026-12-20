//! Minimal JSON for transition values, with no dependencies.
//!
//! Numbers keep their literal text, so an integer above 2^53 survives a round
//! trip. Equality compares numbers by their canonical form, which matches the
//! Go comparison in `statemachine.sameJSON`: `1000`, `1e3`, and `1.000e3` are
//! equal. Objects keep keys sorted, so output is canonical.

use std::collections::BTreeMap;
use std::fmt::Write as _;

/// Maximum nesting depth that the parser accepts. It bounds recursion (CP-02).
pub const MAX_DEPTH: usize = 128;

/// A JSON value.
#[derive(Debug, Clone)]
pub enum Value {
    Null,
    Bool(bool),
    /// The number literal as written. Compare with `PartialEq`, which uses the canonical form.
    Number(String),
    String(String),
    Array(Vec<Value>),
    Object(BTreeMap<String, Value>),
}

impl PartialEq for Value {
    fn eq(&self, other: &Self) -> bool {
        match (self, other) {
            (Value::Null, Value::Null) => true,
            (Value::Bool(a), Value::Bool(b)) => a == b,
            (Value::Number(a), Value::Number(b)) => {
                matches!((canonical_number(a), canonical_number(b)), (Ok(x), Ok(y)) if x == y)
            }
            (Value::String(a), Value::String(b)) => a == b,
            (Value::Array(a), Value::Array(b)) => a == b,
            (Value::Object(a), Value::Object(b)) => a == b,
            _ => false,
        }
    }
}

impl Value {
    /// Returns an object member, or `None`.
    pub fn get(&self, key: &str) -> Option<&Value> {
        match self {
            Value::Object(map) => map.get(key),
            _ => None,
        }
    }

    /// Returns the integer value of an integer literal. A fraction or an exponent is an error.
    pub fn as_i64(&self) -> Result<i64, String> {
        match self {
            Value::Number(text) => {
                text.parse::<i64>().map_err(|_| format!("number {text} is not an i64"))
            }
            _ => Err("value is not a number".to_string()),
        }
    }

    /// Returns the text of a string value.
    pub fn as_str(&self) -> Result<&str, String> {
        match self {
            Value::String(text) => Ok(text),
            _ => Err("value is not a string".to_string()),
        }
    }

    /// Returns the value of a boolean.
    pub fn as_bool(&self) -> Result<bool, String> {
        match self {
            Value::Bool(b) => Ok(*b),
            _ => Err("value is not a boolean".to_string()),
        }
    }

    /// Builds an integer number.
    pub fn int(n: i64) -> Value {
        Value::Number(n.to_string())
    }

    /// Builds an object from key and value pairs.
    pub fn object<const N: usize>(pairs: [(&str, Value); N]) -> Value {
        Value::Object(pairs.into_iter().map(|(k, v)| (k.to_string(), v)).collect())
    }

    /// Writes the value as compact JSON with sorted keys.
    pub fn to_json(&self) -> String {
        let mut out = String::new();
        write_value(&mut out, self);
        out
    }
}

/// Returns one spelling per number value: `0`, or `[-]D[.DDD]e<exp>`.
/// It matches `canonicalNumber` in the Go statemachine package.
pub fn canonical_number(text: &str) -> Result<String, String> {
    let (sign, rest) = match text.strip_prefix('-') {
        Some(r) => ("-", r),
        None => ("", text),
    };
    let lower = rest.to_ascii_lowercase();
    let (mantissa, exp) = match lower.split_once('e') {
        Some((m, e)) => {
            let e = e.strip_prefix('+').unwrap_or(e);
            (
                m.to_string(),
                e.parse::<i64>().map_err(|_| format!("number exponent {e:?} is not valid"))?,
            )
        }
        None => (lower.clone(), 0),
    };
    let (whole, frac) = mantissa.split_once('.').unwrap_or((&mantissa, ""));
    let digits = format!("{whole}{frac}");
    let leading = digits.len() - digits.trim_start_matches('0').len();
    let point = whole.len() as i64 - leading as i64;
    let trimmed = digits.trim_start_matches('0').trim_end_matches('0');
    if trimmed.is_empty() {
        return Ok("0".to_string());
    }
    let mut out = format!("{sign}{}", &trimmed[..1]);
    if trimmed.len() > 1 {
        out.push('.');
        out.push_str(&trimmed[1..]);
    }
    let exponent =
        point.checked_add(exp).and_then(|v| v.checked_sub(1)).ok_or("number exponent overflows")?;
    let _ = write!(out, "e{exponent}");
    Ok(out)
}

/// Parses one JSON document. Trailing data other than whitespace is an error.
pub fn parse(input: &str) -> Result<Value, String> {
    let mut p = Parser { bytes: input.as_bytes(), pos: 0 };
    let value = p.value(0)?;
    p.skip_ws();
    if p.pos != p.bytes.len() {
        return Err(format!("trailing data at byte {}", p.pos));
    }
    Ok(value)
}

struct Parser<'a> {
    bytes: &'a [u8],
    pos: usize,
}

impl Parser<'_> {
    fn skip_ws(&mut self) {
        while matches!(self.bytes.get(self.pos), Some(b' ' | b'\t' | b'\n' | b'\r')) {
            self.pos += 1;
        }
    }

    fn eat(&mut self, lit: &str) -> Result<(), String> {
        if self.bytes[self.pos..].starts_with(lit.as_bytes()) {
            self.pos += lit.len();
            Ok(())
        } else {
            Err(format!("expected {lit} at byte {}", self.pos))
        }
    }

    fn value(&mut self, depth: usize) -> Result<Value, String> {
        if depth > MAX_DEPTH {
            return Err("JSON nesting is too deep".to_string());
        }
        self.skip_ws();
        match self.bytes.get(self.pos) {
            Some(b'n') => self.eat("null").map(|_| Value::Null),
            Some(b't') => self.eat("true").map(|_| Value::Bool(true)),
            Some(b'f') => self.eat("false").map(|_| Value::Bool(false)),
            Some(b'"') => self.string().map(Value::String),
            Some(b'[') => self.array(depth),
            Some(b'{') => self.object(depth),
            Some(b'-' | b'0'..=b'9') => self.number(),
            _ => Err(format!("unexpected input at byte {}", self.pos)),
        }
    }

    fn array(&mut self, depth: usize) -> Result<Value, String> {
        self.pos += 1;
        let mut items = Vec::new();
        self.skip_ws();
        if self.bytes.get(self.pos) == Some(&b']') {
            self.pos += 1;
            return Ok(Value::Array(items));
        }
        loop {
            items.push(self.value(depth + 1)?);
            self.skip_ws();
            match self.bytes.get(self.pos) {
                Some(b',') => self.pos += 1,
                Some(b']') => {
                    self.pos += 1;
                    return Ok(Value::Array(items));
                }
                _ => return Err(format!("expected , or ] at byte {}", self.pos)),
            }
        }
    }

    fn object(&mut self, depth: usize) -> Result<Value, String> {
        self.pos += 1;
        let mut map = BTreeMap::new();
        self.skip_ws();
        if self.bytes.get(self.pos) == Some(&b'}') {
            self.pos += 1;
            return Ok(Value::Object(map));
        }
        loop {
            self.skip_ws();
            if self.bytes.get(self.pos) != Some(&b'"') {
                return Err(format!("expected a key at byte {}", self.pos));
            }
            let key = self.string()?;
            self.skip_ws();
            self.eat(":")?;
            let value = self.value(depth + 1)?;
            if map.insert(key, value).is_some() {
                return Err("duplicate object key".to_string());
            }
            self.skip_ws();
            match self.bytes.get(self.pos) {
                Some(b',') => self.pos += 1,
                Some(b'}') => {
                    self.pos += 1;
                    return Ok(Value::Object(map));
                }
                _ => return Err(format!("expected , or }} at byte {}", self.pos)),
            }
        }
    }

    fn number(&mut self) -> Result<Value, String> {
        let start = self.pos;
        if self.bytes.get(self.pos) == Some(&b'-') {
            self.pos += 1;
        }
        match self.bytes.get(self.pos) {
            Some(b'0') => self.pos += 1,
            Some(b'1'..=b'9') => self.digits(),
            _ => return Err(format!("bad number at byte {start}")),
        }
        if self.bytes.get(self.pos) == Some(&b'.') {
            self.pos += 1;
            if !matches!(self.bytes.get(self.pos), Some(b'0'..=b'9')) {
                return Err(format!("bad fraction at byte {start}"));
            }
            self.digits();
        }
        if matches!(self.bytes.get(self.pos), Some(b'e' | b'E')) {
            self.pos += 1;
            if matches!(self.bytes.get(self.pos), Some(b'+' | b'-')) {
                self.pos += 1;
            }
            if !matches!(self.bytes.get(self.pos), Some(b'0'..=b'9')) {
                return Err(format!("bad exponent at byte {start}"));
            }
            self.digits();
        }
        let text = std::str::from_utf8(&self.bytes[start..self.pos]).map_err(|e| e.to_string())?;
        Ok(Value::Number(text.to_string()))
    }

    fn digits(&mut self) {
        while matches!(self.bytes.get(self.pos), Some(b'0'..=b'9')) {
            self.pos += 1;
        }
    }

    fn hex4(&mut self) -> Result<u32, String> {
        let chunk = self.bytes.get(self.pos..self.pos + 4).ok_or("short unicode escape")?;
        let text = std::str::from_utf8(chunk).map_err(|e| e.to_string())?;
        self.pos += 4;
        u32::from_str_radix(text, 16).map_err(|_| "bad unicode escape".to_string())
    }

    fn string(&mut self) -> Result<String, String> {
        self.pos += 1;
        let mut out = String::new();
        loop {
            let start = self.pos;
            while let Some(&b) = self.bytes.get(self.pos) {
                if b == b'"' || b == b'\\' || b < 0x20 {
                    break;
                }
                self.pos += 1;
            }
            out.push_str(
                std::str::from_utf8(&self.bytes[start..self.pos]).map_err(|e| e.to_string())?,
            );
            match self.bytes.get(self.pos) {
                Some(b'"') => {
                    self.pos += 1;
                    return Ok(out);
                }
                Some(b'\\') => {
                    self.pos += 1;
                    self.escape(&mut out)?;
                }
                Some(_) => return Err(format!("control character in string at byte {}", self.pos)),
                None => return Err("unterminated string".to_string()),
            }
        }
    }

    fn escape(&mut self, out: &mut String) -> Result<(), String> {
        let c = *self.bytes.get(self.pos).ok_or("unterminated escape")?;
        self.pos += 1;
        match c {
            b'"' => out.push('"'),
            b'\\' => out.push('\\'),
            b'/' => out.push('/'),
            b'b' => out.push('\u{8}'),
            b'f' => out.push('\u{c}'),
            b'n' => out.push('\n'),
            b'r' => out.push('\r'),
            b't' => out.push('\t'),
            b'u' => {
                let hi = self.hex4()?;
                let code = if (0xD800..0xDC00).contains(&hi) {
                    self.eat("\\u")?;
                    let lo = self.hex4()?;
                    if !(0xDC00..0xE000).contains(&lo) {
                        return Err("bad surrogate pair".to_string());
                    }
                    0x10000 + ((hi - 0xD800) << 10) + (lo - 0xDC00)
                } else {
                    hi
                };
                out.push(char::from_u32(code).ok_or("bad unicode code point")?);
            }
            _ => return Err(format!("bad escape at byte {}", self.pos - 1)),
        }
        Ok(())
    }
}

fn write_value(out: &mut String, value: &Value) {
    match value {
        Value::Null => out.push_str("null"),
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Number(text) => out.push_str(text),
        Value::String(text) => write_string(out, text),
        Value::Array(items) => {
            out.push('[');
            for (i, item) in items.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_value(out, item);
            }
            out.push(']');
        }
        Value::Object(map) => {
            out.push('{');
            for (i, (k, v)) in map.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_string(out, k);
                out.push(':');
                write_value(out, v);
            }
            out.push('}');
        }
    }
}

fn write_string(out: &mut String, text: &str) {
    out.push('"');
    for c in text.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            c if (c as u32) < 0x20 => {
                let _ = write!(out, "\\u{:04x}", c as u32);
            }
            c => out.push(c),
        }
    }
    out.push('"');
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn canonical_numbers_match_go() {
        for (a, b) in [
            ("1000", "1e3"),
            ("1.50", "15e-1"),
            ("-0.0", "0"),
            ("9007199254740993", "9007199254740993"),
        ] {
            assert_eq!(canonical_number(a).unwrap(), canonical_number(b).unwrap(), "{a} vs {b}");
        }
        assert_ne!(
            canonical_number("9007199254740993").unwrap(),
            canonical_number("9007199254740992").unwrap()
        );
        assert_eq!(canonical_number("1000").unwrap(), "1e3");
        assert_eq!(canonical_number("-12.5").unwrap(), "-1.25e1");
        assert!(canonical_number("1e99999999999999999999").is_err());
    }

    #[test]
    fn round_trips_escapes_and_big_numbers() {
        let text = r#"{"b":[1,2.5e3,-0],"a":"Zo\u00eb \ud83d\ude80 \"q\" \\ \n \u0001 \u003c","n":9007199254740993}"#;
        let v = parse(text).unwrap();
        assert_eq!(v.get("n").unwrap().as_i64().unwrap(), 9_007_199_254_740_993);
        assert_eq!(v.get("a").unwrap().as_str().unwrap(), "Zoë 🚀 \"q\" \\ \n \u{1} <");
        let again = parse(&v.to_json()).unwrap();
        assert_eq!(v, again);
        assert!(v.to_json().starts_with(r#"{"a":"#), "keys must be sorted");
    }

    #[test]
    fn rejects_malformed_input() {
        for bad in [
            "{",
            "[1,]",
            "01",
            "1.",
            "1e",
            "\"\u{1}\"",
            "{\"a\":1,\"a\":2}",
            "\"\\ud800x\"",
            "nul",
            "1 2",
            "\"\\q\"",
        ] {
            assert!(parse(bad).is_err(), "{bad:?} must fail");
        }
        let deep = "[".repeat(MAX_DEPTH + 2) + &"]".repeat(MAX_DEPTH + 2);
        assert!(parse(&deep).is_err(), "nesting must be bounded");
    }

    #[test]
    fn numbers_compare_by_value() {
        assert_eq!(parse("{\"n\":1000}").unwrap(), parse("{\"n\":1e3}").unwrap());
        assert_ne!(parse("{\"n\":5}").unwrap(), parse("{\"n\":\"5\"}").unwrap());
        assert!(parse("1.5").unwrap().as_i64().is_err());
    }
}
