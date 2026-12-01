//! Kodi runs on its own virtual X display. The desktop connection below only reads status.

use super::{EngineError, ALREADY_RUNNING};
use std::fs;
use std::os::unix::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::Mutex;
use std::time::{Duration, Instant};
use x11rb::connection::Connection;
use x11rb::protocol::xproto::{AtomEnum, ConnectionExt as _, MapState, Window};
use x11rb::rust_connection::RustConnection;

/// Kodi's own program names. The `kodi` launcher script runs one of these as
/// a child; the script itself runs as its shell, so it is not counted.
const KODI_NAMES: &[&str] = &["kodi.bin", "kodi", "kodi-x11", "kodi-wayland", "kodi-gbm"];

type XResult<T> = Result<T, Box<dyn std::error::Error>>;

// ---- processes -------------------------------------------------------------

/// The running program's file name, without the " (deleted)" a package
/// upgrade leaves on it. None for a process this user cannot look into.
fn exe_name(pid: u32) -> Option<String> {
    let exe = fs::read_link(format!("/proc/{pid}/exe")).ok()?;
    let name = exe.file_name()?.to_string_lossy().into_owned();
    Some(name.trim_end_matches(" (deleted)").to_string())
}

fn is_kodi(pid: u32) -> bool {
    exe_name(pid).is_some_and(|name| KODI_NAMES.contains(&name.as_str()))
}

fn own_uid() -> u32 {
    // SAFETY: getuid has no preconditions and cannot fail.
    unsafe { libc::getuid() }
}

fn uid_of(pid: u32) -> Option<u32> {
    use std::os::unix::fs::MetadataExt;
    fs::metadata(format!("/proc/{pid}")).ok().map(|meta| meta.uid())
}

/// Fields of `/proc/<pid>/stat` after the command name, which may hold spaces.
fn stat_fields(pid: u32) -> Option<Vec<String>> {
    let text = fs::read_to_string(format!("/proc/{pid}/stat")).ok()?;
    let rest = &text[text.rfind(')')? + 1..];
    Some(rest.split_whitespace().map(str::to_string).collect())
}

/// Gone, or a zombie waiting to be reaped.
fn ended(pid: u32) -> bool {
    stat_fields(pid).is_none_or(|fields| fields.first().is_some_and(|state| state == "Z"))
}

fn parent_of(pid: u32) -> Option<u32> {
    stat_fields(pid)?.get(1)?.parse().ok()
}

/// When a process started, in clock ticks since boot. None when it is gone.
pub(super) fn process_started(pid: u32) -> Option<u64> {
    // Field 22 of stat; the list here starts at field 3.
    stat_fields(pid)?.get(19)?.parse().ok()
}

/// This user's Kodi processes. Another user's Kodi is not ours to attach to,
/// show, hide or stop. None when `/proc` cannot be read.
#[cfg(not(test))]
pub(super) fn scan_kodi() -> Option<Vec<u32>> {
    user_kodi_pids()
}

fn user_kodi_pids() -> Option<Vec<u32>> {
    let own = own_uid();
    let mut pids = Vec::new();
    for entry in fs::read_dir("/proc").ok()? {
        let Some(pid) = entry
            .ok()
            .and_then(|entry| entry.file_name().to_str()?.parse::<u32>().ok())
        else {
            continue;
        };
        if uid_of(pid) == Some(own) && !ended(pid) && is_kodi(pid) {
            pids.push(pid);
        }
    }
    Some(pids)
}

/// Ends a process at once, as TerminateProcess does, and waits up to three
/// seconds for it to go.
fn kill_and_wait(pid: u32) {
    let Ok(target) = libc::pid_t::try_from(pid) else {
        return;
    };
    if target <= 0 {
        return;
    }
    // SAFETY: a plain signal to one process id.
    unsafe {
        libc::kill(target, libc::SIGKILL);
    }
    let deadline = Instant::now() + Duration::from_secs(3);
    while !ended(pid) && Instant::now() < deadline {
        std::thread::sleep(Duration::from_millis(20));
    }
}

pub(super) fn terminate_owned(pid: u32) {
    let pids = super::kodi_pids();
    if pids.len() != 1 || pids[0] != pid {
        return;
    }
    kill_and_wait(pid);
}

pub(super) fn stop_pid(pid: u32) {
    if pid != 0 {
        kill_and_wait(pid);
    }
}

