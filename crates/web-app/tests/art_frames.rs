//! A title's art keeps drawing after its picture turns out to be wide or square.
//!
//! The art block builds its picture inside a binding; before 1.0.12 that binding ran again
//! when a loaded picture changed the frame from poster to wide, which disposed the signals
//! the picture still on the page paints from. The next paint panicked ("the signal was
//! disposed") and took the whole dashboard down (Firefox on Portal 1.0.11). Its own test
//! binary, since the image fetcher is set for the whole process.
#![cfg(not(target_arch = "wasm32"))]

use std::sync::{Arc, Mutex, PoisonError};

use portal_web::widgets::art;
use remedy_ui::image::{set_fetcher, Fetch, FetchDone, FetchReply, FetchRequest};
use remedy_ui::reactive::Cancel;
use remedy_ui::reactive::Signal;
use remedy_ui::testing::TestApp;
use remedy_ui::El;

/// Answers every address with a solid PNG of the size its name says (`.../W x H.png`).
struct Pictures;

impl Fetch for Pictures {
    fn fetch(&self, request: FetchRequest, _cancel: Cancel, done: FetchDone) {
        let name = request.url.rsplit('/').next().unwrap_or("").trim_end_matches(".png").to_owned();
        let (w, h) = name.split_once('x').map_or((2, 3), |(w, h)| (w.parse().unwrap_or(2), h.parse().unwrap_or(3)));
        done(Ok(FetchReply::new(200, vec![("content-type".into(), "image/png".into())], png(w, h))));
    }
}

/// A `w` × `h` opaque grey PNG (stored deflate blocks, no compression).
fn png(w: u32, h: u32) -> Vec<u8> {
    fn crc(data: &[u8]) -> u32 {
        let mut c = 0xffff_ffffu32;
        for &b in data {
            c ^= u32::from(b);
            for _ in 0..8 {
                c = if c & 1 != 0 { 0xedb8_8320 ^ (c >> 1) } else { c >> 1 };
            }
        }
        !c
    }
    fn chunk(out: &mut Vec<u8>, kind: &[u8; 4], data: &[u8]) {
        out.extend_from_slice(&(data.len() as u32).to_be_bytes());
        let mut body = kind.to_vec();
        body.extend_from_slice(data);
        out.extend_from_slice(&body);
        out.extend_from_slice(&crc(&body).to_be_bytes());
    }
    let mut raw = Vec::new();
    for _ in 0..h {
        raw.push(0);
        raw.extend(std::iter::repeat_n([120u8, 120, 120], w as usize).flatten());
    }
    let mut z = vec![0x78, 0x01];
    let blocks: Vec<&[u8]> = raw.chunks(65_535).collect();
    for (i, block) in blocks.iter().enumerate() {
        z.push(u8::from(i + 1 == blocks.len()));
        let len = block.len() as u16;
        z.extend_from_slice(&len.to_le_bytes());
        z.extend_from_slice(&(!len).to_le_bytes());
        z.extend_from_slice(block);
    }
    let (mut a, mut b) = (1u32, 0u32);
    for &x in &raw {
        a = (a + u32::from(x)) % 65_521;
        b = (b + a) % 65_521;
    }
    z.extend_from_slice(&((b << 16) | a).to_be_bytes());
    let mut out = b"\x89PNG\r\n\x1a\n".to_vec();
    let mut ihdr = w.to_be_bytes().to_vec();
    ihdr.extend_from_slice(&h.to_be_bytes());
    ihdr.extend_from_slice(&[8, 2, 0, 0, 0]);
    chunk(&mut out, b"IHDR", &ihdr);
    chunk(&mut out, b"IDAT", &z);
    chunk(&mut out, b"IEND", &[]);
    out
}

#[test]
fn wide_square_and_poster_art_keep_drawing_once_loaded() {
    // Natively a painter's panic is contained by the error boundary (in a page it traps and
    // ends the app), so every panic is recorded here.
    static PANICS: Mutex<Vec<String>> = Mutex::new(Vec::new());
    std::panic::set_hook(Box::new(|info| {
        let at = info.location().map(|l| format!("{}:{}", l.file(), l.line())).unwrap_or_default();
        let msg = info
            .payload()
            .downcast_ref::<String>()
            .cloned()
            .or_else(|| info.payload().downcast_ref::<&str>().map(|s| (*s).to_owned()))
            .unwrap_or_default();
        PANICS.lock().unwrap_or_else(PoisonError::into_inner).push(format!("{at}: {msg}"));
    }));
    set_fetcher(Some(Arc::new(Pictures)));
    // The cells' width, changed once the pictures are in so every one is laid out and
    // painted again.
    let width = Signal::new(120.0f32);
    let mut app = TestApp::window(move |ui, _| {
        let cell = |el: El| {
            let c = ui.el("cell").child(el);
            let c2 = c.clone();
            c.bind(move || {
                let w = width.get();
                let _ = c2.clone().width(w);
            })
        };
        let row = ui
            .el("row")
            .row()
            .gap(8.0)
            .child(cell(art::art(ui, Some("https://art.test/320x180.png"), "Wide", "card")))
            .child(cell(art::art(ui, Some("https://art.test/200x200.png"), "Square", "card")))
            .child(cell(art::art(ui, Some("https://art.test/200x300.png"), "Poster", "")));
        ui.root().child(row);
    });
    // Fetch, decode, size the frames and draw them, over and over: a disposed picture panics
    // on its next paint.
    for _ in 0..60 {
        app.frames(1);
        let _ = remedy_ui::reactive::run_posted();
        std::thread::sleep(std::time::Duration::from_millis(5));
    }
    width.set(150.0);
    for _ in 0..10 {
        app.frames(1);
        let _ = remedy_ui::reactive::run_posted();
    }
    set_fetcher(None);
    let _ = std::panic::take_hook();
    let panics = PANICS.lock().unwrap_or_else(PoisonError::into_inner).clone();
    assert!(panics.is_empty(), "painting the art panicked: {panics:#?}");
}
