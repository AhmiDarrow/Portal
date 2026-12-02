//! Puts a panic on the browser console instead of letting the page die silently.
//!
//! On `wasm32-unknown-unknown` a Rust panic prints to a stderr nobody reads and then traps
//! (`RuntimeError: unreachable executed`), so a crashed dashboard just stops answering with
//! nothing to say why. [`install`] (called first thing in [`crate::start`], in release
//! builds too) logs the panic's message, where it happened and the JavaScript stack with
//! `console.error` before the trap.

/// The line the console shows for a panic: its message and `file:line:column`.
pub fn describe(message: &str, location: Option<(&str, u32, u32)>) -> String {
    match location {
        Some((file, line, col)) => {
            format!("Portal dashboard panicked at {file}:{line}:{col}: {message}")
        }
        None => format!("Portal dashboard panicked: {message}"),
    }
}

/// The panic payload as text (`panic!` gives `&str` or `String`).
pub fn payload_text(payload: &(dyn std::any::Any + Send)) -> &str {
    if let Some(s) = payload.downcast_ref::<&str>() {
        s
    } else if let Some(s) = payload.downcast_ref::<String>() {
        s.as_str()
    } else {
        "Box<dyn Any>"
    }
}

/// Logs every later panic to the console (the browser build only; elsewhere the default
/// hook already prints to stderr).
pub fn install() {
    #[cfg(all(target_arch = "wasm32", target_os = "unknown"))]
    {
        use std::sync::Once;
        static ONCE: Once = Once::new();
        ONCE.call_once(|| {
            std::panic::set_hook(Box::new(|info| {
                let loc = info.location().map(|l| (l.file(), l.line(), l.column()));
                let mut text = describe(payload_text(info.payload()), loc);
                let stack = js_sys_stack();
                if !stack.is_empty() {
                    text.push_str("\n\nStack:\n");
                    text.push_str(&stack);
                }
                web_sys::console::error_1(&text.into());
            }));
        });
    }
}

#[cfg(all(target_arch = "wasm32", target_os = "unknown"))]
fn js_sys_stack() -> String {
    use wasm_bindgen::prelude::*;
    #[wasm_bindgen]
    extern "C" {
        type Error;
        #[wasm_bindgen(constructor)]
        fn new() -> Error;
        #[wasm_bindgen(structural, method, getter)]
        fn stack(error: &Error) -> String;
    }
    Error::new().stack()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn describes_message_and_place() {
        assert_eq!(
            describe("boom", Some(("src/x.rs", 12, 5))),
            "Portal dashboard panicked at src/x.rs:12:5: boom"
        );
        assert_eq!(describe("boom", None), "Portal dashboard panicked: boom");
    }

    #[test]
    fn reads_str_and_string_payloads() {
        let s: Box<dyn std::any::Any + Send> = Box::new("static");
        assert_eq!(payload_text(s.as_ref()), "static");
        let s: Box<dyn std::any::Any + Send> = Box::new(String::from("owned"));
        assert_eq!(payload_text(s.as_ref()), "owned");
        let s: Box<dyn std::any::Any + Send> = Box::new(7u8);
        assert_eq!(payload_text(s.as_ref()), "Box<dyn Any>");
    }

    #[test]
    fn a_real_panic_is_described() {
        let caught = std::panic::catch_unwind(|| panic!("index {} out of range", 3)).unwrap_err();
        assert_eq!(payload_text(caught.as_ref()), "index 3 out of range");
    }
}
