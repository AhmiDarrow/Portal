//! Keeps the page drawn when the browser drops what its canvas showed.
//!
//! RemedyUI draws on demand, and the CPU window (the only one Portal's page uses, see
//! [`crate::start`]) puts only the changed rectangles on its canvas. A browser can lose the
//! canvas's picture without the page doing anything: Firefox moves the tab to another
//! compositor when it is dragged into another window and can re-create it when the window
//! moves to another monitor; a GPU reset throws away accelerated 2D canvases
//! (`contextlost`/`contextrestored`). The page then stayed blank (grey) until something in
//! it changed, since RemedyUI 0e92f3b presents everything again only after
//! `visibilitychange`.
//!
//! So this watches for those moments (the window moving or changing size or pixel ratio, the
//! page shown or focused again, a canvas restored) and, once they settle, has every window
//! present all of itself again through RemedyUI's own `visibilitychange` path (which damages
//! the whole window and asks for a frame while the page is visible).

/// How often the window's place and pixel ratio are compared; a move is caught within this.
pub const WATCH_EVERY_MS: i32 = 400;

/// How many watch ticks after something happened the whole window is presented again. Two:
/// once just after it settles, and once more for a compositor that finishes switching late.
pub const REPAINTS_AFTER_CHANGE: u8 = 2;

/// Where the browser window is and how it draws: a change means it moved, was resized, or
/// went to a monitor with another pixel ratio.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Placement {
    pub x: i32,
    pub y: i32,
    pub width: i32,
    pub height: i32,
    pub ratio: f64,
}

/// What one tick decides, given where the window was and how many repaints are still owed.
#[derive(Debug, Default)]
pub struct Watch {
    last: Option<Placement>,
    owed: u8,
}

impl Watch {
    /// Something happened that can have cost the canvas its picture.
    pub fn disturbed(&mut self) {
        self.owed = REPAINTS_AFTER_CHANGE;
    }

    /// One tick with the window's current placement (`None` while the page is hidden):
    /// whether to present everything again now. While the window keeps moving nothing is
    /// presented; the repaints come once it stops.
    pub fn tick(&mut self, now: Option<Placement>) -> bool {
        let Some(now) = now else { return false };
        let moved = self.last.is_some_and(|last| last != now);
        self.last = Some(now);
        if moved {
            self.owed = REPAINTS_AFTER_CHANGE;
            return false;
        }
        if self.owed == 0 {
            return false;
        }
        self.owed -= 1;
        true
    }
}

/// Starts watching (in a page; elsewhere there is no canvas to lose).
pub fn watch() {
    #[cfg(all(target_arch = "wasm32", target_os = "unknown"))]
    web::watch();
}

#[cfg(all(target_arch = "wasm32", target_os = "unknown"))]
mod web {
    use std::cell::RefCell;
    use std::rc::Rc;

    use wasm_bindgen::JsCast;
    use wasm_bindgen::closure::Closure;

    use super::{Placement, WATCH_EVERY_MS, Watch};

    fn placement(win: &web_sys::Window) -> Option<Placement> {
        let doc = win.document()?;
        if doc.hidden() {
            return None;
        }
        let px = |v: Result<wasm_bindgen::JsValue, wasm_bindgen::JsValue>| {
            v.ok().and_then(|v| v.as_f64()).unwrap_or(0.0) as i32
        };
        Some(Placement {
            x: px(win.screen_x()),
            y: px(win.screen_y()),
            width: px(win.inner_width()),
            height: px(win.inner_height()),
            ratio: win.device_pixel_ratio(),
        })
    }

    /// RemedyUI's `visibilitychange` listener reads `document.hidden`: on a visible page it
    /// damages every window and requests a frame, nothing else.
    fn present_everything(win: &web_sys::Window) {
        let Some(doc) = win.document() else { return };
        if doc.hidden() {
            return;
        }
        if let Ok(event) = web_sys::Event::new("visibilitychange") {
            let _ = doc.dispatch_event(&event);
        }
    }

    pub(super) fn watch() {
        let Some(win) = web_sys::window() else { return };
        let state = Rc::new(RefCell::new(Watch::default()));
        let w = win.clone();
        let s = state.clone();
        let tick = Closure::<dyn FnMut()>::new(move || {
            let now = placement(&w);
            if s.borrow_mut().tick(now) {
                present_everything(&w);
            }
        });
        let _ = win.set_interval_with_callback_and_timeout_and_arguments_0(
            tick.as_ref().unchecked_ref(),
            WATCH_EVERY_MS,
        );
        tick.forget();
        // Shown, focused or restored: present again once things settle. Canvas events do
        // not bubble, so they are caught on the way down (capture).
        let targets: [(&str, bool); 6] = [
            ("focus", false),
            ("pageshow", false),
            ("contextrestored", true),
            ("webglcontextrestored", true),
            ("contextlost", true),
            ("webglcontextlost", true),
        ];
        for (name, capture) in targets {
            let s = state.clone();
            let f = Closure::<dyn FnMut(web_sys::Event)>::new(move |_| s.borrow_mut().disturbed());
            let _ = win.add_event_listener_with_callback_and_bool(name, f.as_ref().unchecked_ref(), capture);
            f.forget();
        }
        if let Some(doc) = win.document() {
            let s = state.clone();
            let d = doc.clone();
            let f = Closure::<dyn FnMut(web_sys::Event)>::new(move |e: web_sys::Event| {
                // Our own event (`present_everything`) is not trusted: not a disturbance.
                if e.is_trusted() && !d.hidden() {
                    s.borrow_mut().disturbed();
                }
            });
            let _ = doc.add_event_listener_with_callback("visibilitychange", f.as_ref().unchecked_ref());
            f.forget();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn at(x: i32, ratio: f64) -> Option<Placement> {
        Some(Placement { x, y: 0, width: 1200, height: 800, ratio })
    }

    #[test]
    fn a_still_window_is_left_alone() {
        let mut w = Watch::default();
        assert!((0..10).all(|_| !w.tick(at(0, 1.0))));
    }

    #[test]
    fn a_moved_window_presents_twice_once_it_stops() {
        let mut w = Watch::default();
        assert!(!w.tick(at(0, 1.0)));
        // Dragging: nothing while it moves.
        assert!(!w.tick(at(40, 1.0)));
        assert!(!w.tick(at(900, 1.0)));
        // Stopped: twice, then quiet again.
        assert!(w.tick(at(900, 1.0)));
        assert!(w.tick(at(900, 1.0)));
        assert!(!w.tick(at(900, 1.0)));
    }

    #[test]
    fn a_new_pixel_ratio_counts_as_a_move() {
        let mut w = Watch::default();
        w.tick(at(0, 1.0));
        assert!(!w.tick(at(0, 1.5)));
        assert!(w.tick(at(0, 1.5)));
    }

    #[test]
    fn focus_or_a_restored_canvas_presents_while_shown_only() {
        let mut w = Watch::default();
        w.tick(at(0, 1.0));
        w.disturbed();
        // Hidden: owed, not spent.
        assert!(!w.tick(None));
        assert!(w.tick(at(0, 1.0)));
        assert!(w.tick(at(0, 1.0)));
        assert!(!w.tick(at(0, 1.0)));
    }
}
