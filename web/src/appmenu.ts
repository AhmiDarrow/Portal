/**
 * The Portal menu: what the tray icon's menu offers, on the dashboard of the
 * PC running Portal. On any other device the name stays a link to Home.
 */

import { api, ApiError, type AppInfo, type CastInfo, type Status, type UpdateInfo } from "./api";

type Loaded = {
  status: Status | null;
  update: UpdateInfo | null;
  cast: CastInfo | null;
  app: AppInfo | null;
};

// The tray icon's menu asks the same questions (crates/launcher/src/tray.rs).
export const RESTART_TEXT = "Restart the Portal server? Anything playing will stop.";
const LAN_TEXT = "Changing who can reach Portal can restart it, which stops anything playing. Continue?";
const QUIT_TEXT =
  "Quit Portal? This stops the Portal server. Anything playing or casting will stop, and Kodi will close if Portal started it.";

let brand: HTMLAnchorElement | null = null;
let menu: HTMLElement | null = null;
let busy = false;
let loaded: Loaded = { status: null, update: null, cast: null, app: null };
let note = "";

function detail(err: unknown): string {
  return err instanceof ApiError || err instanceof Error ? err.message : "That did not work.";
}

function esc(text: string): string {
  return text.replace(/[&<>"']/g, (ch) => `&#${ch.charCodeAt(0)};`);
}

function sleep(ms: number): Promise<void> {
  return new Promise((done) => setTimeout(done, ms));
}

async function quiet<T>(ask: () => Promise<T>): Promise<T | null> {
  try {
    return await ask();
  } catch {
    return null;
  }
}

/** Each answer is shown as it arrives: the engine's can take a moment. */
async function load(): Promise<void> {
  const show = <K extends keyof Loaded>(key: K, ask: () => Promise<Loaded[K]>): Promise<void> =>
    quiet(ask).then((value) => {
      loaded[key] = value;
      if (isOpen() && !busy) paint();
    });
  await Promise.all([
    show("status", api.status),
    show("update", api.update),
    show("cast", api.castInfo),
    show("app", api.app),
  ]);
}

function item(act: string, label: string, enabled = true, checked?: boolean): string {
  const role = checked === undefined ? "menuitem" : "menuitemcheckbox";
  const state = checked === undefined ? "" : ` aria-checked="${checked ? "true" : "false"}"`;
  const off = enabled && !busy ? "" : " disabled";
  // Every item keeps the tick's column, so all labels line up as in the tray menu.
  const mark = `<span class="app-check" aria-hidden="true">${checked ? "✓" : ""}</span>`;
  return `<button type="button" class="app-item" role="${role}"${state} data-app="${act}"${off}>${mark}<span>${esc(label)}</span></button>`;
}

function line(text: string): string {
  return `<p class="app-status">${esc(text)}</p>`;
}

const CARD_NAMES: Record<string, string> = { nvidia: "NVIDIA", intel: "Intel", amd: "AMD" };

/** What encodes the video now, in words. */
function encoderLine(encoder: NonNullable<AppInfo["encoder"]>): string {
  const card = CARD_NAMES[encoder.card];
  if (!card) return "Video encoding: processor (no graphics card found for it)";
  return encoder.hardware ? `Video encoding: ${card} graphics card` : "Video encoding: processor";
}

function paint(): void {
  if (!menu) return;
  const { status, update, cast, app } = loaded;
  const port = location.port || (location.protocol === "https:" ? "443" : "80");
  const tray = app?.tray === true;
  const parts: string[] = [item("home", "Open Portal")];
  if (update?.available && update.latest) parts.push(item("server", `Install update ${update.latest}…`));
  parts.push(`<p class="app-head">Server</p>`);
  parts.push(line(`Server: running on port ${port}`));
  if (status) parts.push(line(`Kodi engine: ${status.state}${status.version ? ` (${status.version})` : ""}`));
  if (update) parts.push(line(`Portal version ${update.current}`));
  if (app?.encoder) parts.push(line(encoderLine(app.encoder)));
  parts.push(`<hr />`);
  parts.push(item("lan", "Allow TVs on this network", cast !== null && tray, cast?.lan === true));
  const card = app?.encoder ? CARD_NAMES[app.encoder.card] !== undefined : false;
  parts.push(item("encoder", "Encode video on the graphics card", card, card && app?.encoder?.hardware === true));
  parts.push(item("engine", "Restart Kodi engine"));
  parts.push(item("restart", "Restart Portal server", tray));
  parts.push(item("check", "Check for updates", update !== null));
  parts.push(`<hr />`);
  parts.push(item("server", "Open settings"));
  parts.push(item("logs", "Open log folder"));
  parts.push(item("about", "About Portal"));
  parts.push(`<hr />`);
  parts.push(item("autostart", "Start with Windows", tray && typeof app?.autostart === "boolean", app?.autostart === true));
  parts.push(item("quit", "Quit Portal", tray));
  parts.push(`<p class="app-note" role="status">${esc(note)}</p>`);
  menu.innerHTML = parts.join("");
}

function say(text: string): void {
  note = text;
  paint();
}

function isOpen(): boolean {
  return menu !== null && !menu.hidden;
}

function close(): void {
  if (!menu || menu.hidden) return;
  menu.hidden = true;
  brand?.setAttribute("aria-expanded", "false");
}

async function open(): Promise<void> {
  if (!menu) return;
  note = "";
  menu.hidden = false;
  brand?.setAttribute("aria-expanded", "true");
  paint();
  menu.querySelector<HTMLButtonElement>(".app-item:not(:disabled)")?.focus();
  await load();
  if (isOpen()) paint();
}

/** Restarts the Portal server, then loads the page fresh once it answers again. */
export async function restartPortal(): Promise<void> {
  await api.appRestart();
  await reloadWhenBack();
}

/** Waits for the server to go away and answer again, then loads the page fresh. */
async function reloadWhenBack(): Promise<void> {
  const until = Date.now() + 90_000;
  let gone = false;
  while (Date.now() < until) {
    await sleep(700);
    const up = (await quiet(api.status)) !== null;
    if (!up) gone = true;
    else if (gone || Date.now() > until - 80_000) break;
  }
  location.reload();
}

async function run(act: string): Promise<void> {
  if (busy) return;
  if (act === "home" || act === "server" || act === "about") {
    close();
    location.hash = act === "home" ? "#/" : "#/" + act;
    return;
  }
  busy = true;
  try {
    if (act === "engine") {
      say("Restarting the Kodi engine…");
      loaded.status = await api.restart();
      say("The Kodi engine restarted.");
    } else if (act === "check") {
      say("Checking for updates…");
      loaded.update = await api.checkUpdate();
      const found = loaded.update.available && loaded.update.latest;
      say(found ? `Portal ${loaded.update.latest} is available.` : "Portal is up to date.");
    } else if (act === "logs") {
      await api.appLogs();
      say("The log folder is open on this PC.");
    } else if (act === "autostart") {
      loaded.app = await api.appAutostart(loaded.app?.autostart !== true);
      say(loaded.app.autostart ? "Portal starts with Windows." : "Portal no longer starts with Windows.");
    } else if (act === "encoder") {
      loaded.app = await api.appEncoder(loaded.app?.encoder?.hardware !== true);
      say(
        loaded.app.encoder?.hardware
          ? "The graphics card encodes the next video you start."
          : "The processor encodes the next video you start.",
      );
    } else if (act === "lan") {
      if (!confirm(LAN_TEXT)) return;
      const next = await api.setCastLan(loaded.cast?.lan !== true);
      loaded.cast = next;
      // An older Portal does not say; it always needed the restart.
      if (next.restart_needed === false) {
        say(next.lan ? "TVs on this network can reach Portal." : "Only this PC can reach Portal.");
        return;
      }
      say("Restarting Portal…");
      await restartPortal();
    } else if (act === "restart") {
      if (!confirm(RESTART_TEXT)) return;
      say("Restarting Portal…");
      await restartPortal();
    } else if (act === "quit") {
      if (!confirm(QUIT_TEXT)) return;
      await api.appQuit();
      say("Portal has quit. Open it again from the Start menu or desktop.");
    }
  } catch (err) {
    say(detail(err));
  } finally {
    busy = false;
    if (isOpen()) paint();
  }
}

/** Turns the Portal name into the menu's button when `local()` says this is the PC running Portal. */
export function wireAppMenu(local: () => boolean): void {
  brand = document.querySelector<HTMLAnchorElement>("a.brand");
  menu = document.querySelector<HTMLElement>("#app-menu");
  if (!brand || !menu) return;
  brand.addEventListener("click", (event) => {
    if (!local()) return;
    event.preventDefault();
    if (isOpen()) close();
    else void open();
  });
  menu.addEventListener("click", (event) => {
    const target = (event.target as HTMLElement).closest<HTMLButtonElement>("[data-app]");
    if (target && !target.disabled) void run(target.dataset.app ?? "");
  });
  document.addEventListener("click", (event) => {
    if (!isOpen()) return;
    // The path, not the target: a click on an item repaints the menu, and
    // the item that was clicked is no longer inside it.
    const path = event.composedPath();
    if (!(menu && path.includes(menu)) && !(brand && path.includes(brand))) close();
  });
  document.addEventListener("keydown", (event) => {
    if (event.key !== "Escape" || !isOpen()) return;
    close();
    brand?.focus();
  });
  window.addEventListener("hashchange", close);
}
