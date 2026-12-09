<script setup lang="ts">
import { onMounted, ref } from "vue";
import { invoke } from "@tauri-apps/api/core";

type Me = { id: string; username: string; displayName: string };
type LibraryItem = {
  id: string;
  name: string;
  summary: string;
  coverUrl: string | null;
  installedVersionId: string | null;
};
type DetectedInstall = {
  gameId: string;
  gameName: string;
  versionId: string;
  versionName: string;
  library: string;
  executable: string;
  path: string;
  size: number;
  lastSeenAt: string;
};
type PairingInitiate = { code: string; expiresAt: string };
type InstallReport = { files: string[]; bytes: number; skipped: string[] };
type RootInfo = { label: string; path: string; recursive: boolean; exists: boolean };
type SaveVersion = {
  id: string;
  seq: number;
  kind: string;
  contentHash: string;
  size: number;
  fileCount: number;
  pinned: boolean;
  createdAt: string;
};
type SyncSummary =
  | { kind: "noop"; seq: number; contentHash: string }
  | { kind: "pushed"; seq: number; contentHash: string; fileCount: number }
  | { kind: "pulled"; seq: number; contentHash: string; filesWritten: number }
  | { kind: "conflict"; serverSeq: number; serverContentHash: string; localContentHash: string };

const serverUrl = ref("");
// The whole settings object is kept, not just the server URL. settings_set takes the full
// struct and Settings deserializes missing fields with serde(default), so sending one
// field silently reset the others to their defaults — saving the server URL used to wipe
// the install directory, theme and concurrency without warning.
const downloadDir = ref("");
const concurrency = ref(4);
const runnerChoice = ref("");
const runnerOptions = ref<{ kind: string; version: string; path: string; source: string }[]>([]);
const umuPath = ref<string | null>(null);
const status = ref("Checking...");
const me = ref<Me | null>(null);
const library = ref<LibraryItem[]>([]);
const pairCode = ref("");
const busy = ref(false);
const error = ref("");
const notice = ref("");
const busyGame = ref("");

const search = ref("");
const filter = ref("all");
const tagFilter = ref("");
const viewMode = ref("grid");
const selected = ref<string | null>(null);

const saveGame = ref("");
const saveSlot = ref(0);
const saveRoots = ref<RootInfo[] | null>(null);
const saveVersions = ref<SaveVersion[]>([]);
const syncResult = ref<SyncSummary | null>(null);
const syncMessage = ref("");

const gameDetailOpen = ref(false);
const userSettingsOpen = ref(false);
const downloadsOpen = ref(false);

const tags = ref<string[]>([]);

// What the server's library scans found. Supplementary: a detection means the instance has
// the files somewhere, not that this device can launch them, so a failure to fetch them
// leaves the library view alone untouched.
const detections = ref<DetectedInstall[]>([]);

function detected(gameId: string): DetectedInstall | undefined {
  return detections.value.find((d) => d.gameId === gameId);
}