/// One start at a time, across every Portal process of this user: an
/// exclusive `flock` on a file in the user's runtime folder.
pub(super) struct KodiStartLock(#[allow(dead_code)] fs::File);

impl KodiStartLock {
    pub(super) fn acquire() -> Result<Self, EngineError> {
        use std::os::unix::io::AsRawFd;
        let dir = std::env::var_os("XDG_RUNTIME_DIR")
            .map(PathBuf::from)
            .filter(|dir| dir.is_dir())
            .unwrap_or_else(std::env::temp_dir);
        let path = dir.join(format!("portal-kodi-start-{}.lock", own_uid()));
        let file = fs::OpenOptions::new()
            .create(true)
            .truncate(false)
            .write(true)
            .open(&path)
            .map_err(|_| EngineError::Message("Could not start Kodi.".into()))?;
        let deadline = Instant::now() + Duration::from_secs(15);
        loop {
            // SAFETY: the descriptor belongs to `file`, which is open.
            if unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) } == 0 {
                // Closing the file releases the lock.
                return Ok(Self(file));
            }
            if Instant::now() >= deadline {
                return Err(EngineError::Unavailable(ALREADY_RUNNING));
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    }
}

/// Starts Kodi in a session of its own, so it outlives Portal and is attached
/// again on the next launch, as a breakaway Kodi does on Windows. No input or
/// output is passed on. When `exe` is the `kodi` launcher script, the Kodi it
/// starts is the process returned.
pub(super) fn spawn_kodi(exe: &Path) -> Result<u32, EngineError> {
    let failed = || EngineError::Message("Could not start Kodi.".into());
    let mut command = Command::new("xvfb-run");
    command.args(["-a", "--server-args=-screen 0 1280x720x24 -nolisten tcp"])
        .arg(exe)
        .arg("--windowing=x11")
        .env_remove("WAYLAND_DISPLAY")
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null());
    // SAFETY: setsid is async-signal-safe and touches no memory.
    unsafe {
        command.pre_exec(|| {
            libc::setsid();
            Ok(())
        });
    }
    let mut child = command.spawn().map_err(|err| {
        EngineError::Message(format!("Could not launch Kodi on its private X display (xvfb-run): {err}"))
    })?;
    let started = child.id();
    // Reaped here, so an ended Kodi does not stay behind as a zombie.
    std::thread::spawn(move || {
        let _ = child.wait();
    });
    let deadline = Instant::now() + Duration::from_secs(10);
    loop {
        if is_kodi(started) {
            return Ok(started);
        }
        if let Some(pid) = user_kodi_pids()
            .unwrap_or_default()
            .into_iter()
            .find(|pid| descends_from(*pid, started))
        {
            return Ok(pid);
        }
        if ended(started) || Instant::now() >= deadline {
            return Err(failed());
        }
        std::thread::sleep(Duration::from_millis(50));
    }
}

fn descends_from(pid: u32, ancestor: u32) -> bool {
    let mut at = pid;
    for _ in 0..16 {
        match parent_of(at) {
            Some(parent) if parent == ancestor => return true,
            Some(parent) if parent > 1 => at = parent,
            _ => return false,
        }
    }
    false
}

// ---- X11 windows -----------------------------------------------------------

struct X {
    conn: RustConnection,
    root: Window,
    pid_atom: u32,
}

impl X {
    fn connect() -> XResult<Self> {
        let (conn, screen) = x11rb::connect(None)?;
        let root = conn
            .setup()
            .roots
            .get(screen)
            .ok_or("no X screen")?
            .root;
        let atom = |name: &[u8]| -> XResult<u32> { Ok(conn.intern_atom(false, name)?.reply()?.atom) };
        let pid_atom = atom(b"_NET_WM_PID")?;
        Ok(Self {
            conn,
            root,
            pid_atom,
        })
    }

    /// Kodi's top-level windows: those whose `_NET_WM_PID` is `pid`, or that
    /// name no process and have Kodi's window class. Looks through window
    /// manager frames, three levels down from the root.
    fn kodi_windows(&self, pid: u32) -> XResult<Vec<Window>> {
        let mut level = vec![self.root];
        let mut found = Vec::new();
        for _ in 0..3 {
            let trees = level
                .iter()
                .map(|window| self.conn.query_tree(*window))
                .collect::<Result<Vec<_>, _>>()?;
            // A window can go between the calls; its reply is an error.
            let children: Vec<Window> = trees
                .into_iter()
                .filter_map(|cookie| cookie.reply().ok())
                .flat_map(|tree| tree.children)
                .collect();
            let pids = children
                .iter()
                .map(|window| {
                    self.conn
                        .get_property(false, *window, self.pid_atom, AtomEnum::CARDINAL, 0, 1)
                })
                .collect::<Result<Vec<_>, _>>()?;
            let classes = children
                .iter()
                .map(|window| {
                    self.conn
                        .get_property(false, *window, AtomEnum::WM_CLASS, AtomEnum::STRING, 0, 64)
                })
                .collect::<Result<Vec<_>, _>>()?;
            let mut next = Vec::new();
            for ((window, owner), class) in children.into_iter().zip(pids).zip(classes) {
                let owner = owner
                    .reply()
                    .ok()
                    .and_then(|prop| prop.value32().and_then(|mut values| values.next()));
                let class = class.reply().ok().map(|prop| prop.value).unwrap_or_default();
                if owner == Some(pid) || (owner.is_none() && class_is_kodi(&class)) {
                    found.push(window);
                } else {
                    next.push(window);
                }
            }
            level = next;
        }
        Ok(found)
    }

    fn viewable(&self, window: Window) -> XResult<bool> {
        Ok(self.conn.get_window_attributes(window)?.reply()?.map_state == MapState::VIEWABLE)
    }

}

fn class_is_kodi(class: &[u8]) -> bool {
    class
        .split(|byte| *byte == 0)
        .any(|part| part.eq_ignore_ascii_case(b"kodi"))
}

/// One connection to the display, shared, opened again after an error.
static DISPLAY: Mutex<Option<X>> = Mutex::new(None);

fn with_x<R>(run: impl FnOnce(&X) -> XResult<R>) -> Option<R> {
    let mut slot = DISPLAY.lock().unwrap_or_else(|err| err.into_inner());
    if slot.is_none() {
        *slot = X::connect().ok();
    }
    let x = slot.as_ref()?;
    let out = run(x).and_then(|value| {
        x.conn.flush()?;
        Ok(value)
    });
    match out {
        Ok(value) => Some(value),
        Err(_) => {
            *slot = None;
            None
        }
    }
}

pub(super) fn window_visible(pid: u32) -> bool {
    with_x(|x| {
        for window in x.kodi_windows(pid)? {
            if x.viewable(window).unwrap_or(false) {
                return Ok(true);
            }
        }
        Ok(false)
    })
    .unwrap_or(false)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_this_process_from_proc() {
        let me = std::process::id();
        assert!(process_started(me).is_some());
        assert!(!ended(me));
        assert_eq!(uid_of(me), Some(own_uid()));
        assert!(!is_kodi(me));
    }
}