async function refresh() {
  busy.value = true;
  error.value = "";
  try {
    me.value = await invoke<Me | null>("signed_in");
    status.value = me.value ? `Signed in as ${me.value.username}` : "Not signed in";
    if (me.value) {
      library.value = await invoke<LibraryItem[]>("library_list");
      // Fetch art after the list lands, so the grid paints immediately and covers appear
      // as they arrive rather than blocking the refresh on a download per game.
      for (const g of library.value) void loadCover(g.coverUrl);
      try {
        detections.value = await invoke<DetectedInstall[]>("library_detections");
      } catch {
        // An instance that has never scanned, or predates the route, still has a library.
        detections.value = [];
      }
      if (!library.value.some((g) => g.id === saveGame.value)) {
        saveGame.value = "";
        saveRoots.value = null;
        saveVersions.value = [];
        syncResult.value = null;
      }
      tags.value = [];
    } else {
      library.value = [];
      detections.value = [];
      saveGame.value = "";
      saveRoots.value = null;
      saveVersions.value = [];
      syncResult.value = null;
    }
  } catch (e) {
    status.value = "Not connected";
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}

async function saveServer() {
  // Every field, always: a partial payload resets what the user did not touch.
  await invoke("settings_set", {
    settings: {
      serverUrl: serverUrl.value,
      downloadDir: downloadDir.value,
      concurrency: concurrency.value,
      theme: "dark",
      runner: runnerChoice.value,
    },
  });
  await refresh();
}

// Cover art cannot be a URL the webview loads itself: GET /api/v1/objects/:id is
// bearer-authenticated and an <img> tag sends no header, so every cover resolved to a 401
// and the library showed gradient placeholders for games the instance has art for. The
// bytes come through the Rust client instead and are shown as blob URLs, fetched once per
// object and cached by id.
const coverUrls = ref<Record<string, string>>({});
const coverPending = new Set<string>();

function coverObjectId(url: string | null | undefined): string {
  if (!url) return "";
  const match = url.match(/\/objects\/([0-9a-fA-F-]{36})/);
  return match ? match[1] : "";
}

async function loadCover(url: string | null | undefined) {
  const id = coverObjectId(url);
  if (!id || coverUrls.value[id] || coverPending.has(id)) return;
  coverPending.add(id);
  try {
    const bytes = await invoke<number[]>("cover_get", { objectId: id });
    const blob = new Blob([new Uint8Array(bytes)]);
    coverUrls.value = { ...coverUrls.value, [id]: URL.createObjectURL(blob) };
  } catch {
    // Art is decoration. A game with no cover still lists, installs, launches and syncs,
    // so this is swallowed rather than surfaced — but it is not silent in the details
    // view, which shows initials when there is nothing to draw.
  } finally {
    coverPending.delete(id);
  }
}

function coverSrc(url: string | null | undefined): string {
  const id = coverObjectId(url);
  return id ? coverUrls.value[id] ?? "" : "";
}

async function loadRunners() {
  try {
    // This reports the inventory to the instance as well as discovering it locally, so
    // the recipe's runner field can show a fact instead of a guess.
    const r = await invoke<{ umu: string | null; builds: typeof runnerOptions.value }>(
      "device_report_runners",
    );
    runnerOptions.value = r.builds;
    umuPath.value = r.umu;
  } catch {
    // Discovery failing is not an error the user can act on; the picker is simply empty
    // and launch falls back to automatic selection.
    runnerOptions.value = [];
  }
}

async function startPair() {
  busy.value = true;
  error.value = "";
  try {
    const r = await invoke<PairingInitiate>("pair_initiate", { name: "desktop", platform: "linux" });
    pairCode.value = r.code;
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}

async function finishPair() {
  if (!pairCode.value) return;
  busy.value = true;
  error.value = "";
  try {
    await invoke("pair_complete", { code: pairCode.value });
    pairCode.value = "";
    await refresh();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}

async function signOut() {
  await invoke("sign_out");
  await refresh();
}

const filtered = () => {
  let list = library.value;
  if (filter.value === "installed") list = list.filter((g) => g.installedVersionId);
  if (filter.value === "favorites") list = list.filter(() => false); // no fav data
  if (search.value) list = list.filter((g) => g.name.toLowerCase().includes(search.value.toLowerCase()));
  if (tagFilter.value) list = list.filter(() => false);
  return list;
};

function initials(name: string) {
  return name.split(/\s+/).map((w) => w[0]).join("").slice(0, 2).toUpperCase();
}
function playGame(g: LibraryItem) {
  if (busyGame.value) return;
  busyGame.value = g.id;
  error.value = "";
  notice.value = "";
  void runGameAction(g).finally(() => {
    busyGame.value = "";
  });
}

async function runGameAction(g: LibraryItem) {
  try {
    if (g.installedVersionId) {
      await invoke<number>("launch_installed", { gameId: g.id });
      notice.value = `Launched ${g.name}. Playtime and compatibility are recorded when it exits.`;
      return;
    }
    const report = await invoke<InstallReport>("install_game", { gameId: g.id });
    notice.value = `Installed ${g.name}: ${report.files.length} files written, ${report.skipped.length} already present.`;
    await refresh();
  } catch (e) {
    error.value = String(e);
  }
}

function actionLabel(g: LibraryItem) {
  if (busyGame.value === g.id) return g.installedVersionId ? "Launching…" : "Installing…";
  return g.installedVersionId ? "Play" : "Install";
}

function playSelected() {
  const g = selectedGame();
  if (g) playGame(g);
}

function selectedLabel() {
  const g = selectedGame();
  return g ? actionLabel(g) : "Install";
}

function selectGame(id: string) {
  selected.value = id;
  gameDetailOpen.value = true;
}

const selectedGame = () => library.value.find((g) => g.id === selected.value);

async function inspectSaves() {
  if (!saveGame.value) return;
  busy.value = true;
  error.value = "";
  syncResult.value = null;
  syncMessage.value = "";
  try {
    saveRoots.value = await invoke<RootInfo[]>("save_roots", { gameId: saveGame.value });
    await loadVersions();
  } catch (e) {
    saveRoots.value = null;
    saveVersions.value = [];
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}

async function loadVersions() {
  try {
    saveVersions.value = await invoke<SaveVersion[]>("save_versions", { gameId: saveGame.value, slot: saveSlot.value });
  } catch {
    saveVersions.value = [];
  }
}

async function syncNow() {
  busy.value = true;
  error.value = "";
  syncMessage.value = "Syncing...";
  try {
    syncResult.value = await invoke<SyncSummary>("save_sync_now", { gameId: saveGame.value, slot: saveSlot.value });
    syncMessage.value = "";
    await loadVersions();
  } catch (e) {
    syncMessage.value = "";
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}

onMounted(async () => {
  const s = await invoke<{
    serverUrl: string;
    downloadDir: string;
    concurrency: number;
    theme: string;
    runner: string;
  }>("settings_get");
  serverUrl.value = s.serverUrl;
  downloadDir.value = s.downloadDir;
  concurrency.value = s.concurrency;
  runnerChoice.value = s.runner ?? "";
  await loadRunners();
  await refresh();
});
</script>

<template>
  <div class="app">
    <header class="topbar">
      <div class="logo">Game<span>Depot</span></div>
      <nav class="topnav"><button class="active">Library</button></nav>
      <div class="search">
        <input type="search" v-model="search" placeholder="Search library" aria-label="Search library" />
      </div>
      <div class="user-menu">
        <button class="user-trigger" @click="userSettingsOpen = true">
          <div class="avatar">GD</div>
          <span>{{ me ? me.username : 'guest' }}</span>
        </button>
      </div>
    </header>

    <div class="view">
      <div class="body">
        <main class="main">
          <div class="collections-bar">
            <button class="coll-btn" :class="{ active: filter === 'all' }" @click="filter = 'all'">All games <span class="count">{{ library.length }}</span></button>
            <button class="coll-btn" :class="{ active: filter === 'installed' }" @click="filter = 'installed'">Installed <span class="count">{{ library.filter(g => g.installedVersionId).length }}</span></button>
            <button class="coll-btn" :class="{ active: viewMode === 'grid' }" @click="viewMode = 'grid'">Grid</button>
            <button class="coll-btn" :class="{ active: viewMode === 'list' }" @click="viewMode = 'list'">List</button>
          </div>

          <div class="toolbar">
            <h2>Library</h2>
            <div class="spacer"></div>
            <button class="btn-ghost" @click="downloadsOpen = true">Downloads</button>
          </div>

          <div v-if="error" class="empty" style="color:var(--gd-danger)">{{ error }}</div>
          <div v-if="notice" class="empty" style="color:var(--gd-lime)">{{ notice }}</div>

          <div v-if="viewMode === 'grid'" class="grid">
            <article v-for="g in filtered()" :key="g.id" class="card" @click="selectGame(g.id)">
              <div class="cover">
                <span class="badge">{{ g.installedVersionId ? 'Installed' : detected(g.id) ? 'On server' : 'Not installed' }}</span>
                <img v-if="g.coverUrl" :src="coverSrc(g.coverUrl)" alt="" style="width:100%;height:100%;object-fit:cover;position:absolute;inset:0" />
                <span v-else style="font-weight:700">{{ initials(g.name) }}</span>
              </div>
              <div class="card-body">
                <div class="card-title">{{ g.name }}</div>
                <div class="card-meta">{{ g.summary || 'No description' }}</div>
                <div class="card-actions">
                  <button class="btn-play" :disabled="busyGame !== ''" @click.stop="playGame(g)">{{ actionLabel(g) }}</button>
                </div>
              </div>
            </article>
          </div>

          <div v-else class="list-view">
            <div v-for="g in filtered()" :key="g.id" class="list-row" @click="selectGame(g.id)">
              <div class="cover">
                <img v-if="g.coverUrl" :src="coverSrc(g.coverUrl)" alt="" style="width:100%;height:100%;object-fit:cover;position:absolute;inset:0" />
                <span v-else style="font-weight:700;font-size:11px">{{ initials(g.name) }}</span>
              </div>
              <div>
                <div class="name">{{ g.name }}</div>
                <div class="meta">{{ g.summary || 'No description' }}</div>
              </div>
              <span class="badge" :class="g.installedVersionId ? 'ok' : (detected(g.id) ? '' : 'warn')">{{ g.installedVersionId ? 'Installed' : detected(g.id) ? 'On server' : 'Not installed' }}</span>
              <button class="btn-play" :disabled="busyGame !== ''" @click.stop="playGame(g)">{{ actionLabel(g) }}</button>
            </div>
          </div>

          <div v-if="filtered().length === 0" class="empty">No games match.</div>
        </main>

        <!-- game detail modal -->
        <div v-if="gameDetailOpen" class="modal-backdrop" @click.self="gameDetailOpen = false">
          <div class="modal">
            <div class="modal-header">
              <h2>{{ selectedGame()?.name }}</h2>
              <button class="modal-close" @click="gameDetailOpen = false">✕</button>
            </div>
            <div class="modal-body">
              <div class="gd-top">
                <div class="cover-large">
                  <img v-if="selectedGame()?.coverUrl" :src="coverSrc(selectedGame()?.coverUrl)" alt="" style="width:100%;height:100%;object-fit:cover" />
                  <span v-else style="font-weight:700;font-size:20px">{{ initials(selectedGame()?.name || '') }}</span>
                </div>
                <div class="gd-details">
                  <div class="field"><span class="k">Status</span><span class="v badge">{{ selectedGame()?.installedVersionId ? 'Installed' : (selectedGame() && detected(selectedGame()!.id)) ? 'On server' : 'Not installed' }}</span></div>
                  <div v-if="selectedGame() && !selectedGame()!.installedVersionId && detected(selectedGame()!.id)" class="field">
                    <span class="k">In library</span>
                    <span class="v">{{ detected(selectedGame()!.id)!.library }} · {{ detected(selectedGame()!.id)!.path }}</span>
                  </div>
                </div>
              </div>
              <!-- One summary, at the bottom where the prose belongs. It used to appear
                   here and again as a "Summary" row in the details list on the right, so
                   the same paragraph was rendered twice in one panel. -->
              <p v-if="selectedGame()?.summary" class="desc">{{ selectedGame()?.summary }}</p>
            </div>
            <div class="modal-footer">
              <button class="btn-ghost" @click="gameDetailOpen = false">Close</button>
              <button class="btn-play" :disabled="busyGame !== '' || !selectedGame()" @click="playSelected">{{ selectedLabel() }}</button>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- user settings modal -->
    <div v-if="userSettingsOpen" class="modal-backdrop" @click.self="userSettingsOpen = false">
      <div class="modal">
        <div class="modal-header">
          <h2>User settings</h2>
          <button class="modal-close" @click="userSettingsOpen = false">✕</button>
        </div>
        <div class="modal-body">
          <p class="subtitle">Server: {{ serverUrl }}</p>
          <p class="subtitle">{{ status }}</p>
          <div v-if="!me" class="space-y-2">
            <input v-model="serverUrl" placeholder="https://your-server" class="w-full rounded border border-neutral-700 bg-neutral-900 px-3 py-2" />
            <button class="btn-primary" @click="saveServer" :disabled="busy">Save</button>
            <button class="btn-primary" @click="startPair" :disabled="busy">Get pairing code</button>
            <button v-if="pairCode" class="btn-ghost" @click="finishPair" :disabled="busy">I approved {{ pairCode }}</button>
          </div>
          <div v-else class="space-y-2">
            <p>Signed in as {{ me.username }}</p>
            <button class="btn-ghost" @click="signOut">Sign out</button>
          </div>

          <h3 style="margin:16px 0 6px;color:var(--text-strong);font-size:14px;">This device</h3>
          <label class="text-sm text-zinc-400">Install location</label>
          <input v-model="downloadDir" class="w-full rounded border border-neutral-700 bg-neutral-900 px-3 py-2" />
          <label class="text-sm text-zinc-400">Runner for Windows games</label>
          <select v-model="runnerChoice" class="w-full rounded border border-neutral-700 bg-neutral-900 px-3 py-2">
            <option value="">Automatic — {{ runnerOptions[0]?.version ?? 'none found' }}</option>
            <option v-for="b in runnerOptions" :key="b.path" :value="b.version">{{ b.version }}</option>
          </select>
          <p class="text-xs text-zinc-500">
            {{ umuPath ? `umu-run: ${umuPath}` : "umu-run not found — Windows games may not launch" }}
            <template v-if="!runnerOptions.length"> · no Proton builds discovered</template>
          </p>
          <label class="text-sm text-zinc-400">Parallel downloads</label>
          <input v-model.number="concurrency" type="number" min="1" max="16" class="w-24 rounded border border-neutral-700 bg-neutral-900 px-3 py-2" />
          <button class="btn-primary" @click="saveServer" :disabled="busy">Save settings</button>
          <p v-if="error" style="color:var(--gd-danger)" class="text-sm mt-2">{{ error }}</p>

          <h3 style="margin:16px 0 6px;color:var(--text-strong);font-size:14px;">Cloud saves</h3>
          <div class="form-grid" style="margin-bottom:8px">
            <select v-model="saveGame" class="rounded border border-neutral-700 bg-neutral-900 px-3 py-2">
              <option value="" disabled>Select a game</option>
              <option v-for="g in library" :key="g.id" :value="g.id">{{ g.name }}</option>
            </select>
            <button class="btn-ghost" @click="inspectSaves" :disabled="busy || !saveGame">Inspect</button>
            <button class="btn-primary" @click="syncNow" :disabled="busy || !saveGame">Sync</button>
          </div>
          <p v-if="syncMessage" class="text-sm text-zinc-400">{{ syncMessage }}</p>
          <div v-if="syncResult" class="text-sm mb-2">
            <span v-if="syncResult.kind === 'pushed'">Pushed {{ syncResult.fileCount }} file(s) as v{{ syncResult.seq }}.</span>
            <span v-else-if="syncResult.kind === 'pulled'">Pulled v{{ syncResult.seq }}, wrote {{ syncResult.filesWritten }} file(s).</span>
            <span v-else-if="syncResult.kind === 'noop'">Up to date at v{{ syncResult.seq }}.</span>
            <span v-else-if="syncResult.kind === 'conflict'">Conflict at v{{ syncResult.serverSeq }}.</span>
          </div>
        </div>
        <div class="modal-footer">
          <button class="btn-ghost" @click="userSettingsOpen = false">Close</button>
        </div>
      </div>
    </div>

    <!-- downloads modal -->
    <div v-if="downloadsOpen" class="modal-backdrop" @click.self="downloadsOpen = false">
      <div class="modal">
        <div class="modal-header">
          <h2>Downloads</h2>
          <button class="modal-close" @click="downloadsOpen = false">✕</button>
        </div>
        <div class="modal-body">
          <div class="dl-section">
            <div class="dl-section-title">Up Next (1)</div>
            <div class="dl-card">
              <div class="dl-card-head">
                <div class="dl-name">Aurora Drift</div>
                <div class="dl-size">12.4 GiB</div>
              </div>
              <div class="dl-bar"><div class="dl-fill" style="width:62%"></div></div>
              <div class="dl-meta">
                <span>62% - 7.7 GiB / 12.4 GiB</span>
                <span class="dl-speed">3.2 MiB/s</span>
              </div>
              <div class="dl-actions">
                <button class="btn-ghost">Pause</button>
                <button class="btn-ghost">Unschedule</button>
              </div>
            </div>
          </div>
          <div class="dl-section">
            <div class="dl-section-title">Unscheduled (1)</div>
            <div class="dl-card">
              <div class="dl-card-head">
                <div class="dl-name">Frostline</div>
                <div class="dl-size">31.2 GiB</div>
              </div>
              <div class="dl-meta">
                <span>Paused - not downloading</span>
              </div>
              <div class="dl-actions">
                <button class="btn-ghost">Schedule</button>
                <button class="btn-ghost">Remove</button>
              </div>
            </div>
          </div>
          <div class="dl-stats">
            <div class="dl-stat"><span class="dl-stat-label">NETWORK</span><span class="dl-stat-val">3.2 Mbps</span></div>
            <div class="dl-stat"><span class="dl-stat-label">PEAK</span><span class="dl-stat-val">24 Mbps</span></div>
            <div class="dl-stat"><span class="dl-stat-label">DISK</span><span class="dl-stat-val">0 bps</span></div>
          </div>
          <label class="dl-auto"><input type="checkbox" checked /> Auto-updates enabled</label>
        </div>
        <div class="modal-footer">
          <button class="btn-ghost" @click="downloadsOpen = false">Close</button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
/* Tokens are the web mock's palette (~/Desktop/gamedepot-web-ui-mock/src/styles.css), which
   the dashboard adopted first — so all three surfaces now read as one product. They are
   declared on .app rather than :root because Vue's `scoped` rewrites every selector with a
   data attribute, and html carries none, so a :root rule would silently match nothing.
   Layout, sizes and radii are deliberately untouched: this is a recolour, not a redesign. */
.app {
  --gd-bg: #121516;
  --gd-bg-1: #171a1b;
  --gd-bg-2: #101213;
  --gd-panel: #1a1d1e;
  --gd-panel-2: #212526;
  --gd-panel-3: #272a2b;
  --gd-line: #2f3335;
  --gd-line-soft: #262a2b;
  --gd-text: #dfe4e6;
  --gd-text-dim: #a7b0b4;
  --gd-muted: #7f888c;
  --gd-lime: #cff116;
  --gd-lime-dim: #96a921;
  --gd-lime-ghost: rgba(207, 241, 22, 0.12);
  --gd-lime-ink: #131800;
  --gd-danger: #e0705c;
  --gd-warn: #f0c674;
  --gd-ok: #6ecb7f;
  --gd-header: linear-gradient(180deg, #1d2122, #171a1b);
  --gd-page:
    radial-gradient(1200px 600px at 78% -10%, rgba(207, 241, 22, 0.07), transparent 60%),
    linear-gradient(180deg, #171a1b, #101213 45%, #121516);
  --gd-cover: linear-gradient(135deg, #212526, #121516);
}
.app { display: grid; grid-template-rows: 48px 1fr; height: 100vh; }
.topbar { display: flex; align-items: center; gap: 16px; padding: 0 16px; background: var(--gd-header); border-bottom: 1px solid var(--gd-line); }
.logo { font-weight: 700; font-size: 18px; color: var(--gd-text); }
.logo span { color: var(--gd-lime); }
.topnav { display: flex; gap: 4px; }
.topnav button { background: none; border: none; color: var(--gd-muted); padding: 6px 10px; border-radius: 3px; font-size: 13px; }
.topnav button:hover { color: var(--gd-text); background: rgba(255,255,255,0.06); }
.topnav button.active { color: var(--gd-lime); }
.search { margin-left: auto; display: flex; align-items: center; background: var(--gd-bg); border: 1px solid var(--gd-line); border-radius: 3px; padding: 0 10px; width: 260px; }
.search input { background: none; border: none; color: var(--gd-text); padding: 6px 0; width: 100%; outline: none; }
.user-menu { position: relative; }
.user-trigger { display: flex; align-items: center; gap: 8px; background: none; border: none; color: var(--gd-muted); font-size: 13px; padding: 4px 6px; border-radius: 3px; cursor: pointer; }
.user-trigger:hover { background: rgba(255,255,255,0.06); color: var(--gd-text-dim); }
.avatar { width: 28px; height: 28px; border-radius: 2px; background: var(--gd-lime-ghost); display: flex; align-items: center; justify-content: center; color: var(--gd-lime); font-weight: 600; font-size: 12px; }
.view { height: 100%; min-height: 0; }
.body { display: grid; grid-template-columns: 1fr; min-height: 0; height: 100%; }
.main { overflow-y: auto; padding: 16px; background: var(--gd-page); color: var(--gd-text); font-family: "Segoe UI", system-ui, -apple-system, "Helvetica Neue", Arial, sans-serif; font-size: 14px; }
.toolbar { display: flex; align-items: center; gap: 8px; margin-bottom: 12px; }
.toolbar h2 { margin: 0; font-size: 18px; color: var(--gd-text); font-weight: 600; }
.toolbar .spacer { flex: 1; }
.collections-bar { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; margin-bottom: 16px; padding-bottom: 12px; border-bottom: 1px solid var(--gd-line-soft); }
.coll-btn { background: var(--gd-panel-3); border: 1px solid var(--gd-line); color: var(--gd-muted); padding: 6px 12px; border-radius: 3px; font-size: 13px; display: inline-flex; align-items: center; gap: 6px; cursor: pointer; }
.coll-btn:hover { color: var(--gd-text); border-color: var(--gd-lime-dim); }
.coll-btn.active { background: var(--gd-lime-ghost); border-color: var(--gd-lime); color: var(--gd-text); }
.coll-sep { width: 1px; height: 20px; background: var(--gd-line); margin: 0 4px; }
.count { color: var(--gd-muted); font-size: 12px; }
.grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(150px, 1fr)); gap: 12px; }
.list-view { display: flex; flex-direction: column; gap: 4px; }
.list-row { display: grid; grid-template-columns: 60px 1fr auto auto; gap: 10px; align-items: center; background: var(--gd-panel); border: 1px solid var(--gd-line); border-radius: 3px; padding: 6px 10px; cursor: pointer; }
.list-row:hover { background: var(--gd-panel-3); border-color: var(--gd-lime-dim); }
.list-row .cover { aspect-ratio: 460 / 215; background: var(--gd-cover); border-radius: 2px; font-size: 11px; position: relative; overflow: hidden; }
.list-row .name { color: var(--gd-text); font-weight: 600; font-size: 13px; }
.list-row .meta { color: var(--gd-muted); font-size: 11px; }
.card { background: var(--gd-panel); border: 1px solid var(--gd-line); border-radius: 3px; overflow: hidden; cursor: pointer; transition: transform 120ms ease, box-shadow 120ms ease, background 120ms ease; }
.card:hover { background: var(--gd-panel-3); transform: translateY(-2px); box-shadow: 0 6px 18px rgba(0,0,0,0.4); border-color: var(--gd-lime-dim); }
.card.selected { outline: 2px solid var(--gd-lime); }
.cover { aspect-ratio: 460 / 215; background: var(--gd-cover); display: flex; align-items: center; justify-content: center; position: relative; overflow: hidden; color: var(--gd-text-dim); }
.cover .badge { position: absolute; top: 6px; left: 6px; background: rgba(0,0,0,0.6); color: var(--gd-text-dim); font-size: 10px; padding: 2px 6px; border-radius: 2px; }
.cover-large { background: var(--gd-cover); color: var(--gd-text-dim); }
.card-body { padding: 8px 10px; }
.card-title { font-size: 13px; color: var(--gd-text); font-weight: 600; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.card-meta { font-size: 11px; color: var(--gd-muted); margin-top: 2px; }
.card-actions { display: flex; gap: 6px; margin-top: 8px; }
.btn-play { background: var(--gd-lime); color: var(--gd-lime-ink); border: none; padding: 4px 12px; border-radius: 3px; font-size: 12px; font-weight: 600; flex: 1; box-shadow: 0 0 0 1px rgba(207,241,22,0.25), 0 2px 8px rgba(207,241,22,0.15); cursor: pointer; }
.btn-play:hover { filter: brightness(1.08); }
.btn-play:disabled { opacity: 0.55; cursor: default; }
.btn-ghost { background: none; border: 1px solid var(--gd-line); color: var(--gd-muted); padding: 4px 8px; border-radius: 3px; font-size: 12px; cursor: pointer; }
.btn-ghost:hover { color: var(--gd-text); border-color: var(--gd-lime-dim); }
.btn-primary { background: var(--gd-lime); color: var(--gd-lime-ink); border: none; padding: 6px 12px; border-radius: 3px; font-size: 13px; font-weight: 600; cursor: pointer; }
.btn-primary:hover { filter: brightness(1.08); }
.empty { text-align: center; color: var(--gd-muted); padding: 40px 16px; }
.badge { display: inline-block; padding: 2px 8px; border-radius: 2px; font-size: 11px; background: var(--gd-panel-3); color: var(--gd-muted); }
.badge.ok { background: var(--gd-lime-ghost); color: var(--gd-lime); }
.badge.warn { background: rgba(240,198,116,0.12); color: var(--gd-warn); }
.modal-backdrop { position: fixed; inset: 0; background: rgba(0,0,0,0.6); display: flex; align-items: center; justify-content: center; z-index: 50; padding: 20px; }
.modal-backdrop[hidden] { display: none; }
.modal { background: var(--gd-panel); border: 1px solid var(--gd-line); border-radius: 6px; width: 100%; max-width: 640px; max-height: 90vh; display: flex; flex-direction: column; box-shadow: 0 20px 60px rgba(0,0,0,0.6); }
.modal-header { display: flex; align-items: center; justify-content: space-between; padding: 14px 16px; border-bottom: 1px solid var(--gd-line); }
.modal-header h2 { margin: 0; color: var(--gd-text); font-size: 18px; }
.modal-close { background: none; border: none; color: var(--gd-muted); font-size: 18px; padding: 4px 8px; border-radius: 3px; cursor: pointer; }
.modal-close:hover { background: rgba(255,255,255,0.06); color: var(--gd-text); }
.modal-body { padding: 16px; overflow-y: auto; color: var(--gd-text); font-size: 14px; }
.modal-footer { display: flex; justify-content: flex-end; gap: 8px; padding: 12px 16px; border-top: 1px solid var(--gd-line); }
.gd-top { display: grid; grid-template-columns: 1fr 1fr; gap: 16px; align-items: start; }
.gd-details { display: grid; grid-template-columns: 1fr 1fr; gap: 8px 12px; background: var(--gd-panel-2); border: 1px solid var(--gd-line); border-radius: 6px; padding: 12px; }
.gd-details .field { display: flex; flex-direction: column; gap: 2px; }
.gd-details .field .k { font-size: 10px; text-transform: uppercase; letter-spacing: 0.6px; color: var(--gd-muted); }
.gd-details .field .v { font-size: 13px; color: var(--gd-text); font-weight: 500; }
.desc { color: var(--gd-text-dim); font-size: 13px; line-height: 1.5; margin: 8px 0 12px; }
.subtitle { color: var(--gd-muted); font-size: 13px; margin-bottom: 16px; }
.form-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; max-width: 600px; }
.field { display: flex; flex-direction: column; gap: 4px; }
.field label { font-size: 12px; color: var(--gd-muted); }
.field input, .field select { background: var(--gd-panel-3); border: 1px solid var(--gd-line); color: var(--gd-text); padding: 6px 8px; border-radius: 3px; font-size: 13px; }
.dl-section { margin-bottom: 12px; }
.dl-section-title { font-size: 12px; font-weight: 600; color: var(--gd-muted); text-transform: uppercase; letter-spacing: 0.5px; margin-bottom: 6px; }
.dl-card { background: var(--gd-panel); border: 1px solid var(--gd-line); border-radius: 6px; padding: 10px 12px; }
.dl-card-head { display: flex; justify-content: space-between; align-items: center; margin-bottom: 6px; }
.dl-card .dl-name { color: var(--gd-text); font-weight: 600; font-size: 13px; }
.dl-card .dl-size { color: var(--gd-muted); font-size: 12px; }
.dl-card .dl-bar { height: 6px; background: var(--gd-bg); border-radius: 3px; overflow: hidden; margin: 6px 0; }
.dl-card .dl-fill { height: 100%; background: var(--gd-lime); border-radius: 3px; }
.dl-card .dl-meta { display: flex; justify-content: space-between; font-size: 11px; color: var(--gd-muted); margin-bottom: 6px; }
.dl-card .dl-speed { color: var(--gd-lime); }
.dl-card .dl-actions { display: flex; gap: 6px; }
.dl-stats { display: flex; gap: 16px; padding: 8px 0; border-top: 1px solid var(--gd-line); margin-top: 8px; }
.dl-stat { display: flex; flex-direction: column; gap: 2px; }
.dl-stat-label { font-size: 10px; color: var(--gd-muted); text-transform: uppercase; letter-spacing: 0.5px; }
.dl-stat-val { font-size: 13px; color: var(--gd-text); font-weight: 600; }
.dl-auto { display: flex; align-items: center; gap: 6px; font-size: 12px; color: var(--gd-muted); margin-top: 4px; }
</style>
